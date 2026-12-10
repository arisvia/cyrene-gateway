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

// modelDisplayName returns the human-readable name a provider's catalog labels a
// model id with, or "" when the catalog has no entry for it.
//
// This is what makes an opaque upstream id priceable: Qoder routes under
// "qmodel_latest" and labels it "Qwen4-Max", which is a real models.dev entry.
// The catalog read is served from the KV memory cache, so it costs no query on
// the request path.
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
	// Price the request from the models.dev rate card. Only token counts the
	// upstream actually reported are billable: the len/4 fallback above is a
	// display estimate, and pricing it would put a fabricated number in the one
	// column operators reconcile against a provider invoice.
	//
	// priceBasis is what the panel needs to tell three very different zeroes
	// apart: a real charge, a model no catalog covers, and a subscription
	// channel where the computed figure is a list-price equivalent rather than
	// money anyone spent.
	priceBasis := "unknown"
	priceSource, priceProvider := "", ""
	// priceVia and priceDisplayName are what let the panel explain an unexpected
	// vendor: a row priced through a display name resolves to a rate card the
	// channel does not itself publish, so the request detail has to say so.
	priceVia, priceDisplayName := "", ""
	if usageKnown {
		price, ok := model.LookupPrice(uc.Provider, uc.Model)
		priceVia = "id"
		if !ok && !model.ChannelKnownToCatalog(uc.Provider) {
			// An opaque upstream id ("qmodel_latest") means nothing to models.dev,
			// but the provider's catalog labels it with the real model name
			// ("Qwen4-Max"), which is a genuine entry. Without this, every Qoder
			// request prices as unknown.
			//
			// Only for a channel models.dev has never heard of. A channel it knows
			// is expected to answer for its own models and only its own, so a model
			// it does not publish is a routing mistake: rescuing that from a global
			// name index gave openai's "claude-opus-5" a confident anthropic price,
			// which is exactly the fabricated number this module refuses to write.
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
				// A subscription connection bills a flat fee, so this figure is
				// what the same tokens would have cost at the vendor's list price.
				// It is useful for comparing channels and useless as a spend
				// figure, so the row has to say which it is.
				//
				// The connection's own auth mode decides, not the channel's
				// default: an api-key on kimi or xai is metered, and an OAuth
				// connection on openai is the ChatGPT subscription.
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
	// Key identity rides in meta, not in the apiKey column: the column holds the
	// secret and is the grouping key for existing rows, so overwriting it would
	// split history. The id is stable, the name is a label that may be edited.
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
		// Tells the panel which kind of number `cost` is: a real charge, a
		// list-price equivalent on a subscription channel, or nothing.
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
	// Keep the raw UA when parsing yielded nothing usable, so the row can still
	// be explained. Stored only in that case: it is caller-controlled text and
	// the parsed identity already covers every normal row.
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
		// Hit rate is prompt-side: the share of supplied context that the
		// provider served from its cache instead of re-reading.
		if promptTokens > 0 {
			rdData["cacheHitRate"] = float64(u.CachedTokens) / float64(promptTokens)
		}
	}
	if u.ReasoningTokens > 0 {
		rdData["reasoningTokens"] = u.ReasoningTokens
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

// recordReadFailure accounts for a turn whose upstream body could not be read.
// The upstream request is bound to the client context, so a mid-read failure is
// usually the client hanging up (499), not an upstream fault (502). Either way
// the upstream may already have generated and billed tokens, so the row must
// land — with whatever usage was captured, or the prompt/response estimate.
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

// selectAvailableConnection picks the best connection using priority, cooldown,
// model locks, quota, and the configured multi-account scheduling strategy
// (session affinity for warm KV caches vs balanced round-robin quota spread).
func (s *Server) selectAvailableConnection(conns []model.ProviderConnection, modelName string, excludeIDs map[string]bool, sessionKey string) *model.ProviderConnection {
	return provider.SelectCredentialByStrategy(conns, modelName, excludeIDs, s.quotaChecker(), sessionKey, s.accountRoutingStrategy())
}

// requestSessionKey resolves the affinity key for a request. Layered priority:
// an explicit client hint or gateway header wins, then a session-semantic agent
// header (allowlisted, token-validated), and only if the client carries no id
// at all does the tenant-scoped content fingerprint pin the conversation.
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

// resolveSessionKey is requestSessionKey for an already parsed request body
// (Anthropic or OpenAI shape).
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

// sessionScope isolates content fingerprints per tenant: the authenticating
// API key id, or the client address (port stripped — agents reconnect from new
// ephemeral ports, which must not re-key their own conversations) in open mode.
func sessionScope(r *http.Request) string {
	if keyObj := auth.APIKeyFromContext(r.Context()); keyObj != nil {
		return "k:" + keyObj.ID
	}
	return "ip:" + auth.ClientIP(r.RemoteAddr)
}
