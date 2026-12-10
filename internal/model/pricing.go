package model

// Pricing backfill from the models.dev catalog. This is deliberately separate
// from the flat metadata catalog in models_dev.go: that one collapses every
// provider into one lowercase-id map (first provider in sort order wins), which
// is harmless for a context window but wrong for money. The same id is published
// by up to 33 providers at different rates — claude-opus-5 ranges from $5 to
// $1.17 per million input tokens — so a flat table would bill some connections
// against a reseller's price and others against a first-party one, and the
// choice would be decided by the provider id's alphabetical position.
//
// The index here is keyed by (provider, model) and resolves through
// canonical_model_id, so a resold id bills at the first-party rate it points at.

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

// PricingURL is the catalog source; var so tests can point it at a mock.
var PricingURL = "https://models.dev/api.json"

const pricingCacheTTL = 24 * time.Hour

// PriceTier is one long-context rate bracket. Size is the prompt-token threshold
// the tier applies *above*: a request whose prompt exceeds Size bills at these
// rates instead of the base ones.
type PriceTier struct {
	// Size is the exclusive lower bound in prompt tokens. The base cost applies
	// at or below it.
	Size        int     `json:"size"`
	Input       float64 `json:"input,omitempty"`
	Output      float64 `json:"output,omitempty"`
	CacheRead   float64 `json:"cache_read,omitempty"`
	CacheWrite  float64 `json:"cache_write,omitempty"`
	Reasoning   float64 `json:"reasoning,omitempty"`
	AudioInput  float64 `json:"input_audio,omitempty"`
	AudioOutput float64 `json:"output_audio,omitempty"`
}

// hasAny reports whether the tier carries at least one usable rate. models.dev
// publishes tiers that omit cache_write for providers that do not bill it.
func (t PriceTier) hasAny() bool {
	return t.Input > 0 || t.Output > 0 || t.CacheRead > 0 || t.CacheWrite > 0
}

// ModelPrice is the resolved rate card for one (provider, model) pair, in USD
// per million tokens.
type ModelPrice struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
	// Name is models.dev's human-readable name for this model. It is what lets an
	// opaque upstream id resolve: Qoder routes under "qmodel_latest" and labels it
	// "Qwen4-Max", which is a real models.dev entry.
	Name string `json:"name,omitempty"`
	// Canonical is the first-party "provider/model" this entry resolves to, empty
	// when models.dev publishes no canonical id for it.
	Canonical string `json:"canonical,omitempty"`
	// Base rates. Zero means models.dev does not publish that component, which is
	// not the same as "free" — a zero rate for an unpriced channel must not be
	// reported as $0.
	Input       float64 `json:"input,omitempty"`
	Output      float64 `json:"output,omitempty"`
	CacheRead   float64 `json:"cache_read,omitempty"`
	CacheWrite  float64 `json:"cache_write,omitempty"`
	Reasoning   float64 `json:"reasoning,omitempty"`
	AudioInput  float64 `json:"input_audio,omitempty"`
	AudioOutput float64 `json:"output_audio,omitempty"`
	// Tiers are sorted ascending by Size. Empty for flat-rate models.
	Tiers []PriceTier `json:"tiers,omitempty"`
}

// known reports whether the card carries a usable input or output rate. Without
// one there is nothing to bill against and the lookup must report a miss rather
// than return a confident $0.
func (p ModelPrice) known() bool {
	return p.Input > 0 || p.Output > 0
}

var (
	pricingMu      sync.RWMutex
	pricingCache   map[string]ModelPrice // key: "provider\x00model", both lowercase
	pricingByModel map[string]ModelPrice // key: lowercase model id, best provider wins
	// pricingByName is keyed by the normalized display name, for providers that
	// route under an opaque id and label it with the real model name.
	pricingByName  map[string]ModelPrice
	pricingFetched time.Time
	pricingFetchMu sync.Mutex
)

// rankProvider scores a provider for the by-model index: first-party vendors win,
// and ties break lexicographically so the winner never depends on map order.
func rankProvider(p ModelPrice) (int, string) {
	name := strings.ToLower(p.Provider)
	if firstPartyVendors[name] {
		return 0, name
	}
	return 1, name
}

