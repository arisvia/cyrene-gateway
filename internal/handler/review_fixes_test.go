package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/arisvia/cyrene-gateway/internal/db"
	"github.com/arisvia/cyrene-gateway/internal/model"
	"github.com/arisvia/cyrene-gateway/internal/provider"
)

func TestMergeAnthropicBetaHeaders(t *testing.T) {
	dst := http.Header{}
	dst.Set("Anthropic-Beta", "claude-code-20250219,fast-mode-2026-02-01")
	src := http.Header{}
	src.Add("anthropic-beta", "fast-mode-2026-02-01, context-1m-2025-08-07")
	src.Add("anthropic-beta", "compact-2026-09-04")

	mergeAnthropicBetaHeaders(dst, src)

	got := dst.Get("anthropic-beta")
	want := "claude-code-20250219,fast-mode-2026-02-01,context-1m-2025-08-07,compact-2026-09-04"
	if got != want {
		t.Fatalf("merged anthropic-beta = %q, want %q", got, want)
	}
	if vals := dst.Values("anthropic-beta"); len(vals) != 1 {
		t.Fatalf("expected single merged header value, got %v", vals)
	}
}

func TestMessagesPassthroughMergesBetaAndRecordsReasoningTokens(t *testing.T) {
	var sawBeta string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawBeta = r.Header.Get("anthropic-beta")
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(
			"event: message_start\n" +
				`data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-6","usage":{"input_tokens":100,"output_tokens":1,"cache_read_input_tokens":20}}}` + "\n\n" +
				"event: content_block_delta\n" +
				`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ok"}}` + "\n\n" +
				"event: message_delta\n" +
				`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":40,"output_tokens_details":{"thinking_tokens":25}}}` + "\n\n" +
				"event: message_stop\n" +
				`data: {"type":"message_stop"}` + "\n\n",
		))
	}))
	defer upstream.Close()

	pid := "test-anthropic-beta-merge"
	provider.Registry[pid] = provider.ProviderInfo{
		ID:       pid,
		Name:     pid,
		BaseURL:  upstream.URL,
		APIType:  "anthropic",
		AuthType: "oauth",
		Headers: map[string]string{
			"Anthropic-Beta": "oauth-2025-04-20,fast-mode-2026-02-01",
		},
	}
	defer delete(provider.Registry, pid)

	srv, database := setupTestServer(t)
	_ = database.CreateConnection(&model.ProviderConnection{
		ID:       "conn-anth-beta",
		Provider: pid,
		AuthType: "api-key",
		IsActive: true,
		Data:     model.ConnectionData{APIKey: "sk-test"},
	})

	req := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(
		`{"model":"`+pid+`/claude-opus-5-6","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`,
	))
	req.Header.Add("anthropic-beta", "context-1m-2025-08-07")
	req.Header.Add("anthropic-beta", "compact-2026-09-04")
	w := httptest.NewRecorder()
	srv.Router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	wantBeta := "oauth-2025-04-20,fast-mode-2026-02-01,context-1m-2025-08-07,compact-2026-09-04"
	if sawBeta != wantBeta {
		t.Fatalf("upstream anthropic-beta = %q, want %q", sawBeta, wantBeta)
	}

	entries, err := database.GetUsageHistory(db.UsageFilter{Limit: 10})
	if err != nil || len(entries) == 0 {
		t.Fatalf("expected usage entry, err=%v len=%d", err, len(entries))
	}
	var meta map[string]any
	if err := json.Unmarshal([]byte(entries[0].Meta), &meta); err != nil {
		t.Fatalf("unmarshal usage meta: %v", err)
	}
	if rt, _ := meta["reasoning_tokens"].(float64); int(rt) != 25 {
		t.Fatalf("expected reasoning_tokens=25 in usage meta, got %+v", meta)
	}
}

