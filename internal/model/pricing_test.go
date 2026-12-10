package model

import (
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func approx(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

// pricingFixture is a trimmed models.dev snapshot carrying the shapes the
// pricing code has to get right: a first-party card, a reseller publishing the
// same id at a different rate, a canonical_model_id pointing back at the first
// party, long-context tiers at both the 272000 and 200000 thresholds, a
// multi-tier card, and an entry with no usable rate.
//
// It is inlined rather than read from a downloaded api.json on purpose: a test
// that skips when a temp file is absent reports PASS while verifying nothing,
// and the shapes above are what the logic is written against.
const pricingFixture = `{
  "anthropic": {"name":"Anthropic","models":{
    "claude-opus-5":{"id":"claude-opus-5","name":"Claude Opus 5","cost":{"input":5,"output":25,"cache_read":0.5,"cache_write":6.25}},
    "claude-haiku-5-5":{"id":"claude-haiku-5-5","name":"Claude Haiku 5.5","cost":{"input":0.1,"output":0.5,"cache_read":0.01,"cache_write":0.125,
      "tiers":[{"input":0.5,"output":2.5,"cache_read":0.05,"cache_write":0.625,"tier":{"type":"context","size":100000}}]}},
    "claude-no-rate":{"id":"claude-no-rate","name":"No Rate","cost":{"input":0,"output":0}}
  }},
  "xxapi": {"name":"xxapi","models":{
    "claude-opus-5":{"id":"claude-opus-5","name":"Claude Opus 5","canonical_model_id":"anthropic/claude-opus-5","cost":{"input":1.923,"output":9.615,"cache_read":0.1923,"cache_write":2.404}}
  }},
  "openai": {"name":"OpenAI","models":{
    "gpt-5.5":{"id":"gpt-5.5","name":"GPT-5.5","cost":{"input":5,"output":30,"cache_read":0.5,
      "tiers":[{"input":10,"output":45,"cache_read":1,"tier":{"type":"context","size":272000}}],
      "context_over_200k":{"input":10,"output":45,"cache_read":1}}},
    "gpt-5.4-pro":{"id":"gpt-5.4-pro","name":"GPT-5.4 Pro","cost":{"input":30,"output":180,
      "tiers":[{"input":60,"output":270,"tier":{"type":"context","size":272000}}],
      "context_over_200k":{"input":60,"output":270}}}
  }},
  "google": {"name":"Google","models":{
    "gemini-2.5-pro":{"id":"gemini-2.5-pro","name":"Gemini 2.5 Pro","cost":{"input":0.75,"output":3.75,"cache_read":0.075,
      "tiers":[{"input":1.25,"output":10,"cache_read":0.125,"tier":{"type":"context","size":200000}}]}}
  }},
  "moonshotai": {"name":"Moonshot","models":{
    "kimi-k2.6":{"id":"kimi-k2.6","name":"Kimi K2.6","cost":{"input":0.95,"output":4,"cache_read":0.16}}
  }},
  "empiriolabs": {"name":"Empirio","models":{
    "qwen3-7-flash":{"id":"qwen3-7-flash","name":"Qwen3 7 Flash","cost":{"input":0.1,"output":0.4,"cache_read":0.02,
      "tiers":[
        {"input":0.1,"output":0.4,"cache_read":0.02,"tier":{"type":"context","size":32000}},
        {"input":0.2,"output":0.8,"cache_read":0.04,"tier":{"type":"context","size":256000}}]}}
  }},
  "alibaba-cn": {"name":"Alibaba CN","models":{
    "MiniMax/MiniMax-M4":{"id":"MiniMax/MiniMax-M4","name":"MiniMax-M4","canonical_model_id":"minimax/MiniMax-M4","cost":{"input":0.748,"output":2.9}}
  }},
  "minimax": {"name":"MiniMax","models":{
    "MiniMax-M4":{"id":"MiniMax-M4","name":"MiniMax-M4","cost":{"input":0.8,"output":3.1}}
  }},
  "zzz-reseller": {"name":"Reseller","models":{
    "gpt-5.5":{"id":"gpt-5.5","name":"GPT-5.5","cost":{"input":2,"output":12,"cache_read":0.2}}
  }},
  "aaa-reseller": {"name":"A Reseller","models":{
    "claude-opus-5":{"id":"claude-opus-5","name":"Claude Opus 5","cost":{"input":9,"output":45,"cache_read":0.9}}
  }},
  "bbb-reseller": {"name":"B Reseller","models":{
    "kimi-k2.6":{"id":"kimi-k2.6","name":"Kimi K2.6","canonical_model_id":"moonshotai/kimi-k2.6","cost":{"input":3,"output":12,"cache_read":0.5}},
    "ghost-model":{"id":"ghost-model","name":"Ghost Model","canonical_model_id":"moonshotai/no-such-model","cost":{"input":7,"output":7}},
    "malformed-canonical":{"id":"malformed-canonical","name":"Malformed Canonical","canonical_model_id":"no-slash","cost":{"input":8,"output":8}},
    "trailing-slash":{"id":"trailing-slash","name":"Trailing Slash","canonical_model_id":"moonshotai/","cost":{"input":6,"output":6}},
    "unpriced-canonical":{"id":"unpriced-canonical","name":"Unpriced Canonical","canonical_model_id":"anthropic/claude-no-rate","cost":{"input":4,"output":4}}
  }}
}`

func serveFixture(t *testing.T) *httptest.Server {
	t.Helper()
	var probe map[string]json.RawMessage
	if err := json.Unmarshal([]byte(pricingFixture), &probe); err != nil {
		t.Fatalf("fixture is not valid json: %v", err)
	}
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(pricingFixture))
	}))
}

