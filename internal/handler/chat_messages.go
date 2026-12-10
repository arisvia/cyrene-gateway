package handler

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/arisvia/cyrene-gateway/internal/auth"
	"github.com/arisvia/cyrene-gateway/internal/cache"
	"github.com/arisvia/cyrene-gateway/internal/db"
	"github.com/arisvia/cyrene-gateway/internal/model"
	"github.com/arisvia/cyrene-gateway/internal/provider"
	"github.com/arisvia/cyrene-gateway/internal/rtk"
	"github.com/arisvia/cyrene-gateway/internal/translator"
	"github.com/arisvia/cyrene-gateway/internal/usage"
)

// Literal keys used to gate JSON decoding on the SSE passthrough path. Most
// streamed lines carry neither, so a byte scan avoids two full unmarshals per
// line without changing which lines get parsed.
var (
	usageKey     = []byte(`"usage"`)
	deltaKey     = []byte(`"delta"`)
	newlineBytes = []byte("\n")
)

// handleMessages implements the Anthropic-compatible /v1/messages passthrough endpoint.
func (s *Server) handleMessages(w http.ResponseWriter, r *http.Request) {
	// Read the raw body for passthrough
	bodyBytes, err := readRequestBody(r)
	if err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "failed to read request body")
		return
	}

	var reqBody map[string]any
	if err := json.Unmarshal(bodyBytes, &reqBody); err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}

	modelStr, _ := reqBody["model"].(string)
	if modelStr == "" {
		writeAnthropicError(w, http.StatusBadRequest, "missing model")
		return
	}

	// Support inline @cg-* / @ocr-* directives and model(effort) suffixes on /v1/messages.
	// Always scrub reasoning_effort from reqBody so native Anthropic passthrough never leaks it.
	dirRes := provider.ScrubDirectivesFromOpenAIBody(reqBody)
	delete(reqBody, "reasoning_effort")
	if dirRes.Model != "" {
		modelStr = dirRes.Model
		reqBody["model"] = modelStr
	}
	cleanModel, modelEffort := provider.ExtractModelReasoningEffort(modelStr)
	if modelEffort != "" {
		modelStr = cleanModel
		reqBody["model"] = modelStr
	}
	effortOverride := dirRes.ReasoningEffort
	if effortOverride == "" {
		effortOverride = modelEffort
	}
	if dirRes.HasOverrides || modelEffort != "" {
		if updated, err := json.Marshal(reqBody); err == nil {
			bodyBytes = updated
		}
	}

	keyObj := auth.APIKeyFromContext(r.Context())
	if !keyAllowsModel(keyObj, modelStr) {
		writeAnthropicError(w, http.StatusForbidden, fmt.Sprintf("model '%s' is not allowed for this API key", modelStr))
		return
	}

	// Inject per-key system prompt context pre-cache
	if keyObj != nil && keyObj.SystemPrompt != "" {
		rtk.InjectSystemPrompt(reqBody, "anthropic", keyObj.SystemPrompt)
		if updated, err := json.Marshal(reqBody); err == nil {
			bodyBytes = updated
		}
	}
	stream, _ := reqBody["stream"].(bool)
	// Resolve the affinity key BEFORE any via-chat delegation and stamp it on
	// the request header: the translated OpenAI body drops every session field,
	// so the header is the only carrier into the combo and adapter pipelines.
	// The layered resolver also covers clients (pi, opencode, ...) that carry no
	// session field or header at all.
	sessionKey := resolveSessionKey(r, reqBody)
	if sessionKey != "" && r.Header.Get("X-Cyrene-Session-ID") == "" {
		r.Header.Set("X-Cyrene-Session-ID", sessionKey)
	}
	// If model is a combo, route via Chat Completions adapter
	if _, isCombo := provider.ResolveCombo(modelStr, s.DB); isCombo {
		s.handleMessagesViaChat(w, r, reqBody, modelStr, stream, effortOverride)
		return
	}

	// Resolve model
	modelInfo, err := provider.ResolveModel(modelStr, s.DB)
	if err != nil || modelInfo.Provider == "" {
		writeAnthropicError(w, http.StatusNotFound, fmt.Sprintf("cannot resolve model: %s", modelStr))
		return
	}
	if provider.IsModelDisabled(modelStr, s.DB) || provider.IsModelDisabled(modelInfo.Provider+"/"+modelInfo.Model, s.DB) {
		writeAnthropicError(w, http.StatusForbidden, fmt.Sprintf("model is disabled: %s", modelStr))
		return
	}
	// Phase: Response Cache check
	var settings *db.Settings
	if s.DB != nil {
		settings, _ = s.DB.GetSettings()
	}
	cacheEnabled := settings != nil && settings.ResponseCacheEnabled && s.Cache != nil
	var cacheKey string
	if cacheEnabled && !cache.ShouldBypass(r.Header) {
		eligible, key, err := cache.IsEligible("messages", bodyBytes, settings.ResponseCacheAll)
		if err == nil && eligible {
			cacheKey = key
			if entry, hit := s.Cache.Get(key); hit {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("X-Cyrene-Cache", "HIT")
				if entry.ServedModel != "" {
					w.Header().Set("X-Cyrene-Served-Model", entry.ServedModel)
				}
				w.WriteHeader(entry.StatusCode)
				w.Write(entry.Body)
				return
			}
		}
	}

	if cacheKey != "" {
		w.Header().Set("X-Cyrene-Cache", "MISS")
		rec := cache.NewRecorder(w)
		defer func() {
			if r := recover(); r != nil {
				panic(r)
			}
			if rec.ShouldCache() {
				ttl := time.Duration(settings.ResponseCacheTTL) * time.Second
				if ttl <= 0 {
					ttl = time.Hour
				}
				servedModel := rec.Header().Get("X-Cyrene-Served-Model")
				tokens := rec.ExtractTokens()
				s.Cache.Set(cacheKey, rec.StatusCode(), rec.HeaderMap(), rec.BodyBytes(), ttl, servedModel, tokens)
			}
		}()
		w = rec
	}

	providerInfo, ok := provider.GetProvider(modelInfo.Provider)
	if !ok {
		writeAnthropicError(w, http.StatusNotFound, fmt.Sprintf("unknown provider: %s", modelInfo.Provider))
		return
	}
	// If the provider does not support native Anthropic Messages API (e.g. Qoder, Antigravity, OpenAI, DeepSeek),
	// delegate directly to handleMessagesViaChat BEFORE selecting a connection.
	// Calling selectAvailableConnection here and then again in handleSingleModelChat advances
	// the round-robin counter twice per request, collapsing equal-priority load balancing.
	if providerInfo.APIType != "anthropic" || provider.IsQoder(modelInfo.Provider) || modelInfo.Provider == "antigravity" {
		s.handleMessagesViaChat(w, r, reqBody, modelStr, stream, effortOverride)
		return
	}

	conns, err := s.DB.ListConnectionsByProvider(modelInfo.Provider)
	if err != nil || len(conns) == 0 {
		writeAnthropicError(w, http.StatusNotFound, fmt.Sprintf("no active credentials for provider: %s", modelInfo.Provider))
		return
	}

	nativeConns, hasNonNativeActive := filterNativeTargetConnections(providerInfo, conns, "anthropic")
	if len(nativeConns) == 0 {
		s.handleMessagesViaChat(w, r, reqBody, modelStr, stream, effortOverride)
		return
	}

	// Only native Anthropic credentials enter the passthrough pool; non-native
	// credentials stay untouched in case all native accounts fail over below.
	conn := s.selectAvailableConnection(nativeConns, modelInfo.Model, nil, sessionKey)
	if conn == nil {
		if hasNonNativeActive {
			s.handleMessagesViaChat(w, r, reqBody, modelStr, stream, effortOverride)
			return
		}
		setPoolRetryAfter(w, nativeConns)
		writeAnthropicError(w, http.StatusServiceUnavailable, fmt.Sprintf("all accounts rate-limited for provider: %s", modelInfo.Provider))
		return
	}
	s.tryRefreshToken(conn)

	// Keep an unmutated copy before rewriting model/TokenSaver/cache_control in
	// case every native Anthropic account fails over and delegates via Chat.
	fallbackReqBody := reqBody
	if hasNonNativeActive {
		fallbackReqBody = cloneJSONMap(reqBody)
	}

	// Body preparation is account-independent: mutate and marshal once.
	reqBody["model"] = modelInfo.Model
	if effortOverride != "" {
		if _, hasThinking := reqBody["thinking"]; !hasThinking {
			translator.ApplyClaudeThinkingEffort(reqBody, modelInfo.Model, effortOverride)
		}
	}

	// Strip output_config.format for non-official Anthropic endpoints to prevent 400 Bad Request
	// (Claude Code sends output_config.format json_schema for session titles which third-party gateways reject)
	if modelInfo.Provider != "anthropic" && modelInfo.Provider != "claude" {
		if oc, ok := reqBody["output_config"].(map[string]any); ok {
			delete(oc, "format")
			if len(oc) == 0 {
				delete(reqBody, "output_config")
			}
		}
	}

	s.applyTokenSaver(reqBody, "anthropic", modelInfo.Provider, modelStr, modelInfo.Model, r)
	s.applyLoopGuard(reqBody, bodyBytes, "anthropic", modelInfo.Provider, modelStr, modelInfo.Model, reqBody["tools"] != nil)
	if s.autoPromptCacheEnabled() {
		translator.AutoInjectClaudeCacheControl(reqBody, true)
	}
	translatedBody, _ := json.Marshal(reqBody)

	// Walk the account pool: an account-scoped failure (429/quota/5xx/transport)
	// retries on the next account instead of failing the client — parity with the
	// chat pipeline's failover loop.
	tried := map[string]bool{conn.ID: true}
	var lastStatus int
	var lastBody []byte
	for cur := conn; cur != nil; {
		retryable, status, body := s.attemptMessagesPassthrough(w, r, reqBody, translatedBody, modelInfo, providerInfo, cur, stream)
		if !retryable {
			// Either the response was proxied or a terminal error was written.
			return
		}
		lastStatus, lastBody = status, body
		if provider.CheckFallbackError(status, string(body), cur.Data.BackoffLevel).IsModelSaturation {
			slog.Warn("Upstream model saturated across accounts, stopping failover loop",
				slog.String("provider", modelInfo.Provider),
				slog.String("model", modelInfo.Model),
				slog.Int("status", status),
			)
			break
		}
		slog.Warn("Messages account unavailable, failing over to the next one",
			slog.String("provider", modelInfo.Provider),
			slog.String("model", modelInfo.Model),
			slog.String("connection", cur.ID),
			slog.Int("status", status),
		)
		s.publishRequestEvent(r, RequestEvent{Type: "fallback", Provider: modelInfo.Provider, Model: modelInfo.Model, Status: "fallback", Endpoint: resolveRequestEndpoint(r, "/v1/messages")})
		next := s.selectAvailableConnection(nativeConns, modelInfo.Model, tried, sessionKey)
		if next != nil {
			tried[next.ID] = true
			s.tryRefreshToken(next)
		}
		cur = next
	}
	if hasNonNativeActive {
		s.handleMessagesViaChat(w, r, fallbackReqBody, modelStr, stream, effortOverride)
		return
	}
	if lastStatus == 0 {
		setPoolRetryAfter(w, nativeConns)
		writeAnthropicError(w, http.StatusServiceUnavailable, fmt.Sprintf("no eligible accounts for provider: %s", modelInfo.Provider))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(lastStatus)
	w.Write(wrapErrorWithHint(lastStatus, lastBody, modelInfo.Provider))
}

