package provider

import (
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/arisvia/cyrene-gateway/internal/model"
)

func TestGetQuotaCooldown(t *testing.T) {
	tests := []struct {
		level    int
		expected time.Duration
	}{
		{0, 2 * time.Second},
		{1, 2 * time.Second},
		{2, 4 * time.Second},
		{3, 8 * time.Second},
		{4, 16 * time.Second},
		{10, 5 * time.Minute}, // 1024s > 5min, capped at max
		{15, 5 * time.Minute},
	}
	for _, tt := range tests {
		got := GetQuotaCooldown(tt.level)
		if got != tt.expected {
			t.Errorf("GetQuotaCooldown(%d) = %v, want %v", tt.level, got, tt.expected)
		}
	}
}

func TestCheckFallbackError(t *testing.T) {
	// Text-based: rate limit triggers backoff
	result := CheckFallbackError(429, "rate limit exceeded", 0)
	if !result.ShouldFallback {
		t.Error("expected ShouldFallback=true for rate limit")
	}
	if result.NewBackoffLevel != 1 {
		t.Errorf("expected NewBackoffLevel=1, got %d", result.NewBackoffLevel)
	}
	if result.Cooldown != 2*time.Second {
		t.Errorf("expected 2s cooldown at level 1, got %v", result.Cooldown)
	}

	// Text-based: no credentials → fixed cooldown
	result = CheckFallbackError(401, "no credentials available", 0)
	if result.Cooldown != CooldownLong {
		t.Errorf("expected CooldownLong for 'no credentials', got %v", result.Cooldown)
	}
	if result.NewBackoffLevel != 0 {
		t.Errorf("expected no backoff for 'no credentials', got level %d", result.NewBackoffLevel)
	}

	// Status-based: 403 → fixed cooldown
	result = CheckFallbackError(403, "", 0)
	if result.Cooldown != CooldownLong {
		t.Errorf("expected CooldownLong for 403, got %v", result.Cooldown)
	}

	// Model-level saturation (e.g. CodeBuddy 14003)
	satResult := CheckFallbackError(429, `{"code":14003,"msg":"Model busy. Please switch models or retry later"}`, 0)
	if !satResult.ShouldFallback {
		t.Error("expected ShouldFallback=true for model saturation")
	}
	if !satResult.IsModelSaturation {
		t.Error("expected IsModelSaturation=true for 14003")
	}
	if satResult.Cooldown != 15*time.Second {
		t.Errorf("expected 15s cooldown for model saturation, got %v", satResult.Cooldown)
	}
	// Status-based: 404 → deterministic non-fallback (does not bench connection)
	result = CheckFallbackError(404, "model unavailable", 0)
	if result.ShouldFallback {
		t.Error("expected ShouldFallback=false for 404")
	}
	if result.Cooldown != 0 {
		t.Errorf("expected 0 cooldown for 404, got %v", result.Cooldown)
	}
	// FreeTierError → deterministic non-fallback (0 cooldown)
	result = CheckFallbackError(403, `{"type":"error","error":{"type":"FreeTierError","message":"Error from provider (Console): OpenCode's free tier can only be used from within OpenCode"}}`, 0)
	if result.ShouldFallback {
		t.Error("expected ShouldFallback=false for FreeTierError")
	}
	if result.Cooldown != 0 {
		t.Errorf("expected 0 cooldown for FreeTierError, got %v", result.Cooldown)
	}
	// Request-scoped errors: 400/413/422 without quota text must not cool down the account
	result = CheckFallbackError(400, `{"error":{"message":"This model's maximum context length is 1048576 tokens"}}`, 0)
	if result.ShouldFallback || result.Cooldown != 0 {
		t.Errorf("expected ShouldFallback=false and 0 cooldown for request-scoped 400, got fallback=%v cooldown=%v", result.ShouldFallback, result.Cooldown)
	}
	result = CheckFallbackError(413, "payload too large", 0)
	if result.ShouldFallback || result.Cooldown != 0 {
		t.Errorf("expected ShouldFallback=false and 0 cooldown for 413, got fallback=%v cooldown=%v", result.ShouldFallback, result.Cooldown)
	}
	// 400 with quota wording MUST still trigger fallback
	result = CheckFallbackError(400, "quota exceeded for current billing cycle", 0)
	if !result.ShouldFallback || result.Cooldown == 0 {
		t.Errorf("expected ShouldFallback=true and non-zero cooldown for 400 with quota exceeded, got fallback=%v cooldown=%v", result.ShouldFallback, result.Cooldown)
	}
	// Unknown error → transient cooldown
	result = CheckFallbackError(500, "something weird happened", 0)
	if result.Cooldown != TransientCooldown {
		t.Errorf("expected TransientCooldown for unknown error, got %v", result.Cooldown)
	}
	// TOS_VIOLATION: account-level suspension parks for 24h, not the generic 2min
	result = CheckFallbackError(403, `{"error":{"code":403,"message":"This service has been disabled in this account for violation of Terms of Service.","status":"PERMISSION_DENIED","details":[{"reason":"TOS_VIOLATION","metadata":{"appeal_url":"https://forms.gle/hGzM9MEUv question"}}]}}`, 0)
	if !result.ShouldFallback {
		t.Error("expected ShouldFallback=true for TOS_VIOLATION (another account may work)")
	}
	if result.Cooldown != CooldownTOS {
		t.Errorf("expected CooldownTOS (24h) for TOS_VIOLATION, got %v", result.Cooldown)
	}
}

