package db

import (
	"os"
	"strings"
	"testing"
	"time"
)

func setupTestDB(t *testing.T) *DB {
	t.Helper()
	tmpFile, err := os.CreateTemp("", "cyrene-test-*.sqlite")
	if err != nil {
		t.Fatal(err)
	}
	tmpFile.Close()
	t.Cleanup(func() { os.Remove(tmpFile.Name()) })

	d, err := Open(tmpFile.Name())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

func TestSaveUsageEntry(t *testing.T) {
	d := setupTestDB(t)

	entry := &UsageEntry{
		Timestamp:        "2026-07-22T10:00:00Z",
		Provider:         "openai",
		Model:            "gpt-4o",
		ConnectionID:     "conn-1",
		APIKey:           "sk-test123",
		Endpoint:         "/v1/chat/completions",
		PromptTokens:     100,
		CompletionTokens: 50,
		Status:           "ok",
	}

	if err := d.SaveUsageEntry(entry); err != nil {
		t.Fatalf("SaveUsageEntry: %v", err)
	}

	// Verify history
	entries, err := d.GetUsageHistory(UsageFilter{Limit: 10})
	if err != nil {
		t.Fatalf("GetUsageHistory: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("expected 1 entry, got %d", len(entries))
	}
	if entries[0].Provider != "openai" {
		t.Errorf("expected provider openai, got %s", entries[0].Provider)
	}
	if entries[0].PromptTokens != 100 {
		t.Errorf("expected 100 prompt tokens, got %d", entries[0].PromptTokens)
	}

	// Verify daily aggregation
	day, err := d.GetUsageDaily("2026-07-22")
	if err != nil {
		t.Fatalf("GetUsageDaily: %v", err)
	}
	if day.Requests != 1 {
		t.Errorf("expected 1 request, got %d", day.Requests)
	}
	if day.PromptTokens != 100 {
		t.Errorf("expected 100 prompt tokens in daily, got %d", day.PromptTokens)
	}
	if day.ByProvider["openai"].Requests != 1 {
		t.Errorf("expected 1 request for openai in byProvider")
	}

	// Verify lifetime counter
	lifetime, err := d.GetTotalRequestsLifetime()
	if err != nil {
		t.Fatalf("GetTotalRequestsLifetime: %v", err)
	}
	if lifetime != 1 {
		t.Errorf("expected lifetime 1, got %d", lifetime)
	}
}

func TestSaveUsageEntryEveryCallIsNewEvent(t *testing.T) {
	d := setupTestDB(t)

	entry := &UsageEntry{
		Timestamp:        "2026-07-22T10:00:00Z",
		Provider:         "openai",
		Model:            "gpt-4o",
		ConnectionID:     "conn-1",
		PromptTokens:     100,
		CompletionTokens: 50,
	}

	if err := d.SaveUsageEntry(entry); err != nil {
		t.Fatal(err)
	}
	// Each call records a new request, even for the same object or a foreign ID.
	entry.ID = 1
	if err := d.SaveUsageEntry(entry); err != nil {
		t.Fatal(err)
	}

	entries, err := d.GetUsageHistory(UsageFilter{Limit: 10})
	if err != nil || len(entries) != 2 {
		t.Fatalf("expected 2 events, got %d: %v", len(entries), err)
	}
	day, err := d.GetUsageDaily("2026-07-22")
	if err != nil || day.Requests != 2 {
		t.Fatalf("expected daily 2, got %+v: %v", day, err)
	}
	lifetime, err := d.GetTotalRequestsLifetime()
	if err != nil || lifetime != 2 {
		t.Fatalf("expected lifetime 2, got %d: %v", lifetime, err)
	}
}

func TestSaveUsageEntrySameSecondDistinctDimensions(t *testing.T) {
	d := setupTestDB(t)
	for _, variant := range []struct{ key, endpoint, status string }{
		{"key-a", "/v1/chat/completions", "ok"},
		{"key-b", "/v1/chat/completions", "ok"},
		{"key-a", "/v1/messages", "ok"},
		{"key-a", "/v1/chat/completions", "error"},
	} {
		if err := d.SaveUsageEntry(&UsageEntry{
			Timestamp: "2026-07-22T10:00:00Z", Provider: "openai", Model: "m", ConnectionID: "conn",
			APIKey: variant.key, Endpoint: variant.endpoint, Status: variant.status,
			PromptTokens: 10, CompletionTokens: 5, Cost: 0.25,
		}); err != nil {
			t.Fatal(err)
		}
	}
	history, err := d.GetUsageHistory(UsageFilter{})
	if err != nil || len(history) != 4 {
		t.Fatalf("history = %d, want 4: %v", len(history), err)
	}
	if history[0].Status != "error" {
		t.Fatalf("lost error event: %+v", history[0])
	}
	day, err := d.GetUsageDaily("2026-07-22")
	if err != nil || day.Requests != 4 || day.PromptTokens != 40 || day.CompletionTokens != 20 || day.Cost != 1 || day.ByProvider["openai"].Requests != 4 || day.ByModel["m|openai"].Requests != 4 {
		t.Fatalf("daily = %+v: %v", day, err)
	}
	lifetime, err := d.GetTotalRequestsLifetime()
	if err != nil || lifetime != 4 {
		t.Fatalf("lifetime = %d, want 4: %v", lifetime, err)
	}
	summary, err := d.GetUsageSummary(time.Time{}, time.Time{})
	if err != nil || summary.ByKey["key-a"].Requests != 3 || summary.ByKey["key-b"].Requests != 1 || summary.ByEndpoint["/v1/chat/completions"].Requests != 3 || summary.ByEndpoint["/v1/messages"].Requests != 1 {
		t.Fatalf("dimensions = %+v / %+v: %v", summary.ByKey, summary.ByEndpoint, err)
	}
}

func TestSaveUsageEntryDailyUsesUTC(t *testing.T) {
	d := setupTestDB(t)
	if err := d.SaveUsageEntry(&UsageEntry{
		Timestamp: "2026-07-22T01:00:00+02:00", Provider: "p", Model: "m", PromptTokens: 10,
	}); err != nil {
		t.Fatal(err)
	}
	day, err := d.GetUsageDaily("2026-07-21")
	if err != nil || day.Requests != 1 || day.PromptTokens != 10 {
		t.Fatalf("UTC daily bucket not used: %+v: %v", day, err)
	}
}

func TestGetUsageSummaryPropagatesQueryErrors(t *testing.T) {
	d := setupTestDB(t)
	if _, err := d.conn.Exec(`DROP TABLE usageHistory`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.GetUsageSummary(time.Time{}, time.Time{}); err == nil {
		t.Fatal("query failure was reported as empty usage")
	}
}

func TestGetUsageHistoryFilter(t *testing.T) {
	d := setupTestDB(t)

	d.SaveUsageEntry(&UsageEntry{
		Timestamp: "2026-07-22T10:00:00Z", Provider: "openai", Model: "gpt-4o",
		PromptTokens: 10, CompletionTokens: 5,
	})
	d.SaveUsageEntry(&UsageEntry{
		Timestamp: "2026-07-22T11:00:00Z", Provider: "anthropic", Model: "claude-3",
		PromptTokens: 20, CompletionTokens: 10,
	})

	// Filter by provider
	entries, _ := d.GetUsageHistory(UsageFilter{Provider: "openai", Limit: 10})
	if len(entries) != 1 {
		t.Fatalf("expected 1 openai entry, got %d", len(entries))
	}

	// Filter by model
	entries, _ = d.GetUsageHistory(UsageFilter{Model: "claude-3", Limit: 10})
	if len(entries) != 1 {
		t.Fatalf("expected 1 claude-3 entry, got %d", len(entries))
	}
}

func TestSaveRequestDetail(t *testing.T) {
	d := setupTestDB(t)

	rd := &RequestDetail{
		ID:           "detail-1",
		Timestamp:    "2026-07-22T10:00:00Z",
		Provider:     "openai",
		Model:        "gpt-4o",
		ConnectionID: "conn-1",
		Status:       "ok",
		Data:         `{"id":"detail-1","provider":"openai","model":"gpt-4o","latency":{"total":150}}`,
	}

	if err := d.SaveRequestDetail(rd); err != nil {
		t.Fatalf("SaveRequestDetail: %v", err)
	}

	// Get by ID
	detail, err := d.GetRequestDetailByID("detail-1")
	if err != nil {
		t.Fatalf("GetRequestDetailByID: %v", err)
	}
	if detail == nil {
		t.Fatal("expected detail, got nil")
	}

	// Get paginated
	result, err := d.GetRequestDetails(RequestDetailFilter{Page: 1, PageSize: 10})
	if err != nil {
		t.Fatalf("GetRequestDetails: %v", err)
	}
	if result.Pagination.TotalItems != 1 {
		t.Errorf("expected 1 total item, got %d", result.Pagination.TotalItems)
	}
	if len(result.Details) != 1 {
		t.Errorf("expected 1 detail, got %d", len(result.Details))
	}
}

func TestGetUsageDailyRange(t *testing.T) {
	d := setupTestDB(t)

	d.SaveUsageEntry(&UsageEntry{
		Timestamp: "2026-07-20T10:00:00Z", Provider: "openai", Model: "gpt-4o",
		PromptTokens: 10, CompletionTokens: 5,
	})
	d.SaveUsageEntry(&UsageEntry{
		Timestamp: "2026-07-22T10:00:00Z", Provider: "openai", Model: "gpt-4o",
		PromptTokens: 20, CompletionTokens: 10,
	})

	days, err := d.GetUsageDailyRange("2026-07-21")
	if err != nil {
		t.Fatalf("GetUsageDailyRange: %v", err)
	}
	if len(days) != 1 {
		t.Fatalf("expected 1 day from 2026-07-21 onwards, got %d", len(days))
	}
	if _, ok := days["2026-07-22"]; !ok {
		t.Error("expected 2026-07-22 in range")
	}
}

func TestGetUsageSummaryDimensions(t *testing.T) {
	d := setupTestDB(t)

	d.SaveUsageEntry(&UsageEntry{
		Timestamp: "2026-07-20T10:00:00Z", Provider: "openai", Model: "gpt-4o",
		APIKey: "sk-client-a", Endpoint: "/v1/chat/completions",
		PromptTokens: 10, CompletionTokens: 5, Cost: 0.01,
	})
	d.SaveUsageEntry(&UsageEntry{
		Timestamp: "2026-07-22T10:00:00Z", Provider: "anthropic", Model: "claude-3-5-sonnet",
		APIKey: "sk-client-b", Endpoint: "/v1/messages",
		PromptTokens: 30, CompletionTokens: 15, Cost: 0.05,
	})
	d.SaveUsageEntry(&UsageEntry{
		Timestamp: "2026-07-22T11:00:00Z", Provider: "qoder", Model: "efficient",
		APIKey: "", Endpoint: "/v1/chat/completions",
		PromptTokens: 20, CompletionTokens: 10, Cost: 0.0,
	})

	start, err := time.Parse(time.RFC3339, "2026-07-21T00:00:00Z")
	if err != nil {
		t.Fatal(err)
	}
	summary, err := d.GetUsageSummary(start, time.Time{})
	if err != nil {
		t.Fatalf("GetUsageSummary: %v", err)
	}
	byKey, byEndpoint := summary.ByKey, summary.ByEndpoint

	if len(byKey) != 2 {
		t.Fatalf("expected 2 keys (sk-client-b and default), got %d", len(byKey))
	}
	if byKey["sk-client-b"].Requests != 1 || byKey["sk-client-b"].PromptTokens != 30 {
		t.Errorf("unexpected stats for sk-client-b: %+v", byKey["sk-client-b"])
	}
	if byKey["default"].Requests != 1 || byKey["default"].PromptTokens != 20 {
		t.Errorf("unexpected stats for default key: %+v", byKey["default"])
	}

	if len(byEndpoint) != 2 {
		t.Fatalf("expected 2 endpoints, got %d", len(byEndpoint))
	}
	if byEndpoint["/v1/messages"].Requests != 1 {
		t.Errorf("unexpected stats for /v1/messages: %+v", byEndpoint["/v1/messages"])
	}
	if byEndpoint["/v1/chat/completions"].Requests != 1 {
		t.Errorf("unexpected stats for /v1/chat/completions: %+v", byEndpoint["/v1/chat/completions"])
	}
}

// Cache hits and failures must survive the daily aggregate, which is the path
// the stats endpoint reads for every period except 24h. Dropping them there
// would make the KPI show a hit rate that silently excluded most traffic.
func TestDayAggregateCarriesCacheAndFailures(t *testing.T) {
	d := setupTestDB(t)

	if err := d.SaveUsageEntry(&UsageEntry{
		Provider: "anthropic", Model: "claude", Status: "ok",
		PromptTokens: 1000, CompletionTokens: 10, Cost: 0.01,
		Meta: `{"cached_tokens":900}`,
	}); err != nil {
		t.Fatal(err)
	}
	if err := d.SaveUsageEntry(&UsageEntry{
		Provider: "anthropic", Model: "claude", Status: "500",
		PromptTokens: 500, CompletionTokens: 0, Cost: 0,
		Meta: `{"cached_tokens":100}`,
	}); err != nil {
		t.Fatal(err)
	}

	day, err := d.GetUsageDaily(time.Now().UTC().Format("2006-01-02"))
	if err != nil {
		t.Fatal(err)
	}
	if day.CachedTokens != 1000 {
		t.Fatalf("day.CachedTokens = %d, want 1000", day.CachedTokens)
	}
	if day.Failed != 1 {
		t.Fatalf("day.Failed = %d, want 1", day.Failed)
	}
	if c := day.ByProvider["anthropic"]; c.CachedTokens != 1000 || c.Failed != 1 {
		t.Fatalf("provider counter lost cache/failures: %+v", c)
	}
}

func TestGetUsageSummaryIndexAndSinglePassMeta(t *testing.T) {
	d := setupTestDB(t)

	// Verify GetUsageSummary uses idx_usage_history_ts rather than a full table scan.
	rows, err := d.conn.Query(`EXPLAIN QUERY PLAN SELECT timestamp, COALESCE(provider,''), COALESCE(model,''), COALESCE(apiKey,''), COALESCE(endpoint,''), promptTokens, completionTokens, cost, COALESCE(status,''), COALESCE(meta,'') FROM usageHistory WHERE 1=1 AND timestamp >= ? AND timestamp <= ?`,
		"2026-07-20T00:00:00Z", "2026-07-25T00:00:00Z")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan strings.Builder
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err == nil {
			plan.WriteString(detail + "\n")
		}
	}
	if !strings.Contains(plan.String(), "idx_usage_history_ts") {
		t.Fatalf("expected query plan to use idx_usage_history_ts, got:\n%s", plan.String())
	}

	for _, e := range []*UsageEntry{
		{
			Timestamp: "2026-07-22T01:00:00+02:00", Provider: "openai", Model: "gpt-5",
			APIKey: "sk-raw", Endpoint: "/v1/chat/completions",
			PromptTokens: 100, CompletionTokens: 20, Cost: 0.5, Status: "ok",
			Meta: `{"key_id":"kid_1","key_name":"Primary Key","client":"codex","client_version":"0.1.0","cached_tokens":40}`,
		},
		{
			Timestamp: "2026-07-22T18:00:00-08:00", Provider: "anthropic", Model: "claude-4",
			APIKey: "sk-raw2", Endpoint: "/v1/messages",
			PromptTokens: 200, CompletionTokens: 30, Cost: 1.0, Status: "ok",
			Meta: `{"client":"claude-cli","client_version":"2.1.0","cached_tokens":60}`,
		},
	} {
		if err := d.SaveUsageEntry(e); err != nil {
			t.Fatal(err)
		}
	}

	start := time.Date(2026, 7, 21, 22, 0, 0, 0, time.UTC)
	end := time.Date(2026, 7, 23, 3, 0, 0, 0, time.UTC)
	sum, err := d.GetUsageSummary(start, end)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Requests != 2 || sum.CachedTokens != 100 {
		t.Fatalf("expected 2 requests & 100 cached tokens, got %+v", sum.DayData)
	}
	if sum.KeyNames["kid_1"] != "Primary Key" || sum.ByKey["kid_1"].CachedTokens != 40 {
		t.Fatalf("unexpected key aggregation: names=%+v byKey=%+v", sum.KeyNames, sum.ByKey)
	}
	if sum.ByClient["codex"].Requests != 1 || sum.ClientVersions["codex"]["0.1.0"] != 1 {
		t.Fatalf("unexpected client aggregation: byClient=%+v versions=%+v", sum.ByClient, sum.ClientVersions)
	}
}

// KeyTokensSince sums prompt+completion tokens for a key within a window,
// grouping on meta.key_id (stable) with a legacy-secret fallback, and excluding
// rows before the window and rows belonging to other keys.
func TestKeyTokensSince(t *testing.T) {
	d := setupTestDB(t)
	// Fixed clock: recent is now-1h, which falls outside the window during the
	// first hour of a UTC day.
	now := time.Date(2026, 7, 22, 12, 0, 0, 0, time.UTC)
	dayStart := now.Truncate(24 * time.Hour)
	recent := now.Add(-time.Hour).Format(time.RFC3339)
	stale := dayStart.Add(-48 * time.Hour).Format(time.RFC3339)

	// Two recent rows for kid-a (via meta.key_id), one stale row excluded, and a
	// recent row for another key that must not bleed in.
	d.SaveUsageEntry(&UsageEntry{Timestamp: recent, Provider: "openai", Model: "m", APIKey: "secret-a", PromptTokens: 10, CompletionTokens: 5, Meta: `{"key_id":"kid-a"}`})
	d.SaveUsageEntry(&UsageEntry{Timestamp: recent, Provider: "openai", Model: "m", APIKey: "secret-a", PromptTokens: 20, CompletionTokens: 10, Meta: `{"key_id":"kid-a"}`})
	d.SaveUsageEntry(&UsageEntry{Timestamp: stale, Provider: "openai", Model: "m", APIKey: "secret-a", PromptTokens: 999, CompletionTokens: 999, Meta: `{"key_id":"kid-a"}`})
	d.SaveUsageEntry(&UsageEntry{Timestamp: recent, Provider: "openai", Model: "m", APIKey: "secret-b", PromptTokens: 500, CompletionTokens: 500, Meta: `{"key_id":"kid-b"}`})
	// A legacy row with no meta groups on the secret itself.
	d.SaveUsageEntry(&UsageEntry{Timestamp: recent, Provider: "openai", Model: "m", APIKey: "legacy-secret", PromptTokens: 7, CompletionTokens: 3})

	got, err := d.KeyTokensSince("kid-a", "secret-a", dayStart)
	if err != nil {
		t.Fatal(err)
	}
	if got != 45 {
		t.Errorf("kid-a tokens = %d, want 45 (10+5+20+10, stale + other-key excluded)", got)
	}

	legacy, err := d.KeyTokensSince("", "legacy-secret", dayStart)
	if err != nil {
		t.Fatal(err)
	}
	if legacy != 10 {
		t.Errorf("legacy secret tokens = %d, want 10", legacy)
	}

	// An empty key reference yields zero without a query.
	if zero, err := d.KeyTokensSince("", "", dayStart); err != nil || zero != 0 {
		t.Errorf("empty key ref = %d (err=%v), want 0", zero, err)
	}
}
