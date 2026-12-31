package model

import (
	"math"
	"testing"
)

func TestCalculateCost_Gemini4CacheWriteDefault125x(t *testing.T) {
	p := ModelPrice{
		Provider:  "google",
		Model:     "gemini-4-hydrogen",
		Input:     2.0,
		Output:    12.0,
		CacheRead: 0.1,
		// CacheWrite intentionally 0 (not yet populated in models.dev)
	}
	res := EstimateCost(p, CostInput{
		PromptTokens:     200_000,
		CachedTokens:     50_000,
		CacheWriteTokens: 100_000,
		CompletionTokens: 10_000,
	})
	if !res.Known {
		t.Fatal("expected Known=true")
	}
	// plain=50k * $2 + cached=50k * $0.1 + written=100k * ($2*1.25=$2.5) + out=10k * $12
	want := (50_000*2.0 + 50_000*0.1 + 100_000*2.5 + 10_000*12.0) / 1e6
	if math.Abs(res.Cost-want) > 1e-9 {
		t.Fatalf("Cost=%.9f, want %.9f", res.Cost, want)
	}
}
