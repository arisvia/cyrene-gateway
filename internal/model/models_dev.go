package model

// models.dev catalog backfill for context_length / max_output metadata a provider's own
// models API omits. Cached in memory; matched exact → lowercase exact → id containment.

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

// ModelsDevURL is the catalog source; var so tests can point it at a mock.
var ModelsDevURL = "https://models.dev/api.json"

const modelsDevCacheTTL = 24 * time.Hour

// ModelsDevEntry is the subset of a models.dev model record we need.
type ModelsDevEntry struct {
	Name    string `json:"name"`
	Family  string `json:"family"`
	Context int    `json:"context"`
	Output  int    `json:"output"`
	// ReleaseDate is models.dev's "release_date" (YYYY-MM-DD), the sole source of
	// the OpenAI `created` field — never synthesized from the fetch time.
	ReleaseDate string `json:"release_date"`
}

var (
	modelsDevMu      sync.RWMutex
	modelsDevCache   map[string]ModelsDevEntry // key: lowercase model id
	modelsDevFetched time.Time
	// modelsDevFetchMu serializes downloads (single-flight); modelsDevMu is only
	// snapshotted under it.
	modelsDevFetchMu sync.Mutex
)

// modelsDevProvider mirrors the per-provider shape of api.json.
type modelsDevProvider struct {
	Name   string `json:"name"`
	Models map[string]struct {
		ID     string `json:"id"`
		Name   string `json:"name"`
		Family string `json:"family"`
		Limit  struct {
			Context int `json:"context"`
			Output  int `json:"output"`
		} `json:"limit"`
		ReleaseDate string `json:"release_date"`
	} `json:"models"`
}

// LoadModelsDevCatalog fetches (or reuses) the models.dev catalog as a
// lowercase-id-keyed map. On fetch failure it returns the stale cache (if
// any) or an error.
func LoadModelsDevCatalog(client *http.Client) (map[string]ModelsDevEntry, time.Time, error) {
	if client == nil {
		// Fail closed: model cannot import provider.SafeHTTPClient (import cycle),
		// so only a caller-supplied SSRF-pinned client may make the request.
		return nil, time.Time{}, fmt.Errorf("models.dev catalog requires an SSRF-pinned HTTP client")
	}

	// Single-flight: without this the TTL check below is a TOCTOU and concurrent
	// callers each download the whole catalog.
	modelsDevFetchMu.Lock()
	defer modelsDevFetchMu.Unlock()

	if !ModelsDevCatalogExpired() {
		modelsDevMu.RLock()
		c, at := modelsDevCache, modelsDevFetched
		modelsDevMu.RUnlock()
		return c, at, nil
	}

	req, err := http.NewRequest("GET", ModelsDevURL, nil)
	if err != nil {
		return modelsDevStale(), ModelsDevFetchedAt(), err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return modelsDevStale(), ModelsDevFetchedAt(), fmt.Errorf("models.dev fetch failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return modelsDevStale(), ModelsDevFetchedAt(), fmt.Errorf("models.dev returned status %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 20*1024*1024))
	if err != nil {
		return modelsDevStale(), ModelsDevFetchedAt(), err
	}

	var providers map[string]modelsDevProvider
	if err := json.Unmarshal(raw, &providers); err != nil {
		return modelsDevStale(), ModelsDevFetchedAt(), fmt.Errorf("models.dev parse failed: %w", err)
	}

	catalog := make(map[string]ModelsDevEntry, 4096)
	// Sorted provider iteration: duplicate ids (with differing release dates) must
	// resolve to the same entry on every fetch, never by map order.
	providerIDs := make([]string, 0, len(providers))
	for id := range providers {
		providerIDs = append(providerIDs, id)
	}
	slices.Sort(providerIDs)
	for _, pid := range providerIDs {
		p := providers[pid]
		for id, m := range p.Models {
			key := strings.ToLower(id)
			if _, dup := catalog[key]; dup {
				continue
			}
			catalog[key] = ModelsDevEntry{
				Name:        m.Name,
				Family:      m.Family,
				Context:     m.Limit.Context,
				Output:      m.Limit.Output,
				ReleaseDate: m.ReleaseDate,
			}
		}
	}

	fetched := time.Now()
	modelsDevMu.Lock()
	modelsDevCache = catalog
	modelsDevFetched = fetched
	modelsDevMu.Unlock()

	// Return the stamp with its catalog: re-reading ModelsDevFetchedAt() later could pair
	// it with a concurrent fetch's time.
	return catalog, fetched, nil
}

