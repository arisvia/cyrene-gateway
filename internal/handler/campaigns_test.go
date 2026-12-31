package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/arisvia/cyrene-gateway/internal/config"
	"github.com/arisvia/cyrene-gateway/internal/db"
	"github.com/arisvia/cyrene-gateway/internal/model"
	"github.com/arisvia/cyrene-gateway/internal/usage"
)

func TestShouldRunAutoCheckinPolicy(t *testing.T) {
	settings := db.DefaultSettings()
	settings.AutoCheckinStartTime = "10:10"
	settings.AutoCheckinIntervalHours = 24
	settings.AutoCheckinJitterMinutes = 0

	mkConn := func(auto bool) *model.ProviderConnection {
		return &model.ProviderConnection{
			ID:       "cb-1",
			Provider: "codebuddy-cn",
			AuthType: "oauth",
			IsActive: true,
			Data: model.ConnectionData{
				AccessToken: "tok",
				ProviderSpecificData: map[string]any{
					campaignAutoCheckinKey: auto,
				},
			},
		}
	}

	// 1. Disabled by default / opt-in required.
	afterWindow := time.Date(2026, 12, 31, 10, 15, 0, 0, campaignTZ)
	if shouldRunAutoCheckin(mkConn(false), settings, afterWindow) {
		t.Fatal("must not run when autoCheckin is false")
	}

	// 2. Before daily window start (10:05 UTC+8 < 10:10).
	beforeWindow := time.Date(2026, 12, 31, 10, 5, 0, 0, campaignTZ)
	if shouldRunAutoCheckin(mkConn(true), settings, beforeWindow) {
		t.Fatal("must not run before daily start window")
	}

	// 3. Inside daily window -> due.
	if !shouldRunAutoCheckin(mkConn(true), settings, afterWindow) {
		t.Fatal("expected due once daily window opens")
	}

	// 4. Already claimed today -> skip.
	claimed := mkConn(true)
	claimed.Data.SetStr(campaignLastDateKey, "2026-12-31")
	claimed.Data.SetStr(campaignLastOutcomeKey, usage.ClaimOutcomeClaimed)
	claimed.Data.SetStr(campaignLastAtKey, afterWindow.Add(-1*time.Minute).UTC().Format(time.RFC3339))
	if shouldRunAutoCheckin(claimed, settings, afterWindow) {
		t.Fatal("must skip when already claimed today")
	}

	// 5. Error earlier today -> wait 2h before retry.
	errored := mkConn(true)
	errored.Data.SetStr(campaignLastDateKey, "2026-12-31")
	errored.Data.SetStr(campaignLastOutcomeKey, usage.ClaimOutcomeError)
	errored.Data.SetStr(campaignLastAtKey, afterWindow.Add(-30*time.Minute).UTC().Format(time.RFC3339))
	if shouldRunAutoCheckin(errored, settings, afterWindow) {
		t.Fatal("must respect 2h error retry backoff")
	}
	errored.Data.SetStr(campaignLastAtKey, afterWindow.Add(-3*time.Hour).UTC().Format(time.RFC3339))
	if !shouldRunAutoCheckin(errored, settings, afterWindow) {
		t.Fatal("expected retry after 2h error backoff")
	}

	// 6. None outcome backs off for 7 days.
	noneConn := mkConn(true)
	noneConn.Data.SetStr(campaignLastDateKey, "2026-12-30")
	noneConn.Data.SetStr(campaignLastOutcomeKey, usage.ClaimOutcomeNone)
	noneConn.Data.SetStr(campaignLastAtKey, afterWindow.Add(-24*time.Hour).UTC().Format(time.RFC3339))
	if shouldRunAutoCheckin(noneConn, settings, afterWindow) {
		t.Fatal("must back off for 7d after none outcome")
	}

	// 7. Sub-daily interval (6h) runs once 6h have elapsed regardless of daily start window.
	subDaily := *settings
	subDaily.AutoCheckinIntervalHours = 6
	recent := mkConn(true)
	recent.Data.SetStr(campaignLastAtKey, beforeWindow.Add(-2*time.Hour).UTC().Format(time.RFC3339))
	recent.Data.SetStr(campaignLastOutcomeKey, usage.ClaimOutcomeAlready)
	if shouldRunAutoCheckin(recent, &subDaily, beforeWindow) {
		t.Fatal("sub-daily 6h interval must not fire after 2h")
	}
	recent.Data.SetStr(campaignLastAtKey, beforeWindow.Add(-7*time.Hour).UTC().Format(time.RFC3339))
	if !shouldRunAutoCheckin(recent, &subDaily, beforeWindow) {
		t.Fatal("sub-daily 6h interval must fire after 7h")
	}
}

