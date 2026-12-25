package handler

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/arisvia/cyrene-gateway/internal/auth"
	"github.com/arisvia/cyrene-gateway/internal/db"
	"github.com/arisvia/cyrene-gateway/internal/metrics"
	"github.com/arisvia/cyrene-gateway/internal/model"
	"github.com/arisvia/cyrene-gateway/internal/provider"
	"github.com/arisvia/cyrene-gateway/internal/usage"
)

// modelDisplayName returns the catalog label for a model id ("" if absent), which makes
// opaque upstream ids priceable (Qoder "qmodel_latest" → "Qwen4-Max"); served from the KV
// memory cache, no request-path query.
func (s *Server) modelDisplayName(providerID, modelID string) string {
	if s == nil || providerID == "" || modelID == "" {
		return ""
	}
	entry := s.cachedModelEntry(providerID, modelID)
	if entry == nil {
		return ""
	}
	return entry.DisplayName
}

// recordUsage persists a usage entry to the database and publishes a real-time event.
func (s *Server) recordUsage(uc *usageContext, u usage.Usage) {
	if uc == nil {
		return
	}
	usageKnown := u.Known || u.TotalTokens > 0
	if s.Metrics != nil {
		dur := time.Since(uc.StartedAt).Seconds()
		if dur < 0 {
			dur = 0
		}
		var measuredUsage *metrics.Usage
		if usageKnown {
			measuredUsage = &metrics.Usage{
				PromptTokens: u.PromptTokens, CompletionTokens: u.CompletionTokens,
				CachedTokens: u.CachedTokens, ReasoningTokens: u.ReasoningTokens,
			}
		}
		s.Metrics.ObserveRequest(uc.Provider, uc.Model, uc.Endpoint, uc.Status, dur, measuredUsage)
	}
	if s.DB == nil {
		return
	}
	statusStr := "ok"
	if uc.Status == 499 {
		statusStr = "canceled"
	} else if uc.Status >= 400 {
		statusStr = fmt.Sprintf("%d", uc.Status)
	}

	promptTokens := u.PromptTokens
	completionTokens := u.CompletionTokens
	if !usageKnown {
		if len(uc.Prompt) > 0 {
			promptTokens = len(uc.Prompt) / 4
			if promptTokens < 1 {
				promptTokens = 1
			}
		}
		if len(uc.Response) > 0 {
			completionTokens = len(uc.Response) / 4
			if completionTokens < 1 {
				completionTokens = 1
			}
		}
	}

	entry := &db.UsageEntry{
		Provider:         uc.Provider,
		Model:            uc.Model,
		ConnectionID:     uc.ConnectionID,
		APIKey:           uc.APIKey,
		Endpoint:         uc.Endpoint,
		PromptTokens:     promptTokens,
		CompletionTokens: completionTokens,
		Status:           statusStr,
	}
	meta := map[string]any{}
	// Price only upstream-reported tokens from the models.dev rate card — pricing the
	// len/4 display estimate would fabricate invoice-reconciled numbers; priceBasis
	// distinguishes real charge / uncovered model / subscription list-price equivalent.
	priceBasis := "unknown"
	priceSource, priceProvider := "", ""
	// priceVia/priceDisplayName let the panel explain a vendor the channel does not
	// itself publish (rows priced via display name).
	priceVia, priceDisplayName := "", ""
	if usageKnown {
		price, ok := model.LookupPrice(uc.Provider, uc.Model)
		priceVia = "id"
		if !ok && !model.ChannelKnownToCatalog(uc.Provider) {
			// Resolve opaque ids via the provider catalog's display name, but only for
			// channels models.dev has never heard of — rescuing a known channel's
			// unpublished model from the global name index gave openai's "claude-opus-5"
			// a fabricated anthropic price.
			if name := s.modelDisplayName(uc.Provider, uc.Model); name != "" {
				if byName, nameOK := model.LookupPriceByDisplayName(name); nameOK {
					price, ok, priceVia = byName, true, "display_name"
					priceDisplayName = name
					meta["price_display_name"] = name
				}
			}
		}
		if ok {
			res := model.EstimateCost(price, model.CostInput{
				PromptTokens:     u.PromptTokens,
				CompletionTokens: u.CompletionTokens,
				CachedTokens:     u.CachedTokens,
				CacheWriteTokens: u.CacheWriteTokens,
				ReasoningTokens:  u.ReasoningTokens,
				Speed:            u.Speed,
				ServiceTier:      u.ServiceTier,
			})
			if res.Known {
				entry.Cost = res.Cost
				priceSource, priceProvider = res.Source, res.Price.Provider
				meta["price_source"] = res.Source
				meta["price_provider"] = res.Price.Provider
				meta["price_via"] = priceVia
				if res.Tier != nil {
					meta["price_tier_size"] = res.Tier.Size
				}
				// Subscription connections bill flat, so the figure is a list-price
				// equivalent, not spend; the connection's own auth mode decides, not the
				// channel default (api-key on kimi/xai is metered, OAuth on openai is
				// subscription).
				if provider.IsSubscriptionConnection(uc.Provider, uc.AuthType) {
					priceBasis = "subscription_equivalent"
				} else {
					priceBasis = "metered"
				}
			} else {
				meta["price_unknown"] = true
			}
		} else {
			meta["price_unknown"] = true
		}
	} else {
		meta["price_unknown"] = true
	}
	meta["price_basis"] = priceBasis
	if u.CacheWriteTokens > 0 {
		meta["cache_write_tokens"] = u.CacheWriteTokens
	}
	// Key identity rides in meta, not the apiKey column: that column is the grouping key
	// for existing rows and overwriting it would split history.
	if uc.APIKeyID != "" {
		meta["key_id"] = uc.APIKeyID
	}
	if uc.APIKeyName != "" {
		meta["key_name"] = uc.APIKeyName
	}
	if uc.Client != "" {
		meta["client"] = uc.Client
	}
	if uc.ClientVersion != "" {
		meta["client_version"] = uc.ClientVersion
	}
	if !usageKnown {
		meta["usage_missing"] = true
	}
	if u.CachedTokens > 0 {
		meta["cached_tokens"] = u.CachedTokens
	}
	if u.ReasoningTokens > 0 {
		meta["reasoning_tokens"] = u.ReasoningTokens
	}
	if u.Speed != "" {
		meta["speed"] = u.Speed
	}
	if u.ServiceTier != "" {
		meta["service_tier"] = u.ServiceTier
	}
	if len(meta) > 0 {
		b, _ := json.Marshal(meta)
		entry.Meta = string(b)
	}
	if err := s.DB.SaveUsageEntry(entry); err != nil {
		slog.Warn("Failed to record usage", "error", err, "model", uc.Model)
	}
	// Persist to requestDetails table for web UI "请求明细"
	latencyMs := int(time.Since(uc.StartedAt).Milliseconds())
	if latencyMs < 0 {
		latencyMs = 0
	}
	rdID := fmt.Sprintf("%d-%s", nextRequestDetailStamp(), uc.Model)
	rdData := map[string]any{
		"id":               rdID,
		"timestamp":        time.Now().UTC().Format(time.RFC3339),
		"provider":         uc.Provider,
		"model":            uc.Model,
		"connectionId":     uc.ConnectionID,
		"status":           statusStr,
		"promptTokens":     promptTokens,
		"completionTokens": completionTokens,
		"cost":             entry.Cost,
		"latencyMs":        latencyMs,
		"endpoint":         uc.Endpoint,
		"usageKnown":       usageKnown,
		// priceBasis tells the panel whether cost is a real charge, a subscription
		// list-price equivalent, or nothing.
		"priceBasis":    priceBasis,
		"priceSource":   priceSource,
		"priceProvider": priceProvider,
		"priceVia":      priceVia,
	}
	if priceDisplayName != "" {
		rdData["priceDisplayName"] = priceDisplayName
	}
	if uc.Turns > 0 {
		rdData["turns"] = uc.Turns
	}
	if uc.Client != "" {
		rdData["client"] = uc.Client
	}
	if uc.ClientVersion != "" {
		rdData["clientVersion"] = uc.ClientVersion
	}
	// Store the raw UA only when parsing yielded nothing usable (caller-controlled text;
	// the parsed identity covers normal rows).
	if (uc.Client == clientIDOther || uc.Client == clientIDUnknown) && uc.RawUA != "" {
		rdData["clientRaw"] = uc.RawUA
	}
	if uc.Prompt != "" {
		rdData["input"] = uc.Prompt
	}
	if uc.Response != "" {
		rdData["output"] = uc.Response
	}
	if u.CachedTokens > 0 {
		rdData["cachedTokens"] = u.CachedTokens
		// Hit rate is prompt-side: the share of supplied context served from the
		// provider's cache.
		if promptTokens > 0 {
			rdData["cacheHitRate"] = float64(u.CachedTokens) / float64(promptTokens)
		}
	}
	if u.ReasoningTokens > 0 {
		rdData["reasoningTokens"] = u.ReasoningTokens
	}
	if u.Speed != "" {
		rdData["speed"] = u.Speed
	}
	if u.ServiceTier != "" {
		rdData["serviceTier"] = u.ServiceTier
	}
	rdBytes, _ := json.Marshal(rdData)
	if err := s.DB.SaveRequestDetail(&db.RequestDetail{
		ID:           rdID,
		Timestamp:    rdData["timestamp"].(string),
		Provider:     uc.Provider,
		Model:        uc.Model,
		ConnectionID: uc.ConnectionID,
		Status:       statusStr,
		Data:         string(rdBytes),
	}); err != nil {
		slog.Warn("Failed to record request detail", "error", err, "model", uc.Model)
	}

	// Publish real-time event for SSE stream
	if s.Events != nil {
		eventType := "completed"
		if uc.Status >= 400 {
			eventType = "failed"
		}
		s.Events.Publish(RequestEvent{
			RequestID: uc.RequestID,
			Type:      eventType,
			Timestamp: time.Now().UTC().Format(time.RFC3339),
			Provider:  uc.Provider,
			Model:     uc.Model,
			Status:    statusStr,
			Prompt:    promptTokens,
			Compl:     completionTokens,
			Endpoint:  uc.Endpoint,
			Client:    uc.Client,
			LatencyMs: int64(latencyMs),
		})
	}
}

