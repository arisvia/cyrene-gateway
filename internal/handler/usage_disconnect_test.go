package handler

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/arisvia/cyrene-gateway/internal/db"
	"github.com/arisvia/cyrene-gateway/internal/model"
	"github.com/arisvia/cyrene-gateway/internal/translator"
)

// errorReader fails on the first read, simulating an upstream body that dies
// mid-transfer (the client hanging up cancels the bound upstream request).
type errorReader struct{}

func (errorReader) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }
func (errorReader) Close() error             { return nil }

// A turn whose upstream body cannot be read must still leave a usage row: the
// upstream may already have generated and billed tokens. A client cancel is
// recorded as 499/canceled, a genuine upstream fault as 502 — never a silent
// drop (LiteLLM cancelled-stream billing parity).
func TestReadFailureStillAccountsUsage(t *testing.T) {
	t.Run("client cancel records canceled row", func(t *testing.T) {
		srv, database := setupTestServer(t)
		conn := &model.ProviderConnection{ID: "rf-cancel", Provider: "openai", AuthType: "api-key", IsActive: true,
			Data: model.ConnectionData{APIKey: "sk-test"}}
		if err := database.CreateConnection(conn); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		r := httptest.NewRequest("POST", "/v1/chat/completions", nil).WithContext(ctx)
		uc := &usageContext{StartedAt: time.Now(), Provider: "openai", Model: "gpt-4o", ConnectionID: conn.ID, Prompt: "a prompt worth estimating", Status: 200}
		resp := &http.Response{StatusCode: 200, Body: errorReader{}, Header: http.Header{}}
		w := httptest.NewRecorder()

		srv.proxyNonStreaming(w, r, resp, translator.FormatOpenAI, "gpt-4o", uc)

		entries, err := database.GetUsageHistory(db.UsageFilter{Provider: "openai"})
		if err != nil || len(entries) != 1 {
			t.Fatalf("a canceled mid-read turn must leave exactly one usage row, got %d (err=%v)", len(entries), err)
		}
		if entries[0].Status != "canceled" {
			t.Errorf("status=%q, want canceled for a client hang-up", entries[0].Status)
		}
	})

	t.Run("upstream fault records 502 row", func(t *testing.T) {
		srv, database := setupTestServer(t)
		conn := &model.ProviderConnection{ID: "rf-fault", Provider: "openai", AuthType: "api-key", IsActive: true,
			Data: model.ConnectionData{APIKey: "sk-test"}}
		if err := database.CreateConnection(conn); err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest("POST", "/v1/chat/completions", nil)
		uc := &usageContext{StartedAt: time.Now(), Provider: "openai", Model: "gpt-4o", ConnectionID: conn.ID, Prompt: "a prompt", Status: 200}
		resp := &http.Response{StatusCode: 200, Body: errorReader{}, Header: http.Header{}}
		w := httptest.NewRecorder()

		srv.proxyNonStreaming(w, r, resp, translator.FormatOpenAI, "gpt-4o", uc)

		entries, err := database.GetUsageHistory(db.UsageFilter{Provider: "openai"})
		if err != nil || len(entries) != 1 {
			t.Fatalf("a failed mid-read turn must leave exactly one usage row, got %d (err=%v)", len(entries), err)
		}
		if entries[0].Status != "502" {
			t.Errorf("status=%q, want 502 for an upstream read fault", entries[0].Status)
		}
	})
}

// The messages SSE no-Flusher fallback used to io.Copy and return without any
// accounting. It must parse the raw Anthropic stream and record its usage.
func TestMessagesNoFlusherStillAccountsUsage(t *testing.T) {
	srv, database := setupTestServer(t)
	conn := &model.ProviderConnection{ID: "msg-noflush", Provider: "anthropic", AuthType: "api-key", IsActive: true,
		Data: model.ConnectionData{APIKey: "sk-ant"}}
	if err := database.CreateConnection(conn); err != nil {
		t.Fatal(err)
	}
	sse := "data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":11,\"output_tokens\":1}}}\n\n" +
		"data: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"hello\"}}\n\n" +
		"data: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":7}}\n\n" +
		"data: [DONE]\n\n"
	resp := &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(sse)), Header: http.Header{"Content-Type": {"text/event-stream"}}}
	uc := &usageContext{StartedAt: time.Now(), Provider: "anthropic", Model: "claude-sonnet-4", ConnectionID: conn.ID, Status: 200}
	r := httptest.NewRequest("POST", "/v1/messages", nil)
	w := httptest.NewRecorder()

	srv.copyMessagesStreamNoFlusher(w, r, resp, uc)

	entries, err := database.GetUsageHistory(db.UsageFilter{Provider: "anthropic"})
	if err != nil || len(entries) != 1 {
		t.Fatalf("no-Flusher messages stream must leave one usage row, got %d (err=%v)", len(entries), err)
	}
	if entries[0].PromptTokens != 11 || entries[0].CompletionTokens != 7 {
		t.Errorf("stored tokens=%d/%d, want 11/7 parsed from the raw SSE", entries[0].PromptTokens, entries[0].CompletionTokens)
	}
}
