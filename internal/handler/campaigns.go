package handler

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/arisvia/cyrene-gateway/internal/db"
	"github.com/arisvia/cyrene-gateway/internal/model"
	"github.com/arisvia/cyrene-gateway/internal/usage"
)

const (
	campaignAutoCheckinKey    = "autoCheckin"
	campaignLastDateKey       = "lastCampaignCheckinDate"
	campaignLastAtKey         = "lastCampaignCheckinAt"
	campaignLastOutcomeKey    = "lastCampaignCheckinOutcome"
	campaignLastAmountKey     = "lastCampaignCheckinAmount"
	campaignLastMessageKey    = "lastCampaignCheckinMessage"
	campaignSweepInterval     = 5 * time.Minute
	campaignErrorRetryBackoff = 2 * time.Hour
	campaignNoneCooldown      = 7 * 24 * time.Hour
)

// campaignTZ uses fixed UTC+8 because both CodeBuddy (00:00 CST) and Qoder (10:00 CST)
// reset their daily reward windows on China Standard Time, independent of host tzdata.
var campaignTZ = time.FixedZone("UTC+8", 8*3600)

func isValidHHMM(s string) bool {
	_, _, ok := parseHHMM(s)
	return ok
}

func parseHHMM(s string) (int, int, bool) {
	parts := strings.Split(strings.TrimSpace(s), ":")
	if len(parts) != 2 || len(parts[0]) != 2 || len(parts[1]) != 2 {
		return 0, 0, false
	}
	h, err1 := strconv.Atoi(parts[0])
	m, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil || h < 0 || h > 23 || m < 0 || m > 59 {
		return 0, 0, false
	}
	return h, m, true
}

// campaignJitterOffset derives a deterministic pseudo-random delay within [0, jitterMinutes]
// for (connID, dateUTC8) so each account spreads naturally across the daily window and
// gateway restarts do not re-roll or prematurely fire today's check-in.
func campaignJitterOffset(connID, dateUTC8 string, jitterMinutes int) time.Duration {
	if jitterMinutes <= 0 {
		return 0
	}
	sum := sha256.Sum256([]byte(connID + "|" + dateUTC8))
	maxSec := uint64(jitterMinutes) * 60
	sec := binary.BigEndian.Uint64(sum[:8]) % (maxSec + 1)
	return time.Duration(sec) * time.Second
}

func connectionAutoCheckinEnabled(conn *model.ProviderConnection) bool {
	if conn == nil || conn.Data.ProviderSpecificData == nil {
		return false
	}
	b, _ := conn.Data.ProviderSpecificData[campaignAutoCheckinKey].(bool)
	return b
}

// shouldRunAutoCheckin evaluates whether conn is due for an automatic campaign check-in
// at now under the active global scheduling policy.
func shouldRunAutoCheckin(conn *model.ProviderConnection, settings *db.Settings, now time.Time) bool {
	if conn == nil || !conn.IsActive || !usage.CampaignSupported(conn.Provider) {
		return false
	}
	if !connectionAutoCheckinEnabled(conn) {
		return false
	}
	if conn.Data.AccessToken == "" && conn.Data.APIKey == "" {
		return false
	}

	startTime := "10:10"
	intervalHours := 24
	jitterMinutes := 60
	if settings != nil {
		if isValidHHMM(settings.AutoCheckinStartTime) {
			startTime = settings.AutoCheckinStartTime
		}
		if settings.AutoCheckinIntervalHours > 0 {
			intervalHours = settings.AutoCheckinIntervalHours
		}
		if settings.AutoCheckinJitterMinutes >= 0 {
			jitterMinutes = settings.AutoCheckinJitterMinutes
		}
	}

	lastDate := conn.Data.Str(campaignLastDateKey)
	lastOutcome := conn.Data.Str(campaignLastOutcomeKey)
	var lastAt time.Time
	if raw := conn.Data.Str(campaignLastAtKey); raw != "" {
		if parsed, err := time.Parse(time.RFC3339, raw); err == nil {
			lastAt = parsed
		}
	}

	// Accounts with no eligible campaign (e.g. Free Qoder or CodeBuddy Intl) back off to
	// a weekly re-check instead of probing upstream every day.
	if lastOutcome == usage.ClaimOutcomeNone && !lastAt.IsZero() && now.Sub(lastAt) < campaignNoneCooldown {
		return false
	}

	if intervalHours < 24 {
		if lastAt.IsZero() {
			return true
		}
		if lastOutcome == usage.ClaimOutcomeError {
			return now.Sub(lastAt) >= min(campaignErrorRetryBackoff, time.Duration(intervalHours)*time.Hour)
		}
		return now.Sub(lastAt) >= time.Duration(intervalHours)*time.Hour
	}

	nowCN := now.In(campaignTZ)
	today := nowCN.Format("2006-01-02")
	startH, startM, _ := parseHHMM(startTime)
	windowStart := time.Date(nowCN.Year(), nowCN.Month(), nowCN.Day(), startH, startM, 0, 0, campaignTZ)
	windowStart = windowStart.Add(campaignJitterOffset(conn.ID, today, jitterMinutes))
	if nowCN.Before(windowStart) {
		return false
	}
	if lastDate == today {
		if lastOutcome == usage.ClaimOutcomeError && (lastAt.IsZero() || now.Sub(lastAt) >= campaignErrorRetryBackoff) {
			return true
		}
		return false
	}
	return true
}