func TestSelectCredential(t *testing.T) {
	now := time.Now()
	future := now.Add(5 * time.Minute).UTC().Format(time.RFC3339)
	past := now.Add(-5 * time.Minute).UTC().Format(time.RFC3339)

	conns := []model.ProviderConnection{
		{ID: "conn-1", Provider: "openai", IsActive: true, Priority: 1,
			Data: model.ConnectionData{RateLimitedUntil: future}}, // rate-limited
		{ID: "conn-2", Provider: "openai", IsActive: true, Priority: 2,
			Data: model.ConnectionData{RateLimitedUntil: past}}, // cooldown expired
		{ID: "conn-3", Provider: "openai", IsActive: false, Priority: 3,
			Data: model.ConnectionData{}}, // inactive
		{ID: "conn-4", Provider: "openai", IsActive: true, Priority: 4,
			Data: model.ConnectionData{}}, // available
	}

	// Should pick conn-2 (first available after skipping rate-limited conn-1)
	selected := SelectCredential(conns, "gpt-4", nil)
	if selected == nil {
		t.Fatal("expected a connection to be selected")
	}
	if selected.ID != "conn-2" {
		t.Errorf("expected conn-2, got %s", selected.ID)
	}

	// Exclude conn-2, should pick conn-4
	selected = SelectCredential(conns, "gpt-4", map[string]bool{"conn-2": true})
	if selected == nil {
		t.Fatal("expected a connection to be selected")
	}
	if selected.ID != "conn-4" {
		t.Errorf("expected conn-4, got %s", selected.ID)
	}

	// Exclude all available → nil
	selected = SelectCredential(conns, "gpt-4", map[string]bool{"conn-2": true, "conn-4": true})
	if selected != nil {
		t.Errorf("expected nil when all excluded, got %s", selected.ID)
	}
}

func TestSelectCredentialWithModelLock(t *testing.T) {
	future := time.Now().Add(5 * time.Minute).UTC().Format(time.RFC3339)

	conns := []model.ProviderConnection{
		{ID: "conn-1", Provider: "openai", IsActive: true, Priority: 1,
			Data: model.ConnectionData{
				ProviderSpecificData: map[string]any{
					"modelLock_gpt-4": future,
				},
			}},
		{ID: "conn-2", Provider: "openai", IsActive: true, Priority: 2,
			Data: model.ConnectionData{}},
	}

	// Model lock active for gpt-4 on conn-1 → should pick conn-2
	selected := SelectCredential(conns, "gpt-4", nil)
	if selected == nil {
		t.Fatal("expected a connection")
	}
	if selected.ID != "conn-2" {
		t.Errorf("expected conn-2 (model-locked conn-1 skipped), got %s", selected.ID)
	}

	// Different model → conn-1 is fine
	selected = SelectCredential(conns, "gpt-3.5-turbo", nil)
	if selected == nil {
		t.Fatal("expected a connection")
	}
	if selected.ID != "conn-1" {
		t.Errorf("expected conn-1 for different model, got %s", selected.ID)
	}
}