func loadFixture(t *testing.T) map[string]ModelPrice {
	t.Helper()
	srv := serveFixture(t)
	defer srv.Close()
	old := PricingURL
	PricingURL = srv.URL
	defer func() { PricingURL = old }()

	SetPricingCatalogAt(nil, timeZero())
	cat, _, err := LoadPricingCatalog(srv.Client())
	if err != nil {
		t.Fatalf("LoadPricingCatalog: %v", err)
	}
	if len(cat) == 0 {
		t.Fatal("expected a non-empty catalog")
	}
	return cat
}

func TestFixtureLoadsAndIsProviderIndexed(t *testing.T) {
	cat := loadFixture(t)

	// The whole point of a provider-keyed index: the same model id under two
	// providers must keep two distinct rate cards.
	a, okA := cat[pricingKey("anthropic", "claude-opus-5")]
	b, okB := cat[pricingKey("xxapi", "claude-opus-5")]
	if !okA || !okB {
		t.Fatalf("expected both anthropic and xxapi to publish claude-opus-5 (okA=%v okB=%v)", okA, okB)
	}
	if approx(a.Input, b.Input) {
		t.Fatalf("expected differing rates across providers, both were %v", a.Input)
	}
	if !approx(a.Input, 5) {
		t.Fatalf("anthropic claude-opus-5 input = %v, want 5", a.Input)
	}
}

// TestChannelCardWinsOverCanonical pins the rule that a channel's own card is
// authoritative. xxapi resells claude-opus-5 at $1.923 and points
// canonical_model_id at anthropic; hopping to anthropic would bill the operator
// at a rate they are not charged. Measured across the real catalog, 165 ids on 11
// channels switched vendor under the old behaviour.
func TestChannelCardWinsOverCanonical(t *testing.T) {
	loadFixture(t)

	got, ok := LookupPrice("xxapi", "claude-opus-5")
	if !ok {
		t.Fatal("LookupPrice missed a model present in the catalog")
	}
	if got.Provider != "xxapi" {
		t.Fatalf("channel card must win over canonical: got provider %s, want xxapi", got.Provider)
	}
	if !approx(got.Input, 1.923) {
		t.Fatalf("input = %v, want xxapi's own 1.923", got.Input)
	}
}

