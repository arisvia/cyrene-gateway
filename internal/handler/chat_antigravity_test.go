package handler

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/arisvia/cyrene-gateway/internal/db"
	"github.com/arisvia/cyrene-gateway/internal/model"
	"github.com/arisvia/cyrene-gateway/internal/provider"
	"github.com/arisvia/cyrene-gateway/internal/translator"
	"github.com/arisvia/cyrene-gateway/internal/usage"
)

func setupAntigravityReviewUpstream(t *testing.T, fixture string) (*Server, <-chan map[string]any) {
	t.Helper()
	received := make(chan map[string]any, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1internal:streamGenerateContent" || r.URL.Query().Get("alt") != "sse" {
			t.Errorf("not routed through Antigravity handler: %s", r.URL)
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		received <- body
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, fixture)
	}))
	t.Cleanup(upstream.Close)
	srv, database := setupTestServer(t)
	if err := database.CreateConnection(&model.ProviderConnection{
		ID: "ag-review", Provider: "antigravity", AuthType: "oauth", IsActive: true,
		Data: model.ConnectionData{AccessToken: "test-only", BaseURL: upstream.URL,
			ProviderSpecificData: map[string]any{"projectId": "review-project"}},
	}); err != nil {
		t.Fatal(err)
	}
	return srv, received
}

func TestAntigravityReviewDeveloperInstructionsEndToEnd(t *testing.T) {
	for _, tc := range []struct {
		path, body string
		want       []string
	}{
		{"/v1/responses", `{"model":"antigravity/claude-sonnet-4-6","instructions":"First line.\n保留指令。","input":[{"role":"developer","content":[{"type":"input_text","text":"Another instruction."}]},{"role":"user","content":"hello"}]}`, []string{"First line.\n保留指令。", "Another instruction."}},
		{"/v1/chat/completions", `{"model":"antigravity/claude-sonnet-4-6","messages":[{"role":"system","content":"System text."},{"role":"developer","content":[{"type":"text","text":"First line.\n"},{"type":"text","text":"保留指令。"}]},{"role":"developer","content":"Another instruction."},{"role":"user","content":"hello"}]}`, []string{"System text.", "First line.\n保留指令。", "Another instruction."}},
	} {
		t.Run(tc.path, func(t *testing.T) {
			srv, received := setupAntigravityReviewUpstream(t, "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"Answer\"}]}}]}\n\n")
			w := httptest.NewRecorder()
			srv.Handler.ServeHTTP(w, httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body)))
			if w.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
			}
			var body map[string]any
			select {
			case body = <-received:
			default:
				t.Fatal("no upstream request")
			}
			inner := body["request"].(map[string]any)
			system, ok := inner["systemInstruction"].(map[string]any)
			if !ok {
				t.Fatalf("missing systemInstruction: %v", inner)
			}
			parts := system["parts"].([]any)
			if len(parts) != len(tc.want) {
				t.Errorf("instruction parts=%v want=%v", parts, tc.want)
			} else {
				for i, want := range tc.want {
					if parts[i].(map[string]any)["text"] != want {
						t.Errorf("instruction %d changed: %v", i, parts[i])
					}
				}
			}
			contents := inner["contents"].([]any)
			if len(contents) != 1 || contents[0].(map[string]any)["role"] != "user" {
				t.Errorf("instruction roles leaked into contents: %v", contents)
			}
		})
	}
}

func TestAntigravityReviewResponsesUsageEndToEnd(t *testing.T) {
	for _, tc := range []struct {
		name, metadata     string
		known              bool
		prompt, completion int
	}{
		{"missing", "", false, 4, 4},
		{"null", `"usageMetadata":null`, false, 4, 4},
		{"empty", `"usageMetadata":{}`, false, 4, 4},
		{"zero", `"usageMetadata":{"promptTokenCount":0,"candidatesTokenCount":0,"totalTokenCount":0}`, true, 0, 0},
		{"output-zero", `"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":0,"totalTokenCount":5}`, true, 5, 0},
		{"known", `"usageMetadata":{"promptTokenCount":11,"candidatesTokenCount":7,"totalTokenCount":18}`, true, 11, 7},
	} {
		for _, stream := range []bool{false, true} {
			for _, nested := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/stream=%t/nested=%t", tc.name, stream, nested), func(t *testing.T) {
					fixture := "data: {\"response\":{\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"Answer with text\"}]},\"finishReason\":\"STOP\"}]}}\n\n"
					if tc.metadata != "" {
						metadata := "{" + tc.metadata + "}"
						if nested {
							metadata = `{"response":` + metadata + `}`
						}
						fixture += "data: " + metadata + "\n\n"
					}
					fixture += "data: {}\n\ndata: [DONE]\n\n"
					srv, _ := setupAntigravityReviewUpstream(t, fixture)
					body := fmt.Sprintf(`{"model":"antigravity/claude-sonnet-4-6","input":"A sixteen prompt","stream":%t}`, stream)
					w := httptest.NewRecorder()
					srv.Handler.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body)))
					if w.Code != http.StatusOK {
						t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
					}
					var response map[string]any
					if stream {
						for _, line := range strings.Split(w.Body.String(), "\n") {
							data, done, ok := translator.ParseSSEDataLineString(line)
							if !ok || done {
								continue
							}
							var event map[string]any
							if err := json.Unmarshal([]byte(data), &event); err != nil {
								t.Fatal(err)
							}
							if event["type"] == "response.completed" {
								response, _ = event["response"].(map[string]any)
							}
						}
					} else if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
						t.Fatal(err)
					}
					if response["output_text"] != "Answer with text" {
						t.Fatalf("lost output: %v", response)
					}
					u, hasUsage := response["usage"].(map[string]any)
					if hasUsage != tc.known {
						t.Errorf("usage presence=%t want=%t: %v", hasUsage, tc.known, response)
					} else if tc.known && (u["input_tokens"] != float64(tc.prompt) || u["output_tokens"] != float64(tc.completion) || u["total_tokens"] != float64(tc.prompt+tc.completion)) {
						t.Errorf("real usage changed: %v", u)
					}
					entries, err := srv.DB.GetUsageHistory(db.UsageFilter{Provider: "antigravity"})
					if err != nil || len(entries) != 1 {
						t.Fatalf("entries=%v err=%v", entries, err)
					}
					entry := entries[0]
					if entry.Endpoint != "/v1/responses" || entry.PromptTokens != tc.prompt || entry.CompletionTokens != tc.completion || strings.Contains(entry.Meta, `"usage_missing":true`) == tc.known {
						t.Errorf("incorrect accounting: %+v", entry)
					}
					details, err := srv.DB.GetRequestDetails(db.RequestDetailFilter{Provider: "antigravity", Page: 1, PageSize: 10})
					if err != nil || len(details.Details) != 1 {
						t.Fatalf("details=%v err=%v", details, err)
					}
					var detail map[string]any
					if err := json.Unmarshal(details.Details[0], &detail); err != nil {
						t.Fatal(err)
					}
					if detail["usageKnown"] != tc.known {
						t.Errorf("usageKnown=%v want=%t", detail["usageKnown"], tc.known)
					}
				})
			}
		}
	}
}

func TestAntigravityUpstreamUsageAndMissingAccounting(t *testing.T) {
	for _, mode := range []string{"json", "aggregate-sse", "stream"} {
		for _, nested := range []bool{false, true} {
			for _, counts := range []string{"known", "no-total", "missing"} {
				t.Run(fmt.Sprintf("%s/nested=%t/%s", mode, nested, counts), func(t *testing.T) {
					srv, database := setupTestServer(t)
					candidates := `"candidates":[{"content":{"parts":[{"text":"Answer with text"},{"thought":true,"text":"Thinking about tools"},{"functionCall":{"name":"weather","args":{"city":"Paris"}}}]},"finishReason":"STOP"}]`
					metadata := `"usageMetadata":{"promptTokenCount":101,"candidatesTokenCount":17,"cachedContentTokenCount":13,"thoughtsTokenCount":9`
					if counts == "known" {
						metadata += `,"totalTokenCount":127`
					}
					metadata += `}`
					if counts == "missing" {
						metadata = ""
					}
					wrap := func(fields string) string {
						if nested {
							return `{"response":{` + fields + `}}`
						}
						return `{` + fields + `}`
					}
					var body string
					if mode == "json" {
						fields := candidates
						if metadata != "" {
							fields += "," + metadata
						}
						body = wrap(fields)
					} else {
						// Usage arrives in a separate terminal frame without candidates.
						body = "data: " + wrap(candidates) + "\n\n"
						if metadata != "" {
							body += "data: " + wrap(metadata) + "\n\n"
						}
						body += "data: [DONE]\n\n"
					}
					resp := &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}
					uc := &usageContext{StartedAt: time.Now(), Provider: "antigravity", Model: "gemini-test", Status: 200, Prompt: "A sixteen prompt"}
					w := httptest.NewRecorder()
					if mode == "stream" {
						srv.proxyAntigravityStreaming(w, httptest.NewRequest("POST", "/v1/chat/completions", nil), resp, "gemini-test", uc, nil)
					} else {
						srv.proxyAntigravityNonStreaming(w, httptest.NewRequest("POST", "/v1/chat/completions", nil), resp, "gemini-test", uc, nil, false)
					}
					if w.Code != 200 || !strings.Contains(w.Body.String(), "weather") || !strings.Contains(w.Body.String(), "Thinking about tools") || uc.Response != "Answer with text" {
						t.Errorf("lost content/tool/thought: HTTP %d %s", w.Code, w.Body.String())
					}
					var responseUsage usage.Usage
					if mode == "stream" {
						for _, line := range strings.Split(w.Body.String(), "\n") {
							data, done, ok := translator.ParseSSEDataLineString(line)
							if ok && !done {
								if u := usage.ExtractFromOpenAI([]byte(data)); u.TotalTokens > 0 {
									responseUsage = u
								}
							}
						}
					} else {
						responseUsage = usage.ExtractFromOpenAI(w.Body.Bytes())
					}
					known := counts != "missing"
					wantUsage := usage.Usage{PromptTokens: 101, CompletionTokens: 26, TotalTokens: 127, CachedTokens: 13, ReasoningTokens: 9, Known: true}
					if known && responseUsage != wantUsage {
						t.Errorf("response usage=%+v, want %+v", responseUsage, wantUsage)
					}
					if !known && strings.Contains(w.Body.String(), `"usage"`) {
						t.Errorf("invented response usage: %s", w.Body.String())
					}
					entries, err := database.GetUsageHistory(db.UsageFilter{Provider: "antigravity"})
					if err != nil || len(entries) != 1 {
						t.Fatalf("usage entries=%v err=%v", entries, err)
					}
					entry := entries[0]
					wantPrompt, wantCompletion := 101, 26
					if !known {
						wantPrompt, wantCompletion = 4, 4
					}
					if entry.PromptTokens != wantPrompt || entry.CompletionTokens != wantCompletion {
						t.Errorf("stored tokens=%d/%d, want %d/%d", entry.PromptTokens, entry.CompletionTokens, wantPrompt, wantCompletion)
					}
					var meta map[string]any
					if err := json.Unmarshal([]byte(entry.Meta), &meta); err != nil {
						t.Fatal(err)
					}
					if known {
						if meta["cached_tokens"] != float64(13) || meta["reasoning_tokens"] != float64(9) || meta["usage_missing"] == true {
							t.Errorf("stored metadata=%v", meta)
						}
					} else if meta["usage_missing"] != true || meta["reasoning_tokens"] != nil {
						t.Errorf("missing usage not unknown: %v", meta)
					}
					details, err := database.GetRequestDetails(db.RequestDetailFilter{Provider: "antigravity", Page: 1, PageSize: 10})
					if err != nil || len(details.Details) != 1 {
						t.Fatalf("details=%v err=%v", details, err)
					}
					var detail map[string]any
					if err := json.Unmarshal(details.Details[0], &detail); err != nil {
						t.Fatal(err)
					}
					if detail["usageKnown"] != known {
						t.Errorf("usageKnown=%v want %t", detail["usageKnown"], known)
					}
				})
			}
		}
	}
}