func TestGeminiColonModelIDRouting(t *testing.T) {
	var sawPath string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"hi"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":2,"totalTokenCount":7}}`))
	}))
	defer upstream.Close()

	pid := "test-gem-colon"
	provider.Registry[pid] = provider.ProviderInfo{
		ID:       pid,
		Name:     pid,
		BaseURL:  upstream.URL,
		APIType:  "gemini",
		AuthType: "api-key",
	}
	defer delete(provider.Registry, pid)

	srv, database := setupTestServer(t)
	_ = database.CreateConnection(&model.ProviderConnection{
		ID:       "conn-gem-colon",
		Provider: pid,
		AuthType: "api-key",
		IsActive: true,
		Data:     model.ConnectionData{APIKey: "k"},
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/v1beta/models/"+pid+"/llama3:8b:generateContent", strings.NewReader(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`))
	srv.Router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 for colon model id, got %d body=%s", w.Code, w.Body.String())
	}
	if !strings.Contains(sawPath, "llama3:8b:generateContent") {
		t.Fatalf("expected upstream path to preserve colon model id, got %q", sawPath)
	}
}

func TestResponseAdaptersIgnoreDuplicateWriteHeader(t *testing.T) {
	w1 := httptest.NewRecorder()
	ra := newResponsesResponseAdapter(w1, true, "gpt-5")
	ra.WriteHeader(http.StatusOK)
	ra.WriteHeader(http.StatusBadGateway)
	if ra.statusCode != http.StatusOK {
		t.Fatalf("responsesResponseAdapter statusCode overwritten to %d", ra.statusCode)
	}

	w2 := httptest.NewRecorder()
	ga := newGeminiResponseAdapter(w2, true, "gemini-3")
	ga.WriteHeader(http.StatusOK)
	ga.WriteHeader(http.StatusBadGateway)
	if ga.statusCode != http.StatusOK {
		t.Fatalf("geminiResponseAdapter statusCode overwritten to %d", ga.statusCode)
	}
}

func TestMessagesPassthroughForwardsRateLimitHeadersAndSpeed(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("anthropic-ratelimit-requests-remaining", "42")
		w.Header().Set("anthropic-fast-output-tokens-remaining", "99000")
		w.Header().Set("request-id", "req_fast_123")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(
			"event: message_start\n" +
				`data: {"type":"message_start","message":{"id":"msg_fast","type":"message","role":"assistant","model":"claude-opus-5-6","usage":{"input_tokens":100,"output_tokens":1,"speed":"fast"}}}` + "\n\n" +
				"event: message_delta\n" +
				`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":20,"speed":"fast"}}` + "\n\n" +
				"event: message_stop\n" +
				`data: {"type":"message_stop"}` + "\n\n",
		))
	}))
	defer upstream.Close()

	pid := "test-anthropic-fast"
	provider.Registry[pid] = provider.ProviderInfo{
		ID:       pid,
		Name:     pid,
		BaseURL:  upstream.URL,
		APIType:  "anthropic",
		AuthType: "api-key",
	}
	defer delete(provider.Registry, pid)

	srv, database := setupTestServer(t)
	_ = database.CreateConnection(&model.ProviderConnection{
		ID:       "conn-anth-fast",
		Provider: pid,
		AuthType: "api-key",
		IsActive: true,
		Data:     model.ConnectionData{APIKey: "sk-test"},
	})

	req := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(
		`{"model":"`+pid+`/claude-opus-5-6","max_tokens":64,"stream":true,"speed":"fast","messages":[{"role":"user","content":"hi"}]}`,
	))
	w := httptest.NewRecorder()
	srv.Router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if got := w.Header().Get("anthropic-ratelimit-requests-remaining"); got != "42" {
		t.Fatalf("missing anthropic-ratelimit header, got %q", got)
	}
	if got := w.Header().Get("anthropic-fast-output-tokens-remaining"); got != "99000" {
		t.Fatalf("missing anthropic-fast header, got %q", got)
	}
	if got := w.Header().Get("request-id"); got != "req_fast_123" {
		t.Fatalf("missing request-id header, got %q", got)
	}
	entries, err := database.GetUsageHistory(db.UsageFilter{Limit: 10})
	if err != nil || len(entries) == 0 {
		t.Fatalf("expected usage entry, err=%v", err)
	}
	var meta map[string]any
	_ = json.Unmarshal([]byte(entries[0].Meta), &meta)
	if meta["speed"] != "fast" {
		t.Fatalf("expected speed=fast in usage meta, got %+v", meta)
	}
}