func TestIsModelLockActive(t *testing.T) {
	future := time.Now().Add(5 * time.Minute).UTC().Format(time.RFC3339)
	expired := time.Now().Add(-5 * time.Minute).UTC().Format(time.RFC3339)

	tests := []struct {
		name  string
		locks map[string]any
		model string
		want  bool
	}{
		{"live model lock blocks its model", map[string]any{"modelLock_gpt": future}, "gpt", true},
		{"live model lock ignores other models", map[string]any{"modelLock_gpt": future}, "gemini", false},
		{"expired model lock unblocks", map[string]any{"modelLock_gpt": expired}, "gpt", false},
		{"account-wide lock blocks every model", map[string]any{"modelLock___all": future}, "gemini", true},
		{"expired account-wide lock unblocks", map[string]any{"modelLock___all": expired}, "gemini", false},
		{"malformed expiry is ignored", map[string]any{"modelLock_gpt": "not-a-time"}, "gpt", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			conn := &model.ProviderConnection{Data: model.ConnectionData{ProviderSpecificData: tt.locks}}
			if got := IsModelLockActive(conn, tt.model); got != tt.want {
				t.Errorf("IsModelLockActive(%q) = %v, want %v", tt.model, got, tt.want)
			}
		})
	}
}

func TestModelLockRemovalPatchTargetsOnlyLocks(t *testing.T) {
	data := map[string]any{
		"modelLock_gpt":   "2027-01-01T00:00:00Z",
		"modelLock___all": "2027-01-01T00:00:00Z",
		"projectId":       "keep-me",
		"ideVersion":      "1.0",
	}

	patch := ModelLockRemovalPatch(data)
	if keys := slices.Sorted(maps.Keys(patch)); len(keys) != 2 || keys[0] != "modelLock___all" || keys[1] != "modelLock_gpt" {
		t.Errorf("patch keys = %v, want both lock keys", keys)
	}
	for key, value := range patch {
		if value != nil {
			t.Errorf("patch[%q] = %v, want nil so the targeted update deletes the key", key, value)
		}
	}

	conn := &model.ProviderConnection{Data: model.ConnectionData{ProviderSpecificData: data}}
	ClearModelLocks(conn)
	if _, ok := conn.Data.ProviderSpecificData["projectId"]; !ok {
		t.Error("unrelated provider data must survive lock clearing")
	}
	if _, ok := conn.Data.ProviderSpecificData["modelLock_gpt"]; ok {
		t.Error("lock key must be cleared in memory")
	}

	if ModelLockRemovalPatch(map[string]any{"projectId": "x"}) != nil {
		t.Error("a connection without locks must yield a nil patch so callers can skip the update")
	}
	if ModelLockRemovalPatch(nil) != nil {
		t.Error("nil provider data must yield a nil patch")
	}
}

func TestApplyAndResetErrorState(t *testing.T) {
	conn := &model.ProviderConnection{
		ID:       "test",
		Provider: "openai",
		IsActive: true,
		Data:     model.ConnectionData{},
	}

	// Set model lock
	SetModelLock(conn, "claude-3-7-sonnet", 5*time.Minute)
	if conn.Data.ProviderSpecificData["modelLock_claude-3-7-sonnet"] == nil {
		t.Fatal("expected model lock to be set")
	}

	// Apply error
	ApplyErrorState(conn, 429, "rate limit exceeded")
	if conn.Data.RateLimitedUntil == "" {
		t.Error("expected RateLimitedUntil to be set")
	}
	if conn.Data.BackoffLevel != 1 {
		t.Errorf("expected BackoffLevel=1, got %d", conn.Data.BackoffLevel)
	}
	if conn.Data.TestStatus != "error" {
		t.Errorf("expected status 'error', got %s", conn.Data.TestStatus)
	}
	// Reset
	ResetAccountState(conn)
	if conn.Data.RateLimitedUntil != "" {
		t.Error("expected RateLimitedUntil to be cleared")
	}
	if conn.Data.BackoffLevel != 0 {
		t.Errorf("expected BackoffLevel=0, got %d", conn.Data.BackoffLevel)
	}
	if conn.Data.TestStatus != "active" {
		t.Errorf("expected status 'active', got %s", conn.Data.TestStatus)
	}
	// ResetAccountState should NOT clear model locks (so single model 429 locks are preserved across successful turns of other models)
	if conn.Data.ProviderSpecificData["modelLock_claude-3-7-sonnet"] == nil {
		t.Error("expected modelLock to be preserved across ResetAccountState")
	}

	// ClearModelLocks clears all model-specific locks (called upon re-testing/validating connection)
	ClearModelLocks(conn)
	if conn.Data.ProviderSpecificData["modelLock_claude-3-7-sonnet"] != nil {
		t.Error("expected modelLock to be cleared by ClearModelLocks")
	}
}