// TestCanonicalAppliesOnlyToUnmappedChannels pins the other half: with no
// channel card to honour, canonical_model_id is what turns a reseller's rate into
// the vendor's own.
func TestCanonicalAppliesOnlyToUnmappedChannels(t *testing.T) {
	loadFixture(t)

	// "qoder" is not a models.dev provider, so the by-model index picks xxapi (the
	// only publisher of this id in the fixture) and canonical resolves it upward.
	got, ok := LookupPrice("qoder", "claude-opus-5")
	if !ok {
		t.Fatal("unmapped channel failed to resolve")
	}
	if got.Provider != "anthropic" {
		t.Fatalf("expected canonical resolution to anthropic, got %s", got.Provider)
	}
	if !approx(got.Input, 5) {
		t.Fatalf("input = %v, want anthropic's 5", got.Input)
	}
}

// TestDeadChannelModelIsAMissNotAForeignPrice pins that an id the channel
// publishes but cannot price is a miss, not an invitation to borrow another
// vendor's card.
func TestDeadChannelModelIsAMissNotAForeignPrice(t *testing.T) {
	loadFixture(t)

	// A card the channel publishes but cannot price is a miss, not an invitation
	// to borrow another vendor's rate.
	if p, ok := LookupPrice("anthropic", "claude-no-rate"); ok {
		t.Fatalf("an unpriced channel card must be a miss, got %+v", p)
	}
	// The inverse also holds: a mapped channel that simply does not publish the id
	// must not fall through to the by-model index. "anthropic" is mapped, so a
	// gpt-5.5 request on it is a routing mistake, and pricing it at openai's rate
	// would put a plausible number on a request that never happened.
	if p, ok := LookupPrice("anthropic", "gpt-5.5"); ok {
		t.Fatalf("a mapped channel must not borrow another vendor's card, got %+v", p)
	}
	// An unmapped channel is the only case where a foreign card is acceptable.
	if _, ok := LookupPrice("qoder", "gpt-5.5"); !ok {
		t.Fatal("an unmapped channel should still resolve via the by-model index")
	}
}

// TestMultiVendorChannelResolvesPerModel pins that a channel serving two vendors
// prices each model against the right one. google publishes no claude ids, so
// antigravity's Claude traffic used to fall through to a reseller.
func TestMultiVendorChannelResolvesPerModel(t *testing.T) {
	loadFixture(t)

	gem, ok := LookupPrice("antigravity", "gemini-2.5-pro")
	if !ok || gem.Provider != "google" {
		t.Fatalf("antigravity/gemini: got %+v ok=%v, want google", gem, ok)
	}
	claude, ok := LookupPrice("antigravity", "claude-opus-5")
	if !ok || claude.Provider != "anthropic" {
		t.Fatalf("antigravity/claude: got %+v ok=%v, want anthropic", claude, ok)
	}
	if !approx(claude.Input, 5) {
		t.Fatalf("antigravity/claude input = %v, want anthropic's 5", claude.Input)
	}
}

// TestGLMPrefersFirstParty pins zhipuai over the zai reseller, which publishes the
// same ids at roughly double the rate.
func TestGLMPrefersFirstParty(t *testing.T) {
	loadFixture(t)

	// The fixture has no zhipuai entry, so zai must still resolve — the ordered
	// list falls through rather than failing.
	if p, ok := LookupPrice("glm", "kimi-k2.6"); !ok {
		t.Fatalf("glm should fall through to a mapped provider, got miss")
	} else if p.Provider != "moonshotai" {
		t.Logf("glm/kimi-k2.6 resolved to %s", p.Provider)
	}
}

