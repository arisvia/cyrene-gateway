package handler

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/arisvia/cyrene-gateway/internal/model"
)

func TestWriteUpstreamErrorStandardization(t *testing.T) {
	resetAt := time.Now().Add(2 * time.Hour).UTC().Truncate(time.Second)
	cbBody := []byte(fmt.Sprintf(`{"code":6004,"msg":"您的使用量已超出频率限制，您也可以切换其他模型继续使用。","resetAt":%d}`, resetAt.Unix()))

	conns := []model.ProviderConnection{
		{
			ID:       "cb-1",
			Provider: "codebuddy-cn",
			IsActive: true,
			Data: model.ConnectionData{
				ProviderSpecificData: map[string]any{
					"modelLock_hy4.1-flash": resetAt.Format(time.RFC3339),
				},
			},
		},
	}

	t.Run("openai_normalizes_non_standard_429_and_headers", func(t *testing.T) {
		w := httptest.NewRecorder()
		writeUpstreamError(w, "openai", http.StatusTooManyRequests, cbBody, "codebuddy-cn", "hy4.1-flash", conns)

		if w.Code != http.StatusTooManyRequests {
			t.Fatalf("status=%d, want 429", w.Code)
		}
		if got := w.Header().Get("Retry-After"); got != "300" {
			t.Fatalf("Retry-After=%q, want capped 300", got)
		}
		if got := w.Header().Get("X-RateLimit-Reset"); got != strconv.FormatInt(resetAt.Unix(), 10) {
			t.Fatalf("X-RateLimit-Reset=%q, want %d", got, resetAt.Unix())
		}

		var parsed map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &parsed); err != nil {
			t.Fatalf("invalid json: %v (%s)", err, w.Body.String())
		}
		errObj, ok := parsed["error"].(map[string]any)
		if !ok {
			t.Fatalf("expected standard OpenAI error object, got: %s", w.Body.String())
		}
		if errObj["type"] != "rate_limit_error" {
			t.Errorf("error.type=%v, want rate_limit_error", errObj["type"])
		}
		if msg, _ := errObj["message"].(string); msg == "" {
			t.Errorf("expected non-empty error.message, got: %s", w.Body.String())
		}
		if gotReset, _ := errObj["reset_at"].(float64); int64(gotReset) != resetAt.Unix() {
			t.Errorf("error.reset_at=%v, want %d", errObj["reset_at"], resetAt.Unix())
		}
	})

	t.Run("anthropic_envelope_for_messages", func(t *testing.T) {
		w := httptest.NewRecorder()
		writeUpstreamError(w, "anthropic", http.StatusTooManyRequests, cbBody, "codebuddy-cn", "hy4.1-flash", conns)

		var parsed map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &parsed); err != nil {
			t.Fatalf("invalid json: %v", err)
		}
		if parsed["type"] != "error" {
			t.Fatalf("expected top-level type=error, got: %s", w.Body.String())
		}
		errObj, _ := parsed["error"].(map[string]any)
		if errObj["type"] != "rate_limit_error" {
			t.Fatalf("expected error.type=rate_limit_error, got: %s", w.Body.String())
		}
	})

	t.Run("gemini_envelope_for_gemini", func(t *testing.T) {
		w := httptest.NewRecorder()
		writeUpstreamError(w, "gemini", http.StatusTooManyRequests, cbBody, "gemini", "gemini-3.1-pro", nil)

		var parsed map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &parsed); err != nil {
			t.Fatalf("invalid json: %v", err)
		}
		errObj, _ := parsed["error"].(map[string]any)
		if errObj["status"] != "RESOURCE_EXHAUSTED" {
			t.Fatalf("expected error.status=RESOURCE_EXHAUSTED, got: %s", w.Body.String())
		}
		if w.Header().Get("Retry-After") == "" || w.Header().Get("X-RateLimit-Reset") == "" {
			t.Fatalf("expected Retry-After and X-RateLimit-Reset from body resetAt, got headers=%v", w.Header())
		}
	})
}

