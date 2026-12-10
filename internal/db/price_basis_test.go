package db

import "testing"

// TestPriceBasisFromMeta pins the three-way split a cost row can carry. Getting
// this wrong is silent: a subscription channel's list-price equivalent would be
// counted as money spent, or an unmeasured row would be counted as free.
func TestPriceBasisFromMeta(t *testing.T) {
	cases := []struct {
		name             string
		meta             string
		cost             float64
		wantSubscription float64
		wantUnpriced     bool
	}{
		{"metered row keeps its cost as spend", `{"price_basis":"metered"}`, 1.5, 0, false},
		{"subscription row is split out", `{"price_basis":"subscription_equivalent"}`, 2.25, 2.25, false},
		{"unknown basis is unpriced", `{"price_basis":"unknown"}`, 0, 0, true},
		{"absent basis is unpriced", `{"cached_tokens":10}`, 0, 0, true},
		{"empty meta is unpriced", ``, 0, 0, true},
		{"malformed meta is unpriced", `{not json`, 1.0, 0, true},
		{"zero-cost metered row is still priced", `{"price_basis":"metered"}`, 0, 0, false},
		{"unrecognised basis is unpriced", `{"price_basis":"whatever"}`, 1.0, 0, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sub, unpriced := priceBasisFromMeta(c.meta, c.cost)
			if sub != c.wantSubscription {
				t.Errorf("subscriptionCost = %v, want %v", sub, c.wantSubscription)
			}
			if unpriced != c.wantUnpriced {
				t.Errorf("unpriced = %v, want %v", unpriced, c.wantUnpriced)
			}
		})
	}
}

// TestAddUsageToDay_SplitsCostByBasis pins that the daily roll-up keeps metered
// spend and subscription equivalents apart. A total that mixes both is neither a
// spend figure nor a comparison figure.
func TestAddUsageToDay_SplitsCostByBasis(t *testing.T) {
	var day DayData

	addUsageToDay(&day, UsageEntry{
		Provider: "openai", Model: "gpt-5.5", Cost: 1.0, Status: "ok",
		Meta: `{"price_basis":"metered"}`,
	})
	addUsageToDay(&day, UsageEntry{
		Provider: "antigravity", Model: "claude-opus-5", Cost: 2.0, Status: "ok",
		Meta: `{"price_basis":"subscription_equivalent"}`,
	})
	addUsageToDay(&day, UsageEntry{
		Provider: "custom", Model: "mystery", Cost: 0, Status: "ok",
		Meta: `{"price_basis":"unknown"}`,
	})

	if day.Requests != 3 {
		t.Errorf("requests = %d, want 3", day.Requests)
	}
	if day.Cost != 3.0 {
		t.Errorf("cost = %v, want 3.0", day.Cost)
	}
	if day.SubscriptionCost != 2.0 {
		t.Errorf("subscriptionCost = %v, want 2.0", day.SubscriptionCost)
	}
	if day.UnpricedRequests != 1 {
		t.Errorf("unpricedRequests = %d, want 1", day.UnpricedRequests)
	}

	// The same split has to reach the per-dimension counters, or a breakdown row
	// would claim a subscription channel spent money.
	ag := day.ByProvider["antigravity"]
	if ag.SubscriptionCost != 2.0 || ag.UnpricedRequests != 0 {
		t.Errorf("antigravity counter = %+v, want subscriptionCost 2.0 and no unpriced", ag)
	}
	custom := day.ByProvider["custom"]
	if custom.UnpricedRequests != 1 {
		t.Errorf("custom counter = %+v, want 1 unpriced request", custom)
	}
	oa := day.ByProvider["openai"]
	if oa.SubscriptionCost != 0 || oa.UnpricedRequests != 0 {
		t.Errorf("openai counter = %+v, want a pure metered row", oa)
	}
}

// TestAddUsageToDay_LegacyRowsAreUnpriced pins that rows written before pricing
// existed count as unpriced rather than as free. Their cost column is a zero
// value, not a measurement, and the panel has to be able to say so.
func TestAddUsageToDay_LegacyRowsAreUnpriced(t *testing.T) {
	var day DayData
	addUsageToDay(&day, UsageEntry{Provider: "openai", Model: "gpt-4o", Cost: 0, Status: "ok"})

	if day.UnpricedRequests != 1 {
		t.Errorf("unpricedRequests = %d, want 1 for a row with no meta", day.UnpricedRequests)
	}
	if day.Cost != 0 {
		t.Errorf("cost = %v, want 0", day.Cost)
	}
}