func TestFormatRetryAfter(t *testing.T) {
	// Empty
	if got := FormatRetryAfter(""); got != "" {
		t.Errorf("expected empty for empty input, got %q", got)
	}

	// Past → "reset after 0s"
	past := time.Now().Add(-1 * time.Minute).UTC().Format(time.RFC3339)
	if got := FormatRetryAfter(past); got != "reset after 0s" {
		t.Errorf("expected 'reset after 0s' for past time, got %q", got)
	}

	// Future ~90s → "reset after 1m 30s" (approximately)
	future := time.Now().Add(90 * time.Second).UTC().Format(time.RFC3339)
	got := FormatRetryAfter(future)
	if got == "" {
		t.Error("expected non-empty for future time")
	}
}

func TestSelectCredentialRotatesWithinEqualPriorityTier(t *testing.T) {
	credentialRoundRobin.reset()
	t.Cleanup(credentialRoundRobin.reset)

	conns := []model.ProviderConnection{
		{ID: "a", Provider: "antigravity", AuthType: "oauth", IsActive: true, Priority: 0},
		{ID: "b", Provider: "antigravity", AuthType: "oauth", IsActive: true, Priority: 0},
	}

	counts := map[string]int{}
	for range 10 {
		got := SelectCredential(conns, "gemini-3-pro", nil)
		if got == nil {
			t.Fatal("expected a connection")
		}
		counts[got.ID]++
	}
	if counts["a"] != 5 || counts["b"] != 5 {
		t.Errorf("equal-priority tier must split evenly, got %v", counts)
	}
}

func TestSelectCredentialKeepsPriorityOrderAcrossTiers(t *testing.T) {
	credentialRoundRobin.reset()
	t.Cleanup(credentialRoundRobin.reset)

	conns := []model.ProviderConnection{
		{ID: "primary", Provider: "antigravity", AuthType: "oauth", IsActive: true, Priority: 0},
		{ID: "backup-1", Provider: "antigravity", AuthType: "oauth", IsActive: true, Priority: 10},
		{ID: "backup-2", Provider: "antigravity", AuthType: "oauth", IsActive: true, Priority: 10},
	}

	for range 6 {
		if got := SelectCredential(conns, "gemini-3-pro", nil); got == nil || got.ID != "primary" {
			t.Fatalf("lower priority value must always win, got %v", got)
		}
	}

	// Primary cooling down → the backup tier load-balances instead of pinning one row.
	conns[0].Data.RateLimitedUntil = time.Now().Add(time.Minute).UTC().Format(time.RFC3339)
	counts := map[string]int{}
	for range 10 {
		got := SelectCredential(conns, "gemini-3-pro", nil)
		if got == nil {
			t.Fatal("expected a backup connection")
		}
		counts[got.ID]++
	}
	if counts["backup-1"] != 5 || counts["backup-2"] != 5 {
		t.Errorf("backup tier must split evenly, got %v", counts)
	}
}

func TestSelectCredentialSkipsTierThatIsFullyOverQuota(t *testing.T) {
	credentialRoundRobin.reset()
	t.Cleanup(credentialRoundRobin.reset)

	conns := []model.ProviderConnection{
		{ID: "full", Provider: "codebuddy", AuthType: "oauth", IsActive: true, Priority: 0,
			Data: model.ConnectionData{QuotaLimit: 100, QuotaPeriod: "daily"}},
		{ID: "spare", Provider: "codebuddy", AuthType: "oauth", IsActive: true, Priority: 10},
	}
	quota := func(id, period string) int {
		if id == "full" {
			return 100
		}
		return 0
	}

	for range 4 {
		got := SelectCredentialWithQuota(conns, "m", nil, quota)
		if got == nil || got.ID != "spare" {
			t.Fatalf("exhausted tier must fall through to the next one, got %v", got)
		}
	}
}

