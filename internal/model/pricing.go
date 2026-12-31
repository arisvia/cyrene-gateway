package model

// Pricing backfill from the models.dev catalog, keyed by (provider, model):
// the same id sells at different rates per provider, so the flat one-card-per-id
// metadata catalog in models_dev.go must not decide prices.
// canonical_model_id is resolved only in the unmapped-channel fallback.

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

// PriceTier is one long-context rate bracket, applied when the prompt exceeds Size.
type PriceTier struct {
	// Size is the exclusive prompt-token lower bound; at or below it, base rates apply.
	Size        int     `json:"size"`
	Input       float64 `json:"input,omitempty"`
	Output      float64 `json:"output,omitempty"`
	CacheRead   float64 `json:"cache_read,omitempty"`
	CacheWrite  float64 `json:"cache_write,omitempty"`
	Reasoning   float64 `json:"reasoning,omitempty"`
	AudioInput  float64 `json:"input_audio,omitempty"`
	AudioOutput float64 `json:"output_audio,omitempty"`
}

// hasAny reports whether the tier carries at least one usable rate (models.dev omits
// cache_write for some providers).
func (t PriceTier) hasAny() bool {
	return t.Input > 0 || t.Output > 0 || t.CacheRead > 0 || t.CacheWrite > 0
}

// ModelPrice is the resolved rate card for one (provider, model) pair, in USD
// per million tokens.
type ModelPrice struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
	// Name is models.dev's human-readable name; it lets an opaque upstream id
	// (e.g. Qoder's "qmodel_latest") resolve through its display name.
	Name string `json:"name,omitempty"`
	// Canonical is the first-party "provider/model" this entry resolves to, empty
	// when models.dev publishes no canonical id for it.
	Canonical string `json:"canonical,omitempty"`
	// Base rates; zero means unpublished, not free — never report it as $0.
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

// known reports whether the card has a usable input or output rate; without one a lookup
// must miss, not report $0.
func (p ModelPrice) known() bool {
	return p.Input > 0 || p.Output > 0
}

var (
	pricingMu      sync.RWMutex
	pricingCache   map[string]ModelPrice // key: "provider\x00model", both lowercase
	pricingByModel map[string]ModelPrice // key: lowercase model id, best provider wins
	// pricingByName is keyed by normalized display name, for opaque upstream ids.
	pricingByName  map[string]ModelPrice
	pricingFetched time.Time
	pricingFetchMu sync.Mutex
)

// rankProvider scores a provider: first-party wins, ties break lexicographically so map
// order never decides.
func rankProvider(p ModelPrice) (int, string) {
	name := strings.ToLower(p.Provider)
	if firstPartyVendors[name] {
		return 0, name
	}
	return 1, name
}

// buildModelIndex picks one rate card per model id: first-party vendor first,
// else the lexicographically first provider with a usable rate. Built once per
// catalog load so the unmapped-channel fallback is a map hit, not a scan.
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

// normalizeModelName lowercases and turns spaces into dashes, matching models_dev.go's
// name normalization.
func normalizeModelName(s string) string {
	return strings.ReplaceAll(strings.ToLower(strings.TrimSpace(s)), " ", "-")
}

// buildNameIndex picks one rate card per display name: first-party vendor first,
// else the lexicographically first provider with a usable rate.
// Consulted only for an exact normalized match — never containment.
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
			// ContextOver200k is the legacy single 200K tier; used only when Tiers
			// is absent, since its baked-in threshold can differ from the real bracket.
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
		// Fail closed: a bare http.Client would bypass the SSRF guard.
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
	// Deterministic iteration: duplicate ids must resolve identically on every fetch.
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

// gatewayProviderToModelsDev maps relabeled, regional or multi-vendor channel ids
// onto models.dev providers, most authoritative first: the first entry with a
// usable card for the model wins. Channels named after their vendor need no entry.
var gatewayProviderToModelsDev = map[string][]string{
	"claude": {"anthropic"},
	// Antigravity serves Gemini and Claude; google publishes no claude ids.
	"antigravity": {"google", "anthropic"},
	"gemini":      {"google"},
	"vertex":      {"google-vertex", "anthropic"},
	"github":      {"github-copilot"},
	"kimi":        {"moonshotai"},
	// zhipuai is the first party; zai resells the same ids at higher rates.
	"glm":              {"zhipuai", "zai"},
	"glm-cn":           {"zhipuai", "zai"},
	"grok-cli":         {"xai"},
	"alicode":          {"alibaba"},
	"alicode-cn":       {"alibaba-cn"},
	"custom-openai":    {"openai"},
	"custom-anthropic": {"anthropic"},
}

// modelsDevProvidersFor returns the provider ids to try, most specific first; the
// channel's own id is always appended last so vendor-named channels resolve without a map
// entry.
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