// buildModelIndex picks one rate card per model id, preferring a first-party
// vendor and otherwise the lexicographically first provider with a usable rate.
//
// It is built once per catalog load so the unmapped-channel fallback is a map
// hit instead of a scan: the catalog carries ~10k entries and the old loop ran
// on every request, which is a per-request cost for a table that only changes
// once a day.
func buildModelIndex(cat map[string]ModelPrice) map[string]ModelPrice {
	idx := make(map[string]ModelPrice, len(cat))
	for _, p := range cat {
		if !p.known() {
			continue
		}
		key := strings.ToLower(p.Model)
		cur, ok := idx[key]
		if !ok {
			idx[key] = p
			continue
		}
		rankNew, nameNew := rankProvider(p)
		rankCur, nameCur := rankProvider(cur)
		if rankNew < rankCur || (rankNew == rankCur && nameNew < nameCur) {
			idx[key] = p
		}
	}
	return idx
}

// normalizeModelName folds a display name to its comparison form: lowercased,
// spaces to dashes. Same normalization models_dev.go applies to names, so a name
// that resolves metadata there resolves pricing here.
func normalizeModelName(s string) string {
	return strings.ReplaceAll(strings.ToLower(strings.TrimSpace(s)), " ", "-")
}

// buildNameIndex picks one rate card per display name, preferring a first-party
// vendor and otherwise the lexicographically first provider with a usable rate.
//
// Unlike the metadata catalog's name resolution, this index is consulted only for
// an exact normalized match. A containment match would let "Qwen4-Max" price
// against "Qwen4-Max-Preview", and a plausible price for the wrong model is worse
// than no price at all.
func buildNameIndex(cat map[string]ModelPrice) map[string]ModelPrice {
	idx := make(map[string]ModelPrice, len(cat))
	for _, p := range cat {
		if !p.known() || p.Name == "" {
			continue
		}
		key := normalizeModelName(p.Name)
		if key == "" {
			continue
		}
		cur, ok := idx[key]
		if !ok {
			idx[key] = p
			continue
		}
		rankNew, nameNew := rankProvider(p)
		rankCur, nameCur := rankProvider(cur)
		if rankNew < rankCur || (rankNew == rankCur && nameNew < nameCur) {
			idx[key] = p
		}
	}
	return idx
}

func pricingKey(provider, modelID string) string {
	return strings.ToLower(provider) + "\x00" + strings.ToLower(modelID)
}

// pricingProvider mirrors the per-provider shape of api.json, including the cost
// block and canonical id the flat metadata catalog discards.
type pricingProvider struct {
	Name   string `json:"name"`
	Models map[string]struct {
		ID        string `json:"id"`
		Name      string `json:"name"`
		Family    string `json:"family"`
		Canonical string `json:"canonical_model_id"`
		Cost      *struct {
			Input       float64 `json:"input"`
			Output      float64 `json:"output"`
			CacheRead   float64 `json:"cache_read"`
			CacheWrite  float64 `json:"cache_write"`
			Reasoning   float64 `json:"reasoning"`
			AudioInput  float64 `json:"input_audio"`
			AudioOutput float64 `json:"output_audio"`
			Tiers       []struct {
				Input       float64 `json:"input"`
				Output      float64 `json:"output"`
				CacheRead   float64 `json:"cache_read"`
				CacheWrite  float64 `json:"cache_write"`
				Reasoning   float64 `json:"reasoning"`
				AudioInput  float64 `json:"input_audio"`
				AudioOutput float64 `json:"output_audio"`
				Tier        *struct {
					Type string `json:"type"`
					Size int    `json:"size"`
				} `json:"tier"`
			} `json:"tiers"`
			// ContextOver200k is the legacy flat spelling of a single 200K tier.
			// Only used when Tiers is absent: its threshold is baked into the field
			// name, so OpenAI's real 272K bracket would be billed from 200K if this
			// were preferred.
			ContextOver200k *struct {
				Input       float64 `json:"input"`
				Output      float64 `json:"output"`
				CacheRead   float64 `json:"cache_read"`
				CacheWrite  float64 `json:"cache_write"`
				Reasoning   float64 `json:"reasoning"`
				AudioInput  float64 `json:"input_audio"`
				AudioOutput float64 `json:"output_audio"`
			} `json:"context_over_200k"`
		} `json:"cost"`
	} `json:"models"`
}

