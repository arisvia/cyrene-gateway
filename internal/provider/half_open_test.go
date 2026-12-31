package provider

import (
	"testing"
	"time"

	"github.com/arisvia/cyrene-gateway/internal/model"
)

func TestHalfOpenSingleProbePreventsStampede(t *testing.T) {
	ResetHalfOpenGate()
	ResetProviderBreaker()
	defer func() {
		ResetHalfOpenGate()
		ResetProviderBreaker()
	}()

	expired := time.Now().Add(-1 * time.Second).UTC()
	conn := model.ProviderConnection{
		ID:       "ho-1",
		Provider: "openai",
		AuthType: "api-key",
		IsActive: true,
		Priority: 1,
	}
	conn.Data.RateLimitedUntil = expired.Format(time.RFC3339)

	// Put connection into cooldown, then simulate cooldown expiry.
	RecordHalfOpenCooldown(conn.ID, "", expired)

	conns := []model.ProviderConnection{conn}
	first := SelectCredentialWithQuota(conns, "gpt-5.4", nil, nil)
	if first == nil || first.ID != "ho-1" {
		t.Fatalf("first probe after cooldown expiry must be admitted, got %v", first)
	}

	// Second concurrent caller must NOT stampede while probe #1 is still in flight.
	second := SelectCredentialWithQuota(conns, "gpt-5.4", nil, nil)
	if second != nil {
		t.Fatalf("expected nil while half-open probe is in flight, got %v", second.ID)
	}

	// Once probe #1 succeeds, ResetAccountState reopens full concurrency.
	ResetAccountState(&conn)
	conns = []model.ProviderConnection{conn}
	third := SelectCredentialWithQuota(conns, "gpt-5.4", nil, nil)
	fourth := SelectCredentialWithQuota(conns, "gpt-5.4", nil, nil)
	if third == nil || fourth == nil {
		t.Fatalf("expected full concurrency after ResetAccountState, got third=%v fourth=%v", third, fourth)
	}
}

func TestHalfOpenFallsOverToHealthySiblingWhileProbing(t *testing.T) {
	ResetHalfOpenGate()
	ResetProviderBreaker()
	defer func() {
		ResetHalfOpenGate()
		ResetProviderBreaker()
	}()

	expired := time.Now().Add(-1 * time.Second).UTC()
	c1 := model.ProviderConnection{
		ID:       "ho-a",
		Provider: "codebuddy-cn",
		AuthType: "oauth",
		IsActive: true,
		Priority: 1,
	}
	c1.Data.ProviderSpecificData = map[string]any{
		modelLockPrefix + "hy4.1-flash": expired.Format(time.RFC3339),
	}
	c2 := model.ProviderConnection{ID: "ho-b", Provider: "codebuddy-cn", AuthType: "oauth", IsActive: true, Priority: 1}
	RecordHalfOpenCooldown(c1.ID, "hy4.1-flash", expired)

	// First caller picks c1 (or c2); acquire c1's probe directly and verify next caller routes to c2.
	if !TryAcquireHalfOpenProbe(&c1, "hy4.1-flash", time.Now()) {
		t.Fatal("expected c1 probe slot to be available")
	}
	got := SelectCredentialSticky([]model.ProviderConnection{c1, c2}, "hy4.1-flash", nil, nil, "sess-ho")
	if got == nil || got.ID != "ho-b" {
		t.Fatalf("expected failover to healthy sibling ho-b while ho-a is probing, got %v", got)
	}
	// Sibling model on c1 is not blocked by hy4.1-flash's model-scoped probe.
	if IsHalfOpenProbing(&c1, "minimax-m4", time.Now()) {
		t.Fatal("model-scoped probe on hy4.1-flash must not block minimax-m4")
	}
}

func TestProviderCircuitBreakerTripsOn3Distinct5xx(t *testing.T) {
	ResetHalfOpenGate()
	ResetProviderBreaker()
	defer func() {
		ResetHalfOpenGate()
		ResetProviderBreaker()
	}()

	now := time.Now()
	const pid = "cb-outage-test"

	// 2 distinct accounts failing 502 must NOT trip provider circuit.
	RecordProviderOutageFailure(pid, "c1", 502, now)
	RecordProviderOutageFailure(pid, "c2", 502, now)
	if IsProviderCircuitOpen(pid, now) {
		t.Fatal("provider circuit must not trip on only 2 distinct failing accounts")
	}

	// 429 must never count toward 5xx outage breaker.
	RecordProviderOutageFailure(pid, "c3", 429, now)
	if IsProviderCircuitOpen(pid, now) {
		t.Fatal("429 must not trip provider 5xx circuit")
	}

	// 3rd distinct account failing 502 trips the provider circuit.
	RecordProviderOutageFailure(pid, "c3", 502, now)
	if !IsProviderCircuitOpen(pid, now) {
		t.Fatal("expected provider circuit open after 3 distinct 5xx accounts")
	}

	conns := []model.ProviderConnection{
		{ID: "c4", Provider: pid, AuthType: "api-key", IsActive: true, Priority: 1},
	}
	if got := SelectCredentialWithQuota(conns, "m", nil, nil); got != nil {
		t.Fatalf("expected fast-fail nil while provider circuit is open, got %v", got.ID)
	}

	// After open window expires, exactly one half-open probe is admitted.
	afterOpen := now.Add(providerBreakerOpenDur + time.Second)
	if !TryAcquireProviderCircuitProbe(pid, afterOpen) {
		t.Fatal("expected first half-open provider probe to succeed")
	}
	if TryAcquireProviderCircuitProbe(pid, afterOpen) {
		t.Fatal("expected second concurrent provider probe to be blocked")
	}

	// Success closes the circuit.
	RecordProviderSuccess(pid)
	if IsProviderCircuitOpen(pid, afterOpen) {
		t.Fatal("expected circuit closed after RecordProviderSuccess")
	}
}

func TestGeminiNativeContentPrefixAffinity(t *testing.T) {
	turn1 := map[string]any{
		"system_instruction": map[string]any{
			"parts": []any{map[string]any{"text": "You are a Go expert."}},
		},
		"contents": []any{
			map[string]any{"role": "user", "parts": []any{map[string]any{"text": "Explain channels"}}},
		},
	}
	turn2 := map[string]any{
		"systemInstruction": map[string]any{
			"parts": []any{map[string]any{"text": "You are a Go expert."}},
		},
		"contents": []any{
			map[string]any{"role": "user", "parts": []any{map[string]any{"text": "Explain channels"}}},
			map[string]any{"role": "model", "parts": []any{map[string]any{"text": "Channels connect goroutines."}}},
			map[string]any{"role": "user", "parts": []any{map[string]any{"text": "Show an example"}}},
		},
	}

	k1 := SessionKeyFromContentFallback(turn1, "k:tenant-a")
	k2 := SessionKeyFromContentFallback(turn2, "k:tenant-a")
	kOtherTenant := SessionKeyFromContentFallback(turn1, "k:tenant-b")

	if k1 == "" || k1 != k2 {
		t.Fatalf("expected matching non-empty Gemini prefix keys across turns, got k1=%q k2=%q", k1, k2)
	}
	if k1 == kOtherTenant {
		t.Fatalf("expected tenant isolation, got identical key %q", k1)
	}
}