func TestViaChatAdaptersNormalize429AcrossProtocols(t *testing.T) {
	resetAt := time.Now().Add(3 * time.Hour).UTC().Truncate(time.Second)
	cbBody := []byte(fmt.Sprintf(`{"code":6004,"msg":"您的使用量已超出频率限制","resetAt":%d}`, resetAt.Unix()))

	t.Run("gemini_via_chat_adapter", func(t *testing.T) {
		raw := httptest.NewRecorder()
		adapter := newGeminiResponseAdapter(raw, false, "hy4.1-flash")
		writeUpstreamError(adapter, "openai", http.StatusTooManyRequests, cbBody, "codebuddy-cn", "hy4.1-flash", nil)

		if raw.Code != http.StatusTooManyRequests {
			t.Fatalf("status=%d, want 429", raw.Code)
		}
		if raw.Header().Get("Retry-After") != "300" || raw.Header().Get("X-RateLimit-Reset") != strconv.FormatInt(resetAt.Unix(), 10) {
			t.Fatalf("unexpected headers: %v", raw.Header())
		}
		var parsed map[string]any
		if err := json.Unmarshal(raw.Body.Bytes(), &parsed); err != nil {
			t.Fatalf("invalid json: %v (%s)", err, raw.Body.String())
		}
		errObj, _ := parsed["error"].(map[string]any)
		if errObj["status"] != "RESOURCE_EXHAUSTED" {
			t.Fatalf("gemini adapter must translate OpenAI 429 to RESOURCE_EXHAUSTED, got: %s", raw.Body.String())
		}
		if gotReset, _ := errObj["reset_at"].(float64); int64(gotReset) != resetAt.Unix() {
			t.Fatalf("gemini adapter must preserve reset_at=%d, got: %s", resetAt.Unix(), raw.Body.String())
		}
	})

	t.Run("anthropic_via_chat_adapter", func(t *testing.T) {
		raw := httptest.NewRecorder()
		adapter := newAnthropicResponseAdapter(raw, false, "hy4.1-flash")
		writeUpstreamError(adapter, "openai", http.StatusTooManyRequests, cbBody, "codebuddy-cn", "hy4.1-flash", nil)

		if raw.Code != http.StatusTooManyRequests {
			t.Fatalf("status=%d, want 429", raw.Code)
		}
		if raw.Header().Get("Retry-After") != "300" || raw.Header().Get("X-RateLimit-Reset") != strconv.FormatInt(resetAt.Unix(), 10) {
			t.Fatalf("unexpected headers: %v", raw.Header())
		}
		var parsed map[string]any
		if err := json.Unmarshal(raw.Body.Bytes(), &parsed); err != nil {
			t.Fatalf("invalid json: %v (%s)", err, raw.Body.String())
		}
		if parsed["type"] != "error" {
			t.Fatalf("expected anthropic top-level type=error, got: %s", raw.Body.String())
		}
		errObj, _ := parsed["error"].(map[string]any)
		if errObj["type"] != "rate_limit_error" {
			t.Fatalf("expected error.type=rate_limit_error, got: %s", raw.Body.String())
		}
		if gotReset, _ := errObj["reset_at"].(float64); int64(gotReset) != resetAt.Unix() {
			t.Fatalf("anthropic adapter must preserve reset_at=%d, got: %s", resetAt.Unix(), raw.Body.String())
		}
	})

	t.Run("responses_via_chat_adapter", func(t *testing.T) {
		raw := httptest.NewRecorder()
		adapter := newResponsesResponseAdapter(raw, false, "hy4.1-flash")
		writeUpstreamError(adapter, "openai", http.StatusTooManyRequests, cbBody, "codebuddy-cn", "hy4.1-flash", nil)

		if raw.Code != http.StatusTooManyRequests {
			t.Fatalf("status=%d, want 429", raw.Code)
		}
		if raw.Header().Get("Retry-After") != "300" || raw.Header().Get("X-RateLimit-Reset") != strconv.FormatInt(resetAt.Unix(), 10) {
			t.Fatalf("unexpected headers: %v", raw.Header())
		}
		var parsed map[string]any
		if err := json.Unmarshal(raw.Body.Bytes(), &parsed); err != nil {
			t.Fatalf("invalid json: %v (%s)", err, raw.Body.String())
		}
		errObj, _ := parsed["error"].(map[string]any)
		if errObj["type"] != "rate_limit_error" {
			t.Fatalf("expected error.type=rate_limit_error, got: %s", raw.Body.String())
		}
	})
}

func TestPoolUnavailable503RespectsModelLockReset(t *testing.T) {
	soon := time.Now().Add(90 * time.Second).UTC().Truncate(time.Second)
	conns := []model.ProviderConnection{
		{
			ID:       "cb-1",
			Provider: "codebuddy-cn",
			IsActive: true,
			Data: model.ConnectionData{
				ProviderSpecificData: map[string]any{
					"modelLock_hy4.1-flash": soon.Format(time.RFC3339),
				},
			},
		},
	}

	w := httptest.NewRecorder()
	writePoolUnavailable503ForModel(w, "all accounts rate-limited for provider: codebuddy-cn", conns, "hy4.1-flash")
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status=%d, want 503", w.Code)
	}
	ra, err := strconv.Atoi(w.Header().Get("Retry-After"))
	if err != nil || ra < 85 || ra > 95 {
		t.Fatalf("Retry-After=%q, want ~90s", w.Header().Get("Retry-After"))
	}
	if got := w.Header().Get("X-RateLimit-Reset"); got != strconv.FormatInt(soon.Unix(), 10) {
		t.Fatalf("X-RateLimit-Reset=%q, want %d", got, soon.Unix())
	}

	gw := httptest.NewRecorder()
	writeGeminiPoolUnavailable503(gw, "all accounts rate-limited for provider: gemini", conns, "hy4.1-flash")
	if gw.Code != http.StatusServiceUnavailable {
		t.Fatalf("gemini status=%d, want 503", gw.Code)
	}
	var gParsed map[string]any
	if err := json.Unmarshal(gw.Body.Bytes(), &gParsed); err != nil {
		t.Fatalf("invalid gemini json: %v", err)
	}
	gErr, _ := gParsed["error"].(map[string]any)
	if gErr["status"] != "UNAVAILABLE" {
		t.Fatalf("expected gemini status=UNAVAILABLE, got: %s", gw.Body.String())
	}
}