// LoadPricingCatalog fetches (or reuses) the models.dev rate cards, keyed by
// (provider, model). On fetch failure it returns the stale cache (if any) or an
// error.
func LoadPricingCatalog(client *http.Client) (map[string]ModelPrice, time.Time, error) {
	if client == nil {
		// Fail closed, for the same reason LoadModelsDevCatalog does: a bare
		// http.Client here would bypass the SSRF guard for any caller that forgets
		// to inject the pinned one.
		return nil, time.Time{}, fmt.Errorf("pricing catalog requires an SSRF-pinned HTTP client")
	}

	pricingFetchMu.Lock()
	defer pricingFetchMu.Unlock()

	if !PricingCatalogExpired() {
		pricingMu.RLock()
		c, at := pricingCache, pricingFetched
		pricingMu.RUnlock()
		return c, at, nil
	}

	req, err := http.NewRequest("GET", PricingURL, nil)
	if err != nil {
		return pricingStale(), PricingFetchedAt(), err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return pricingStale(), PricingFetchedAt(), fmt.Errorf("pricing catalog fetch failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return pricingStale(), PricingFetchedAt(), fmt.Errorf("pricing catalog returned status %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 20*1024*1024))
	if err != nil {
		return pricingStale(), PricingFetchedAt(), err
	}

	var providers map[string]pricingProvider
	if err := json.Unmarshal(raw, &providers); err != nil {
		return pricingStale(), PricingFetchedAt(), fmt.Errorf("pricing catalog parse failed: %w", err)
	}

	catalog := make(map[string]ModelPrice, 4096)
	// Deterministic iteration: same id under several providers must resolve the
	// same way on every fetch, or a cached and a freshly downloaded catalog would
	// disagree about the rate.
	providerIDs := make([]string, 0, len(providers))
	for id := range providers {
		providerIDs = append(providerIDs, id)
	}
	slices.Sort(providerIDs)
	for _, pid := range providerIDs {
		p := providers[pid]
		for id, m := range p.Models {
			price := ModelPrice{Provider: pid, Model: id, Name: m.Name, Canonical: m.Canonical}
			if m.Cost != nil {
				price.Input = m.Cost.Input
				price.Output = m.Cost.Output
				price.CacheRead = m.Cost.CacheRead
				price.CacheWrite = m.Cost.CacheWrite
				price.Reasoning = m.Cost.Reasoning
				price.AudioInput = m.Cost.AudioInput
				price.AudioOutput = m.Cost.AudioOutput
				for _, t := range m.Cost.Tiers {
					if t.Tier == nil || t.Tier.Type != "context" || t.Tier.Size <= 0 {
						continue
					}
					price.Tiers = append(price.Tiers, PriceTier{
						Size:        t.Tier.Size,
						Input:       t.Input,
						Output:      t.Output,
						CacheRead:   t.CacheRead,
						CacheWrite:  t.CacheWrite,
						Reasoning:   t.Reasoning,
						AudioInput:  t.AudioInput,
						AudioOutput: t.AudioOutput,
					})
				}
				if len(price.Tiers) == 0 && m.Cost.ContextOver200k != nil {
					c := m.Cost.ContextOver200k
					price.Tiers = append(price.Tiers, PriceTier{
						Size:        200_000,
						Input:       c.Input,
						Output:      c.Output,
						CacheRead:   c.CacheRead,
						CacheWrite:  c.CacheWrite,
						Reasoning:   c.Reasoning,
						AudioInput:  c.AudioInput,
						AudioOutput: c.AudioOutput,
					})
				}
			}
			slices.SortFunc(price.Tiers, func(a, b PriceTier) int { return a.Size - b.Size })
			catalog[pricingKey(pid, id)] = price
		}
	}

	fetched := time.Now()
	pricingMu.Lock()
	pricingCache = catalog
	pricingByModel = buildModelIndex(catalog)
	pricingByName = buildNameIndex(catalog)
	pricingFetched = fetched
	pricingMu.Unlock()

	return catalog, fetched, nil
}

