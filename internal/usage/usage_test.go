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