// claimConnectionCampaigns executes one check-then-claim round for conn, persists the
// outcome metadata, and refreshes quota headroom immediately when credits are granted.
func (s *Server) claimConnectionCampaigns(ctx context.Context, conn *model.ProviderConnection) usage.ClaimSummary {
	if conn == nil {
		return usage.ClaimSummary{Supported: false, Outcome: usage.ClaimOutcomeError, Message: "connection not found"}
	}
	if !usage.CampaignSupported(conn.Provider) {
		return usage.ClaimSummary{
			Supported: false,
			Outcome:   usage.ClaimOutcomeNone,
			Message:   "No campaign API for " + conn.Provider,
		}
	}

	s.tryRefreshToken(conn)

	client := s.getHTTPClient(20 * time.Second)
	creds := usage.QuotaCredentials{
		Provider:    conn.Provider,
		APIKey:      conn.Data.APIKey,
		AccessToken: conn.Data.AccessToken,
		BaseURL:     conn.Data.BaseURL,
	}
	res := usage.ClaimCampaigns(ctx, client, creds)

	now := time.Now()
	patch := map[string]any{
		campaignLastDateKey:    now.In(campaignTZ).Format("2006-01-02"),
		campaignLastAtKey:      now.UTC().Format(time.RFC3339),
		campaignLastOutcomeKey: res.Outcome,
		campaignLastAmountKey:  res.Amount,
		campaignLastMessageKey: res.Message,
	}
	if s.DB != nil {
		_ = s.DB.UpdateConnectionProviderData(conn.ID, patch)
	}

	if res.Outcome == usage.ClaimOutcomeClaimed && usage.QuotaSupported(conn.Provider) {
		quotaRes := usage.FetchQuota(ctx, client, usage.QuotaCredentials{
			Provider:     conn.Provider,
			APIKey:       conn.Data.APIKey,
			AccessToken:  conn.Data.AccessToken,
			ProjectID:    conn.Data.Str("projectId"),
			Organization: conn.Data.Str("organizationName"),
			BaseURL:      conn.Data.BaseURL,
		})
		s.persistQuotaDeadline(conn, quotaRes)
		s.reconcileQuotaRecovery(conn, quotaRes)
	}
	return res
}

// handleConnectionCampaignClaim runs one check-then-claim round of the upstream activity
// API (Qoder daily credits, CodeBuddy/WorkBuddy check-in) by path id; upstreams dedupe
// per reward window, so repeats report "already" instead of double-granting.
func (s *Server) handleConnectionCampaignClaim(w http.ResponseWriter, r *http.Request) {
	conn, err := s.DB.GetConnection(r.PathValue("id"))
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "connection not found"})
		return
	}
	writeJSON(w, http.StatusOK, s.claimConnectionCampaigns(r.Context(), conn))
}

// handleConnectionCampaignAutoToggle enables or disables per-account scheduled daily
// check-in for connections whose provider supports claimable campaigns.
func (s *Server) handleConnectionCampaignAutoToggle(w http.ResponseWriter, r *http.Request) {
	conn, err := s.DB.GetConnection(r.PathValue("id"))
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "connection not found"})
		return
	}
	if !usage.CampaignSupported(conn.Provider) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "campaign check-in not supported for " + conn.Provider})
		return
	}
	var req struct {
		Enabled bool `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON"})
		return
	}
	if err := s.DB.UpdateConnectionProviderData(conn.ID, map[string]any{campaignAutoCheckinKey: req.Enabled}); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to update auto check-in setting"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "autoCheckin": req.Enabled})
}

// StartBackgroundCampaignCheckin periodically checks opted-in accounts against the global
// auto check-in policy and claims daily credits with jitter and per-account staggering.
func (s *Server) StartBackgroundCampaignCheckin(ctx context.Context) {
	go func() {
		select {
		case <-ctx.Done():
			return
		case <-time.After(45 * time.Second):
		}
		s.runCampaignCheckinSweep(ctx, time.Now())

		ticker := time.NewTicker(campaignSweepInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				s.runCampaignCheckinSweep(ctx, now)
			}
		}
	}()
}

func (s *Server) runCampaignCheckinSweep(ctx context.Context, now time.Time) {
	if s.DB == nil {
		return
	}
	settings, err := s.DB.GetSettings()
	if err != nil {
		return
	}
	conns, err := s.DB.ListConnections()
	if err != nil {
		return
	}

	var due []*model.ProviderConnection
	for i := range conns {
		if shouldRunAutoCheckin(&conns[i], settings, now) {
			due = append(due, &conns[i])
		}
	}
	if len(due) == 0 {
		return
	}

	stagger := time.Duration(max(settings.AutoCheckinStaggerSeconds, 0)) * time.Second
	for i, conn := range due {
		if ctx.Err() != nil {
			return
		}
		if i > 0 && stagger > 0 {
			timer := time.NewTimer(stagger)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
		res := s.claimConnectionCampaigns(ctx, conn)
		slog.Info("Auto campaign check-in finished",
			slog.String("provider", conn.Provider),
			slog.String("connection", conn.ID),
			slog.String("outcome", res.Outcome),
			slog.Float64("amount", res.Amount),
			slog.String("message", res.Message),
		)
	}
}