// attemptMessagesPassthrough executes one native Anthropic Messages passthrough
// on a single account. retryable=true means the account failed in a way another
// account might not repeat (quota, throttle, transport) and NOTHING was written
// to w, so the caller may try the next account. retryable=false means the
// response is complete — proxied to the client or a terminal error written.
func (s *Server) attemptMessagesPassthrough(
	w http.ResponseWriter,
	r *http.Request,
	reqBody map[string]any,
	translatedBody []byte,
	modelInfo model.ModelInfo,
	providerInfo provider.ProviderInfo,
	conn *model.ProviderConnection,
	stream bool,
) (retryable bool, status int, errBody []byte) {
	baseURL, _ := effectiveProviderTarget(providerInfo, conn)

	// Phase 30: resolve transport for URL building + auth injection.
	transport := provider.ResolveTransport(providerInfo, baseURL, "anthropic", conn)
	targetURL := provider.BuildTransportURL(transport, modelInfo.Model, stream)
	if targetURL == "" {
		targetURL = strings.TrimRight(baseURL, "/") + "/v1/messages"
	}

	upstreamReq, err := http.NewRequestWithContext(r.Context(), "POST", targetURL, bytes.NewReader(translatedBody))
	if err != nil {
		writeAnthropicError(w, http.StatusInternalServerError, "failed to create upstream request")
		return
	}

	for k, v := range transport.Headers {
		upstreamReq.Header.Set(k, v)
	}
	// Forward Anthropic-specific client headers if present
	if v := r.Header.Get("anthropic-version"); v != "" && upstreamReq.Header.Get("anthropic-version") == "" {
		upstreamReq.Header.Set("anthropic-version", v)
	}
	if v := r.Header.Get("anthropic-beta"); v != "" && upstreamReq.Header.Get("anthropic-beta") == "" {
		upstreamReq.Header.Set("anthropic-beta", v)
	}
	if stream {
		upstreamReq.Header.Set("Accept", "text/event-stream")
	}
	creds := provider.ResolveCredentials(conn, modelInfo.Provider, modelInfo.Model)
	provider.ApplyAuth(upstreamReq, transport, creds)
	upstreamReq.Header.Set("Content-Type", "application/json")
	slog.Info("Messages passthrough",
		slog.String("model", modelInfo.Model),
		slog.String("provider", modelInfo.Provider),
		slog.Bool("stream", stream),
	)
	start := time.Now()
	endpoint := resolveRequestEndpoint(r, "/v1/messages")
	s.publishRequestEvent(r, RequestEvent{Type: "routing", Provider: modelInfo.Provider, Model: modelInfo.Model, Endpoint: endpoint, Status: "routing"})

	clientTimeout := 5 * time.Minute
	if stream {
		clientTimeout = 0
	}
	client := s.getHTTPClient(clientTimeout)
	resp, err := client.Do(upstreamReq)
	if err != nil {
		if r.Context().Err() != nil {
			// The client hung up: never cool down an account (and cascade the
			// failover walk) for a cancellation that no account caused.
			return false, 0, nil
		}
		msg := sanitizeTransportError(err)
		slog.Error("Messages upstream request failed", "error", msg, "provider", modelInfo.Provider)
		provider.ApplyErrorState(conn, http.StatusBadGateway, msg)
		s.DB.UpdateConnectionHealth(conn.ID, conn.Data)
		return true, http.StatusBadGateway, []byte("upstream request failed: " + msg)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		slog.Warn("Messages upstream error response", "status", resp.StatusCode, "provider", modelInfo.Provider, "body", string(errBody))
		provider.ApplyErrorState(conn, resp.StatusCode, string(errBody))
		s.DB.UpdateConnectionHealth(conn.ID, conn.Data)

		latencyMs := int(time.Since(start).Milliseconds())
		if latencyMs < 0 {
			latencyMs = 0
		}
		statusStr := fmt.Sprintf("%d", resp.StatusCode)
		rdID := fmt.Sprintf("%d-%s", nextRequestDetailStamp(), modelInfo.Model)
		rdData := map[string]any{
			"id":           rdID,
			"timestamp":    time.Now().UTC().Format(time.RFC3339),
			"provider":     modelInfo.Provider,
			"model":        modelInfo.Model,
			"connectionId": conn.ID,
			"status":       statusStr,
			"latencyMs":    latencyMs,
			"endpoint":     endpoint,
			"client":       detectClientAgent(r),
			"error":        string(errBody),
			"turns":        countTurnsRaw(reqBody),
			"input":        extractAnthropicPrompt(reqBody),
		}
		rdBytes, _ := json.Marshal(rdData)
		_ = s.DB.SaveRequestDetail(&db.RequestDetail{
			ID:           rdID,
			Timestamp:    rdData["timestamp"].(string),
			Provider:     modelInfo.Provider,
			Model:        modelInfo.Model,
			ConnectionID: conn.ID,
			Status:       statusStr,
			Data:         string(rdBytes),
		})
		if s.Metrics != nil {
			s.Metrics.ObserveRequest(modelInfo.Provider, modelInfo.Model, endpoint, resp.StatusCode, time.Since(start).Seconds(), nil)
		}
		s.publishRequestEvent(r, RequestEvent{Type: "request", Provider: modelInfo.Provider, Model: modelInfo.Model, Status: statusStr, Endpoint: endpoint, LatencyMs: int64(latencyMs)})

		// Account-scoped failures (quota exhausted, throttled, upstream 5xx)
		// are worth another account; request-scoped 4xx are terminal.
		if provider.CheckFallbackError(resp.StatusCode, string(errBody), conn.Data.BackoffLevel).ShouldFallback {
			return true, resp.StatusCode, errBody
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(resp.StatusCode)
		w.Write(wrapErrorWithHint(resp.StatusCode, errBody, modelInfo.Provider))
		return false, 0, nil
	}

	provider.ResetAccountState(conn)
	s.DB.UpdateConnectionHealth(conn.ID, conn.Data)

	prompt := extractAnthropicPrompt(reqBody)
	apiKeyID, apiKeyName := extractRequestAPIKeyIdentity(r)
	uc := &usageContext{
		Client:        detectClientAgent(r),
		ClientVersion: detectClientVersion(r),
		RawUA:         rawUserAgent(r),
		RequestID:     ensureRequestID(r),
		Provider:      modelInfo.Provider,
		Model:         modelInfo.Model,
		ConnectionID:  conn.ID,
		APIKey:        extractRequestAPIKey(r),
		APIKeyID:      apiKeyID,
		APIKeyName:    apiKeyName,
		Endpoint:      endpoint,
		StartedAt:     start,
		Status:        resp.StatusCode,
		Prompt:        prompt,
		Turns:         countTurnsRaw(reqBody),
	}
	// For Anthropic passthrough, stream directly without translation
	if stream {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache, no-transform")
		w.Header().Set("Connection", "keep-alive")
		w.Header().Set("X-Accel-Buffering", "no")
		w.WriteHeader(http.StatusOK)

		flusher, ok := w.(http.Flusher)
		if !ok {
			s.copyMessagesStreamNoFlusher(w, r, resp, uc)
			return
		}
		flusher.Flush()

		stallReader := provider.NewStallTimeoutReader(resp.Body, provider.DefaultStreamStallTimeout)
		defer stallReader.Close()
		scanner := bufio.NewScanner(stallReader)
		scanner.Buffer(make([]byte, 0, 64*1024), maxSSELineBytes)
		var totalUsage usage.Usage
		var outBuilder strings.Builder
		var totalStreamChars int
		ctx := r.Context()

		for scanner.Scan() {
			select {
			case <-ctx.Done():
				if uc != nil {
					uc.Status = 499
					uc.Response = outBuilder.String()
				}
				if totalUsage.TotalTokens > 0 {
					s.recordUsage(uc, totalUsage)
				} else {
					estimatedPrompt := len(translatedBody) / 4
					if estimatedPrompt < 1 {
						estimatedPrompt = 1
					}
					complTokens := totalStreamChars / 4
					if complTokens < 1 && outBuilder.Len() > 0 {
						complTokens = outBuilder.Len() / 4
					}
					s.recordUsage(uc, usage.Usage{
						PromptTokens:     estimatedPrompt,
						CompletionTokens: complTokens,
						TotalTokens:      estimatedPrompt + complTokens,
					})
				}
				return
			default:
			}
			line := scanner.Bytes()
			if data, _, ok0 := translator.ParseSSEDataLine(line); ok0 {
				// Most lines are content_block_delta and carry no usage at all.
				// Parsing every line twice was the dominant cost of this loop on
				// long streams. Both keys are literal in the payload, so a byte
				// scan gates the full unmarshal without changing behaviour.
				if bytes.Contains(data, usageKey) {
					if u := usage.ExtractFromClaudeSSE(data); u.TotalTokens > 0 {
						if u.PromptTokens > 0 {
							totalUsage.PromptTokens = u.PromptTokens
						}
						if u.CompletionTokens > 0 {
							totalUsage.CompletionTokens = u.CompletionTokens
						}
						if u.CachedTokens > 0 {
							totalUsage.CachedTokens = u.CachedTokens
						}
						// Cache-creation tokens ride inside PromptTokens but bill at
						// the cache-write rate. Dropping them here made every
						// streamed cache-writing turn under-bill by the difference
						// between the two rates (opus-5: $5.00 vs $6.25 per M).
						if u.CacheWriteTokens > 0 {
							totalUsage.CacheWriteTokens = u.CacheWriteTokens
						}
						totalUsage.TotalTokens = totalUsage.PromptTokens + totalUsage.CompletionTokens
					}
				}
				if bytes.Contains(data, deltaKey) {
					var ev struct {
						Type  string `json:"type"`
						Delta struct {
							Type string `json:"type"`
							Text string `json:"text"`
						} `json:"delta"`
					}
					if err := json.Unmarshal(data, &ev); err == nil && ev.Delta.Text != "" {
						totalStreamChars += len(ev.Delta.Text)
						if outBuilder.Len() < 16384 {
							outBuilder.WriteString(ev.Delta.Text)
						}
					}
				}
			}
			w.Write(line)
			w.Write(newlineBytes)
			flusher.Flush()
		}
		if scanErr := scanner.Err(); scanErr != nil {
			slog.Warn("Messages passthrough SSE scan error", "error", scanErr, "model", modelInfo.Model)
			if uc != nil {
				// A read interrupted by the client hanging up is a cancellation,
				// not an upstream fault; only a genuine scan error is a 502.
				if ctx.Err() != nil {
					uc.Status = 499
				} else {
					uc.Status = http.StatusBadGateway
					// Without a terminal frame the client only sees the stream stop
					// and cannot distinguish truncation from a clean end.
					fmt.Fprintf(w, "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"api_error\",\"message\":%q}}\n\n", scanErr.Error())
					flusher.Flush()
				}
			}
		}
		uc.Response = outBuilder.String()
		if totalUsage.TotalTokens > 0 {
			s.recordUsage(uc, totalUsage)
		} else {
			// Always account: a pure tool_use stream or a truncation before any
			// text still consumed prompt tokens. Estimate from what was captured.
			estimatedPrompt := len(translatedBody) / 4
			if estimatedPrompt < 1 {
				estimatedPrompt = 1
			}
			complTokens := totalStreamChars / 4
			if complTokens < 1 {
				complTokens = outBuilder.Len() / 4
			}
			s.recordUsage(uc, usage.Usage{
				PromptTokens:     estimatedPrompt,
				CompletionTokens: complTokens,
				TotalTokens:      estimatedPrompt + complTokens,
			})
		}
	} else {
		respBody, err := io.ReadAll(resp.Body)
		if err != nil {
			s.recordReadFailure(r, uc, usage.Usage{})
			writeAnthropicError(w, http.StatusBadGateway, "failed to read upstream response")
			return
		}
		var anthropicResp struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		}
		if err := json.Unmarshal(respBody, &anthropicResp); err == nil {
			var sb strings.Builder
			for _, c := range anthropicResp.Content {
				if c.Type == "text" || c.Text != "" {
					if sb.Len() > 0 {
						sb.WriteString("\n")
					}
					sb.WriteString(c.Text)
				}
			}
			uc.Response = sb.String()
		}
		u := usage.ExtractFromClaude(respBody)
		if u.TotalTokens > 0 {
			s.recordUsage(uc, u)
		} else {
			// Always account: a pure tool_use turn or a truncation before any
			// text still consumed prompt tokens. recordUsage estimates from the
			// prompt/response when usage is unknown, so the row never vanishes.
			s.recordUsage(uc, usage.Usage{})
		}
		// Copy headers and body (strip hop-by-hop)
		for key, values := range resp.Header {
			if isHopByHopHeader(key) {
				continue
			}
			for _, v := range values {
				w.Header().Add(key, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		w.Write(respBody)
	}

	return false, 0, nil
}

// copyMessagesStreamNoFlusher handles the rare ResponseWriter without a Flusher:
// copy the raw Anthropic SSE, but still parse and account for it. A bare
// io.Copy+return used to drop the usage row entirely.
func (s *Server) copyMessagesStreamNoFlusher(w http.ResponseWriter, r *http.Request, resp *http.Response, uc *usageContext) {
	body, _ := io.ReadAll(resp.Body)
	var totalUsage usage.Usage
	var text strings.Builder
	for _, line := range bytes.Split(body, newlineBytes) {
		data, _, ok0 := translator.ParseSSEDataLine(line)
		if !ok0 {
			continue
		}
		if bytes.Contains(data, usageKey) {
			if u := usage.ExtractFromClaudeSSE(data); u.TotalTokens > 0 {
				if u.PromptTokens > 0 {
					totalUsage.PromptTokens = u.PromptTokens
				}
				if u.CompletionTokens > 0 {
					totalUsage.CompletionTokens = u.CompletionTokens
				}
				if u.CachedTokens > 0 {
					totalUsage.CachedTokens = u.CachedTokens
				}
				if u.CacheWriteTokens > 0 {
					totalUsage.CacheWriteTokens = u.CacheWriteTokens
				}
				totalUsage.TotalTokens = totalUsage.PromptTokens + totalUsage.CompletionTokens
			}
		}
		if bytes.Contains(data, deltaKey) {
			var ev struct {
				Delta struct {
					Text string `json:"text"`
				} `json:"delta"`
			}
			if err := json.Unmarshal(data, &ev); err == nil && ev.Delta.Text != "" && text.Len() < 16384 {
				text.WriteString(ev.Delta.Text)
			}
		}
	}
	if uc != nil {
		if r.Context().Err() != nil {
			uc.Status = 499
		}
		uc.Response = text.String()
	}
	s.recordUsage(uc, totalUsage)
	_, _ = w.Write(body)
}