// LookupPrice resolves a gateway (provider, model) pair to a rate card, in order:
//  1. the channel's own card, under the id as sent and with any provider prefix stripped;
//  2. nothing, when models.dev knows the channel but it does not publish this model;
//  3. the by-model index through canonical_model_id, for channels models.dev
//     never indexed.
//
// A miss stays a miss: no rate is ever guessed from a family or name match.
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

	// 1. The channel's own card wins outright; canonical_model_id is deliberately NOT
	//    followed here — the operator is billed by this provider even when it is a
	//    reseller. Canonical resolution belongs only to the fallback in step 3.
	for _, id := range dedupeIDs(modelID, bare) {
		for _, pid := range pids {
			if p, ok := cat[pricingKey(pid, id)]; ok && p.known() {
				return p, true
			}
		}
	}

	// 2. Known channel without a usable card for this model: a miss, never the by-model
	//    index — that would price a routing mistake at another vendor's rate.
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

	// 3. Unknown channel: the by-model index, canonical-resolved to the vendor's own
	//    rate.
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

// dedupeIDs returns the id as sent, then the prefix-stripped form when it differs.
func dedupeIDs(modelID, bare string) []string {
	if bare == "" || bare == modelID {
		return []string{modelID}
	}
	return []string{modelID, bare}
}

// ChannelKnownToCatalog reports whether models.dev publishes anything for this channel.
// A known channel's unpublished model is a routing mistake and must stay unpriced,
// not be rescued by a global name index.
func ChannelKnownToCatalog(provider string) bool {
	pricingMu.RLock()
	cat := pricingCache
	pricingMu.RUnlock()
	return channelKnownToCatalog(cat, provider)
}

// LookupPriceByDisplayName resolves a rate card from the display name a provider
// labels an opaque id with (e.g. Qoder's "qmodel_latest" labelled "Qwen4-Max").
// The match is exact after normalization — never containment.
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

// channelKnownToCatalog reports whether models.dev publishes anything for this channel.
// A prefix scan suffices: it is a cold path, run only when the channel has no card.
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

// firstPartyVendors breaks ties when several providers publish one model id.
// Entries must be vendors publishing their own models, never resellers or
// aggregators: a missing vendor loses the tie-break to a reseller's higher rate.
var firstPartyVendors = map[string]bool{
	"anthropic": true, "openai": true, "google": true, "google-vertex": true,
	"deepseek": true, "moonshotai": true, "zhipuai": true, "zai": true, "xai": true,
	"mistral": true, "cohere": true, "groq": true, "cerebras": true,
	"perplexity": true, "alibaba": true, "alibaba-cn": true,
	"github-copilot": true, "nvidia": true, "together": true, "fireworks": true,
	// Vendors added after losing tie-breaks to resellers.
	"minimax": true, "minimax-cn": true, "meta": true, "xiaomi": true,
	"amazon": true, "tencent-tokenhub": true, "ibm": true, "bytedance-seed": true,
	"qwen": true, "inception": true, "ai21": true, "baidu": true,
}

// resolveCanonical follows canonical_model_id to the first-party entry; false when the id
// is absent or malformed, or the target is missing or unpriced — then the caller's own
// entry stands.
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
	// CachedTokens is the cached portion of PromptTokens (cache_read_input_tokens),
	// billed at the cache-read rate.
	CachedTokens int
	// CacheWriteTokens is the portion written to cache this turn
	// (cache_creation_input_tokens). Billed at the cache-write rate.
	CacheWriteTokens int
	// ReasoningTokens is visibility-only; output is normally billed at the plain output
	// rate.
	ReasoningTokens int
	// Speed is Anthropic's usage.speed ("fast" bills at 2x base rates).
	Speed string
	// ServiceTier is OpenAI/Gemini's response.service_tier ("flex"=0.5x, "priority"/"fast"=2x).
	ServiceTier string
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

// EstimateCost prices one request in USD. The tier is selected by prompt size and
// applied to the whole request, not per token. Cached and cache-write tokens are
// subtracted from plain input first: PromptTokens is normalized to include them.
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
	if writeRate == 0 && inputRate > 0 {
		ml := strings.ToLower(strings.TrimSpace(p.Model))
		if strings.Contains(ml, "gemini-4") || strings.Contains(ml, "gemini-helium") {
			// Gemini 4 cache-write billing (1.25x base input rate, effective Jan 12, 2027).
			writeRate = inputRate * 1.25
		}
	}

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
	if strings.EqualFold(in.Speed, "fast") {
		total *= 2.0
		source += ":fast"
	} else {
		switch strings.ToLower(strings.TrimSpace(in.ServiceTier)) {
		case "flex":
			total *= 0.5
			source += ":flex"
		case "priority":
			total *= 2.0
			source += ":priority"
		case "fast":
			total *= 2.0
			source += ":fast"
		}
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

// selectTier picks the highest bracket the prompt exceeds; Tiers are sorted
// ascending, and a prompt at or below every bracket bills at base rates.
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

// SetPricingCatalogAt installs rate cards with their fetch instant so restoring from disk
// does not reset the TTL.
func SetPricingCatalogAt(catalog map[string]ModelPrice, fetchedAt time.Time) {
	pricingMu.Lock()
	pricingCache = catalog
	// Rebuild the indexes here too: this is the restart/restore path for them.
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

// GetPricingCatalog returns the live rate-card map, shared not copied: treat it as
// read-only.
func GetPricingCatalog() map[string]ModelPrice {
	pricingMu.RLock()
	defer pricingMu.RUnlock()
	return pricingCache
}

// pricingCachePayload is the persisted rate-card layout: entries plus fetch stamp.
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

// DecodePricingCache parses a persisted envelope; missing entries or fetch stamp are
// rejected so old layouts refresh.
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