func TestAntigravityToolAndThoughtOnlyUsage(t *testing.T) {
	for _, part := range []string{
		`{"thought":true,"text":"Thinking only now"}`,
		`{"functionCall":{"name":"search","args":{"q":"Go"}}}`,
	} {
		for _, stream := range []bool{false, true} {
			for _, known := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/stream=%t/known=%t", part, stream, known), func(t *testing.T) {
					srv, database := setupTestServer(t)
					// Nested candidates with top-level metadata is also an upstream format.
					body := `{"response":{"candidates":[{"content":{"parts":[` + part + `]}}]}`
					if known {
						body += `,"usageMetadata":{"promptTokenCount":11,"candidatesTokenCount":2,"thoughtsTokenCount":7,"totalTokenCount":20}`
					}
					body += `}`
					if stream {
						body = "data: " + body + "\n\ndata: [DONE]\n\n"
					}
					w := httptest.NewRecorder()
					resp := &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}
					uc := &usageContext{Provider: "antigravity", Model: "model", StartedAt: time.Now(), Status: 200, Prompt: "test prompt"}
					if stream {
						srv.proxyAntigravityStreaming(w, httptest.NewRequest("POST", "/v1/chat/completions", nil), resp, "model", uc, nil)
					} else {
						srv.proxyAntigravityNonStreaming(w, httptest.NewRequest("POST", "/v1/chat/completions", nil), resp, "model", uc, nil, false)
					}
					entries, err := database.GetUsageHistory(db.UsageFilter{Provider: "antigravity"})
					if err != nil || len(entries) != 1 {
						t.Fatalf("entries=%v err=%v", entries, err)
					}
					entry := entries[0]
					if known {
						if entry.PromptTokens != 11 || entry.CompletionTokens != 9 || !strings.Contains(w.Body.String(), `"total_tokens":20`) || !strings.Contains(w.Body.String(), `"reasoning_tokens":7`) {
							t.Errorf("lost real usage: entry=%+v response=%s", entry, w.Body.String())
						}
					} else {
						if !strings.Contains(entry.Meta, `"usage_missing":true`) || strings.Contains(w.Body.String(), `"usage"`) {
							t.Errorf("invented usage: entry=%+v response=%s", entry, w.Body.String())
						}
						if strings.Contains(part, "thought") && (uc.Response != "Thinking only now" || entry.CompletionTokens != 4) {
							t.Errorf("thought-only fallback lost: entry=%+v response=%q", entry, uc.Response)
						}
					}
				})
			}
		}
	}
}

// Cold-cache routing (no catalog yet) maps the caller's words onto upstream's
// tier suffixes: the id the caller named outranks a generic reasoning_effort, and
// an unexpressed preference lands on the mid tier.
func TestAntigravityThinkingTierRouting(t *testing.T) {
	cases := []struct {
		model          string
		effort         string
		expectedTarget string
		expectedLevel  int
	}{
		// 1. family root with no preference -> mid tier
		{"antigravity/gemini-3.8-flash", "", "gemini-3.8-flash-medium", 2},
		// 2-3. reasoning_effort selects the tier
		{"antigravity/gemini-3.8-flash", "high", "gemini-3.8-flash-high", 3},
		{"gemini-3.8-flash", "low", "gemini-3.8-flash-low", 1},
		// 4-5. retired families keep the requested suffix
		{"antigravity/gemini-3.5-flash", "high", "gemini-3.5-flash-high", 3},
		{"antigravity/gemini-3.5-flash", "low", "gemini-3.5-flash-low", 1},
		// 6. claude families get the same suffix treatment
		{"antigravity/claude-sonnet-5-5", "low", "claude-sonnet-5-5-low", 1},
		// 7. the tier baked into the id takes precedence over reasoning_effort
		{"gemini-3.8-flash-high", "low", "gemini-3.8-flash-high", 3},
		// 8. a tier absent from every older build still resolves
		{"gemini-4-hydrogen", "xhigh", "gemini-4-hydrogen-xhigh", 100},
		{"gemini-4-hydrogen-xhigh", "", "gemini-4-hydrogen-xhigh", 100},
	}

	for _, c := range cases {
		t.Run(c.model+"_"+c.effort, func(t *testing.T) {
			targetModel, level, _, _ := resolveAntigravityModel(c.model, c.effort, nil)
			if targetModel != c.expectedTarget {
				t.Errorf("model=%s effort=%s: expected target %s, got %s", c.model, c.effort, c.expectedTarget, targetModel)
			}
			if level != c.expectedLevel {
				t.Errorf("model=%s effort=%s: expected level %d, got %d", c.model, c.effort, c.expectedLevel, level)
			}
		})
	}
}

// The live catalog declares the depth each model runs at, so a tier this build
// never compiled is honored instead of downgraded: gemini-4-hydrogen-xhigh used to
// miss the suffix table, default to "medium" and get sent upstream as
// thinkingLevel=medium, silently changing the model the caller picked.
func TestAntigravityThinkingLevelComesFromCatalog(t *testing.T) {
	catalog := []model.ModelMetadata{
		{ID: "gemini-4-hydrogen-xhigh", Family: "gemini", Capabilities: []string{"chat", "reasoning"}, ThinkingLevel: 100},
		{ID: "gemini-4-hydrogen-medium", Family: "gemini", Capabilities: []string{"chat", "reasoning"}, ThinkingLevel: 2},
		{ID: "gemini-4-argon-high", Family: "gemini", Capabilities: []string{"chat", "reasoning"}, ThinkingLevel: 3},
		{ID: "gemini-3.8-flash-tiered", Family: "gemini", Capabilities: []string{"chat", "reasoning"}, ThinkingLevel: 3},
	}

	target, level, inject, _ := resolveAntigravityModel("gemini-4-hydrogen-xhigh", "", catalog)
	if target != "gemini-4-hydrogen-xhigh" || level != 100 || !inject {
		t.Errorf("named xhigh: target=%s level=%d inject=%t, want gemini-4-hydrogen-xhigh/100/true", target, level, inject)
	}

	// reasoning_effort picks the sibling; the depth still comes from the catalog.
	target, level, inject, _ = resolveAntigravityModel("gemini-4-hydrogen", "xhigh", catalog)
	if target != "gemini-4-hydrogen-xhigh" || level != 100 || !inject {
		t.Errorf("effort xhigh: target=%s level=%d inject=%t, want gemini-4-hydrogen-xhigh/100/true", target, level, inject)
	}

	// No preference: the mid sibling wins over the deeper one in the same family.
	target, level, _, _ = resolveAntigravityModel("gemini-4-hydrogen", "", catalog)
	if target != "gemini-4-hydrogen-medium" || level != 2 {
		t.Errorf("no preference: target=%s level=%d, want gemini-4-hydrogen-medium/2", target, level)
	}

	// "-tiered" is a variant, not a thinking level: upstream answers 400 for
	// thinkingLevel "tiered", so the catalog's own declared level is sent and the
	// conflicting reasoning_effort is ignored.
	target, level, inject, _ = resolveAntigravityModel("gemini-3.8-flash-tiered", "low", catalog)
	if target != "gemini-3.8-flash-tiered" || level != 3 || !inject {
		t.Errorf("tiered variant: target=%s level=%d inject=%t, want gemini-3.8-flash-tiered/3/true", target, level, inject)
	}

	// Models outside the family still get no thinkingConfig at all.
	target, level, inject, _ = resolveAntigravityModel("claude-sonnet-4-6", "high", catalog)
	if target != "claude-sonnet-4-6-high" || inject {
		t.Errorf("claude must not take thinkingConfig: target=%s level=%d inject=%t", target, level, inject)
	}
}

