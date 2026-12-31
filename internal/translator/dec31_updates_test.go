package translator

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestBuildGeminiThinkingConfig_HeliumVsGemini4Minimal(t *testing.T) {
	helium := BuildGeminiThinkingConfig("gemini-helium", "minimal")
	if helium == nil || helium["thinkingLevel"] != "MINIMAL" {
		t.Fatalf("gemini-helium minimal: got %+v, want thinkingLevel=MINIMAL", helium)
	}
	for _, m := range []string{"gemini-4-neon", "gemini-4-hydrogen", "google/gemini-4-neon"} {
		got := BuildGeminiThinkingConfig(m, "minimal")
		if got == nil || got["thinkingLevel"] != "LOW" {
			t.Fatalf("%s minimal must downgrade to LOW (rejects MINIMAL with 400), got %+v", m, got)
		}
	}
}

func TestSanitizeClaude56RequestAndNullableSchema(t *testing.T) {
	body := map[string]any{
		"model":    "claude-sonnet-5-6",
		"thinking": map[string]any{"type": "between_tools", "budget_tokens": 8192},
		"tools": []any{
			map[string]any{
				"name": "lookup",
				"input_schema": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"tag": map[string]any{
							"type":     "string",
							"nullable": true,
						},
					},
				},
			},
		},
		"output_config": map[string]any{
			"format": map[string]any{
				"type": "json_schema",
				"schema": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"note": map[string]any{"type": "string", "nullable": true},
					},
				},
			},
		},
	}

	SanitizeClaude56Request(body, "claude-sonnet-5-6")

	th := body["thinking"].(map[string]any)
	if th["type"] != "adaptive" {
		t.Fatalf("thinking.type=%v, want adaptive", th["type"])
	}
	if _, hasBudget := th["budget_tokens"]; hasBudget {
		t.Fatalf("expected budget_tokens stripped when converting between_tools -> adaptive, got %+v", th)
	}
	prop := body["tools"].([]any)[0].(map[string]any)["input_schema"].(map[string]any)["properties"].(map[string]any)["tag"].(map[string]any)
	if _, hasNullable := prop["nullable"]; hasNullable {
		t.Fatalf("expected nullable key stripped, got %+v", prop)
	}
	types, ok := prop["type"].([]any)
	if !ok || len(types) != 2 || types[0] != "string" || types[1] != "null" {
		t.Fatalf("expected type=[string null], got %#v", prop["type"])
	}
	outProp := body["output_config"].(map[string]any)["format"].(map[string]any)["schema"].(map[string]any)["properties"].(map[string]any)["note"].(map[string]any)
	if _, hasNullable := outProp["nullable"]; hasNullable {
		t.Fatalf("expected output_config schema nullable stripped, got %+v", outProp)
	}
	outTypes, ok := outProp["type"].([]any)
	if !ok || len(outTypes) != 2 || outTypes[0] != "string" || outTypes[1] != "null" {
		t.Fatalf("expected output_config schema type=[string null], got %#v", outProp["type"])
	}
}

func TestClaudeStopReasonSchemaEnforcementFailed(t *testing.T) {
	if got := claudeStopToOpenAI("schema_enforcement_failed"); got != "content_filter" {
		t.Fatalf("claudeStopToOpenAI(schema_enforcement_failed)=%q, want content_filter", got)
	}
}

func TestMarshalJSONNoEscapePreservesXMLTags(t *testing.T) {
	raw, err := MarshalJSONNoEscape(map[string]any{
		"content": "<system>a & b</system>",
	})
	if err != nil {
		t.Fatalf("MarshalJSONNoEscape failed: %v", err)
	}
	s := string(raw)
	if strings.Contains(s, `\u003c`) || strings.Contains(s, `\u0026`) {
		t.Fatalf("expected unescaped XML/HTML characters, got: %s", s)
	}
	if !strings.Contains(s, "<system>a & b</system>") {
		t.Fatalf("expected literal tag content, got: %s", s)
	}
}

func TestGeminiToOpenAIRequest_SnakeCaseSDK(t *testing.T) {
	payload := map[string]any{
		"system_instruction": map[string]any{
			"parts": []any{map[string]any{"text": "Be concise"}},
		},
		"contents": []any{
			map[string]any{
				"role": "user",
				"parts": []any{
					map[string]any{"text": "check order"},
					map[string]any{
						"inline_data": map[string]any{
							"mime_type": "image/png",
							"data":      "AAAA",
						},
					},
				},
			},
		},
		"generation_config": map[string]any{
			"top_p":             0.9,
			"max_output_tokens": 2048,
			"thinking_config": map[string]any{
				"thinking_level": "HIGH",
			},
		},
		"tools": []any{
			map[string]any{
				"function_declarations": []any{
					map[string]any{
						"name":        "get_order",
						"description": "Fetch order",
						"parameters":  map[string]any{"type": "object"},
					},
				},
			},
		},
		"tool_config": map[string]any{
			"function_calling_config": map[string]any{
				"mode":                   "ANY",
				"allowed_function_names": []any{"get_order"},
			},
		},
	}

	out, err := GeminiToOpenAIRequest(payload, "gpt-5.4")
	if err != nil {
		t.Fatalf("GeminiToOpenAIRequest failed: %v", err)
	}
	if out["top_p"] != 0.9 || out["max_tokens"] != 2048 || out["reasoning_effort"] != "high" {
		t.Fatalf("generation_config snake_case not mapped: %+v", out)
	}
	tools, ok := out["tools"].([]any)
	if !ok || len(tools) != 1 {
		t.Fatalf("expected 1 tool from function_declarations, got %#v", out["tools"])
	}
	tc, ok := out["tool_choice"].(map[string]any)
	if !ok || tc["function"].(map[string]any)["name"] != "get_order" {
		t.Fatalf("tool_config snake_case not mapped: %#v", out["tool_choice"])
	}
}

func TestOpenAIToClaudeResponse_Preserves64BitIntInToolArgs(t *testing.T) {
	openAI := []byte(`{"id":"c1","object":"chat.completion","model":"claude-sonnet-5-6","choices":[{"index":0,"message":{"role":"assistant","content":"","tool_calls":[{"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{\"snowflake_id\":9007199254740993123}"}}]},"finish_reason":"tool_calls"}]}`)
	out, err := OpenAIToClaudeResponse(openAI, "claude-sonnet-5-6")
	if err != nil {
		t.Fatalf("OpenAIToClaudeResponse failed: %v", err)
	}
	if !strings.Contains(string(out), "9007199254740993123") {
		t.Fatalf("64-bit integer precision lost in Claude tool_use input: %s", string(out))
	}
	// Verify valid JSON.
	var check map[string]any
	if err := json.Unmarshal(out, &check); err != nil {
		t.Fatalf("output invalid JSON: %v", err)
	}
}
