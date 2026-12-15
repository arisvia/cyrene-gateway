package handler

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/arisvia/cyrene-gateway/internal/model"
	"github.com/arisvia/cyrene-gateway/internal/provider"
)

func TestTestModelOpenCodeFreeModel(t *testing.T) {
	t.Setenv("CYRENE_OPENCODE_VERSION", provider.OpenCodeVersionFloor)
	var capturedAuth string
	var capturedUA string
	var capturedClient string
	var capturedSession string

	mockUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedAuth = r.Header.Get("Authorization")
		capturedUA = r.Header.Get("User-Agent")
		capturedClient = r.Header.Get("x-opencode-client")
		capturedSession = r.Header.Get("x-opencode-session")

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"pong"}}]}`))
	}))
	defer mockUpstream.Close()

	srv, database := setupTestServer(t)
	conn := &model.ProviderConnection{
		ID:       "oc-test-conn",
		Provider: "opencode",
		AuthType: "api-key",
		IsActive: true,
		Data: model.ConnectionData{
			APIKey:  "my-unfunded-secret-key",
			BaseURL: mockUpstream.URL,
		},
	}
	database.CreateConnection(conn)

	// Test free model: big-pickle -> must route with Bearer public and OpenCode fingerprint headers
	reqBody := `{"model":"opencode/big-pickle","connectionId":"oc-test-conn"}`
	req := newLocalRequest("POST", "/api/models/test", strings.NewReader(reqBody))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	srv.Handler.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d: %s", w.Code, w.Body.String())
	}
	var res map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if ok, _ := res["ok"].(bool); !ok {
		t.Fatalf("expected ok=true, got %v (error: %v)", res["ok"], res["error"])
	}

	if capturedAuth != "Bearer public" {
		t.Errorf("expected Bearer public for free model test, got %q", capturedAuth)
	}
	if capturedUA != provider.OpenCodeUserAgent() {
		t.Errorf("expected User-Agent %s, got %q", provider.OpenCodeUserAgent(), capturedUA)
	}
	if capturedClient != "desktop" {
		t.Errorf("expected x-opencode-client desktop, got %q", capturedClient)
	}
	if !strings.HasPrefix(capturedSession, "ses_") || len(capturedSession) != 30 {
		t.Errorf("expected 30-char canonical session, got %q", capturedSession)
	}

	// Test paid model: deepseek-v4-pro -> must route with configured APIKey
	reqPaidBody := `{"model":"opencode/deepseek-v4-pro","connectionId":"oc-test-conn"}`
	reqPaid := newLocalRequest("POST", "/api/models/test", strings.NewReader(reqPaidBody))
	reqPaid.Header.Set("Content-Type", "application/json")
	wPaid := httptest.NewRecorder()

	srv.Handler.ServeHTTP(wPaid, reqPaid)
	if wPaid.Code != http.StatusOK {
		t.Fatalf("expected status 200 for paid model, got %d: %s", wPaid.Code, wPaid.Body.String())
	}
	if capturedAuth != "Bearer my-unfunded-secret-key" {
		t.Errorf("expected Bearer my-unfunded-secret-key for paid model, got %q", capturedAuth)
	}
}

func TestTestModelCodebuddyCNAndErrorFormatting(t *testing.T) {
	var capturedHeaders http.Header
	var capturedBody map[string]any
	upstreamStatus := http.StatusOK
	upstreamContentType := "text/event-stream"
	upstreamPayload := "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata: [DONE]\n\n"

	mockUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedHeaders = r.Header.Clone()
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &capturedBody)
		w.Header().Set("Content-Type", upstreamContentType)
		w.WriteHeader(upstreamStatus)
		_, _ = io.WriteString(w, upstreamPayload)
	}))
	defer mockUpstream.Close()

	srv, database := setupTestServer(t)
	conn := &model.ProviderConnection{
		ID:       "cb-cn-test",
		Provider: "codebuddy-cn",
		AuthType: "oauth",
		IsActive: true,
		Data: model.ConnectionData{
			AccessToken: "cb-cn-tok",
			BaseURL:     mockUpstream.URL + "/v2/chat/completions",
		},
	}
	if err := database.CreateConnection(conn); err != nil {
		t.Fatal(err)
	}

	// 1. Model test must use PrepareUpstreamRequest (stream=true, leading system, full header family).
	req := newLocalRequest("POST", "/api/models/test", strings.NewReader(`{"model":"codebuddy-cn/glm-5.3-flash","connectionId":"cb-cn-test"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.Handler.ServeHTTP(w, req)

	var res map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if ok, _ := res["ok"].(bool); !ok {
		t.Fatalf("expected ok=true, got %+v", res)
	}
	if capturedBody["stream"] != true {
		t.Errorf("expected stream=true, got %v", capturedBody["stream"])
	}
	msgs, _ := capturedBody["messages"].([]any)
	if len(msgs) != 2 || msgs[0].(map[string]any)["role"] != "system" {
		t.Errorf("expected leading system message, got %+v", msgs)
	}
	if capturedHeaders.Get("X-Domain") != "copilot.tencent.com" {
		t.Errorf("X-Domain = %q, want copilot.tencent.com", capturedHeaders.Get("X-Domain"))
	}
	if capturedHeaders.Get("Accept") != "text/event-stream" {
		t.Errorf("Accept = %q, want text/event-stream", capturedHeaders.Get("Accept"))
	}
	if capturedHeaders.Get("X-Request-Id") == "" || capturedHeaders.Get("X-Root-Request-Id") == "" {
		t.Errorf("missing X-Request-Id / X-Root-Request-Id headers: %+v", capturedHeaders)
	}

	// 2. Tencent {code, msg} 400 envelope must surface both code and msg in both testConnection and handleTestModel.
	upstreamStatus = http.StatusBadRequest
	upstreamContentType = "application/json"
	upstreamPayload = `{"code":11128,"msg":"request illegal"}`

	w2 := httptest.NewRecorder()
	req2 := newLocalRequest("POST", "/api/models/test", strings.NewReader(`{"model":"codebuddy-cn/glm-5.3-flash","connectionId":"cb-cn-test"}`))
	req2.Header.Set("Content-Type", "application/json")
	srv.Handler.ServeHTTP(w2, req2)
	var res2 map[string]any
	_ = json.Unmarshal(w2.Body.Bytes(), &res2)
	if ok, _ := res2["ok"].(bool); ok {
		t.Fatalf("expected ok=false on 400, got %+v", res2)
	}
	if errStr, _ := res2["error"].(string); !strings.Contains(errStr, "11128") || !strings.Contains(errStr, "request illegal") {
		t.Errorf("handleTestModel swallowed Tencent error details: %q", errStr)
	}

	batchRes := srv.testConnection(httptest.NewRequest("POST", "/test", nil), conn, srv.getHTTPClient(5*time.Second))
	if batchRes.OK || !strings.Contains(batchRes.Error, "11128") || !strings.Contains(batchRes.Error, "request illegal") {
		t.Errorf("testConnection swallowed Tencent error details: %+v", batchRes)
	}
}