func TestAntigravityAdaptiveModelResolution(t *testing.T) {
	mockCatalog := []model.ModelMetadata{
		{ID: "gemini-3.8-flash-high", Family: "gemini", Capabilities: []string{"chat", "code", "reasoning"}},
		{ID: "gemini-3.8-flash-medium", Family: "gemini", Capabilities: []string{"chat", "code", "reasoning"}},
		{ID: "gemini-3.8-flash-low", Family: "gemini", Capabilities: []string{"chat", "code", "reasoning"}},
		{ID: "gemini-4.0-flash-high", Family: "gemini", Capabilities: []string{"chat", "code", "reasoning"}},
		{ID: "claude-sonnet-4-6", Family: "claude", Capabilities: []string{"chat", "code"}},
		{ID: "gpt-oss-120b-medium", Family: "gpt-oss", Capabilities: []string{"chat", "code"}},
		{ID: "gemini-3.1-flash-image", Family: "gemini", Capabilities: []string{"image-generation"}},
	}

	// 1. Exact match for Claude: thinking MUST NOT be injected
	target, _, injectThinking, isImg := resolveAntigravityModel("claude-sonnet-4-6", "high", mockCatalog)
	if target != "claude-sonnet-4-6" {
		t.Errorf("expected claude-sonnet-4-6, got %s", target)
	}
	if injectThinking {
		t.Errorf("claude-sonnet-4-6 must never inject thinkingConfig")
	}
	if isImg {
		t.Errorf("claude-sonnet-4-6 is not an image model")
	}

	// 2. Exact match for GPT-OSS: thinking MUST NOT be injected
	target, _, injectThinking, _ = resolveAntigravityModel("gpt-oss-120b-medium", "medium", mockCatalog)
	if target != "gpt-oss-120b-medium" {
		t.Errorf("expected gpt-oss-120b-medium, got %s", target)
	}
	if injectThinking {
		t.Errorf("gpt-oss-120b-medium must never inject thinkingConfig")
	}

	// 3. Dynamic effort probing for a new future model (gemini-4.0-flash + high).
	// These fixtures carry no declared ThinkingLevel, so the depth falls back to
	// the tier suffix table.
	target, level, injectThinking, _ := resolveAntigravityModel("gemini-4.0-flash", "high", mockCatalog)
	if target != "gemini-4.0-flash-high" {
		t.Errorf("expected gemini-4.0-flash-high via dynamic probe, got %s", target)
	}
	if level != 3 {
		t.Errorf("expected level 3 from the tier suffix, got %d", level)
	}
	if !injectThinking {
		t.Errorf("gemini-4.0-flash-high with reasoning capability should inject thinkingConfig")
	}

	// 4. Image model detection
	target, _, injectThinking, isImg = resolveAntigravityModel("gemini-3.1-flash-image", "", mockCatalog)
	if !isImg {
		t.Errorf("expected isImage=true for gemini-3.1-flash-image")
	}
	if injectThinking {
		t.Errorf("image model must not inject thinking")
	}
}

func TestAntigravityConvertOpenAIToGeminiContents(t *testing.T) {
	messages := []Message{
		{
			Role:    "system",
			Content: json.RawMessage(`"You are a helpful assistant"`),
		},
		{
			Role:    "user",
			Content: json.RawMessage(`"What is the weather?"`),
		},
		{
			Role:    "assistant",
			Content: json.RawMessage(`""`),
			ToolCalls: json.RawMessage(`[
				{
					"id": "call_123",
					"type": "function",
					"function": {
						"name": "get_weather",
						"arguments": "{\"location\":\"Beijing\"}"
					}
				}
			]`),
		},
		{
			Role:    "tool",
			Content: json.RawMessage(`"Sunny, 25C"`),
		},
	}

	contents, systemParts := convertOpenAIToGeminiContents(messages)

	if len(systemParts) != 1 || systemParts[0]["text"] != "You are a helpful assistant" {
		t.Fatalf("unexpected systemParts: %+v", systemParts)
	}
	if len(contents) != 3 {
		t.Fatalf("expected 3 contents, got %d", len(contents))
	}

	// Check assistant message has functionCall with defaultThinkingAgSignature
	modelContent := contents[1]
	if modelContent["role"] != "model" {
		t.Errorf("expected role model, got %s", modelContent["role"])
	}
	parts, ok := modelContent["parts"].([]map[string]any)
	if !ok || len(parts) != 1 {
		t.Fatalf("expected 1 part (functionCall only when text is empty), got %+v", modelContent["parts"])
	}
	fcPart := parts[0]
	if fcPart["thoughtSignature"] != defaultThinkingAgSignature {
		t.Errorf("expected thoughtSignature %q, got %v", defaultThinkingAgSignature, fcPart["thoughtSignature"])
	}
	fc, ok := fcPart["functionCall"].(map[string]any)
	if !ok || fc["name"] != "get_weather" {
		t.Errorf("expected functionCall get_weather, got %+v", fc)
	}
}

func TestAntigravityConvertOpenAIToGeminiContents_OmitEmptyTextParts(t *testing.T) {
	messages := []Message{
		{
			Role:    "system",
			Content: json.RawMessage(`""`),
		},
		{
			Role:    "user",
			Content: json.RawMessage(`"hello"`),
		},
		{
			Role:    "assistant",
			Content: json.RawMessage(`""`),
			ToolCalls: json.RawMessage(`[
				{
					"id": "call_1",
					"type": "function",
					"function": {
						"name": "lookup",
						"arguments": "{}"
					}
				}
			]`),
		},
	}

	contents, systemParts := convertOpenAIToGeminiContents(messages)
	if len(systemParts) != 0 {
		t.Fatalf("expected 0 systemParts for empty text, got %+v", systemParts)
	}
	if len(contents) != 2 {
		t.Fatalf("expected 2 contents (user and model), got %d: %+v", len(contents), contents)
	}
	modelTurn := contents[1]
	parts := modelTurn["parts"].([]map[string]any)
	if len(parts) != 1 {
		t.Fatalf("expected model turn to omit empty text part and have only 1 part, got %d: %+v", len(parts), parts)
	}
	if parts[0]["functionCall"] == nil {
		t.Fatalf("expected functionCall part, got %+v", parts[0])
	}
	if _, hasText := parts[0]["text"]; hasText {
		t.Fatalf("part should not have text key: %+v", parts[0])
	}
}

func TestAntigravityGemini4SamplingParamStrippingAndFROrder(t *testing.T) {
	// 1. Verify isGemini4Model detection
	if !isGemini4Model("gemini-4") || !isGemini4Model("antigravity/gemini-4.0-flash") || !isGemini4Model("gemini-4-argon") {
		t.Fatal("expected isGemini4Model to match gemini-4 variations")
	}
	if isGemini4Model("gemini-3.8-flash") || isGemini4Model("gemini-2.5-pro") {
		t.Fatal("expected isGemini4Model not to match gemini 2.x or 3.x")
	}

	// 2. Verify functionResponse placed last for Gemini 4
	messages := []Message{
		{Role: "user", Content: json.RawMessage(`"hello"`)},
		{Role: "tool", ToolCallID: "call_1", Content: json.RawMessage(`"tool output 1"`)},
		{Role: "user", Content: json.RawMessage(`"and what about this"`)},
		{Role: "tool", ToolCallID: "call_2", Content: json.RawMessage(`"tool output 2"`)},
	}

	contents, _ := convertOpenAIToGeminiContents(messages, "gemini-4")
	if len(contents) != 1 {
		t.Fatalf("expected adjacent user/tool turns merged into 1 user turn, got %d", len(contents))
	}
	userTurn := contents[0]
	parts := userTurn["parts"].([]map[string]any)
	if len(parts) != 4 {
		t.Fatalf("expected 4 parts, got %d", len(parts))
	}
	// The last two parts MUST be functionResponse
	if _, ok := parts[2]["functionResponse"]; !ok {
		t.Errorf("expected part 2 to be functionResponse, got %+v", parts[2])
	}
	if _, ok := parts[3]["functionResponse"]; !ok {
		t.Errorf("expected part 3 to be functionResponse, got %+v", parts[3])
	}
}

func TestAntigravityStreamingCandidatesPayloads(t *testing.T) {
	srv, _ := setupTestServer(t)

	// Test 1: root candidates with thought and text
	sseData := `data: {"candidates": [{"content": {"role": "model", "parts": [{"thought": true, "text": "Thinking..."}]}}]}

data: {"candidates": [{"content": {"role": "model", "parts": [{"text": "Hello world"}]}}]}

data: [DONE]
`
	resp := &http.Response{
		StatusCode: 200,
		Body:       io.NopCloser(strings.NewReader(sseData)),
		Header:     make(http.Header),
	}
	uc := &usageContext{
		StartedAt: time.Now(),
		Provider:  "antigravity",
		Model:     "claude-sonnet-4-6",
	}
	w := httptest.NewRecorder()
	srv.proxyAntigravityStreaming(w, httptest.NewRequest("POST", "/v1/chat/completions", nil), resp, "claude-sonnet-4-6", uc, nil)

	if w.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d", w.Code)
	}
	if uc.Response != "Hello world" {
		t.Errorf("expected uc.Response to be 'Hello world', got %q", uc.Response)
	}
	body := w.Body.String()
	if !strings.Contains(body, "Thinking...") || !strings.Contains(body, "Hello world") {
		t.Errorf("expected stream to contain both reasoning and content: %s", body)
	}
}