func modelsDevStale() map[string]ModelsDevEntry {
	modelsDevMu.RLock()
	defer modelsDevMu.RUnlock()
	return modelsDevCache
}

// modelsDevMatch records how a catalog hit was obtained: a containment hit can be
// a different model ("grok-4" inside "grok-4-fast-reasoning"), so consumers that
// need certainty (release dates, output caps) must reject it.
type modelsDevMatch int

const (
	matchNone modelsDevMatch = iota
	// matchExact: identifier equals a catalog key after prefix stripping or space→dash
	// normalization.
	matchExact
	// matchNameExact: the identifier equals one catalog entry's display name.
	matchNameExact
	// matchContains: one string contains the other. Names and limits only.
	matchContains
)

// LookupModelsDev resolves a model id against the catalog: exact lowercase
// match first, then stripped provider prefix (e.g. "openai/gpt-4o" -> "gpt-4o"),
// then safe fuzzy containment (e.g. modelID contains catalog key).
func LookupModelsDev(catalog map[string]ModelsDevEntry, modelID string) (ModelsDevEntry, bool) {
	entry, match := lookupModelsDev(catalog, modelID)
	return entry, match != matchNone
}

func lookupModelsDev(catalog map[string]ModelsDevEntry, modelID string) (ModelsDevEntry, modelsDevMatch) {
	if len(catalog) == 0 || modelID == "" {
		return ModelsDevEntry{}, matchNone
	}
	lower := strings.ToLower(modelID)
	if e, ok := catalog[lower]; ok {
		return e, matchExact
	}
	// Strip provider prefix (e.g. "openai/gpt-4o" -> "gpt-4o").
	if idx := strings.Index(lower, "/"); idx > 0 {
		if e, ok := catalog[lower[idx+1:]]; ok {
			return e, matchExact
		}
	}
	// Exact stripped dash/space match
	lowerDashed := strings.ReplaceAll(lower, " ", "-")
	if e, ok := catalog[lowerDashed]; ok {
		return e, matchExact
	}
	// Fuzzy containment: longest match wins (min 4 chars); equal-length ties break
	// lexically so map order never decides.
	best, bestKey := ModelsDevEntry{}, ""
	for key, e := range catalog {
		if len(key) < 4 {
			continue
		}
		if !strings.Contains(lower, key) && !strings.Contains(lowerDashed, key) &&
			!(len(lower) >= 6 && strings.Contains(key, lower)) {
			continue
		}
		if len(key) > len(bestKey) || (len(key) == len(bestKey) && key < bestKey) {
			best, bestKey = e, key
		}
	}
	if bestKey != "" {
		return best, matchContains
	}
	// Display-name resolution for opaque ids: exact normalized-name hits win outright;
	// otherwise longest containment (min 4 chars), ties broken by catalog key, not map
	// order.
	nameNorm := lowerDashed
	bestName, bestNameKey, bestNameLen := ModelsDevEntry{}, "", 0
	for key, e := range catalog {
		if e.Name == "" {
			continue
		}
		en := strings.ReplaceAll(strings.ToLower(e.Name), " ", "-")
		if en == nameNorm {
			return e, matchNameExact
		}
		if len(en) >= 4 &&
			(strings.Contains(nameNorm, en) || (len(nameNorm) >= 6 && strings.Contains(en, nameNorm))) &&
			(len(en) > bestNameLen || (len(en) == bestNameLen && key < bestNameKey)) {
			bestName, bestNameKey, bestNameLen = e, key, len(en)
		}
	}
	if bestNameLen > 0 {
		return bestName, matchContains
	}
	return ModelsDevEntry{}, matchNone
}

// ModelsDevOutputLimit returns the advertised max output, or 0 when unknown. Exact
// identifier matches only: the value caps requests, and a fuzzy hit could silently cap
// the wrong model.
func ModelsDevOutputLimit(providerID, modelID string) int {
	modelsDevMu.RLock()
	defer modelsDevMu.RUnlock()
	cat := modelsDevCache
	if len(cat) == 0 {
		return 0
	}
	for _, raw := range []string{providerID + "/" + modelID, modelID} {
		lower := strings.ToLower(raw)
		if e, ok := cat[lower]; ok && e.Output > 0 {
			return e.Output
		}
		if idx := strings.Index(lower, "/"); idx > 0 {
			if e, ok := cat[lower[idx+1:]]; ok && e.Output > 0 {
				return e.Output
			}
		}
		if dashed := strings.ReplaceAll(lower, " ", "-"); dashed != lower {
			if e, ok := cat[dashed]; ok && e.Output > 0 {
				return e.Output
			}
		}
	}
	return 0
}