func TestDualAuthSelection_OAuthWinsEvenWithWorsePriority(t *testing.T) {
	credentialRoundRobin.reset()
	t.Cleanup(credentialRoundRobin.reset)

	// 9router parity: dual-auth pools prefer OAuth across the whole pool, so an
	// OAuth account with a larger priority number still outranks an API key.
	conns := []model.ProviderConnection{
		{ID: "conn-apikey", Provider: "kimi", AuthType: "api-key", IsActive: true, Priority: 0,
			Data: model.ConnectionData{APIKey: "sk-test"}},
		{ID: "conn-oauth", Provider: "kimi", AuthType: "oauth", IsActive: true, Priority: 50,
			Data: model.ConnectionData{AccessToken: "oauth_token"}},
	}

	for range 4 {
		selected := SelectCredential(conns, "kimi-k2", nil)
		if selected == nil || selected.ID != "conn-oauth" {
			t.Fatalf("OAuth must outrank API key regardless of priority, got %v", selected)
		}
	}
}

func TestCheckFallbackError_QuotaExhaustionParksAccount(t *testing.T) {
	cases := []struct{ name, body string }{
		{"antigravity RESOURCE_EXHAUSTED", `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"You have exhausted your capacity on this model."}}`},
		{"google enum", `{"error":{"status":"RATE_LIMIT_EXCEEDED"}}`},
		{"google enum underscored", `{"error":{"status":"rate_limit_exceeded"}}`},
		{"codebuddy usage limit", `{"error":{"message":"You have reached your usage limit for today"}}`},
		{"quota exceeded", `{"error":{"message":"quota exceeded for this project"}}`},
		{"insufficient balance", `{"error":{"message":"insufficient balance"}}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := CheckFallbackError(429, c.body, 0)
			if !got.ShouldFallback {
				t.Fatal("quota exhaustion must fail over to another account")
			}
			if got.Cooldown != CooldownQuota {
				t.Errorf("expected %v park cooldown, got %v", CooldownQuota, got.Cooldown)
			}
		})
	}

	// A momentary throttle stays on the short exponential path.
	got := CheckFallbackError(429, `{"error":{"message":"rate limit reached, slow down"}}`, 0)
	if got.Cooldown != 2*time.Second || got.NewBackoffLevel != 1 {
		t.Errorf("plain rate limit must keep short backoff, got %v level=%d", got.Cooldown, got.NewBackoffLevel)
	}
}

// A structured identifier outranks prose, and prose no longer has to survive a
// vendor rephrasing its message for the classification to hold.
func TestCheckFallbackErrorStructuredCodes(t *testing.T) {
	cases := []struct {
		name         string
		status       int
		body         string
		wantCooldown time.Duration
		wantFallback bool
	}{
		{
			name:         "antigravity grpc enum parks the account",
			status:       429,
			body:         `{"error":{"code":429,"message":"Capacity has been reset for another account.","status":"RESOURCE_EXHAUSTED"}}`,
			wantCooldown: CooldownQuota,
			wantFallback: true,
		},
		{
			name:         "rephrased quota message still classifies by status",
			status:       429,
			body:         `{"error":{"status":"rateLimitExceeded","message":"Nothing matches any rule text today."}}`,
			wantCooldown: CooldownQuota,
			wantFallback: true,
		},
		{
			name:         "openai error code",
			status:       429,
			body:         `{"error":{"message":"You exceeded your current quota.","type":"insufficient_quota","code":"insufficient_quota"}}`,
			wantCooldown: CooldownQuota,
			wantFallback: true,
		},
		{
			name:         "anthropic overload backs off instead of parking",
			status:       529,
			body:         `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`,
			wantCooldown: 2 * time.Second,
			wantFallback: true,
		},
		{
			// The digits only mean saturation when they ARE the code: as prose they
			// matched any payload mentioning 14003 (a token count, an id).
			name:         "unrelated digits are not error code 14003",
			status:       500,
			body:         `{"error":{"message":"queue depth 140030 exceeded while draining stream"}}`,
			wantCooldown: TransientCooldown,
			wantFallback: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := CheckFallbackError(tc.status, tc.body, 0)
			if got.ShouldFallback != tc.wantFallback {
				t.Errorf("ShouldFallback = %v, want %v", got.ShouldFallback, tc.wantFallback)
			}
			if got.Cooldown != tc.wantCooldown {
				t.Errorf("Cooldown = %v, want %v", got.Cooldown, tc.wantCooldown)
			}
		})
	}

	if res := CheckFallbackError(429, `{"code":14003,"msg":"模型繁忙，请稍后重试"}`, 0); !res.IsModelSaturation {
		t.Errorf("numeric code 14003 must classify as model saturation regardless of language: %+v", res)
	}

	// JSON array envelopes (Gemini/Vertex), nested stringified Qoder envelopes,
	// and billing prose phrases must classify as CooldownQuota.
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"gemini array envelope", 429, `[{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"quota"}}]`},
		{"credit balance too low", 400, `{"error":{"type":"invalid_request_error","message":"Your credit balance is too low to access the Anthropic API."}}`},
		{"weekly limit", 429, `{"error":{"message":"You have reached your weekly limit"}}`},
		{"quota_exceeded code", 429, `{"error":{"code":"quota_exceeded","message":"limit"}}`},
		{"usage_limit_reached code", 429, `{"error":{"code":"usage_limit_reached","message":"limit"}}`},
		{"billing_hard_limit_reached code", 429, `{"error":{"code":"billing_hard_limit_reached","message":"limit"}}`},
		{"qoder pricingUrl", 403, `{"code":"112","pricingUrl":"https://qoder.ai/pricing"}`},
		{"chinese quota exhausted", 403, `{"code":"110","message":"您的账号额度已用完，请充值"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := CheckFallbackError(tc.status, tc.body, 0)
			if !res.ShouldFallback || res.Cooldown != CooldownQuota {
				t.Fatalf("%s: got fallback=%v cooldown=%v, want true/%v", tc.name, res.ShouldFallback, res.Cooldown, CooldownQuota)
			}
		})
	}
}