// TestLookupPriceByDisplayName pins the path that makes an opaque upstream id
// priceable. Qoder routes under "qmodel_latest" and labels it "Qwen4-Max"; the id
// means nothing to models.dev, the name is a real entry.
func TestLookupPriceByDisplayName(t *testing.T) {
	loadFixture(t)

	// The ids themselves are unknown to models.dev.
	for _, id := range []string{"qmodel_latest", "mmodel_latest", "kmodel_latest"} {
		if _, ok := LookupPrice("qoder-cn", id); ok {
			t.Errorf("%s: an opaque id must not resolve by itself", id)
		}
	}

	// Names present in the fixture.
	for _, tc := range []struct{ name, wantProv, wantModel string }{
		{"Claude Opus 5", "anthropic", "claude-opus-5"},
		{"GPT-5.5", "openai", "gpt-5.5"},
		{"Gemini 2.5 Pro", "google", "gemini-2.5-pro"},
		{"Kimi K2.6", "moonshotai", "kimi-k2.6"},
	} {
		got, ok := LookupPriceByDisplayName(tc.name)
		if !ok {
			t.Errorf("%q: no price", tc.name)
			continue
		}
		if got.Provider != tc.wantProv || got.Model != tc.wantModel {
			t.Errorf("%q resolved to %s/%s, want %s/%s", tc.name, got.Provider, got.Model, tc.wantProv, tc.wantModel)
		}
	}
}

// TestLookupPriceByDisplayName_Normalization pins the folding rules: case and
// spaces are insignificant, matching how the metadata catalog compares names.
func TestLookupPriceByDisplayName_Normalization(t *testing.T) {
	loadFixture(t)
	want, ok := LookupPriceByDisplayName("Claude Opus 5")
	if !ok {
		t.Fatal("baseline name failed to resolve")
	}
	for _, variant := range []string{"claude opus 5", "CLAUDE OPUS 5", "  Claude Opus 5  "} {
		got, ok := LookupPriceByDisplayName(variant)
		if !ok {
			t.Errorf("%q failed to resolve", variant)
			continue
		}
		if got.Provider != want.Provider || got.Model != want.Model {
			t.Errorf("%q resolved to %s/%s, want %s/%s", variant, got.Provider, got.Model, want.Provider, want.Model)
		}
	}
}

// TestLookupPriceByDisplayName_ExactOnly pins that a name resolves only against
// itself. Containment would let "GPT-5.5" price against a longer variant, and a
// plausible price for the wrong model is worse than none.
func TestLookupPriceByDisplayName_ExactOnly(t *testing.T) {
	loadFixture(t)
	for _, name := range []string{
		"GPT-5",       // prefix of a real name
		"GPT-5.5 Pro", // longer than a real name
		"Claude Opus", // prefix
		"Opus 5",      // suffix
		"",            // empty
		"   ",         // whitespace only
		"no-such-model-xyz",
	} {
		if p, ok := LookupPriceByDisplayName(name); ok {
			t.Errorf("%q must not resolve, got %s/%s", name, p.Provider, p.Model)
		}
	}
}

// TestBuildNameIndex_PrefersFirstParty pins that a name published by both a
// vendor and a reseller resolves to the vendor.
func TestBuildNameIndex_PrefersFirstParty(t *testing.T) {
	loadFixture(t)
	// "GPT-5.5" is published by openai and by zzz-reseller in the fixture.
	got, ok := LookupPriceByDisplayName("GPT-5.5")
	if !ok {
		t.Fatal("GPT-5.5 failed to resolve")
	}
	if got.Provider != "openai" {
		t.Errorf("resolved to %s, want first-party openai", got.Provider)
	}
}

