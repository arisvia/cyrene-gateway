package provider

import (
	"strings"

	"github.com/arisvia/cyrene-gateway/internal/model"
)

// deploymentCaps lists endpoints refusing max_tokens above a fixed size. The number is a
// cold-cache fallback only: modelsDevOutputLimit tightens the cap when the model
// advertises less.
var deploymentCaps = []struct {
	provider    string
	modelMatch  string // substring on the model id; "" = any model on that provider
	fallbackCap int
}{
	// NVIDIA NIM's fixed deployment ceiling is not always stated on the hosted model
	// card.
	{provider: "nvidia", fallbackCap: 4096},
	// VolcEngine Ark serves the Kimi family with its own output ceiling.
	{provider: "volcengine-ark", modelMatch: "kimi", fallbackCap: 32768},
}

// ClampMaxTokens caps requested output length in place; true when a value was lowered.
func ClampMaxTokens(providerID string, modelName string, body map[string]any) bool {
	limit, ok := clampOutputCap(providerID, modelName)
	if !ok {
		return false
	}

	clamped := false
	for _, key := range []string{"max_tokens", "max_completion_tokens", "max_output_tokens"} {
		v, exists := body[key]
		if !exists {
			continue
		}
		switch n := v.(type) {
		case float64:
			if int(n) > limit {
				body[key] = float64(limit)
				clamped = true
			}
		case int:
			if n > limit {
				body[key] = limit
				clamped = true
			}
		}
	}
	return clamped
}

// clampOutputCap resolves the endpoint's known refusal point, tightened by a smaller
// advertised limit. Providers with no documented refusal are left alone — never silently
// shorten an answer the endpoint would have produced.
func clampOutputCap(providerID, modelName string) (int, bool) {
	lowerModel := strings.ToLower(modelName)
	for _, rule := range deploymentCaps {
		if rule.provider != "" && rule.provider != providerID {
			continue
		}
		if rule.modelMatch != "" && !strings.Contains(lowerModel, rule.modelMatch) {
			continue
		}
		limit := rule.fallbackCap
		// The advertised limit only lowers the cap, never raises it: a catalogue entry
		// says nothing about what this deployment accepts, and the larger number is the
		// refusal we prevent.
		if advertised := model.ModelsDevOutputLimit(providerID, modelName); advertised > 0 && advertised < limit {
			limit = advertised
		}
		if limit > 0 {
			return limit, true
		}
		return 0, false
	}
	return 0, false
}