func TestAutoCheckinToggleAndSweep(t *testing.T) {
	database, err := db.Open(":memory:")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer database.Close()

	var claims atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v2/billing/meter/checkin-activity-status":
			fmt.Fprint(w, `{"code":0,"msg":"OK","data":{"active":true,"today_checked_in":false,"today_credit":100}}`)
		case "/v2/billing/meter/daily-checkin":
			claims.Add(1)
			fmt.Fprint(w, `{"code":0,"msg":"OK","data":{"credit":100}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	srv := NewServer(database, &config.Config{AllowPrivateNetworks: true})
	settings := db.DefaultSettings()
	settings.AutoCheckinStartTime = "00:00"
	settings.AutoCheckinJitterMinutes = 0
	settings.AutoCheckinStaggerSeconds = 0
	if err := database.SaveSettings(settings); err != nil {
		t.Fatalf("save settings: %v", err)
	}

	c1 := &model.ProviderConnection{
		ID: "cb-auto-1", Provider: "codebuddy-cn", AuthType: "oauth", IsActive: true, Priority: 1,
		Data: model.ConnectionData{AccessToken: "tok-1", BaseURL: upstream.URL},
	}
	c2 := &model.ProviderConnection{
		ID: "cb-manual-2", Provider: "codebuddy-cn", AuthType: "oauth", IsActive: true, Priority: 2,
		Data: model.ConnectionData{AccessToken: "tok-2", BaseURL: upstream.URL},
	}
	cOpenAI := &model.ProviderConnection{
		ID: "oa-1", Provider: "openai", AuthType: "api-key", IsActive: true, Priority: 1,
		Data: model.ConnectionData{APIKey: "sk-test"},
	}
	for _, c := range []*model.ProviderConnection{c1, c2, cOpenAI} {
		if err := database.CreateConnection(c); err != nil {
			t.Fatalf("create conn %s: %v", c.ID, err)
		}
	}

	localReq := func(method, target, body string) *http.Request {
		r := httptest.NewRequest(method, target, bytes.NewBufferString(body))
		r.Host = "127.0.0.1:8317"
		r.RemoteAddr = "127.0.0.1:1234"
		return r
	}

	// Toggle c1 ON via HTTP handler.
	req := localReq("PUT", "/api/usage/connection/cb-auto-1/campaigns/auto", `{"enabled":true}`)
	rec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("toggle status = %d, body = %s", rec.Code, rec.Body.String())
	}

	// Unsupported provider must return 400.
	reqBad := localReq("PUT", "/api/usage/connection/oa-1/campaigns/auto", `{"enabled":true}`)
	recBad := httptest.NewRecorder()
	srv.Handler.ServeHTTP(recBad, reqBad)
	if recBad.Code != http.StatusBadRequest {
		t.Fatalf("unsupported provider toggle status = %d, want 400", recBad.Code)
	}

	// Run sweep: only c1 should be claimed.
	srv.runCampaignCheckinSweep(context.Background(), time.Now())
	if got := claims.Load(); got != 1 {
		t.Fatalf("claims = %d, want 1", got)
	}

	updated, err := database.GetConnection("cb-auto-1")
	if err != nil {
		t.Fatalf("reload c1: %v", err)
	}
	if updated.Data.Str(campaignLastOutcomeKey) != usage.ClaimOutcomeClaimed {
		t.Fatalf("persisted outcome = %q, want claimed", updated.Data.Str(campaignLastOutcomeKey))
	}
	if updated.Data.Str(campaignLastDateKey) == "" {
		t.Fatal("expected lastCampaignCheckinDate to be persisted")
	}

	// Second sweep same day must be a no-op.
	srv.runCampaignCheckinSweep(context.Background(), time.Now())
	if got := claims.Load(); got != 1 {
		t.Fatalf("second sweep same day should not re-claim, got %d", got)
	}

	// Verify PATCH /api/settings normalizes and persists auto-checkin policy.
	patchReq := localReq("PATCH", "/api/settings", `{"autoCheckinStartTime":"09:30","autoCheckinIntervalHours":12,"autoCheckinJitterMinutes":45,"autoCheckinStaggerSeconds":20}`)
	patchRec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(patchRec, patchReq)
	if patchRec.Code != http.StatusOK {
		t.Fatalf("patch settings status = %d, body = %s", patchRec.Code, patchRec.Body.String())
	}
	getReq := localReq("GET", "/api/settings", "")
	getRec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(getRec, getReq)
	var gotSettings db.Settings
	if err := json.Unmarshal(getRec.Body.Bytes(), &gotSettings); err != nil {
		t.Fatalf("unmarshal settings: %v", err)
	}
	if gotSettings.AutoCheckinStartTime != "09:30" || gotSettings.AutoCheckinIntervalHours != 12 ||
		gotSettings.AutoCheckinJitterMinutes != 45 || gotSettings.AutoCheckinStaggerSeconds != 20 {
		t.Fatalf("unexpected settings = %+v", gotSettings)
	}
}
