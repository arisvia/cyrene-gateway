package provider

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/arisvia/cyrene-gateway/internal/model"
)

func TestParseRetryResetHeadersAndBodies(t *testing.T) {
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)

	t.Run("retry_after_seconds_header", func(t *testing.T) {
		h := http.Header{"Retry-After": []string{"45"}}
		d, ts := ParseRetryReset(h, "", now)
		if d != 45*time.Second || !ts.Equal(now.Add(45*time.Second)) {
			t.Fatalf("got (%v, %v), want 45s", d, ts)
		}
	})

	t.Run("retry_after_http_date_header", func(t *testing.T) {
		target := now.Add(2 * time.Minute)
		h := http.Header{"Retry-After": []string{target.Format(http.TimeFormat)}}
		d, _ := ParseRetryReset(h, "", now)
		if d != 2*time.Minute {
			t.Fatalf("got %v, want 2m", d)
		}
	})

	t.Run("anthropic_rfc3339_reset_header", func(t *testing.T) {
		target := now.Add(10 * time.Minute)
		h := http.Header{"Anthropic-Ratelimit-Tokens-Reset": []string{target.Format(time.RFC3339)}}
		d, _ := ParseRetryReset(h, "", now)
		if d != 10*time.Minute {
			t.Fatalf("got %v, want 10m", d)
		}
	})

	t.Run("openai_duration_reset_header", func(t *testing.T) {
		h := http.Header{
			"X-Ratelimit-Reset-Requests": []string{"12s"},
			"X-Ratelimit-Reset-Tokens":   []string{"6m0s"},
		}
		d, _ := ParseRetryReset(h, "", now)
		if d != 6*time.Minute {
			t.Fatalf("got %v, want 6m", d)
		}
	})

	t.Run("codebuddy_body_resetAt_unix_seconds", func(t *testing.T) {
		resetUnix := now.Add(3*time.Hour + 39*time.Minute).Unix()
		body := fmt.Sprintf(`{"code":6004,"msg":"您的使用量已超出频率限制，您也可以切换其他模型继续使用。","resetAt":%d,"extra":{"resetAt":%d}}`, resetUnix, resetUnix)
		d, ts := ParseRetryReset(nil, body, now)
		want := 3*time.Hour + 39*time.Minute
		if d != want || ts.Unix() != resetUnix {
			t.Fatalf("got (%v, %d), want (%v, %d)", d, ts.Unix(), want, resetUnix)
		}
	})

	t.Run("google_grpc_retryDelay_nested", func(t *testing.T) {
		body := `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"90s"}]}}`
		d, _ := ParseRetryReset(nil, body, now)
		if d != 90*time.Second {
			t.Fatalf("got %v, want 90s", d)
		}
	})

	t.Run("clamped_at_max_24h", func(t *testing.T) {
		farFuture := now.Add(72 * time.Hour).Unix()
		body := fmt.Sprintf(`{"resetAt":%d}`, farFuture)
		d, _ := ParseRetryReset(nil, body, now)
		if d != MaxParsedResetCooldown {
			t.Fatalf("got %v, want %v", d, MaxParsedResetCooldown)
		}
	})

	t.Run("past_timestamp_ignored", func(t *testing.T) {
		past := now.Add(-10 * time.Minute).Unix()
		body := fmt.Sprintf(`{"resetAt":%d}`, past)
		d, ts := ParseRetryReset(nil, body, now)
		if d != 0 || !ts.IsZero() {
			t.Fatalf("expected zero for past resetAt, got (%v, %v)", d, ts)
		}
	})
}

func TestApplyErrorStateWithContextModelScopedLock(t *testing.T) {
	resetAt := time.Now().Add(4 * time.Hour).UTC().Truncate(time.Second)
	body := fmt.Sprintf(`{"code":6004,"msg":"您的使用量已超出频率限制，您也可以切换其他模型继续使用。","resetAt":%d}`, resetAt.Unix())

	conn := &model.ProviderConnection{
		ID:       "cb-1",
		Provider: "codebuddy-cn",
		IsActive: true,
		Data:     model.ConnectionData{TestStatus: "active"},
	}

	patch := ApplyErrorStateWithContext(conn, "hy4.1-flash", http.StatusTooManyRequests, nil, body)
	if len(patch) == 0 {
		t.Fatal("expected modelLock patch for codebuddy 6004 model-scoped rate limit")
	}
	if conn.Data.RateLimitedUntil != "" {
		t.Fatalf("model-scoped 429 must not set account-wide RateLimitedUntil, got %q", conn.Data.RateLimitedUntil)
	}
	if !IsModelLockActive(conn, "hy4.1-flash") {
		t.Fatal("hy4.1-flash must be model-locked")
	}
	if IsModelLockActive(conn, "minimax-m4") {
		t.Fatal("sibling model minimax-m4 must remain unlocked")
	}

	// Verify lock duration reflects resetAt (~4h), not 2s exponential backoff.
	rawLock, _ := patch["modelLock_hy4.1-flash"].(string)
	lockUntil, err := time.Parse(time.RFC3339, rawLock)
	if err != nil {
		t.Fatalf("invalid lock timestamp %q: %v", rawLock, err)
	}
	remaining := time.Until(lockUntil)
	if remaining < 3*time.Hour+55*time.Minute || remaining > 4*time.Hour+5*time.Minute {
		t.Fatalf("expected ~4h model lock, got %v", remaining)
	}
}

func TestApplyErrorStateWithContextAccountWideRetryAfter(t *testing.T) {
	conn := &model.ProviderConnection{
		ID:       "oa-1",
		Provider: "openai",
		IsActive: true,
		Data:     model.ConnectionData{TestStatus: "active"},
	}
	h := http.Header{"Retry-After": []string{"120"}}
	patch := ApplyErrorStateWithContext(conn, "gpt-5.4", http.StatusTooManyRequests, h, `{"error":{"message":"Too many requests"}}`)
	if len(patch) != 0 {
		t.Fatalf("account-wide 429 must not return modelLock patch, got %v", patch)
	}
	until, err := time.Parse(time.RFC3339, conn.Data.RateLimitedUntil)
	if err != nil {
		t.Fatalf("expected valid RateLimitedUntil, got %q (%v)", conn.Data.RateLimitedUntil, err)
	}
	rem := time.Until(until)
	if rem < 110*time.Second || rem > 130*time.Second {
		t.Fatalf("expected ~120s account cooldown from Retry-After, got %v", rem)
	}
}