// recordReadFailure books unreadable-body turns (usually client hangup → 499, since the
// upstream request is bound to the client context) — the row must land because tokens may
// already be billed.
func (s *Server) recordReadFailure(r *http.Request, uc *usageContext, u usage.Usage) {
	if uc == nil {
		return
	}
	if r != nil && r.Context().Err() != nil {
		uc.Status = 499
	} else {
		uc.Status = http.StatusBadGateway
	}
	s.recordUsage(uc, u)
}

func (s *Server) accountRoutingStrategy() string {
	if s == nil || s.DB == nil {
		return provider.RoutingStrategyAffinity
	}
	settings, err := s.DB.GetSettings()
	if err != nil || settings == nil || settings.AccountRoutingStrategy == "" {
		return provider.RoutingStrategyAffinity
	}
	return settings.AccountRoutingStrategy
}

// selectAvailableConnection picks by priority, cooldown, model locks, quota and the
// configured strategy (session affinity for warm KV caches vs round-robin quota spread).
func (s *Server) selectAvailableConnection(conns []model.ProviderConnection, modelName string, excludeIDs map[string]bool, sessionKey string) *model.ProviderConnection {
	return provider.SelectCredentialByStrategy(conns, modelName, excludeIDs, s.quotaChecker(), sessionKey, s.accountRoutingStrategy())
}