func TestSelectCredentialByStrategy(t *testing.T) {
	conns := stickyPool("strategy-pool")
	// Affinity keeps the same session on one account.
	pinned := SelectCredentialByStrategy(conns, "", nil, nil, "sess-1", RoutingStrategyAffinity)
	for i := range 4 {
		got := SelectCredentialByStrategy(conns, "", nil, nil, "sess-1", RoutingStrategyAffinity)
		if got == nil || got.ID != pinned.ID {
			t.Fatalf("affinity iteration %d left %s for %v", i, pinned.ID, got)
		}
	}
	// Balanced ignores sessionKey and rotates per call across healthy accounts.
	a := SelectCredentialByStrategy(conns, "", nil, nil, "sess-1", RoutingStrategyBalanced)
	b := SelectCredentialByStrategy(conns, "", nil, nil, "sess-1", RoutingStrategyBalanced)
	if a == nil || b == nil || a.ID == b.ID {
		t.Fatalf("balanced routing must alternate per turn even with sessionKey, got %v then %v", a, b)
	}
}

func TestCheckFallbackErrorNumericStatusMsgAndEmptyPricingURL(t *testing.T) {
	// Numeric status in JSON error body + "msg" field must classify as quota exhaustion.
	res := CheckFallbackError(200, `{"error":{"status":429,"msg":"insufficient quota on this account"}}`, 0)
	if !res.ShouldFallback || res.Cooldown != CooldownQuota {
		t.Fatalf("numeric error.status + msg expected CooldownQuota fallback, got %+v", res)
	}

	// Non-numeric JSON null code must not break unmarshaling, and empty pricingUrl must not park 15m.
	resEmptyPricing := CheckFallbackError(403, `{"code":null,"pricingUrl":"","message":"temporary policy check"}`, 0)
	if resEmptyPricing.Cooldown == CooldownQuota {
		t.Fatalf("empty pricingUrl must not trigger 15m CooldownQuota, got %+v", resEmptyPricing)
	}
}