func TestAntigravityNonStreamingFormats(t *testing.T) {
	srv, _ := setupTestServer(t)

	// 1. Raw JSON response (from generateContent or direct JSON relay)
	rawJSON := `{"response": {"candidates": [{"content": {"role": "model", "parts": [{"thought": true, "text": "Reasoning"}, {"text": "Answer"}]}}]}, "usageMetadata": {"promptTokenCount": 5, "candidatesTokenCount": 10}}`
	respJSON := &http.Response{
		StatusCode: 200,
		Body:       io.NopCloser(strings.NewReader(rawJSON)),
		Header:     http.Header{"Content-Type": []string{"application/json"}},
	}
	uc1 := &usageContext{
		StartedAt: time.Now(),
		Provider:  "antigravity",
		Model:     "gemini-3.8-flash",
	}
	w1 := httptest.NewRecorder()
	srv.proxyAntigravityNonStreaming(w1, httptest.NewRequest("POST", "/v1/chat/completions", nil), respJSON, "gemini-3.8-flash", uc1, nil, false)
	if w1.Code != http.StatusOK {
		t.Fatalf("raw JSON: expected 200, got %d", w1.Code)
	}
	if uc1.Response != "Answer" {
		t.Errorf("expected 'Answer', got %q", uc1.Response)
	}
	var obj1 map[string]any
	if err := json.Unmarshal(w1.Body.Bytes(), &obj1); err != nil {
		t.Fatalf("unmarshal json: %v", err)
	}
	msg := obj1["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)
	if msg["content"] != "Answer" || msg["reasoning_content"] != "Reasoning" {
		t.Errorf("unexpected message payload: %+v", msg)
	}
}

func TestAntigravityToolCallingSupport(t *testing.T) {
	srv, _ := setupTestServer(t)

	// 1. Verify convertOpenAIToGeminiContents handles tool role with functionResponse
	messages := []Message{
		{
			Role:      "assistant",
			ToolCalls: json.RawMessage(`[{"id":"call_weather_1","type":"function","function":{"name":"get_weather","arguments":"{\"location\":\"Tokyo\"}"}}]`),
		},
		{
			Role:       "tool",
			ToolCallID: "call_weather_1",
			Content:    json.RawMessage(`"{\"temp\": 22}"`),
		},
	}
	contents, _ := convertOpenAIToGeminiContents(messages)
	if len(contents) != 2 {
		t.Fatalf("expected 2 contents, got %d", len(contents))
	}
	toolMsg := contents[1]
	if toolMsg["role"] != "user" {
		t.Errorf("expected toolMsg role 'user', got %v", toolMsg["role"])
	}
	parts := toolMsg["parts"].([]map[string]any)
	if len(parts) != 1 || parts[0]["functionResponse"] == nil {
		t.Fatalf("expected functionResponse in parts, got %+v", parts)
	}
	fr := parts[0]["functionResponse"].(map[string]any)
	if fr["name"] != "get_weather" {
		t.Errorf("expected functionResponse name 'get_weather', got %v", fr["name"])
	}

	// 2. Verify proxyAntigravityStreaming emits tool_calls
	toolSSE := `data: {"candidates": [{"content": {"role": "model", "parts": [{"functionCall": {"name": "get_weather", "args": {"location": "Paris"}}}]}}], "finishReason": "STOP"}` + "\n\n"
	respStream := &http.Response{
		StatusCode: 200,
		Body:       io.NopCloser(strings.NewReader(toolSSE)),
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
	}
	ucStream := &usageContext{StartedAt: time.Now(), Provider: "antigravity", Model: "gemini-3.8-flash"}
	wStream := httptest.NewRecorder()
	srv.proxyAntigravityStreaming(wStream, httptest.NewRequest("POST", "/v1/chat/completions", nil), respStream, "gemini-3.8-flash", ucStream, nil)
	if !strings.Contains(wStream.Body.String(), `"tool_calls"`) || !strings.Contains(wStream.Body.String(), "get_weather") {
		t.Errorf("expected tool_calls in stream, got: %s", wStream.Body.String())
	}

	// 3. Verify proxyAntigravityNonStreaming emits tool_calls
	toolJSON := `{"candidates": [{"content": {"role": "model", "parts": [{"functionCall": {"name": "search", "args": {"q": "golang"}}}]}}]}`
	respNonStream := &http.Response{
		StatusCode: 200,
		Body:       io.NopCloser(strings.NewReader(toolJSON)),
		Header:     http.Header{"Content-Type": []string{"application/json"}},
	}
	ucNonStream := &usageContext{StartedAt: time.Now(), Provider: "antigravity", Model: "gemini-3.8-flash"}
	wNonStream := httptest.NewRecorder()
	srv.proxyAntigravityNonStreaming(wNonStream, httptest.NewRequest("POST", "/v1/chat/completions", nil), respNonStream, "gemini-3.8-flash", ucNonStream, nil, false)
	var nonStreamObj map[string]any
	if err := json.Unmarshal(wNonStream.Body.Bytes(), &nonStreamObj); err != nil {
		t.Fatalf("unmarshal failed: %v", err)
	}
	choice0 := nonStreamObj["choices"].([]any)[0].(map[string]any)
	if choice0["finish_reason"] != "tool_calls" {
		t.Errorf("expected finish_reason 'tool_calls', got %v", choice0["finish_reason"])
	}
	msgObj := choice0["message"].(map[string]any)
	tcList := msgObj["tool_calls"].([]any)
	if len(tcList) != 1 {
		t.Fatalf("expected 1 tool call, got %d", len(tcList))
	}
}

func TestAntigravityToolDeclarationSchemaSanitization(t *testing.T) {
	// Replicates grep tool with type: ["number", "null"] and additionalProperties: false
	rawTools := json.RawMessage(`[
		{
			"type": "function",
			"function": {
				"name": "grep",
				"description": "Regex search",
				"parameters": {
					"type": "object",
					"properties": {
						"pattern": {"type": "string"},
						"skip": {"type": ["number", "null"]}
					},
					"required": ["pattern"],
					"additionalProperties": false
				}
			}
		}
	]`)

	var toolsList []map[string]any
	if err := json.Unmarshal(rawTools, &toolsList); err != nil {
		t.Fatalf("unmarshal tools: %v", err)
	}

	var declarations []any
	for _, raw := range toolsList {
		fn := raw["function"].(map[string]any)
		params := fn["parameters"].(map[string]any)
		cleaned := translator.CleanJSONSchemaForGemini(params)
		declarations = append(declarations, map[string]any{
			"name":        fn["name"],
			"description": fn["description"],
			"parameters":  cleaned,
		})
	}

	if len(declarations) != 1 {
		t.Fatalf("expected 1 declaration, got %d", len(declarations))
	}
	decl := declarations[0].(map[string]any)
	params := decl["parameters"].(map[string]any)

	// Proto field is not repeating: type must be string, not slice
	props := params["properties"].(map[string]any)
	skip := props["skip"].(map[string]any)
	if skip["type"] != "number" {
		t.Errorf("skip.type = %v, want 'number'", skip["type"])
	}
	if _, ok := params["additionalProperties"]; ok {
		t.Errorf("additionalProperties must be stripped for Gemini/Antigravity compatibility")
	}
}

func TestAntigravityToolCallIDsSurviveHistoryConversion(t *testing.T) {
	messages := []Message{
		{Role: "user", Content: json.RawMessage(`"read the file"`)},
		{Role: "assistant", ToolCalls: json.RawMessage(`[{"id":"call_9f60_0","type":"function","function":{"name":"read","arguments":"{\"path\":\"AGENTS.md\"}"}},{"id":"call_9f60_1","type":"function","function":{"name":"bash","arguments":"{\"command\":\"ls\"}"}}]`)},
		{Role: "tool", ToolCallID: "call_9f60_0", Content: json.RawMessage(`"file text"`)},
		{Role: "tool", ToolCallID: "call_9f60_1", Content: json.RawMessage(`"dir listing"`)},
	}
	contents, _ := convertOpenAIToGeminiContents(messages, "claude-opus-5-5-high")
	if len(contents) != 3 {
		t.Fatalf("expected 3 turns (tool results merge), got %d: %+v", len(contents), contents)
	}

	aParts := contents[1]["parts"].([]map[string]any)
	if len(aParts) != 2 {
		t.Fatalf("expected 2 functionCall parts, got %+v", aParts)
	}
	wantIDs := map[string]string{}
	for i, part := range aParts {
		fc, ok := part["functionCall"].(map[string]any)
		if !ok {
			t.Fatalf("part %d is not a functionCall: %+v", i, part)
		}
		id, _ := fc["id"].(string)
		if id == "" {
			t.Errorf("functionCall part %d lost its id: %+v", i, fc)
		}
		wantIDs[fc["name"].(string)] = id
	}

	uParts := contents[2]["parts"].([]map[string]any)
	if len(uParts) != 2 {
		t.Fatalf("expected 2 functionResponse parts, got %+v", uParts)
	}
	for _, part := range uParts {
		fr, ok := part["functionResponse"].(map[string]any)
		if !ok {
			t.Fatalf("expected functionResponse, got %+v", part)
		}
		if fr["id"] != wantIDs[fr["name"].(string)] {
			t.Errorf("functionResponse %v id = %v, want %v", fr["name"], fr["id"], wantIDs[fr["name"].(string)])
		}
	}
}

func TestAntigravitySynthesizesMissingToolCallIDs(t *testing.T) {
	messages := []Message{
		{Role: "assistant", ToolCalls: json.RawMessage(`[{"type":"function","function":{"name":"read","arguments":"{}"}},{"type":"function","function":{"name":"read","arguments":"{}"}}]`)},
	}
	contents, _ := convertOpenAIToGeminiContents(messages)
	parts := contents[0]["parts"].([]map[string]any)
	seen := map[string]bool{}
	for i, part := range parts {
		fc := part["functionCall"].(map[string]any)
		id, _ := fc["id"].(string)
		if id == "" {
			t.Errorf("functionCall %d missing id; Claude backends 400 on tool_use.id", i)
		}
		if seen[id] {
			t.Errorf("duplicate synthesized id %q across calls", id)
		}
		seen[id] = true
	}
}

func TestAntigravityStreamingSeparatesParallelToolCalls(t *testing.T) {
	srv, _ := setupTestServer(t)
	stream := "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"functionCall\":{\"name\":\"read\",\"args\":{\"path\":\"a\"}}}]}}]}\n\n" +
		"data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"functionCall\":{\"name\":\"bash\",\"args\":{\"command\":\"ls\"}}}]}}]}\n\n"
	resp := &http.Response{
		StatusCode: 200,
		Body:       io.NopCloser(strings.NewReader(stream)),
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
	}
	uc := &usageContext{StartedAt: time.Now(), Provider: "antigravity", Model: "gemini-3.8-flash"}
	w := httptest.NewRecorder()
	srv.proxyAntigravityStreaming(w, httptest.NewRequest("POST", "/v1/chat/completions", nil), resp, "gemini-3.8-flash", uc, nil)

	slots := map[string]int{}
	count := 0
	for _, line := range strings.Split(w.Body.String(), "\n") {
		data, isDone, ok := translator.ParseSSEDataLineString(line)
		if !ok || isDone {
			continue
		}
		var chunk struct {
			Choices []struct {
				Delta struct {
					ToolCalls []struct {
						Index    int    `json:"index"`
						ID       string `json:"id"`
						Function struct {
							Name string `json:"name"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"delta"`
			} `json:"choices"`
		}
		if err := json.Unmarshal([]byte(data), &chunk); err != nil || len(chunk.Choices) == 0 {
			continue
		}
		for _, tc := range chunk.Choices[0].Delta.ToolCalls {
			slots[tc.Function.Name] = tc.Index
			count++
		}
	}
	if count != 2 {
		t.Fatalf("expected 2 tool_call deltas, got %d:\n%s", count, w.Body.String())
	}
	if slots["read"] == slots["bash"] {
		t.Errorf("parallel tool calls landed in the same slot (clients would concatenate arguments): %+v", slots)
	}

	// Intermediate parallel tool-call chunks must NOT emit premature finish_reason="tool_calls"
	// (which truncates downstream adapters like OpenAIToGeminiSSETranslator after the first call);
	// a single terminal finish_reason="tool_calls" chunk must arrive at stream end.
	var finishReasons []string
	for _, line := range strings.Split(w.Body.String(), "\n") {
		data, isDone, ok := translator.ParseSSEDataLineString(line)
		if !ok || isDone {
			continue
		}
		var chunk struct {
			Choices []struct {
				FinishReason *string `json:"finish_reason"`
			} `json:"choices"`
		}
		if err := json.Unmarshal([]byte(data), &chunk); err == nil && len(chunk.Choices) > 0 && chunk.Choices[0].FinishReason != nil {
			finishReasons = append(finishReasons, *chunk.Choices[0].FinishReason)
		}
	}
	if len(finishReasons) != 1 || finishReasons[0] != "tool_calls" {
		t.Fatalf("expected exactly 1 terminal finish_reason=tool_calls, got %v in:\n%s", finishReasons, w.Body.String())
	}
}

func runAntigravityStreamFixture(t *testing.T, fixture string) (string, int) {
	t.Helper()
	srv, _ := setupTestServer(t)
	resp := &http.Response{
		StatusCode: 200,
		Body:       io.NopCloser(strings.NewReader(fixture)),
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
	}
	uc := &usageContext{StartedAt: time.Now(), Provider: "antigravity", Model: "claude-opus-5-5-high", Status: http.StatusOK}
	w := httptest.NewRecorder()
	srv.proxyAntigravityStreaming(w, httptest.NewRequest("POST", "/v1/chat/completions", nil), resp, "claude-opus-5-5-high", uc, nil)
	return w.Body.String(), uc.Status
}

func TestAntigravityStreamInBandErrorFrameAborts(t *testing.T) {
	body, status := runAntigravityStreamFixture(t,
		"data: {\"error\":{\"code\":429,\"message\":\"quota exceeded\",\"status\":\"RESOURCE_EXHAUSTED\"}}\n\n")
	if !strings.Contains(body, "quota exceeded") {
		t.Fatalf("expected in-band error to reach the client, got: %s", body)
	}
	if !strings.Contains(body, "rate_limit_error") {
		t.Errorf("expected anthropic-mapped error type, got: %s", body)
	}
	if strings.Contains(body, "[DONE]") {
		t.Errorf("error must replace the terminal frame, got: %s", body)
	}
	if status != 429 {
		t.Errorf("uc.Status = %d, want 429", status)
	}
}

func TestAntigravityStreamRefusalTurnIsNotAbort(t *testing.T) {
	// SAFETY with zero parts is a legitimate terminal turn; the emptiness
	// guard must not false-positive (F17) and no error frame may appear.
	body, status := runAntigravityStreamFixture(t,
		"data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[]},\"finishReason\":\"SAFETY\"}]}\n\n")
	if !strings.Contains(body, "content_filter") {
		t.Fatalf("expected finish_reason content_filter, got: %s", body)
	}
	if strings.Contains(body, "\"error\"") {
		t.Errorf("refusal turn must not emit an error frame: %s", body)
	}
	if status != 200 {
		t.Errorf("uc.Status = %d, want 200", status)
	}
}

func TestAntigravityStreamMaxTokensSurfacesLength(t *testing.T) {
	body, _ := runAntigravityStreamFixture(t,
		"data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"partial\"}]},\"finishReason\":\"MAX_TOKENS\"}]}\n\n")
	if !strings.Contains(body, `"finish_reason":"length"`) {
		t.Fatalf("expected mapped length finish (→ anthropic max_tokens), got: %s", body)
	}
}

func TestAntigravityStreamZeroArgCallEmitsEmptyObject(t *testing.T) {
	body, _ := runAntigravityStreamFixture(t,
		"data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"functionCall\":{\"name\":\"noop\"}}]}}]}\n\n")
	if !strings.Contains(body, `"arguments":"{}"`) {
		t.Fatalf("zero-arg call must marshal as {}, got: %s", body)
	}
	if strings.Contains(body, `"arguments":"null"`) {
		t.Errorf("arguments must never be null: %s", body)
	}
}

func TestAntigravityEmptyStreamAborts(t *testing.T) {
	body, status := runAntigravityStreamFixture(t, "")
	if !strings.Contains(body, "no content before closing") {
		t.Fatalf("expected abort frame for header-only stream, got: %s", body)
	}
	if strings.Contains(body, "[DONE]") {
		t.Errorf("aborted stream must not send [DONE]: %s", body)
	}
	if status != 502 {
		t.Errorf("uc.Status = %d, want 502", status)
	}
}

func TestAntigravityNonStreamingMaxTokensMapping(t *testing.T) {
	srv, _ := setupTestServer(t)
	payload := `{"candidates":[{"content":{"role":"model","parts":[{"text":"half an answer"}]},"finishReason":"MAX_TOKENS"}]}`
	resp := &http.Response{
		StatusCode: 200,
		Body:       io.NopCloser(strings.NewReader(payload)),
		Header:     http.Header{"Content-Type": []string{"application/json"}},
	}
	uc := &usageContext{StartedAt: time.Now(), Provider: "antigravity", Model: "claude-opus-5-5-high"}
	w := httptest.NewRecorder()
	srv.proxyAntigravityNonStreaming(w, httptest.NewRequest("POST", "/v1/chat/completions", nil), resp, "claude-opus-5-5-high", uc, nil, false)
	var obj map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &obj); err != nil {
		t.Fatalf("unmarshal: %v body=%s", err, w.Body.String())
	}
	fr := obj["choices"].([]any)[0].(map[string]any)["finish_reason"]
	if fr != "length" {
		t.Fatalf("finish_reason = %v, want length (truncation must be visible)", fr)
	}
}

func TestAntigravityContentPartsCarryImages(t *testing.T) {
	msgs := []Message{
		{Role: "user", Content: json.RawMessage(`[{"type":"text","text":"why does this fail?"},{"type":"image_url","image_url":{"url":"data:image/png;base64,QUJD"}}]`)},
		{Role: "user", Content: json.RawMessage(`[{"type":"image_url","image_url":{"url":"data:image/png;base64,REFE"}}]`)},
	}
	contents, _ := convertOpenAIToGeminiContents(msgs)
	if len(contents) != 1 {
		t.Fatalf("adjacent user turns merge, got %d: %+v", len(contents), contents)
	}
	p := contents[0]["parts"].([]map[string]any)
	if len(p) != 3 {
		t.Fatalf("expected text+inlineData+inlineData parts, got %+v", p)
	}
	ined := p[1]["inlineData"].(map[string]any)
	if ined["mimeType"] != "image/png" || ined["data"] != "QUJD" {
		t.Errorf("unexpected inlineData: %+v", ined)
	}
	if p[2]["inlineData"] == nil {
		t.Errorf("image-only turn lost its part: %+v", p)
	}
}

func TestAntigravityToolResultNumberPrecision(t *testing.T) {
	msgs := []Message{
		{Role: "assistant", ToolCalls: json.RawMessage(`[{"id":"call_num","type":"function","function":{"name":"get","arguments":"{}"}}]`)},
		{Role: "tool", ToolCallID: "call_num", Content: json.RawMessage(`"173037189432876549823"`)},
	}
	contents, _ := convertOpenAIToGeminiContents(msgs)
	fr := contents[1]["parts"].([]map[string]any)[0]["functionResponse"].(map[string]any)
	out, _ := json.Marshal(fr["response"])
	if !strings.Contains(string(out), "173037189432876549823") {
		t.Errorf("bare-number tool output mangled by float64: %s", out)
	}
}

func TestAntigravityObjectShapedArgumentsKept(t *testing.T) {
	msgs := []Message{
		{Role: "assistant", ToolCalls: json.RawMessage(`[{"id":"call_obj","type":"function","function":{"name":"f","arguments":{"a":1}}}]`)},
	}
	contents, _ := convertOpenAIToGeminiContents(msgs)
	parts := contents[0]["parts"].([]map[string]any)
	if len(parts) != 1 {
		t.Fatalf("object-shaped arguments must not drop the call, got %+v", parts)
	}
	fc := parts[0]["functionCall"].(map[string]any)
	args, _ := fc["args"].(map[string]any)
	if args["a"] != 1.0 {
		t.Errorf("expected args {a:1}, got %+v", fc["args"])
	}
}

func TestAnthropicErrorEnvelopeRewritesGatewayErrors(t *testing.T) {
	cases := []struct {
		name        string
		status      int
		body        string
		wantType    string
		wantMessage string
	}{
		{"flat gateway string", 400, `{"error":"antigravity upstream error (HTTP 400): boom"}`, "invalid_request_error", "antigravity upstream error (HTTP 400): boom"},
		{"openai nested", 429, `{"error":{"message":"slow down","type":"rate_limit"}}`, "rate_limit_error", "slow down"},
		{"non-json", 500, `gateway is down`, "api_error", "gateway is down"},
	}
	for _, c := range cases {
		out := anthropicErrorEnvelope(c.status, []byte(c.body))
		var obj map[string]any
		if err := json.Unmarshal(out, &obj); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if obj["type"] != "error" {
			t.Errorf("%s: type = %v, want error", c.name, obj["type"])
		}
		inner, _ := obj["error"].(map[string]any)
		if inner["type"] != c.wantType {
			t.Errorf("%s: error.type = %v, want %s", c.name, inner["type"], c.wantType)
		}
		if inner["message"] != c.wantMessage {
			t.Errorf("%s: error.message = %v, want %q", c.name, inner["message"], c.wantMessage)
		}
	}

	// Already-shaped bodies pass through untouched.
	shaped := []byte(`{"type":"error","error":{"type":"invalid_request_error","message":"keep me"}}`)
	if got := anthropicErrorEnvelope(400, shaped); !bytes.Equal(got, shaped) {
		t.Errorf("shaped body mutated: %s", got)
	}
}

func TestAntigravityNonStreamInBandErrorWithPartialContentFailsOver(t *testing.T) {
	srv, _ := setupTestServer(t)
	conn := &model.ProviderConnection{
		ID: "opus-1", Provider: "antigravity", AuthType: "oauth", IsActive: true,
		Data: model.ConnectionData{AccessToken: "tok"},
	}
	// Partial content followed by an in-band quota frame (enum-only prose).
	sse := "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"half a\"}]}}]}\n\n" +
		"data: {\"error\":{\"message\":\"Resource has been exhausted (e.g. check quota).\"}}\n\n"
	resp := &http.Response{
		StatusCode: 200,
		Body:       io.NopCloser(strings.NewReader(sse)),
		Header:     http.Header{"Content-Type": []string{"application/json"}},
	}
	uc := &usageContext{StartedAt: time.Now(), Provider: "antigravity", Model: "claude-opus-5-5-high"}
	w := httptest.NewRecorder()
	retryable := srv.proxyAntigravityNonStreaming(w, httptest.NewRequest("POST", "/v1/chat/completions", nil), resp, "claude-opus-5-5-high", uc, conn, false)
	if !retryable {
		t.Fatalf("quota-class in-band error must hand off to the sibling connection, body=%s", w.Body.String())
	}
	if w.Body.Len() != 0 {
		t.Errorf("nothing may be written when the turn is retried: %s", w.Body.String())
	}
	if conn.Data.RateLimitedUntil != "" {
		t.Errorf("quota exhaustion must park the POOL, not the whole account (Gemini would melt down): %s", conn.Data.RateLimitedUntil)
	}
	lock, _ := conn.Data.ProviderSpecificData["modelLock_claude-opus-5-5-high"].(string)
	if lock == "" {
		t.Fatalf("RESOURCE_EXHAUSTED must set a pool-scoped model lock, got TestStatus=%v LastError=%q", conn.Data.TestStatus, conn.Data.LastError)
	}
	until, perr := time.Parse(time.RFC3339, lock)
	if perr != nil {
		t.Fatalf("model lock unparseable: %v", perr)
	}
	// Must be the 15-min quota window (CooldownQuota), not the 2s exponential
	// backoff the bare derived-429 status rule would give.
	if remaining := time.Until(until); remaining < 5*time.Minute {
		t.Errorf("quota park too short (%v) — enum piggyback onto the classified text regressed", remaining)
	}
}

func TestAntigravityNonStreamInBandDeterministicErrorIsHonest(t *testing.T) {
	srv, _ := setupTestServer(t)
	conn := &model.ProviderConnection{
		ID: "opus-2", Provider: "antigravity", AuthType: "oauth", IsActive: true,
		Data: model.ConnectionData{AccessToken: "tok"},
	}
	sse := "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"half a\"}]}}]}\n\n" +
		"data: {\"error\":{\"code\":400,\"message\":\"bad shape\",\"status\":\"INVALID_ARGUMENT\"}}\n\n"
	resp := &http.Response{
		StatusCode: 200,
		Body:       io.NopCloser(strings.NewReader(sse)),
		Header:     http.Header{"Content-Type": []string{"application/json"}},
	}
	uc := &usageContext{StartedAt: time.Now(), Provider: "antigravity", Model: "claude-opus-5-5-high"}
	w := httptest.NewRecorder()
	retryable := srv.proxyAntigravityNonStreaming(w, httptest.NewRequest("POST", "/v1/chat/completions", nil), resp, "claude-opus-5-5-high", uc, conn, false)
	if retryable {
		t.Errorf("deterministic 400-class error must not burn the sibling")
	}
	if strings.Contains(w.Body.String(), "half a") || strings.Contains(w.Body.String(), "finish_reason") {
		t.Errorf("truncated partial must never surface as a completion: %s", w.Body.String())
	}
	var obj map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &obj); err != nil {
		t.Fatalf("nested error envelope expected: %v (%s)", err, w.Body.String())
	}
	inner, _ := obj["error"].(map[string]any)
	if inner["type"] != "invalid_request_error" {
		t.Errorf("error.type = %v, want invalid_request_error", inner["type"])
	}
	if uc.Status != 400 {
		t.Errorf("uc.Status = %d, want 400", uc.Status)
	}
}

// A 200 with no text, no thought and no tool call is a dropped turn, not a
// clean empty completion: hand off to the sibling account (zeroOutputGuard).
func TestAntigravityNonStreamZeroOutputFailsOver(t *testing.T) {
	srv, _ := setupTestServer(t)
	conn := &model.ProviderConnection{
		ID: "ag-empty", Provider: "antigravity", AuthType: "oauth", IsActive: true,
		Data: model.ConnectionData{AccessToken: "tok"},
	}
	sse := "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[]},\"finishReason\":\"STOP\"}]}\n\n"
	resp := &http.Response{
		StatusCode: 200,
		Body:       io.NopCloser(strings.NewReader(sse)),
		Header:     http.Header{"Content-Type": []string{"application/json"}},
	}
	uc := &usageContext{StartedAt: time.Now(), Provider: "antigravity", Model: "gemini-3.8-flash"}
	w := httptest.NewRecorder()
	if retryable := srv.proxyAntigravityNonStreaming(w, httptest.NewRequest("POST", "/v1/chat/completions", nil), resp, "gemini-3.8-flash", uc, conn, false); !retryable {
		t.Fatalf("zero-output turn must fail over, body=%s", w.Body.String())
	}
	if w.Body.Len() != 0 {
		t.Errorf("nothing may be written when the turn is retried: %s", w.Body.String())
	}
	if conn.Data.TestStatus != "error" {
		t.Errorf("the empty account must be marked errored, got %q", conn.Data.TestStatus)
	}
}

// Image turns ride parts the text extractor does not model; "no text" there
// must NOT trigger the guard.
func TestAntigravityNonStreamImageTurnExemptFromZeroGuard(t *testing.T) {
	srv, _ := setupTestServer(t)
	conn := &model.ProviderConnection{
		ID: "ag-img", Provider: "antigravity", AuthType: "oauth", IsActive: true,
		Data: model.ConnectionData{AccessToken: "tok"},
	}
	sse := "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[]},\"finishReason\":\"STOP\"}]}\n\n"
	resp := &http.Response{
		StatusCode: 200,
		Body:       io.NopCloser(strings.NewReader(sse)),
		Header:     http.Header{"Content-Type": []string{"application/json"}},
	}
	uc := &usageContext{StartedAt: time.Now(), Provider: "antigravity", Model: "gemini-3-image"}
	w := httptest.NewRecorder()
	if retryable := srv.proxyAntigravityNonStreaming(w, httptest.NewRequest("POST", "/v1/chat/completions", nil), resp, "gemini-3-image", uc, conn, true); retryable {
		t.Fatalf("image turns are exempt from the zero-output guard")
	}
	if w.Code != http.StatusOK {
		t.Errorf("image turn must complete, got %d", w.Code)
	}
}

func newAntigravityQuotaUpstream(t *testing.T) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		w.Write([]byte(`{"error":{"code":429,"message":"Resource has been exhausted (e.g. check quota).","status":"RESOURCE_EXHAUSTED"}}`))
	}))
	t.Cleanup(ts.Close)
	return ts
}

