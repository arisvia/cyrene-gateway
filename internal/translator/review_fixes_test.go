package translator

import "testing"

func TestClaudeToOpenAINullParamsAndEffortFallback(t *testing.T) {
	req := map[string]any{
		"model":          "claude-opus-5-6",
		"temperature":    nil,
		"top_p":          nil,
		"max_tokens":     nil,
		"stop_sequences": nil,
		"output_config": map[string]any{
			"format": map[string]any{"type": "json_schema"},
		},
		"effort": "xhigh",
		"messages": []any{
			map[string]any{"role": "user", "content": "hi"},
		},
	}
	out, err := ClaudeToOpenAIRequest(req)
	if err != nil {
		t.Fatalf("ClaudeToOpenAIRequest error: %v", err)
	}
	for _, k := range []string{"temperature", "top_p", "max_tokens", "stop"} {
		if _, exists := out[k]; exists {
			t.Fatalf("explicit null %q must not be forwarded, got %+v", k, out[k])
		}
	}
	if out["reasoning_effort"] != "xhigh" {
		t.Fatalf("expected fallback reasoning_effort=xhigh when output_config omits effort, got %v", out["reasoning_effort"])
	}
}

func TestResponsesToOpenAIServiceTierAndNullParams(t *testing.T) {
	req := map[string]any{
		"model":        "gpt-6-astra",
		"temperature":  nil,
		"top_p":        nil,
		"service_tier": "fast",
		"input":        "hello",
	}
	out, err := ResponsesToOpenAIRequest(req)
	if err != nil {
		t.Fatalf("ResponsesToOpenAIRequest error: %v", err)
	}
	if _, exists := out["temperature"]; exists {
		t.Fatalf("explicit null temperature must not be forwarded")
	}
	if _, exists := out["top_p"]; exists {
		t.Fatalf("explicit null top_p must not be forwarded")
	}
	if out["service_tier"] != "fast" {
		t.Fatalf("expected service_tier=fast to be preserved, got %v", out["service_tier"])
	}
}

func TestBuildGeminiThinkingConfig_Gemini4UsesThinkingLevel(t *testing.T) {
	for _, m := range []string{"gemini-4-hydrogen", "gemini-4-carbon", "gemini-helium"} {
		tc := BuildGeminiThinkingConfig(m, "xhigh")
		if tc == nil || tc["thinkingLevel"] != "XHIGH" {
			t.Fatalf("model %s xhigh: got %+v, want thinkingLevel=XHIGH", m, tc)
		}
		if _, hasBudget := tc["thinkingBudget"]; hasBudget {
			t.Fatalf("model %s must not emit thinkingBudget alongside thinkingLevel: %+v", m, tc)
		}
		if off := BuildGeminiThinkingConfig(m, "none"); off != nil {
			t.Fatalf("model %s none: expected nil thinkingConfig (Gemini 4 rejects thinkingBudget:0), got %+v", m, off)
		}
	}

	// Legacy Gemini 2.5 keeps thinkingBudget
	tc25 := BuildGeminiThinkingConfig("gemini-2.5-pro", "high")
	if tc25 == nil || tc25["thinkingBudget"] != 16384 {
		t.Fatalf("gemini-2.5-pro high: got %+v, want thinkingBudget=16384", tc25)
	}

	// End-to-end OpenAI -> Gemini translation for Gemini 4
	out, err := openAIToGemini("gemini-4-hydrogen", map[string]any{
		"reasoning_effort": "high",
		"messages":         []any{map[string]any{"role": "user", "content": "hi"}},
	}, false)
	if err != nil {
		t.Fatalf("openAIToGemini error: %v", err)
	}
	gc, _ := out["generationConfig"].(map[string]any)
	tc, _ := gc["thinkingConfig"].(map[string]any)
	if tc["thinkingLevel"] != "HIGH" || tc["thinkingBudget"] != nil {
		t.Fatalf("openAIToGemini gemini-4-hydrogen thinkingConfig = %+v, want thinkingLevel=HIGH only", tc)
	}
}