func pricingStale() map[string]ModelPrice {
	pricingMu.RLock()
	defer pricingMu.RUnlock()
	return pricingCache
}

// gatewayProviderToModelsDev maps a gateway channel id onto the models.dev
// providers that publish its rates, most authoritative first. Most channels are
// named after the vendor they proxy and need no entry; the ones here are relabels
// (an IDE or CLI brand selling another vendor's models), regional variants, or
// channels that serve models from more than one vendor.
//
// The list is ordered by preference: the first entry with a usable card for the
// model wins, so a channel serving several vendors resolves each model to the
// right one instead of falling through to a reseller.
var gatewayProviderToModelsDev = map[string][]string{
	"claude": {"anthropic"},
	// Antigravity serves both Gemini and Claude, and google publishes no claude
	// ids at all. Listing anthropic keeps its Claude traffic off the by-model
	// fallback, where a reseller card could win the tie-break.
	"antigravity": {"google", "anthropic"},
	"gemini":      {"google"},
	"vertex":      {"google-vertex", "anthropic"},
	"github":      {"github-copilot"},
	"kimi":        {"moonshotai"},
	// zhipuai is the first party; zai is a reseller publishing the same 19 ids at
	// roughly double the rate (zai/glm-4.5v 0.6/1.8 vs zhipuai 0.29879/0.89637).
	"glm":              {"zhipuai", "zai"},
	"glm-cn":           {"zhipuai", "zai"},
	"grok-cli":         {"xai"},
	"alicode":          {"alibaba"},
	"alicode-cn":       {"alibaba-cn"},
	"custom-openai":    {"openai"},
	"custom-anthropic": {"anthropic"},
}

// modelsDevProvidersFor returns the models.dev provider ids to try for a gateway
// channel, most specific first. The channel's own id is always included last so
// a channel that matches models.dev by name (openai, deepseek, mistral, groq,
// cerebras, perplexity, cohere, openrouter, nvidia, together, fireworks,
// deepinfra, xai) resolves without an entry in the map above.
func modelsDevProvidersFor(provider string) []string {
	lower := strings.ToLower(provider)
	mapped := gatewayProviderToModelsDev[lower]
	out := make([]string, 0, len(mapped)+1)
	out = append(out, mapped...)
	if len(mapped) == 0 || mapped[len(mapped)-1] != lower {
		out = append(out, lower)
	}
	return out
}

// LookupPrice resolves a gateway (provider, model) pair to a rate card.
//
// Resolution order:
//  1. The channel's own card, under the id exactly as sent and again with any
//     provider prefix stripped. Authoritative: the operator is billed by this
//     provider, so this is the honest estimate even when the provider is a
//     reseller. The unstripped form matters because some channels publish their
//     cards under vendor-prefixed ids ("z-ai/glm-5.2"), and stripping first
//     made those cards unreachable — openrouter's whole catalog then fell
//     through to whatever another vendor charged for the bare id.
//  2. A miss, when the channel is known to models.dev but does not publish this
//     model. Borrowing another vendor's rate here would put a plausible number on
//     a request that never happened.
//  3. For a channel models.dev has never heard of (Qoder, CodeBuddy, Cline,
//     KiloCode, Cursor and the other IDE brands), the by-model index, resolved
//     through canonical_model_id so the answer is the vendor's own rate.
//
// A miss is a miss: this never invents a rate from a family or a name match,
// because a plausible-looking price for the wrong model is worse than none.
func LookupPrice(provider, modelID string) (ModelPrice, bool) {
	pricingMu.RLock()
	cat, byModel := pricingCache, pricingByModel
	pricingMu.RUnlock()
	if len(cat) == 0 || modelID == "" {
		return ModelPrice{}, false
	}
	// Strip a provider prefix the client may have sent ("openai/gpt-4o").
	bare := modelID
	if idx := strings.Index(bare, "/"); idx > 0 {
		bare = bare[idx+1:]
	}
	pids := modelsDevProvidersFor(provider)

	// 1. The channel's own card wins outright.
	//
	// canonical_model_id is deliberately NOT followed here. When the mapped
	// provider is itself a reseller (glm→zai, alicode→alibaba, openrouter,
	// opencode…), the canonical hop discards the rate the operator is actually
	// billed at and substitutes a different vendor's — measured at 165 ids across
	// 11 channels switching vendor, e.g. zai/glm-5 $1.00/$3.20 becoming
	// zhipuai $0.59758/$2.68911. The operator pays the reseller, so the reseller's
	// card is the honest estimate. Canonical resolution belongs only to the
	// fallback below, where there is no channel card to honour.
	for _, id := range dedupeIDs(modelID, bare) {
		for _, pid := range pids {
			if p, ok := cat[pricingKey(pid, id)]; ok && p.known() {
				return p, true
			}
		}
	}

	// 2. The channel is known to models.dev but has no card for this model. Two
	// cases, both a miss: the card exists with no usable rate, or the channel
	// simply does not publish this id. Falling through to the by-model index here
	// would price a routing mistake at another vendor's rate.
	for _, id := range dedupeIDs(modelID, bare) {
		for _, pid := range pids {
			if _, ok := cat[pricingKey(pid, id)]; ok {
				return ModelPrice{}, false
			}
		}
	}
	if channelKnownToCatalog(cat, provider) {
		return ModelPrice{}, false
	}

	// 3. The channel is unknown to models.dev, so a foreign card is the only
	// evidence available; canonical resolution makes it the vendor's own rate
	// rather than a reseller's.
	if p, ok := byModel[strings.ToLower(bare)]; ok {
		if canon, ok := resolveCanonical(cat, p); ok {
			return canon, true
		}
		if p.known() {
			return p, true
		}
	}
	return ModelPrice{}, false
}

