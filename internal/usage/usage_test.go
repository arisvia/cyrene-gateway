package usage

import (
	"encoding/json"
	"testing"
)

func TestResponsesUsage(t *testing.T) {
	for _, total := range []string{"", `,"total_tokens":18`} {
		data := []byte(`{"usage":{"input_tokens":11,"output_tokens":7,"input_tokens_details":{"cached_tokens":3},"output_tokens_details":{"reasoning_tokens":2}` + total + `}}`)
		u := ExtractFromResponses(data)
		want := Usage{PromptTokens: 11, CompletionTokens: 7, TotalTokens: 18, CachedTokens: 3, ReasoningTokens: 2, Known: true}
		if u != want {
			t.Fatalf("got %+v, want %+v", u, want)
		}
		body, err := json.Marshal(map[string]any{"usage": u.OpenAI()})
		if err != nil {
			t.Fatal(err)
		}
		if got := ExtractFromSSELine(body); got != want {
			t.Fatalf("OpenAI round trip got %+v, want %+v", got, want)
		}
	}
}

func TestOpenAIUsageWithoutTotal(t *testing.T) {
	data := []byte(`{"usage":{"prompt_tokens":11,"completion_tokens":7}}`)
	if got := ExtractFromSSELine(data); got.TotalTokens != 18 {
		t.Fatalf("missing normalized total: %+v", got)
	}
	for _, empty := range []string{`{}`, `{"usage":null}`, `[DONE]`, `{`} {
		if got := ExtractFromSSELine([]byte(empty)); got != (Usage{}) {
			t.Fatalf("unexpected usage for %q: %+v", empty, got)
		}
	}
}

// Claude reports thinking tokens under usage.output_tokens_details; they must
// land in ReasoningTokens so the panel's reasoning share covers Claude too
// (new-api#8431 parity). Thinking is a subset of output, never added on top.
func TestClaudeUsageThinkingTokens(t *testing.T) {
	body := []byte(`{"usage":{"input_tokens":10,"output_tokens":50,"cache_read_input_tokens":4,"output_tokens_details":{"thinking_tokens":30}}}`)
	want := Usage{PromptTokens: 14, CompletionTokens: 50, TotalTokens: 64, CachedTokens: 4, ReasoningTokens: 30, Known: true}
	if got := ExtractFromClaude(body); got != want {
		t.Fatalf("non-stream got %+v, want %+v", got, want)
	}
	delta := []byte(`{"type":"message_delta","usage":{"output_tokens":50,"output_tokens_details":{"thinking_tokens":30}}}`)
	wantDelta := Usage{CompletionTokens: 50, TotalTokens: 50, ReasoningTokens: 30, Known: true}
	if got := ExtractFromClaudeSSE(delta); got != wantDelta {
		t.Fatalf("message_delta got %+v, want %+v", got, wantDelta)
	}
	start := []byte(`{"type":"message_start","message":{"usage":{"input_tokens":10,"output_tokens":1,"output_tokens_details":{"thinking_tokens":2}}}}`)
	wantStart := Usage{PromptTokens: 10, CompletionTokens: 1, TotalTokens: 11, ReasoningTokens: 2, Known: true}
	if got := ExtractFromClaudeSSE(start); got != wantStart {
		t.Fatalf("message_start got %+v, want %+v", got, wantStart)
	}
}

func TestResponsesUsageCacheWriteTokens(t *testing.T) {
	data := []byte(`{"usage":{"input_tokens":100,"output_tokens":20,"input_tokens_details":{"cached_tokens":40,"cache_write_tokens":30},"output_tokens_details":{"reasoning_tokens":5}}}`)
	got := ExtractFromResponses(data)
	want := Usage{PromptTokens: 100, CompletionTokens: 20, TotalTokens: 120, CachedTokens: 40, CacheWriteTokens: 30, ReasoningTokens: 5, Known: true}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestGeminiUsageNormalizedTotal(t *testing.T) {
	data := []byte(`{"usageMetadata":{"promptTokenCount":12,"candidatesTokenCount":8,"thoughtsTokenCount":4,"cachedContentTokenCount":6}}`)
	got := ExtractFromGemini(data)
	want := Usage{PromptTokens: 12, CompletionTokens: 12, TotalTokens: 24, CachedTokens: 6, ReasoningTokens: 4, Known: true}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestUsageSpeedAndServiceTier(t *testing.T) {
	claudeFast := []byte(`{"usage":{"input_tokens":10,"output_tokens":5,"speed":"fast"}}`)
	if got := ExtractFromClaude(claudeFast); got.Speed != "fast" {
		t.Fatalf("ExtractFromClaude speed = %q, want fast", got.Speed)
	}
	claudeSSE := []byte(`{"type":"message_delta","usage":{"output_tokens":5,"speed":"fast"}}`)
	if got := ExtractFromClaudeSSE(claudeSSE); got.Speed != "fast" {
		t.Fatalf("ExtractFromClaudeSSE speed = %q, want fast", got.Speed)
	}
	oaiPriority := []byte(`{"service_tier":"priority","usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`)
	if got := ExtractFromOpenAI(oaiPriority); got.ServiceTier != "priority" {
		t.Fatalf("ExtractFromOpenAI service_tier = %q, want priority", got.ServiceTier)
	}
	respFlex := []byte(`{"service_tier":"flex","usage":{"input_tokens":10,"output_tokens":5}}`)
	if got := ExtractFromResponses(respFlex); got.ServiceTier != "flex" {
		t.Fatalf("ExtractFromResponses service_tier = %q, want flex", got.ServiceTier)
	}
}