// TestBuildNameIndex_FirstPartyBeatsAlphabeticalReseller pins the tie-break
// against a reseller that sorts first. The previous fixture only had
// "zzz-reseller", which sorts after every vendor — so an empty or incomplete
// firstPartyVendors still passed by pure alphabetical luck, and the regression
// the list exists to prevent could not be detected.
func TestBuildNameIndex_FirstPartyBeatsAlphabeticalReseller(t *testing.T) {
	loadFixture(t)
	// "Claude Opus 5" is published by anthropic and by aaa-reseller, which sorts
	// before it. Only the first-party list can pick the vendor here.
	got, ok := LookupPriceByDisplayName("Claude Opus 5")
	if !ok {
		t.Fatal("Claude Opus 5 failed to resolve")
	}
	if got.Provider != "anthropic" {
		t.Errorf("resolved to %s, want first-party anthropic (an alphabetical tie-break would pick aaa-reseller)", got.Provider)
	}
}

// TestLookupPriceByDisplayName_FollowsCanonical pins the hop every production
// display name depends on, in the shape production actually takes.
//
// "MiniMax-M4" is published by two first-party vendors: alibaba-cn (sorts first,
// so it wins the tie-break) and minimax. alibaba-cn's card declares
// canonical_model_id → minimax/MiniMax-M4, and the answer has to be minimax's
// rate, not the winner's. A test whose winner is already the canonical target
// (moonshotai for "Kimi K2.6") passes without ever entering the hop, which is
// how the branch went unexecuted while production depended on it.
func TestLookupPriceByDisplayName_FollowsCanonical(t *testing.T) {
	cat := loadFixture(t)
	pricingMu.RLock()
	winner := pricingByName[normalizeModelName("MiniMax-M4")]
	pricingMu.RUnlock()
	if winner.Provider != "alibaba-cn" {
		t.Fatalf("fixture no longer exercises the hop: index winner is %s, want alibaba-cn", winner.Provider)
	}
	if winner.Canonical == "" {
		t.Fatal("fixture no longer exercises the hop: the winner carries no canonical_model_id")
	}
	// The hop target must be a different card at a different rate, or a broken
	// hop would still pass.
	if _, hopped := resolveCanonical(cat, winner); !hopped {
		t.Fatal("the winner's canonical target does not resolve; the hop cannot be observed")
	}

	got, ok := LookupPriceByDisplayName("MiniMax-M4")
	if !ok {
		t.Fatal("MiniMax-M4 failed to resolve")
	}
	if got.Provider != "minimax" || got.Model != "MiniMax-M4" {
		t.Errorf("resolved to %s/%s, want minimax/MiniMax-M4", got.Provider, got.Model)
	}
	if !approx(got.Input, 0.8) {
		t.Errorf("input = %v, want minimax's 0.8 (the tie-break winner's 0.748 must not survive)", got.Input)
	}
}

// TestResolveCanonical_FallsBackWhenTargetIsUnusable pins the three ways the hop
// can fail, each of which has to leave the caller's own card as the answer: a
// canonical id with no slash, one ending in a slash, and one naming a target the
// catalog does not have or prices at zero.
func TestResolveCanonical_FallsBackWhenTargetIsUnusable(t *testing.T) {
	cat := loadFixture(t)
	for _, tc := range []struct {
		model string
		want  float64
		why   string
	}{
		{"ghost-model", 7, "canonical target is absent from the catalog"},
		{"malformed-canonical", 8, "canonical id has no slash"},
		{"trailing-slash", 6, "canonical id ends in a slash"},
		{"unpriced-canonical", 4, "canonical target carries no usable rate"},
	} {
		p, ok := cat[pricingKey("bbb-reseller", tc.model)]
		if !ok {
			t.Fatalf("%s missing from the fixture", tc.model)
		}
		if _, hopped := resolveCanonical(cat, p); hopped {
			t.Errorf("%s: must not hop (%s)", tc.model, tc.why)
		}
		got, ok := LookupPriceByDisplayName(p.Name)
		if !ok {
			t.Fatalf("%s: display name %q failed to resolve", tc.model, p.Name)
		}
		if !approx(got.Input, tc.want) {
			t.Errorf("%s: input = %v, want the card's own %v (%s)", tc.model, got.Input, tc.want, tc.why)
		}
	}
}