// dedupeIDs returns the id forms to try, longest-context first and without
// repeating one: the id exactly as sent, then the prefix-stripped form when it
// differs.
func dedupeIDs(modelID, bare string) []string {
	if bare == "" || bare == modelID {
		return []string{modelID}
	}
	return []string{modelID, bare}
}

// ChannelKnownToCatalog reports whether models.dev publishes anything at all for
// this gateway channel. The display-name fallback has to respect it: a channel
// models.dev knows is expected to answer for its own models and only its own, so
// a model it does not publish is a routing mistake and must stay unpriced
// instead of being rescued by a global name index.
func ChannelKnownToCatalog(provider string) bool {
	pricingMu.RLock()
	cat := pricingCache
	pricingMu.RUnlock()
	return channelKnownToCatalog(cat, provider)
}

// LookupPriceByDisplayName resolves a rate card from the human-readable name a
// provider labels an opaque id with.
//
// Some channels route under ids that mean nothing outside their own catalog —
// Qoder sends "qmodel_latest", "mmodel_latest" and "kmodel_latest" — and carry the
// real model name in their catalog's display_name. Those names are genuine
// models.dev entries ("Qwen4-Max", "MiniMax-M4", "Kimi-K3.1-Pro"), so resolving
// through the name is what makes such traffic priceable at all.
//
// The match is exact after normalization and nothing else. Containment would let
// a name resolve against a longer one, and a plausible price for the wrong model
// is worse than no price.
func LookupPriceByDisplayName(displayName string) (ModelPrice, bool) {
	key := normalizeModelName(displayName)
	if key == "" {
		return ModelPrice{}, false
	}
	pricingMu.RLock()
	cat, byName := pricingCache, pricingByName
	pricingMu.RUnlock()
	if len(cat) == 0 {
		return ModelPrice{}, false
	}
	p, ok := byName[key]
	if !ok {
		return ModelPrice{}, false
	}
	if canon, ok := resolveCanonical(cat, p); ok {
		return canon, true
	}
	return p, p.known()
}

// channelKnownToCatalog reports whether models.dev publishes anything at all for
// this gateway channel. A known channel is expected to answer for its own models
// and only its own; an unknown one (an IDE brand models.dev has never indexed)
// has to borrow, which is what the by-model fallback is for.
//
// The prefix scan is a cold path — it runs only when the channel has no card for
// the requested model, and the catalog changes once a day — so it is not worth
// maintaining a second provider-keyed index for it.
func channelKnownToCatalog(cat map[string]ModelPrice, provider string) bool {
	for _, pid := range modelsDevProvidersFor(provider) {
		prefix := strings.ToLower(pid) + "\x00"
		for key := range cat {
			if strings.HasPrefix(key, prefix) {
				return true
			}
		}
	}
	return false
}