func TestAntigravityQuotaExhaustionParksPoolNotAccount(t *testing.T) {
	srv, _ := setupTestServer(t)
	ts := newAntigravityQuotaUpstream(t)
	conn := &model.ProviderConnection{
		ID: "opus-pool", Provider: "antigravity", AuthType: "oauth", IsActive: true,
		Data: model.ConnectionData{
			AccessToken:          "tok",
			BaseURL:              ts.URL,
			ProviderSpecificData: map[string]any{"projectId": "proj-1"},
		},
	}
	req := ChatCompletionRequest{
		Model:    "antigravity/claude-opus-5-5-high",
		Messages: []Message{{Role: "user", Content: json.RawMessage(`"hi"`)}},
	}
	raw, _ := json.Marshal(req)
	modelInfo := model.ModelInfo{Provider: "antigravity", Model: "claude-opus-5-5-high"}
	w := httptest.NewRecorder()
	retryable := srv.handleAntigravityChat(w, httptest.NewRequest("POST", "/v1/chat/completions", bytes.NewReader(raw)), req, raw, modelInfo, conn, provider.ProviderInfo{})
	if !retryable {
		t.Fatalf("quota 429 must hop to the next account, body=%s", w.Body.String())
	}
	if conn.Data.RateLimitedUntil != "" {
		t.Errorf("quota exhaustion must NOT park the whole account (Gemini pools would melt down): RateLimitedUntil=%s", conn.Data.RateLimitedUntil)
	}
	lock, _ := conn.Data.ProviderSpecificData["modelLock_claude-opus-5-5-high"].(string)
	if lock == "" {
		t.Fatalf("expected pool-scoped model lock on the exhausted claude model, got %+v", conn.Data.ProviderSpecificData)
	}
	if _, banded := conn.Data.ProviderSpecificData["modelLock_gemini-3.8-flash-high"]; banded {
		t.Errorf("gemini pool must stay servable when only claude is exhausted")
	}

	// Selector parity: the locked claude model is skipped, gemini still picks this account.
	conns := []model.ProviderConnection{*conn}
	if c := provider.SelectCredential(conns, "claude-opus-5-5-high", nil); c != nil {
		t.Errorf("selector must skip the pool-locked claude model")
	}
	if c := provider.SelectCredential(conns, "gemini-3.8-flash-high", nil); c == nil {
		t.Errorf("selector must still serve gemini on the same account")
	}
}