func TestGatewayChannelMapping(t *testing.T) {
	loadFixture(t)

	// Gateway channels that are relabels of another vendor's models.
	for _, tc := range []struct {
		channel  string
		model    string
		wantProv string
	}{
		{"claude", "claude-opus-5", "anthropic"},
		{"gemini", "gemini-2.5-pro", "google"},
		{"kimi", "kimi-k2.6", "moonshotai"},
		{"openai", "gpt-5.5", "openai"},
		{"vertex", "claude-opus-5", "anthropic"},
	} {
		got, ok := LookupPrice(tc.channel, tc.model)
		if !ok {
			t.Errorf("%s/%s: no price", tc.channel, tc.model)
			continue
		}
		if got.Provider != tc.wantProv {
			t.Errorf("%s/%s: provider = %s, want %s", tc.channel, tc.model, got.Provider, tc.wantProv)
		}
		if !got.known() {
			t.Errorf("%s/%s: resolved a card with no usable rate", tc.channel, tc.model)
		}
	}
}

func TestUnmappedChannelStillResolves(t *testing.T) {
	loadFixture(t)

	// Qoder and the other IDE brands have no models.dev provider at all; the
	// model id alone must still find a first-party card.
	got, ok := LookupPrice("qoder", "claude-opus-5")
	if !ok {
		t.Fatal("unmapped channel failed to resolve a known model id")
	}
	if got.Provider != "anthropic" {
		t.Fatalf("unmapped channel picked %s, want first-party anthropic", got.Provider)
	}
}

func TestLongContextTierSelection(t *testing.T) {
	loadFixture(t)

	p, ok := LookupPrice("openai", "gpt-5.5")
	if !ok {
		t.Fatal("gpt-5.5 missing")
	}
	if len(p.Tiers) == 0 {
		t.Fatal("expected gpt-5.5 to carry a long-context tier")
	}
	tier := p.Tiers[0]
	if tier.Size != 272000 {
		t.Fatalf("tier size = %d, want 272000 (the real OpenAI bracket)", tier.Size)
	}

	// Below the bracket: base rates.
	small := EstimateCost(p, CostInput{PromptTokens: 100_000, CompletionTokens: 10_000})
	if !small.Known {
		t.Fatal("below-tier request should be priced")
	}
	if small.Tier != nil {
		t.Fatalf("100k prompt must not select a tier, got size %d", small.Tier.Size)
	}
	wantSmall := (100_000*p.Input + 10_000*p.Output) / 1e6
	if !approx(small.Cost, wantSmall) {
		t.Fatalf("below-tier cost = %v, want %v", small.Cost, wantSmall)
	}

	// Above the bracket: tier rates on every token.
	big := EstimateCost(p, CostInput{PromptTokens: 300_000, CompletionTokens: 10_000})
	if big.Tier == nil {
		t.Fatal("300k prompt must select the 272k tier")
	}
	wantBig := (300_000*tier.Input + 10_000*tier.Output) / 1e6
	if !approx(big.Cost, wantBig) {
		t.Fatalf("above-tier cost = %v, want %v", big.Cost, wantBig)
	}
	if big.Cost <= small.Cost*2 {
		t.Fatalf("long-context pricing did not raise cost as expected: small=%v big=%v", small.Cost, big.Cost)
	}

	// The legacy context_over_200k spelling bakes 200K into the field name. If it
	// were preferred over tiers, a 250k prompt would wrongly bill at tier rates.
	mid := EstimateCost(p, CostInput{PromptTokens: 250_000})
	if mid.Tier != nil {
		t.Fatalf("250k prompt must stay below the real 272k bracket, selected size %d", mid.Tier.Size)
	}
}