// firstPartyVendors are the upstream vendors themselves. Used only to break ties
// when an unmapped channel's model id is published by several providers.
//
// Every entry must be a vendor that publishes its own models, not a reseller or
// an aggregator: a missing vendor silently loses the tie-break to whichever
// reseller sorts first, which is how a 2x over-estimate reaches the dashboard.
var firstPartyVendors = map[string]bool{
	"anthropic": true, "openai": true, "google": true, "google-vertex": true,
	"deepseek": true, "moonshotai": true, "zhipuai": true, "zai": true, "xai": true,
	"mistral": true, "cohere": true, "groq": true, "cerebras": true,
	"perplexity": true, "alibaba": true, "alibaba-cn": true,
	"github-copilot": true, "nvidia": true, "together": true, "fireworks": true,
	// Vendors that were missing and lost the tie-break to a reseller.
	"minimax": true, "minimax-cn": true, "meta": true, "xiaomi": true,
	"amazon": true, "tencent-tokenhub": true, "ibm": true, "bytedance-seed": true,
	"qwen": true, "inception": true, "ai21": true, "baidu": true,
}

// resolveCanonical follows canonical_model_id to the first-party entry. It
// returns false when the entry has no canonical id, when the target is absent
// from the catalog, or when the target carries no usable rate — in every one of
// those cases the caller's own entry is the better answer.
func resolveCanonical(cat map[string]ModelPrice, p ModelPrice) (ModelPrice, bool) {
	if p.Canonical == "" {
		return ModelPrice{}, false
	}
	idx := strings.Index(p.Canonical, "/")
	if idx <= 0 || idx == len(p.Canonical)-1 {
		return ModelPrice{}, false
	}
	target, ok := cat[pricingKey(p.Canonical[:idx], p.Canonical[idx+1:])]
	if !ok || !target.known() {
		return ModelPrice{}, false
	}
	return target, true
}

// CostInput is the token breakdown a request is billed on.
type CostInput struct {
	PromptTokens     int
	CompletionTokens int
	// CachedTokens is the portion of PromptTokens the upstream reported as served
	// from cache (cache_read_input_tokens). Billed at the cache-read rate.
	CachedTokens int
	// CacheWriteTokens is the portion written to cache this turn
	// (cache_creation_input_tokens). Billed at the cache-write rate.
	CacheWriteTokens int
	// ReasoningTokens is reported for visibility; models.dev publishes a separate
	// reasoning rate for only 203 of 10k models, so output is normally billed at
	// the plain output rate.
	ReasoningTokens int
}

// CostResult is a priced request. Known is false when no rate card matched, in
// which case Cost is 0 and must not be read as "free".
type CostResult struct {
	Cost   float64
	Known  bool
	Price  ModelPrice
	Tier   *PriceTier
	Source string
}

// EstimateCost prices one request in USD.
//
// Long-context tiers apply to the whole request, not per token: providers switch
// the rate for every token once the prompt crosses the bracket, which is why
// Tier is selected by prompt size and then applied uniformly.
//
// Cached and cache-write tokens are subtracted from the plain input count before
// billing, because the upstream totals already include them (Anthropic's
// input_tokens excludes cache reads but Gemini's promptTokenCount includes them,
// and the gateway normalizes to the inclusive form).
func EstimateCost(p ModelPrice, in CostInput) CostResult {
	if !p.known() {
		return CostResult{}
	}
	tier := selectTier(p, in.PromptTokens)
	rate := func(base, tiered float64) float64 {
		if tier != nil && tiered > 0 {
			return tiered
		}
		return base
	}

	inputRate := rate(p.Input, tierInput(tier))
	outputRate := rate(p.Output, tierOutput(tier))
	readRate := rate(p.CacheRead, tierCacheRead(tier))
	writeRate := rate(p.CacheWrite, tierCacheWrite(tier))

	cached := clampNonNegative(in.CachedTokens)
	written := clampNonNegative(in.CacheWriteTokens)
	plain := in.PromptTokens - cached - written
	if plain < 0 {
		plain = 0
	}

	total := 0.0
	total += float64(plain) * inputRate
	total += float64(cached) * readRate
	total += float64(written) * writeRate
	total += float64(clampNonNegative(in.CompletionTokens)) * outputRate

	// Rates are USD per million tokens.
	total /= 1_000_000

	source := "models.dev"
	if tier != nil {
		source = fmt.Sprintf("models.dev:> %d", tier.Size)
	}
	return CostResult{Cost: total, Known: true, Price: p, Tier: tier, Source: source}
}