// requestSessionKey resolves the affinity key by priority: explicit client/gateway
// header, then allowlisted token-validated agent headers, then the tenant-scoped content
// fingerprint.
func requestSessionKey(r *http.Request, rawBody []byte) string {
	if v := r.Header.Get("X-Cyrene-Session-ID"); v != "" {
		return provider.BoundSessionKey(v)
	}
	var m map[string]any
	if len(rawBody) > 0 {
		_ = json.Unmarshal(rawBody, &m)
	}
	return resolveSessionKey(r, m)
}

// resolveSessionKey is requestSessionKey for an already parsed body (Anthropic or OpenAI
// shape).
func resolveSessionKey(r *http.Request, bodyMap map[string]any) string {
	if v := r.Header.Get("X-Cyrene-Session-ID"); v != "" {
		return provider.BoundSessionKey(v)
	}
	if k := provider.SessionKeyFromBodyMap(bodyMap); k != "" {
		return k
	}
	if k := provider.SessionKeyFromHeaders(r.Header); k != "" {
		return k
	}
	return provider.SessionKeyFromContentFallback(bodyMap, sessionScope(r))
}

// sessionScope isolates fingerprints per tenant: API key id, or port-stripped client IP
// in open mode (ephemeral reconnect ports must not re-key conversations).
func sessionScope(r *http.Request) string {
	if keyObj := auth.APIKeyFromContext(r.Context()); keyObj != nil {
		return "k:" + keyObj.ID
	}
	return "ip:" + auth.ClientIP(r.RemoteAddr)
}