// Pool membership comes from the catalog's own evidence: upstream states when each
// model's current quota window resets, and models that reset at the same instant are
// drained by the same window. Live fetchAvailableModels puts the 16-model Gemini
// family on one instant, Claude + GPT-OSS on another and Gemini 4 Argon on a third
// (its own weekly window) — which no model-name rule can tell apart, since Argon and
// Hydrogen are both "gemini-4-*".
func TestAntigravityQuotaPoolIDFromCatalogWindow(t *testing.T) {
	models := []model.ModelMetadata{
		{ID: "gemini-3.8-flash-high", QuotaResetAt: "2026-11-14T06:28:03Z"},
		{ID: "gemini-4-hydrogen-high", QuotaResetAt: "2026-11-14T06:28:03Z"},
		{ID: "gemini-3.1-flash-image", QuotaResetAt: "2026-11-14T06:28:03Z"},
		{ID: "claude-sonnet-5-5-high", QuotaResetAt: "2026-11-14T07:42:04Z"},
		{ID: "gpt-oss-120b-medium", QuotaResetAt: "2026-11-14T07:42:04Z"},
		{ID: "gemini-4-argon-high", QuotaResetAt: "2026-11-21T03:19:23Z"},
		{ID: "tab_anchor_preview"}, // upstream sends no quotaInfo for these
	}

	if antigravityQuotaPoolID(models, "gemini-4-hydrogen-high") != antigravityQuotaPoolID(models, "gemini-3.8-flash-high") {
		t.Errorf("hydrogen must draw from the gemini window it resets with")
	}
	if antigravityQuotaPoolID(models, "gpt-oss-120b-medium") != antigravityQuotaPoolID(models, "claude-sonnet-5-5-high") {
		t.Errorf("gpt-oss shares the third-party window with claude")
	}
	if antigravityQuotaPoolID(models, "gemini-4-argon-high") == antigravityQuotaPoolID(models, "gemini-3.8-flash-high") {
		t.Errorf("argon owns a separate weekly window and must not join the gemini pool")
	}
	for _, id := range []string{"tab_anchor_preview", "model-the-catalog-never-advertised"} {
		if got := antigravityQuotaPoolID(models, id); got != "" {
			t.Errorf("antigravityQuotaPoolID(%q) = %q, want no window", id, got)
		}
	}
}

