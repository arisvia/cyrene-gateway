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

// Literal keys gate JSON decoding on the SSE passthrough path: most lines carry neither,
// so a byte scan avoids two full unmarshals per line.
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
	if err := unmarshalJSONNoDupKeys(bodyBytes, &reqBody); err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}

	modelStr, _ := reqBody["model"].(string)
	if modelStr == "" {
		writeAnthropicError(w, http.StatusBadRequest, "missing model")
		return
	}

	// Support @cg-*/@ocr-* directives and model(effort) suffixes; always scrub
	// reasoning_effort so native Anthropic passthrough never leaks it.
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
	// Resolve and stamp the affinity key BEFORE via-chat delegation: the translated
	// OpenAI body drops session fields, so the header is the only carrier into the
	// combo/adapter pipelines (the layered resolver also covers clients with no session
	// field at all).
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
	// Non-native providers delegate to handleMessagesViaChat BEFORE selecting a
	// connection: selecting here and again in handleSingleModelChat would advance
	// round-robin twice per request and collapse equal-priority balancing.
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

	// Only native credentials enter the passthrough pool; non-native ones stay untouched
	// for the via-Chat fallback below.
	conn := s.selectAvailableConnection(nativeConns, modelInfo.Model, nil, sessionKey)
	if conn == nil {
		if hasNonNativeActive {
			s.handleMessagesViaChat(w, r, reqBody, modelStr, stream, effortOverride)
			return
		}
		setPoolRetryAfterForModel(w, nativeConns, modelInfo.Model)
		writeAnthropicError(w, http.StatusServiceUnavailable, fmt.Sprintf("all accounts rate-limited for provider: %s", modelInfo.Provider))
		return
	}
	s.tryRefreshToken(conn)

	// Keep an unmutated copy before model/TokenSaver/cache_control rewrites for the
	// via-Chat fallback.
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
	translator.SanitizeClaude56Request(reqBody, modelInfo.Model)

	// Strip output_config.format on third-party endpoints: Claude Code's json_schema
	// session-title requests are rejected with 400 there.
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
	translatedBody, _ := translator.MarshalJSONNoEscape(reqBody)

	// Pool walk: account-scoped failures (429/quota/5xx/transport) retry on the next
	// account.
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
		setPoolRetryAfterForModel(w, nativeConns, modelInfo.Model)
		writeAnthropicError(w, http.StatusServiceUnavailable, fmt.Sprintf("no eligible accounts for provider: %s", modelInfo.Provider))
		return
	}
	writeUpstreamError(w, "anthropic", lastStatus, lastBody, modelInfo.Provider, modelInfo.Model, nativeConns)
}

// attemptMessagesPassthrough runs one native Anthropic passthrough; retryable=true means
// an account-scoped failure with NOTHING written to w (caller may hop accounts), false
// means the response is complete.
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

	// Resolve transport for URL building + auth injection.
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
	mergeAnthropicBetaHeaders(upstreamReq.Header, r.Header)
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
			// Client hangup: never cool an account (and cascade failover) for a
			// cancellation no account caused.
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
		s.applyUpstreamErrorState(conn, modelInfo.Model, resp.StatusCode, resp.Header, string(errBody))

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

		// Account-scoped failures (quota/throttle/5xx) are worth another account;
		// request-scoped 4xx are terminal.
		if provider.CheckFallbackError(resp.StatusCode, string(errBody), conn.Data.BackoffLevel).ShouldFallback {
			return true, resp.StatusCode, errBody
		}
		writeUpstreamError(w, "anthropic", resp.StatusCode, errBody, modelInfo.Provider, modelInfo.Model, nil)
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
		AuthType:      conn.AuthType,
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
		for key, values := range resp.Header {
			lower := strings.ToLower(key)
			if strings.HasPrefix(lower, "anthropic-ratelimit-") || strings.HasPrefix(lower, "anthropic-fast-") || lower == "request-id" {
				for _, v := range values {
					w.Header().Add(key, v)
				}
			}
		}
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
				// Most lines are usage-free content_block_delta: the literal-key byte
				// scan gates the full unmarshal, which was this loop's dominant cost on
				// long streams.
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
						// Cache-creation tokens ride inside PromptTokens but bill at the
						// cache-write rate; dropping them under-billed every
						// cache-writing turn (opus-5: $5.00 vs $6.25 per M).
						if u.CacheWriteTokens > 0 {
							totalUsage.CacheWriteTokens = u.CacheWriteTokens
						}
						if u.ReasoningTokens > 0 {
							totalUsage.ReasoningTokens = u.ReasoningTokens
						}
						if u.Speed != "" {
							totalUsage.Speed = u.Speed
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
				// Client-hangup interruption is a cancellation, not an upstream fault;
				// only a genuine scan error is a 502.
				if ctx.Err() != nil {
					uc.Status = 499
				} else {
					uc.Status = http.StatusBadGateway
					// Without a terminal frame the client cannot distinguish truncation
					// from a clean end.
					fmt.Fprintf(w, "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"api_error\",\"message\":%q}}\n\n", scanErr.Error())
					flusher.Flush()
				}
			}
		}
		uc.Response = outBuilder.String()
		if totalUsage.TotalTokens > 0 {
			s.recordUsage(uc, totalUsage)
		} else {
			// Always account: tool_use-only or truncated streams still consumed prompt
			// tokens; estimate from what was captured.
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
			// Always account: tool_use-only or truncated turns still consumed prompt
			// tokens; recordUsage estimates from prompt/response so the row never
			// vanishes.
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

// copyMessagesStreamNoFlusher copies raw Anthropic SSE for a Flusher-less writer while
// still parsing and accounting — a bare io.Copy dropped the usage row.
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
				if u.ReasoningTokens > 0 {
					totalUsage.ReasoningTokens = u.ReasoningTokens
				}
				if u.Speed != "" {
					totalUsage.Speed = u.Speed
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

// mergeAnthropicBetaHeaders merges comma-separated anthropic-beta flags from dst and src
// into a single deduplicated header value, preserving order so client betas are never
// dropped when a provider transport already sets baseline betas (e.g. Claude OAuth).
func mergeAnthropicBetaHeaders(dst, src http.Header) {
	var merged []string
	seen := make(map[string]struct{})
	addValues := func(vals []string) {
		for _, raw := range vals {
			for _, part := range strings.Split(raw, ",") {
				flag := strings.TrimSpace(part)
				if flag == "" {
					continue
				}
				if _, ok := seen[flag]; ok {
					continue
				}
				seen[flag] = struct{}{}
				merged = append(merged, flag)
			}
		}
	}
	if dst != nil {
		addValues(dst.Values("anthropic-beta"))
	}
	if src != nil {
		addValues(src.Values("anthropic-beta"))
	}
	if len(merged) > 0 && dst != nil {
		dst.Set("anthropic-beta", strings.Join(merged, ","))
	}
}
