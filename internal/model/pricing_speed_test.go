package model

import (
	"math"
	"testing"
)

func TestEstimateCostSpeedAndServiceTierMultipliers(t *testing.T) {
	card := ModelPrice{
		Provider: "anthropic",
		Model:    "claude-opus-5-6",
		Input:    4.0,
		Output:   20.0,
	}
	base := EstimateCost(card, CostInput{PromptTokens: 1_000_000, CompletionTokens: 1_000_000})
	if !base.Known || math.Abs(base.Cost-24.0) > 1e-9 {
		t.Fatalf("base cost = %+v, want 24.0", base)
	}

	fast := EstimateCost(card, CostInput{PromptTokens: 1_000_000, CompletionTokens: 1_000_000, Speed: "fast"})
	if math.Abs(fast.Cost-48.0) > 1e-9 || fast.Source != "models.dev:fast" {
		t.Fatalf("fast cost = %+v, want 48.0 with :fast source", fast)
	}

	flex := EstimateCost(card, CostInput{PromptTokens: 1_000_000, CompletionTokens: 1_000_000, ServiceTier: "flex"})
	if math.Abs(flex.Cost-12.0) > 1e-9 || flex.Source != "models.dev:flex" {
		t.Fatalf("flex cost = %+v, want 12.0 with :flex source", flex)
	}

	priority := EstimateCost(card, CostInput{PromptTokens: 1_000_000, CompletionTokens: 1_000_000, ServiceTier: "priority"})
	if math.Abs(priority.Cost-48.0) > 1e-9 || priority.Source != "models.dev:priority" {
		t.Fatalf("priority cost = %+v, want 48.0 with :priority source", priority)
	}
}