func tierInput(t *PriceTier) float64 {
	if t == nil {
		return 0
	}
	return t.Input
}

func tierOutput(t *PriceTier) float64 {
	if t == nil {
		return 0
	}
	return t.Output
}

func tierCacheRead(t *PriceTier) float64 {
	if t == nil {
		return 0
	}
	return t.CacheRead
}

func tierCacheWrite(t *PriceTier) float64 {
	if t == nil {
		return 0
	}
	return t.CacheWrite
}

// selectTier picks the highest bracket the prompt has crossed. Tiers are sorted
// ascending, so the last one with Size below the prompt wins; a prompt at or
// below every bracket bills at base rates.
func selectTier(p ModelPrice, promptTokens int) *PriceTier {
	var chosen *PriceTier
	for i := range p.Tiers {
		t := &p.Tiers[i]
		if !t.hasAny() {
			continue
		}
		if promptTokens > t.Size {
			chosen = t
		}
	}
	return chosen
}

func clampNonNegative(v int) int {
	if v < 0 {
		return 0
	}
	return v
}

// SetPricingCatalog installs a rate-card map, stamped as just fetched.
func SetPricingCatalog(catalog map[string]ModelPrice) {
	SetPricingCatalogAt(catalog, time.Now())
}

// SetPricingCatalogAt installs rate cards together with the instant they were
// fetched, so restoring from disk does not reset the TTL (same reason
// SetModelsDevCatalogAt exists).
func SetPricingCatalogAt(catalog map[string]ModelPrice, fetchedAt time.Time) {
	pricingMu.Lock()
	pricingCache = catalog
	// This is the path a restart takes to restore from SQLite, so the index has
	// to be rebuilt here too — otherwise the by-model fallback silently stops
	// resolving for unmapped channels until the next network refresh.
	pricingByModel = buildModelIndex(catalog)
	pricingByName = buildNameIndex(catalog)
	pricingFetched = fetchedAt
	pricingMu.Unlock()
}

// PricingCatalogExpired reports whether loading would go to the network.
func PricingCatalogExpired() bool {
	pricingMu.RLock()
	defer pricingMu.RUnlock()
	return pricingCache == nil || time.Since(pricingFetched) >= pricingCacheTTL
}

// PricingFetchedAt reports when the in-memory rate cards were last fetched.
func PricingFetchedAt() time.Time {
	pricingMu.RLock()
	defer pricingMu.RUnlock()
	return pricingFetched
}

// GetPricingCatalog returns the live in-memory rate cards. The map is shared,
// not copied, and must be treated as read-only.
func GetPricingCatalog() map[string]ModelPrice {
	pricingMu.RLock()
	defer pricingMu.RUnlock()
	return pricingCache
}

// pricingCachePayload is the persisted rate-card layout: entries plus the fetch
// stamp.
type pricingCachePayload struct {
	FetchedAt time.Time             `json:"fetched_at"`
	Entries   map[string]ModelPrice `json:"entries"`
}

// EncodePricingCache serializes rate cards for KV storage.
func EncodePricingCache(entries map[string]ModelPrice, fetchedAt time.Time) (string, error) {
	data, err := json.Marshal(pricingCachePayload{FetchedAt: fetchedAt, Entries: entries})
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// DecodePricingCache parses a persisted rate-card envelope, rejecting payloads
// missing entries or the fetch stamp so an old layout refreshes cleanly.
func DecodePricingCache(raw string) (map[string]ModelPrice, time.Time, error) {
	var payload pricingCachePayload
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		return nil, time.Time{}, err
	}
	if payload.Entries == nil || payload.FetchedAt.IsZero() {
		return nil, time.Time{}, fmt.Errorf("malformed pricing cache payload: fetched_at or entries missing")
	}
	return payload.Entries, payload.FetchedAt, nil
}