// LookupModelsDevGlobal resolves a model id or display name against the cached models.dev catalog.
func LookupModelsDevGlobal(identifiers ...string) *ModelMetadata {
	modelsDevMu.RLock()
	defer modelsDevMu.RUnlock()
	cat := modelsDevCache
	if len(cat) == 0 {
		return nil
	}
	for _, raw := range identifiers {
		if raw == "" {
			continue
		}
		e, match := lookupModelsDev(cat, raw)
		if match == matchNone {
			continue
		}
		primaryID := raw
		if len(identifiers) > 0 && identifiers[0] != "" {
			primaryID = identifiers[0]
		}
		// `created` must never come from a containment match: the key may belong to
		// a different model, and a wrong release date is indistinguishable downstream.
		var created int64
		if match != matchContains {
			created = releaseDateToEpoch(e.ReleaseDate)
		}
		return &ModelMetadata{
			ID:            primaryID,
			DisplayName:   e.Name,
			ContextLength: e.Context,
			MaxOutput:     e.Output,
			Family:        e.Family,
			Created:       created,
			FromUpstream:  false,
		}
	}
	return nil
}

// releaseDateToEpoch converts "release_date" to the Unix stamp for OpenAI `created`.
// Unknown dates and the 1970-01-01 placeholder yield 0, which consumers omit.
func releaseDateToEpoch(date string) int64 {
	if date == "" {
		return 0
	}
	t, err := time.Parse("2006-01-02", date)
	if err != nil || t.Year() <= 1970 {
		return 0
	}
	return t.Unix()
}

// SetModelsDevCatalog updates the in-memory models.dev catalog, stamped as just
// fetched. Restoring persisted entries must use SetModelsDevCatalogAt instead.
func SetModelsDevCatalog(catalog map[string]ModelsDevEntry) {
	SetModelsDevCatalogAt(catalog, time.Now())
}

// SetModelsDevCatalogAt installs a catalog with its original fetch instant.
// Priming from disk with "now" would reset the TTL on every boot and the catalog
// would never refresh from upstream again.
func SetModelsDevCatalogAt(catalog map[string]ModelsDevEntry, fetchedAt time.Time) {
	modelsDevMu.Lock()
	modelsDevCache = catalog
	modelsDevFetched = fetchedAt
	modelsDevMu.Unlock()
}

// modelsDevCachePayload is the persisted catalog layout: entries plus fetch stamp.
type modelsDevCachePayload struct {
	FetchedAt time.Time                 `json:"fetched_at"`
	Entries   map[string]ModelsDevEntry `json:"entries"`
}

// EncodeModelsDevCache serializes the catalog for KV storage.
func EncodeModelsDevCache(entries map[string]ModelsDevEntry, fetchedAt time.Time) (string, error) {
	data, err := json.Marshal(modelsDevCachePayload{FetchedAt: fetchedAt, Entries: entries})
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// DecodeModelsDevCache parses a persisted catalog envelope and rejects missing
// entries or fetch timestamps so stale/unrecognized cache layouts are refreshed cleanly.
func DecodeModelsDevCache(raw string) (map[string]ModelsDevEntry, time.Time, error) {
	var payload modelsDevCachePayload
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		return nil, time.Time{}, err
	}
	if payload.Entries == nil || payload.FetchedAt.IsZero() {
		return nil, time.Time{}, fmt.Errorf("malformed models.dev cache payload: fetched_at or entries missing")
	}
	return payload.Entries, payload.FetchedAt, nil
}

// ModelsDevFetchedAt reports the last upstream fetch time; persistence must store
// this instant, not the wall clock, or a reused cache never expires.
func ModelsDevFetchedAt() time.Time {
	modelsDevMu.RLock()
	defer modelsDevMu.RUnlock()
	return modelsDevFetched
}

// ModelsDevCatalogExpired reports whether loading would go to the network: nothing
// cached, or past the TTL.
func ModelsDevCatalogExpired() bool {
	modelsDevMu.RLock()
	defer modelsDevMu.RUnlock()
	return modelsDevCache == nil || time.Since(modelsDevFetched) >= modelsDevCacheTTL
}

// GetModelsDevCatalog returns the live catalog map, shared not copied: treat it as
// read-only. Writers replace the whole map under modelsDevMu; any future in-place edit
// must copy first.
func GetModelsDevCatalog() map[string]ModelsDevEntry {
	modelsDevMu.RLock()
	defer modelsDevMu.RUnlock()
	return modelsDevCache
}