func TestTestModelGithubReasoningUsesMaxCompletionTokens(t *testing.T) {
	var capturedBody map[string]any
	mockUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &capturedBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"ok"}}]}`)
	}))
	defer mockUpstream.Close()

	srv, database := setupTestServer(t)
	conn := &model.ProviderConnection{
		ID:       "gh-test",
		Provider: "github",
		AuthType: "oauth",
		IsActive: true,
		Data: model.ConnectionData{
			AccessToken: "gh-tok",
			BaseURL:     mockUpstream.URL + "/chat/completions",
		},
	}
	if err := database.CreateConnection(conn); err != nil {
		t.Fatal(err)
	}

	req := newLocalRequest("POST", "/api/models/test", strings.NewReader(`{"model":"github/gpt-5","connectionId":"gh-test"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.Handler.ServeHTTP(w, req)

	if _, hasOld := capturedBody["max_tokens"]; hasOld {
		t.Errorf("github/gpt-5 probe must not send max_tokens: %+v", capturedBody)
	}
	if capturedBody["max_completion_tokens"] == nil {
		t.Errorf("github/gpt-5 probe must send max_completion_tokens: %+v", capturedBody)
	}
}

func TestInspectTestSuccessResponseAndErrorParsingEdgeCases(t *testing.T) {
	// SSE with id:/retry: metadata and mixed-case Content-Type must still inspect data:.
	sseResp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"Text/Event-Stream; charset=utf-8"}},
		Body: io.NopCloser(strings.NewReader(
			"id: evt-1\nretry: 3000\nevent: error\ndata: {\"code\":11128,\"msg\":\"request illegal\"}\n\n",
		)),
	}
	if ok, msg := inspectTestSuccessResponse(sseResp); ok || !strings.Contains(msg, "11128") {
		t.Fatalf("expected 200 SSE error after id/retry to fail, got ok=%v msg=%q", ok, msg)
	}

	// Falsy JSON error fields on 200 responses must not be flagged as failures.
	for _, payload := range []string{`{"error":false,"ok":true}`, `{"error":"","ok":true}`, `{"error":{},"ok":true}`} {
		if ok, msg := checkTestEnvelopeOK(http.StatusOK, []byte(payload)); !ok {
			t.Errorf("checkTestEnvelopeOK(%s) falsely failed: %q", payload, msg)
		}
	}

	// Long Chinese plain-text errors must stay valid UTF-8 after truncation.
	longCN := strings.Repeat("请求被网关拦截限制", 20)
	formatted := parseUpstreamErrorMessage(http.StatusForbidden, []byte(longCN))
	if !utf8.ValidString(formatted) {
		t.Errorf("truncated Chinese error produced invalid UTF-8: %q", formatted)
	}
	if !strings.HasSuffix(formatted, "...") {
		t.Errorf("expected ellipsis suffix on truncated snippet, got %q", formatted)
	}

	// HTML error pages should surface <title> instead of raw HTML markup.
	htmlErr := parseUpstreamErrorMessage(http.StatusBadGateway, []byte("<!DOCTYPE html><html><head><title>502 Bad Gateway</title></head><body><h1>502</h1></body></html>"))
	if htmlErr != "HTTP 502: 502 Bad Gateway" {
		t.Errorf("HTML error parsing = %q, want %q", htmlErr, "HTTP 502: 502 Bad Gateway")
	}

	// testConnection must catch 200 JSON error envelopes too (not just SSE).
	mockJSONErr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"code":11128,"msg":"request illegal"}`)
	}))
	defer mockJSONErr.Close()

	srv, database := setupTestServer(t)
	conn := &model.ProviderConnection{
		ID:       "cb-intl-200-err",
		Provider: "codebuddy",
		AuthType: "oauth",
		IsActive: true,
		Data: model.ConnectionData{
			AccessToken: "tok",
			BaseURL:     mockJSONErr.URL + "/v2/chat/completions",
		},
	}
	_ = database.CreateConnection(conn)
	res := srv.testConnection(httptest.NewRequest("POST", "/test", nil), conn, srv.getHTTPClient(5*time.Second))
	if res.OK || !strings.Contains(res.Error, "11128") {
		t.Errorf("testConnection must fail on 200 JSON error envelope, got %+v", res)
	}
}