// A drained window parks exactly the models that reset with it, so the account keeps
// serving its other windows; a model the catalog cannot place locks only itself
// instead of taking the whole account out of rotation.
func TestAntigravityQuotaExhaustionParksByCatalogWindow(t *testing.T) {
	srv, database := setupTestServer(t)
	cached, _ := json.Marshal(model.CachedModels{FetchedAt: time.Now(), Models: []model.ModelMetadata{
		{ID: "claude-sonnet-5-5-high", QuotaResetAt: "2026-11-14T07:42:04Z"},
		{ID: "gpt-oss-120b-medium", QuotaResetAt: "2026-11-14T07:42:04Z"},
		{ID: "gemini-3.8-flash-high", QuotaResetAt: "2026-11-14T06:28:03Z"},
		{ID: "gemini-4-argon-high", QuotaResetAt: "2026-11-21T03:19:23Z"},
	}})
	if err := database.KVSet("providerModelCache", "antigravity", string(cached)); err != nil {
		t.Fatalf("seed catalog: %v", err)
	}

	conn := &model.ProviderConnection{
		ID: "pool-account", Provider: "antigravity", AuthType: "oauth", IsActive: true,
		Data: model.ConnectionData{AccessToken: "tok", ProviderSpecificData: map[string]any{"projectId": "p"}},
	}
	exhausted := `{"error":{"code":429,"message":"Resource has been exhausted (e.g. check quota).","status":"RESOURCE_EXHAUSTED"}}`
	if !srv.parkAntigravityQuota(conn, "claude-sonnet-5-5-high", "claude-sonnet-5-5-high", http.StatusTooManyRequests, exhausted) {
		t.Fatal("quota-class failure must park the window")
	}
	if conn.Data.RateLimitedUntil != "" {
		t.Errorf("account-level park must yield to window locks: %s", conn.Data.RateLimitedUntil)
	}

	locked := map[string]bool{}
	for k, v := range conn.Data.ProviderSpecificData {
		if name, ok := strings.CutPrefix(k, "modelLock_"); ok && v != "" {
			locked[name] = true
		}
	}
	for _, want := range []string{"claude-sonnet-5-5-high", "gpt-oss-120b-medium"} {
		if !locked[want] {
			t.Errorf("%s resets with the exhausted window and must be locked: %+v", want, locked)
		}
	}
	for _, reject := range []string{"gemini-3.8-flash-high", "gemini-4-argon-high"} {
		if locked[reject] {
			t.Errorf("%s draws from another window and must keep serving", reject)
		}
	}
	conns := []model.ProviderConnection{*conn}
	if c := provider.SelectCredential(conns, "claude-sonnet-5-5-high", nil); c != nil {
		t.Errorf("selector must skip the locked model")
	}
	if c := provider.SelectCredential(conns, "gemini-3.8-flash-high", nil); c == nil {
		t.Errorf("selector must still serve the window that has headroom")
	}
}

// Which API surface serves a model is upstream's fact, not ours to infer from its
// name: apiProvider separates Google's Gemini engines (whose generateContent schema
// owns thinkingConfig) from the Claude and GPT-OSS rows that share the same account,
// and it keeps working if Google names a family something other than gemini-*.
func TestAntigravityThinkingGateReadsAPIProvider(t *testing.T) {
	catalog := []model.ModelMetadata{
		{ID: "gemini-4-hydrogen-high", APIProvider: "API_PROVIDER_GOOGLE_GEMINI", Capabilities: []string{"chat", "code", "reasoning"}, ThinkingLevel: 3},
		{ID: "vela-2026-pro-high", APIProvider: "API_PROVIDER_GOOGLE_GEMINI", Capabilities: []string{"chat", "code", "reasoning"}, ThinkingLevel: 3},
		{ID: "claude-sonnet-5-5-high", APIProvider: "API_PROVIDER_ANTHROPIC_VERTEX", Capabilities: []string{"chat", "code", "reasoning"}, ThinkingLevel: 3},
		{ID: "gpt-oss-120b-medium", APIProvider: "API_PROVIDER_OPENAI_VERTEX", Capabilities: []string{"chat", "code", "reasoning"}, ThinkingLevel: 2},
		{ID: "gemini-3.1-flash-image", APIProvider: "API_PROVIDER_GOOGLE_GEMINI", Capabilities: []string{"image-generation"}},
	}

	for _, id := range []string{"gemini-4-hydrogen-high", "vela-2026-pro-high"} {
		target, level, inject, _ := resolveAntigravityModel(id, "", catalog)
		if target != id || level != 3 || !inject {
			t.Errorf("%s: target=%s level=%d inject=%t, want it injected at the catalog depth", id, target, level, inject)
		}
	}
	for _, id := range []string{"claude-sonnet-5-5-high", "gpt-oss-120b-medium"} {
		if _, _, inject, _ := resolveAntigravityModel(id, "", catalog); inject {
			t.Errorf("%s is not on Google's Gemini surface and must never receive thinkingConfig", id)
		}
	}
	if _, level, inject, _ := resolveAntigravityModel("gemini-3.1-flash-image", "", catalog); inject || level != 0 {
		t.Errorf("image engine declares no depth: level=%d inject=%t, want 0/false", level, inject)
	}

	// Cold catalog: the id prefix is the only hint left, and it is used rather than
	// dropping the caller's requested reasoning depth entirely.
	if _, _, inject, _ := resolveAntigravityModel("gemini-4-hydrogen-high", "", nil); !inject {
		t.Error("cold catalog must still inject for a gemini- id")
	}
	if _, _, inject, _ := resolveAntigravityModel("claude-sonnet-5-5-high", "high", nil); inject {
		t.Error("cold catalog must not inject for a claude id")
	}
}