func TestResponsesCompactPassthrough(t *testing.T) {
	var sawPath, sawTier, sawModel string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawPath = r.URL.Path
		sawTier = r.Header.Get("OpenAI-Service-Tier")
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		sawModel, _ = body["model"].(string)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"cmp_1","object":"response.compaction","output":[{"type":"compaction","encrypted_content":"enc"}],"usage":{"input_tokens":50,"output_tokens":10}}`))
	}))
	defer upstream.Close()

	pid := "test-compact-provider"
	provider.Registry[pid] = provider.ProviderInfo{
		ID:       pid,
		Name:     pid,
		BaseURL:  upstream.URL + "/v1",
		APIType:  "responses",
		AuthType: "api-key",
	}
	defer delete(provider.Registry, pid)

	srv, database := setupTestServer(t)
	_ = database.CreateConnection(&model.ProviderConnection{
		ID:       "conn-compact",
		Provider: pid,
		AuthType: "api-key",
		IsActive: true,
		Data:     model.ConnectionData{APIKey: "sk-compact"},
	})

	req := httptest.NewRequest("POST", "/v1/responses/compact", strings.NewReader(
		`{"model":"`+pid+`/gpt-6-astra","input":[{"role":"user","content":"long history"}]}`,
	))
	req.Header.Set("OpenAI-Service-Tier", "fast")
	w := httptest.NewRecorder()
	srv.Router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if sawPath != "/v1/responses/compact" {
		t.Fatalf("upstream path = %q, want /v1/responses/compact", sawPath)
	}
	if sawModel != "gpt-6-astra" {
		t.Fatalf("upstream model = %q, want gpt-6-astra", sawModel)
	}
	if sawTier != "fast" {
		t.Fatalf("upstream OpenAI-Service-Tier = %q, want fast", sawTier)
	}
}

func TestRejectDuplicateJSONKeys(t *testing.T) {
	srv, _ := setupTestServer(t)
	dupTop := `{"model":"cheap","model":"expensive","messages":[{"role":"user","content":"hi"}]}`
	dupNested := `{"model":"gpt-5","metadata":{"a":1,"a":2},"input":"hi"}`

	for _, tc := range []struct {
		path string
		body string
	}{
		{"/v1/chat/completions", dupTop},
		{"/v1/messages", dupTop},
		{"/v1/responses", dupNested},
		{"/v1/responses/compact", dupNested},
		{"/v1beta/models/gemini-4:generateContent", dupNested},
	} {
		w := httptest.NewRecorder()
		srv.Router.ServeHTTP(w, httptest.NewRequest("POST", tc.path, strings.NewReader(tc.body)))
		if w.Code != http.StatusBadRequest {
			t.Errorf("POST %s with duplicate JSON keys: got %d, want 400 (body=%s)", tc.path, w.Code, w.Body.String())
		}
	}
}

func TestHasSignedAnthropicThinking(t *testing.T) {
	signed := map[string]any{
		"messages": []any{
			map[string]any{
				"role": "assistant",
				"content": []any{
					map[string]any{"type": "thinking", "thinking": "hmm", "signature": "sig_abc"},
				},
			},
		},
	}
	if !hasSignedAnthropicThinking(signed) {
		t.Fatal("expected signed thinking block to be detected")
	}
	signed["thinking"] = map[string]any{
		"type":          "adaptive",
		"block_binding": map[string]any{"prefix_mismatch_behavior": "drop_block"},
	}
	if hasSignedAnthropicThinking(signed) {
		t.Fatal("drop_block opt-in should allow prefix mutations")
	}
}