func TestCheckFallbackError_Codebuddy11128(t *testing.T) {
	// Missing system message is a request-shape bug: do not cool down or fail over.
	shape := CheckFallbackError(400, `{"code":11128,"msg":"first message is not system prompt"}`, 0)
	if shape.ShouldFallback || shape.Cooldown != 0 {
		t.Fatalf("11128 missing system prompt must stay non-fallback/0 cooldown, got %+v", shape)
	}

	// WAF/channel rejection must back off exponentially and allow account failover.
	waf := CheckFallbackError(400, `{"code":11128,"msg":"request illegal"}`, 0)
	if !waf.ShouldFallback || waf.NewBackoffLevel != 1 || waf.Cooldown != 2*time.Second {
		t.Fatalf("11128 WAF rejection expected backoff level 1 (2s) + fallback, got %+v", waf)
	}
	waf2 := CheckFallbackError(400, `{"code":11128,"msg":"request illegal"}`, waf.NewBackoffLevel)
	if waf2.NewBackoffLevel != 2 || waf2.Cooldown != 4*time.Second {
		t.Fatalf("11128 WAF backoff must escalate, got %+v", waf2)
	}
}

func TestIsQuotaOrRateLimitCooldown(t *testing.T) {
	future := time.Now().Add(10 * time.Minute).UTC().Format(time.RFC3339)

	quotaConn := &model.ProviderConnection{
		Data: model.ConnectionData{
			RateLimitedUntil: future,
			LastError:        `{"error":{"status":"RESOURCE_EXHAUSTED","message":"quota exceeded"}}`,
		},
	}
	if !IsQuotaOrRateLimitCooldown(quotaConn) {
		t.Error("expected quota exhaustion cooldown to be recoverable")
	}

	backoffConn := &model.ProviderConnection{
		Data: model.ConnectionData{RateLimitedUntil: future, BackoffLevel: 2, LastError: "HTTP 429"},
	}
	if !IsQuotaOrRateLimitCooldown(backoffConn) {
		t.Error("expected 429 backoff cooldown to be recoverable")
	}

	tosConn := &model.ProviderConnection{
		Data: model.ConnectionData{RateLimitedUntil: future, BackoffLevel: 1, LastError: "TOS_VIOLATION suspended"},
	}
	if IsQuotaOrRateLimitCooldown(tosConn) || !IsTOSSuspended(tosConn) {
		t.Error("TOS suspension must never be classified as a recoverable quota cooldown")
	}

	authConn := &model.ProviderConnection{
		Data: model.ConnectionData{RateLimitedUntil: future, LastError: "HTTP 401: invalid api key"},
	}
	if IsQuotaOrRateLimitCooldown(authConn) {
		t.Error("auth failure must not be classified as a recoverable quota cooldown")
	}

	// Stale BackoffLevel from an earlier 429 must not cause a subsequent auth error to be misclassified.
	staleBackoffAuth := &model.ProviderConnection{
		Data: model.ConnectionData{RateLimitedUntil: future, BackoffLevel: 2, LastError: "HTTP 401: invalid api key"},
	}
	if IsQuotaOrRateLimitCooldown(staleBackoffAuth) {
		t.Error("auth failure with stale BackoffLevel must not be classified as a recoverable quota cooldown")
	}
	ApplyErrorState(backoffConn, 401, "HTTP 401: unauthorized")
	if backoffConn.Data.BackoffLevel != 0 {
		t.Errorf("ApplyErrorState(401) must reset stale BackoffLevel, got %d", backoffConn.Data.BackoffLevel)
	}

	// CodeBuddy 11128 WAF rejection uses backoff, not quota exhaustion; quota refresh must not clear it.
	wafConn := &model.ProviderConnection{
		Data: model.ConnectionData{
			RateLimitedUntil: future,
			BackoffLevel:     2,
			LastError:        `{"code":11128,"msg":"request illegal"}`,
		},
	}
	if IsQuotaOrRateLimitCooldown(wafConn) {
		t.Error("CodeBuddy 11128 WAF backoff must not be classified as a recoverable quota cooldown")
	}
}