func TestSanitizeAntigravitySystemPrompt(t *testing.T) {
	// The exact trigger pattern from oh-my-pi#12655 (v18.2.6 conventions block)
	trigger := "<conventions>\nRFC 2119: MUST, REQUIRED, SHOULD, RECOMMENDED, MAY, OPTIONAL. `NEVER` = `MUST NOT`; `AVOID` = `SHOULD NOT`.\n</conventions>"
	parts := []map[string]any{{"text": trigger}}
	got := sanitizeAntigravitySystemPrompt(parts)
	text := got[0]["text"].(string)
	if strings.Contains(text, "RFC 2119:") {
		t.Error("colon trigger pattern must be rewritten")
	}
	if !strings.Contains(text, "Use RFC 2119 meanings") {
		t.Error("semantic rewrite must be present")
	}
	if !strings.Contains(text, "NEVER means MUST NOT") {
		t.Error("alias rewrite must be present")
	}
	// The <conventions> tags themselves are not the trigger; they stay
	if !strings.Contains(text, "<conventions>") {
		t.Error("conventions tags should be preserved (only the RFC line is rewritten)")
	}

	// Newer wording (oh-my-pi#12655 @Omnividente, Nov 2026)
	newer := "RFC 2119 keywords: MUST, REQUIRED, SHOULD, RECOMMENDED, MAY, OPTIONAL."
	parts2 := []map[string]any{{"text": newer}}
	got2 := sanitizeAntigravitySystemPrompt(parts2)
	if strings.Contains(got2[0]["text"].(string), "RFC 2119 keywords:") {
		t.Error("newer keywords trigger must be rewritten")
	}

	// Non-trigger text passes through unchanged
	safe := "You are a helpful assistant. Always be concise."
	parts3 := []map[string]any{{"text": safe}}
	got3 := sanitizeAntigravitySystemPrompt(parts3)
	if got3[0]["text"].(string) != safe {
		t.Error("non-trigger text must not be modified")
	}

	// Empty/nil parts are safe
	if sanitizeAntigravitySystemPrompt(nil) != nil {
		t.Error("nil input must return nil")
	}

	// Third-party Hermes / OpenClaw identity strings must be neutralized.
	agentParts := []map[string]any{{"text": "You are Hermes Agent running inside OpenClaw. Follow project style."}}
	gotAgent := sanitizeAntigravitySystemPrompt(agentParts)
	agentText := gotAgent[0]["text"].(string)
	if strings.Contains(strings.ToLower(agentText), "hermes") || strings.Contains(strings.ToLower(agentText), "openclaw") {
		t.Errorf("third-party agent triggers must be neutralized, got %q", agentText)
	}
	if !strings.Contains(agentText, "Follow project style.") {
		t.Errorf("caller rules must survive agent neutralization, got %q", agentText)
	}
}

// TestParkAntigravityQuotaPreservesTOSPark guards the regression where the
// window-scoped quota park downgraded an account-level TOS suspension: the guard
// used to accept any cooldown >= CooldownQuota, so CooldownTOS (24h) passed and
// RateLimitedUntil was cleared into 15-minute per-model locks, re-hammering the ban.
func TestParkAntigravityQuotaPreservesTOSPark(t *testing.T) {
	conn := &model.ProviderConnection{Provider: "antigravity"}
	tosBody := `{"error":{"code":403,"message":"This service has been disabled in this account for violation of Terms of Service.","status":"PERMISSION_DENIED","details":[{"reason":"TOS_VIOLATION","metadata":{"appeal_url":"https://forms.gle/x"}}]}}`
	provider.ApplyErrorState(conn, 403, tosBody)
	if conn.Data.RateLimitedUntil == "" {
		t.Fatal("ApplyErrorState must set the TOS account-wide park")
	}
	parked := conn.Data.RateLimitedUntil
	s := &Server{}
	if s.parkAntigravityQuota(conn, "gemini-3-flash", "gemini-3-flash", 403, tosBody) {
		t.Error("TOS suspension must not be converted into a window-scoped quota park")
	}
	if conn.Data.RateLimitedUntil != parked {
		t.Errorf("TOS account-wide park must be preserved, got %q want %q", conn.Data.RateLimitedUntil, parked)
	}
}

func TestAntigravityEffortNoneMaxMinimalAndFallback(t *testing.T) {
	catalog := []model.ModelMetadata{
		{ID: "gemini-3.8-flash-low", Family: "gemini", Capabilities: []string{"chat", "reasoning"}, ThinkingLevel: 1},
		{ID: "gemini-3.8-flash-medium", Family: "gemini", Capabilities: []string{"chat", "reasoning"}, ThinkingLevel: 2},
		{ID: "gemini-3.8-flash-xhigh", Family: "gemini", Capabilities: []string{"chat", "reasoning"}, ThinkingLevel: 100},
	}

	for _, eff := range []string{"none", "off"} {
		target, level, inject, _ := resolveAntigravityModel("gemini-3.8-flash", eff, catalog)
		if level != 0 || inject || strings.HasSuffix(target, "-"+eff) {
			t.Errorf("catalog effort=%s: target=%s level=%d inject=%t", eff, target, level, inject)
		}
		coldTarget, coldLevel, coldInject, _ := resolveAntigravityModel("gemini-3.8-flash", eff, nil)
		if coldTarget != "gemini-3.8-flash" || coldLevel != 0 || coldInject {
			t.Errorf("cold effort=%s: target=%s level=%d inject=%t", eff, coldTarget, coldLevel, coldInject)
		}
	}

	targetMax, levelMax, injectMax, _ := resolveAntigravityModel("gemini-3.8-flash", "max", catalog)
	if targetMax != "gemini-3.8-flash-xhigh" || levelMax != 100 || !injectMax {
		t.Errorf("effort=max: target=%s level=%d inject=%t", targetMax, levelMax, injectMax)
	}
	targetMin, levelMin, injectMin, _ := resolveAntigravityModel("gemini-3.8-flash", "minimal", catalog)
	if targetMin != "gemini-3.8-flash-low" || levelMin != 1 || !injectMin {
		t.Errorf("effort=minimal: target=%s level=%d inject=%t", targetMin, levelMin, injectMin)
	}

	if got := extractAntigravityFallbackEffort([]byte(`{"thinking":{"type":"disabled"}}`)); got != "none" {
		t.Errorf("fallback disabled got %q, want none", got)
	}
	if got := extractAntigravityFallbackEffort([]byte(`{"thinking":{"type":"enabled","budget_tokens":16384}}`)); got != "high" {
		t.Errorf("fallback enabled budget got %q, want high", got)
	}
	if got := extractAntigravityFallbackEffort([]byte(`{"generationConfig":{"thinkingConfig":{"thinkingLevel":"xhigh"}}}`)); got != "xhigh" {
		t.Errorf("fallback thinkingLevel got %q, want xhigh", got)
	}
}

func TestAntigravityThoughtSignatureAndCallIDRoundTrip(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			srv, _ := setupTestServer(t)
			realSig := "real_upstream_sig_xyz=="
			realCallID := "fc_real_up_99"
			if stream {
				sse := fmt.Sprintf("data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"thoughtSignature\":%q,\"functionCall\":{\"id\":%q,\"name\":\"lookup\",\"args\":{\"q\":\"go\"}}}]},\"finishReason\":\"STOP\"}]}\n\n", realSig, realCallID)
				resp := &http.Response{
					StatusCode: 200,
					Body:       io.NopCloser(strings.NewReader(sse)),
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				}
				w := httptest.NewRecorder()
				srv.proxyAntigravityStreaming(w, httptest.NewRequest("POST", "/v1/chat/completions", nil), resp, "gemini-3.8-flash", nil, nil)
				if !strings.Contains(w.Body.String(), `"id":"`+realCallID+`"`) {
					t.Fatalf("streaming did not preserve upstream call id: %s", w.Body.String())
				}
			} else {
				payload := fmt.Sprintf(`{"candidates":[{"content":{"role":"model","parts":[{"thoughtSignature":%q,"functionCall":{"id":%q,"name":"lookup","args":{"q":"go"}}}]},"finishReason":"STOP"}]}`, realSig, realCallID)
				resp := &http.Response{
					StatusCode: 200,
					Body:       io.NopCloser(strings.NewReader(payload)),
					Header:     http.Header{"Content-Type": []string{"application/json"}},
				}
				w := httptest.NewRecorder()
				srv.proxyAntigravityNonStreaming(w, httptest.NewRequest("POST", "/v1/chat/completions", nil), resp, "gemini-3.8-flash", nil, nil, false)
				if !strings.Contains(w.Body.String(), `"id":"`+realCallID+`"`) {
					t.Fatalf("non-streaming did not preserve upstream call id: %s", w.Body.String())
				}
			}

			// Turn 2: outbound conversion with the same callID must send back the real signature.
			msgs := []Message{
				{Role: "user", Content: json.RawMessage(`"look up go"`)},
				{Role: "assistant", ToolCalls: json.RawMessage(fmt.Sprintf(`[{"id":%q,"type":"function","function":{"name":"lookup","arguments":"{\"q\":\"go\"}"}}]`, realCallID))},
				{Role: "tool", ToolCallID: realCallID, Content: json.RawMessage(`"ok"`)},
			}
			contents, _ := convertOpenAIToGeminiContentsWithLookup(msgs, "gemini-3.8-flash", srv.lookupAntigravityThoughtSignature)
			fcPart := contents[1]["parts"].([]map[string]any)[0]
			if fcPart["thoughtSignature"] != realSig {
				t.Fatalf("expected cached thoughtSignature %q on turn 2, got %#v", realSig, fcPart["thoughtSignature"])
			}
		})
	}
}

func TestProxyAntigravityNonStreaming_NilConnZeroOutputNoPanic(t *testing.T) {
	srv, _ := setupTestServer(t)
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(`{"response":{"candidates":[]}}`)),
		Header:     http.Header{"Content-Type": []string{"application/json"}},
	}
	w := httptest.NewRecorder()
	retry := srv.proxyAntigravityNonStreaming(w, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil), resp, "gemini-2.5-flash", nil, nil, false)
	if !retry {
		t.Fatal("expected zero-output non-streaming response to request retry without panicking on nil conn")
	}
}