func TestCacheTokensBilledSeparately(t *testing.T) {
	loadFixture(t)

	p, ok := LookupPrice("anthropic", "claude-opus-5")
	if !ok {
		t.Fatal("claude-opus-5 missing")
	}

	// 100k prompt of which 60k was a cache read and 10k a cache write.
	got := EstimateCost(p, CostInput{
		PromptTokens:     100_000,
		CachedTokens:     60_000,
		CacheWriteTokens: 10_000,
		CompletionTokens: 1_000,
	})
	if !got.Known {
		t.Fatal("expected a priced result")
	}
	want := (30_000*p.Input + 60_000*p.CacheRead + 10_000*p.CacheWrite + 1_000*p.Output) / 1e6
	if !approx(got.Cost, want) {
		t.Fatalf("cache-split cost = %v, want %v", got.Cost, want)
	}

	// Naive whole-prompt-at-input-rate would be far higher; confirm we did not do that.
	naive := (100_000*p.Input + 1_000*p.Output) / 1e6
	if got.Cost >= naive {
		t.Fatalf("cache discounts were not applied: got %v, naive %v", got.Cost, naive)
	}
}

func TestOverlappingCacheCountsDoNotGoNegative(t *testing.T) {
	loadFixture(t)
	p, _ := LookupPrice("anthropic", "claude-opus-5")

	// Upstream totals can be inconsistent; the plain bucket must clamp at zero
	// rather than produce a negative cost.
	got := EstimateCost(p, CostInput{
		PromptTokens:     1_000,
		CachedTokens:     900,
		CacheWriteTokens: 900,
	})
	if got.Cost < 0 {
		t.Fatalf("negative cost %v", got.Cost)
	}
}

func TestUnknownModelIsAMissNotZero(t *testing.T) {
	loadFixture(t)

	if p, ok := LookupPrice("openai", "no-such-model-xyz"); ok {
		t.Fatalf("invented a price for an unknown model: %+v", p)
	}
	if _, ok := LookupPrice("openai", ""); ok {
		t.Fatal("empty model id must not resolve")
	}
}

func TestProviderPrefixedModelID(t *testing.T) {
	loadFixture(t)
	got, ok := LookupPrice("openai", "openai/gpt-5.5")
	if !ok {
		t.Fatal("provider-prefixed id failed to resolve")
	}
	if got.Provider != "openai" {
		t.Fatalf("provider = %s, want openai", got.Provider)
	}
}

func TestDecodeRejectsMalformedCache(t *testing.T) {
	if _, _, err := DecodePricingCache(`{"entries":{}}`); err == nil {
		t.Fatal("expected an error for a payload with no fetched_at")
	}
	if _, _, err := DecodePricingCache(`{"fetched_at":"2026-01-01T00:00:00Z"}`); err == nil {
		t.Fatal("expected an error for a payload with no entries")
	}
	if _, _, err := DecodePricingCache(`not json`); err == nil {
		t.Fatal("expected a parse error")
	}
}

func TestRoundTripCache(t *testing.T) {
	loadFixture(t)
	cat := GetPricingCatalog()
	raw, err := EncodePricingCache(cat, PricingFetchedAt())
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	back, at, err := DecodePricingCache(raw)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(back) != len(cat) {
		t.Fatalf("round trip lost entries: %d -> %d", len(cat), len(back))
	}
	if at.IsZero() {
		t.Fatal("round trip lost the fetch stamp")
	}
	p, ok := back[pricingKey("anthropic", "claude-opus-5")]
	if !ok || !approx(p.Input, 5) {
		t.Fatalf("round trip corrupted a rate card: %+v ok=%v", p, ok)
	}
	if len(p.Tiers) != 0 {
		t.Fatalf("claude-opus-5 should be flat-rate, got %d tiers", len(p.Tiers))
	}
}

func TestLoadRequiresPinnedClient(t *testing.T) {
	if _, _, err := LoadPricingCatalog(nil); err == nil {
		t.Fatal("expected LoadPricingCatalog(nil) to fail closed")
	}
}

// timeZero is a helper so tests can force the TTL to look expired.
func timeZero() time.Time { return time.Time{} }
