package handler

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strconv"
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

func isHopByHopHeader(h string) bool {
	h = strings.ToLower(h)
	switch h {
	case "connection", "keep-alive", "proxy-authenticate", "proxy-authorization",
		"te", "trailers", "transfer-encoding", "upgrade":
		return true
	}
	return false
}

// usageContext carries metadata for recording usage after a proxied response.
type usageContext struct {
	RequestID    string
	StartedAt    time.Time
	Provider     string
	Model        string
	ConnectionID string
	// AuthType is how this connection authenticates ("oauth", "api-key",
	// "access_token"). It decides whether a computed cost is money spent or a
	// list-price equivalent: a channel can offer both modes, and only the OAuth
	// one bills a flat fee. The registry's default is not a substitute — kimi,
	// qoder and xai all default to oauth and all accept an api-key that is
	// metered.
	AuthType string
	APIKey   string
	// APIKeyID and APIKeyName identify the dispatching key. The bare value in
	// APIKey is the secret itself, which is neither readable nor stable enough
	// to group reporting by: keys get renamed, and deleted keys leave rows that
	// can no longer be resolved back to anything.
	APIKeyID   string
	APIKeyName string
	Endpoint   string
	Status     int
	Client     string
	Prompt     string
	Response   string
	// ClientVersion is the version parsed from the same UA as Client.
	ClientVersion string
	// RawUA is retained only to explain an "other" classification.
	RawUA string
	// Turns is the number of user messages in the request, i.e. how many
	// conversational exchanges the caller has had. Recorded because a 300k-token
	// request means very different things at turn 2 and turn 60.
	Turns int
}

// countTurnsRaw is countTurns for handlers that hold the raw Anthropic body
// rather than the parsed OpenAI message list.
func countTurnsRaw(body map[string]any) int {
	raw, ok := body["messages"].([]any)
	if !ok {
		return 0
	}
	n := 0
	for _, m := range raw {
		msg, ok := m.(map[string]any)
		if !ok {
			continue
		}
		if role, _ := msg["role"].(string); strings.EqualFold(role, "user") {
			n++
		}
	}
	return n
}

// countTurns reports how many user-role messages the request carried. Only user
// messages count: assistant/tool rows are the model's own history, not a turn.
func countTurns(messages []Message) int {
	n := 0
	for _, m := range messages {
		if strings.EqualFold(m.Role, "user") {
			n++
		}
	}
	return n
}

func capPromptText(s string) string {
	const maxPromptChars = 16384
	if len(s) > maxPromptChars {
		return s[:maxPromptChars] + "..."
	}
	return s
}

func extractPromptSummary(messages []Message) string {
	if len(messages) == 0 {
		return ""
	}
	for i := len(messages) - 1; i >= 0; i-- {
		if strings.ToLower(messages[i].Role) == "user" {
			txt := parseMessageContent(messages[i].Content)
			if txt != "" {
				return capPromptText(txt)
			}
		}
	}
	return capPromptText(parseMessageContent(messages[len(messages)-1].Content))
}

func extractAnthropicPrompt(reqBody map[string]any) string {
	rawMsgs, ok := reqBody["messages"].([]any)
	if !ok || len(rawMsgs) == 0 {
		return ""
	}
	extractText := func(content any) string {
		switch c := content.(type) {
		case string:
			return c
		case []any:
			var sb strings.Builder
			for _, item := range c {
				if block, ok := item.(map[string]any); ok {
					if t, ok := block["text"].(string); ok && t != "" {
						if sb.Len() > 0 {
							sb.WriteString("\n")
						}
						sb.WriteString(t)
					}
				}
			}
			return sb.String()
		}
		return ""
	}
	for i := len(rawMsgs) - 1; i >= 0; i-- {
		msg, ok := rawMsgs[i].(map[string]any)
		if !ok {
			continue
		}
		if role, _ := msg["role"].(string); strings.ToLower(role) == "user" {
			txt := extractText(msg["content"])
			if txt != "" {
				return capPromptText(txt)
			}
		}
	}
	if last, ok := rawMsgs[len(rawMsgs)-1].(map[string]any); ok {
		return capPromptText(extractText(last["content"]))
	}
	return ""
}

// FlexibleStop accepts either a single JSON string ("stop": "\n") or an array of strings,
// matching the OpenAI Chat Completions specification.
type FlexibleStop []string

func (fs *FlexibleStop) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*fs = nil
		return nil
	}
	if trimmed[0] == '"' {
		var single string
		if err := json.Unmarshal(trimmed, &single); err != nil {
			return err
		}
		if single != "" {
			*fs = FlexibleStop{single}
		} else {
			*fs = nil
		}
		return nil
	}
	var list []string
	if err := json.Unmarshal(trimmed, &list); err != nil {
		return err
	}
	*fs = FlexibleStop(list)
	return nil
}

// ChatCompletionRequest represents an OpenAI-compatible chat request
type ChatCompletionRequest struct {
	Temperature         *float64        `json:"temperature,omitempty"`
	MaxTokens           *int            `json:"max_tokens,omitempty"`
	MaxCompletionTokens *int            `json:"max_completion_tokens,omitempty"`
	ReasoningEffort     string          `json:"reasoning_effort,omitempty"`
	Model               string          `json:"model"`
	Messages            []Message       `json:"messages"`
	Tools               json.RawMessage `json:"tools,omitempty"`
	ToolChoice          json.RawMessage `json:"tool_choice,omitempty"`
	Stop                FlexibleStop    `json:"stop,omitempty"`
	TopP                *float64        `json:"top_p,omitempty"`
	Stream              bool            `json:"stream,omitempty"`
}

// EffectiveMaxTokens returns max_completion_tokens when set, otherwise max_tokens.
func (r ChatCompletionRequest) EffectiveMaxTokens() int {
	if r.MaxCompletionTokens != nil && *r.MaxCompletionTokens > 0 {
		return *r.MaxCompletionTokens
	}
	if r.MaxTokens != nil && *r.MaxTokens > 0 {
		return *r.MaxTokens
	}
	return 0
}

type Message struct {
	Role       string          `json:"role"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
	Content    json.RawMessage `json:"content"`
	ToolCalls  json.RawMessage `json:"tool_calls,omitempty"`
}

func (s *Server) handleChatCompletions(w http.ResponseWriter, r *http.Request) {
	rawBody, err := readRequestBody(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "failed to read body"})
		return
	}

	var req ChatCompletionRequest
	if err := json.Unmarshal(rawBody, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
		return
	}

	// In-turn prompt directives (@cg-model:..., @cg-effort:..., @ocr-...)
	if updatedBody, dirRes, err := provider.ScrubDirectivesFromRawJSON(rawBody); err == nil && dirRes.HasOverrides {
		rawBody = updatedBody
		_ = json.Unmarshal(rawBody, &req)
	}

	if req.Model == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "missing model"})
		return
	}
	requestID := ensureRequestID(r)
	w.Header().Set(requestIDHeader, requestID)
	s.publishRequestEvent(r, RequestEvent{Type: "accepted", Model: req.Model, Status: "accepted"})

	// Strip reasoning effort suffix from model name (e.g. "claude-3-7-sonnet(high)" -> effort="high")
	if cleanModel, effort := provider.ExtractModelReasoningEffort(req.Model); effort != "" {
		req.Model = cleanModel
		if req.ReasoningEffort == "" {
			req.ReasoningEffort = effort
		}
		var bodyMap map[string]any
		if err := json.Unmarshal(rawBody, &bodyMap); err == nil {
			bodyMap["model"] = cleanModel
			if _, hasEffort := bodyMap["reasoning_effort"]; !hasEffort {
				bodyMap["reasoning_effort"] = effort
			}
			if updated, err := json.Marshal(bodyMap); err == nil {
				rawBody = updated
			}
		}
	}
	keyObj := auth.APIKeyFromContext(r.Context())
	if !keyAllowsModel(keyObj, req.Model) {
		writeJSON(w, http.StatusForbidden, map[string]string{
			"error": fmt.Sprintf("model '%s' is not allowed for this API key", req.Model),
		})
		return
	}

	// Check if model is disabled
	if provider.IsModelDisabled(req.Model, s.DB) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": fmt.Sprintf("model is disabled: %s", req.Model)})
		return
	}

	// Inject per-key system prompt context pre-cache
	if keyObj != nil && keyObj.SystemPrompt != "" {
		var bodyMap map[string]any
		if err := json.Unmarshal(rawBody, &bodyMap); err == nil {
			rtk.InjectSystemPrompt(bodyMap, "openai", keyObj.SystemPrompt)
			if updated, err := json.Marshal(bodyMap); err == nil {
				rawBody = updated
				_ = json.Unmarshal(rawBody, &req)
			}
		}
	}

	// Phase: Response Cache check
	var settings *db.Settings
	if s.DB != nil {
		settings, _ = s.DB.GetSettings()
	}
	cacheEnabled := settings != nil && settings.ResponseCacheEnabled && s.Cache != nil
	var cacheKey string
	if cacheEnabled && !cache.ShouldBypass(r.Header) {
		eligible, key, err := cache.IsEligible("chat", rawBody, settings.ResponseCacheAll)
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

	// Check if model string is a combo
	if combo, ok := provider.ResolveCombo(req.Model, s.DB); ok {
		s.handleComboChat(w, r, req, rawBody, combo)
		return
	}

	// Single model path
	s.handleSingleModelChat(w, r, req, rawBody)
}

// getHTTPClient returns an HTTP client, using proxy rotation if available.
func (s *Server) getHTTPClient(timeout time.Duration) *http.Client {
	allowPrivate := false
	if s.Config != nil && s.Config.AllowPrivateNetworks {
		allowPrivate = true
	}
	if s.Proxies != nil {
		client := s.Proxies.GetHTTPClient(allowPrivate)
		client.Timeout = timeout
		return client
	}
	return provider.SafeHTTPClient(timeout, allowPrivate)
}

// handleSingleModelChat processes a single model request (non-combo).
func (s *Server) handleSingleModelChat(w http.ResponseWriter, r *http.Request, req ChatCompletionRequest, rawBody []byte) {
	startedAt := time.Now()
	// Resolve model to provider + model name
	modelInfo, err := provider.ResolveModel(req.Model, s.DB)
	if err != nil || modelInfo.Provider == "" {
		writeModelNotFoundError(w, fmt.Sprintf("cannot resolve model: %s", req.Model))
		return
	}
	if provider.IsModelDisabled(modelInfo.Provider+"/"+modelInfo.Model, s.DB) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": fmt.Sprintf("model is disabled: %s", req.Model)})
		return
	}
	// Get provider info
	providerInfo, ok := provider.GetProvider(modelInfo.Provider)
	if !ok {
		writeModelNotFoundError(w, fmt.Sprintf("unknown provider: %s", modelInfo.Provider))
		return
	}

	// Get credentials for this provider
	conns, err := s.DB.ListConnectionsByProvider(modelInfo.Provider)
	if err != nil {
		reason := fmt.Sprintf("failed to list credentials for provider: %s", modelInfo.Provider)
		s.saveAbandonedRequestDetail(r, req, modelInfo, "", resolveRequestEndpoint(r, "/v1/chat/completions"), startedAt, http.StatusServiceUnavailable, reason+": "+err.Error())
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": reason})
		return
	}

	if len(conns) == 0 {
		reason := fmt.Sprintf("no active credentials for provider: %s", modelInfo.Provider)
		s.saveAbandonedRequestDetail(r, req, modelInfo, "", resolveRequestEndpoint(r, "/v1/chat/completions"), startedAt, http.StatusNotFound, reason)
		writeModelNotFoundError(w, reason)
		return
	}

	// An explicit connection pin from the client narrows the pool to one account.
	var pinned *model.ProviderConnection
	if targetConnID := r.Header.Get("X-Cyrene-Connection-ID"); targetConnID != "" {
		for i := range conns {
			if conns[i].ID == targetConnID && conns[i].IsActive {
				pinned = &conns[i]
				break
			}
		}
	}

	// Walk the pool until an account serves the request. Without this loop a
	// single exhausted or throttled account failed the client's request even
	// when other accounts for the same provider had capacity.
	sessionKey := requestSessionKey(r, rawBody)
	tried := make(map[string]bool)
	var lastStatus int
	var lastBody []byte
	var lastProvider string
	var lastConnID string

	for {
		var conn *model.ProviderConnection
		if pinned != nil {
			// The client pinned a specific account: never silently serve from a
			// different one. A failure here is reported, not failed over.
			if tried[pinned.ID] {
				break
			}
			conn = pinned
		} else {
			conn = s.selectAvailableConnection(conns, modelInfo.Model, tried, sessionKey)
		}
		if conn == nil {
			break
		}
		tried[conn.ID] = true
		lastConnID = conn.ID
		s.tryRefreshToken(conn)

		retryable, status, body := s.attemptSingleModelChat(w, r, req, rawBody, modelInfo, providerInfo, conn)
		if !retryable {
			// Either the response was already streamed/proxied, or a terminal
			// error was written. Nothing left to do.
			return
		}
		lastStatus, lastBody, lastProvider = status, body, conn.Provider
		if pinned != nil {
			// Pinned: nothing to fail over to, the error surfaces below.
			break
		}
		if provider.CheckFallbackError(status, string(body), conn.Data.BackoffLevel).IsModelSaturation {
			slog.Warn("Upstream model saturated across accounts, stopping failover loop",
				slog.String("provider", modelInfo.Provider),
				slog.String("model", modelInfo.Model),
				slog.Int("status", status),
			)
			break
		}
		slog.Warn("Account unavailable, failing over to the next one",
			slog.String("provider", modelInfo.Provider),
			slog.String("model", modelInfo.Model),
			slog.String("connection", conn.ID),
			slog.Int("status", status),
		)
		s.publishRequestEvent(r, RequestEvent{Type: "fallback", Provider: modelInfo.Provider, Model: modelInfo.Model, Status: "fallback", Endpoint: resolveRequestEndpoint(r, "/v1/chat/completions")})
	}

	if lastStatus == 0 {
		endpoint := resolveRequestEndpoint(r, "/v1/chat/completions")
		if len(tried) == 0 {
			reason := fmt.Sprintf("all accounts rate-limited for provider: %s", modelInfo.Provider)
			s.saveAbandonedRequestDetail(r, req, modelInfo, "", endpoint, startedAt, http.StatusServiceUnavailable, reason)
			writePoolUnavailable503(w, reason, conns)
			return
		}
		// Every attempt failed without producing an HTTP status (specialized
		// executors report their own terminal frames or a bare retryable flag).
		reason := fmt.Sprintf("all accounts unavailable for provider: %s", modelInfo.Provider)
		s.saveAbandonedRequestDetail(r, req, modelInfo, lastConnID, endpoint, startedAt, http.StatusServiceUnavailable, reason)
		writePoolUnavailable503(w, reason, conns)
		return
	}
	// Every account failed the same way: surface the last upstream error.
	s.saveAbandonedRequestDetail(r, req, modelInfo, lastConnID, resolveRequestEndpoint(r, "/v1/chat/completions"), startedAt, lastStatus, strings.TrimSpace(string(lastBody)))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(lastStatus)
	w.Write(wrapErrorWithHint(lastStatus, lastBody, lastProvider))
}

// saveAbandonedRequestDetail writes the 请求明细 row for a request that ended
// without ever being served: no credentials, every account cooling down, the
// failover walk exhausted, or the client hanging up mid-wait.
//
// These paths replied with a JSON error and recorded nothing, so the loudest
// failures were invisible in the panel — an empty request log looked like traffic
// that never arrived instead of a provider that never answered, which is exactly
// how a stuck upstream queue gets misread as a routing bug.
//
// Only the detail row is written, never the usage row: usage and cost are billing
// surfaces, and a request the upstream never served consumed nothing.
func (s *Server) saveAbandonedRequestDetail(r *http.Request, req ChatCompletionRequest, modelInfo model.ModelInfo, connID, endpoint string, startedAt time.Time, status int, reason string) {
	if s.DB == nil || modelInfo.Provider == "" || modelInfo.Model == "" {
		return
	}
	statusStr := fmt.Sprintf("%d", status)
	if status == 499 {
		statusStr = "canceled"
	}
	latencyMs := int(time.Since(startedAt).Milliseconds())
	if latencyMs < 0 {
		latencyMs = 0
	}
	rdID := fmt.Sprintf("%d-%s", nextRequestDetailStamp(), modelInfo.Model)
	client := detectClientAgent(r)
	rdData := map[string]any{
		"id":           rdID,
		"timestamp":    time.Now().UTC().Format(time.RFC3339),
		"provider":     modelInfo.Provider,
		"model":        modelInfo.Model,
		"connectionId": connID,
		"status":       statusStr,
		"latencyMs":    latencyMs,
		"endpoint":     endpoint,
		"client":       client,
		"error":        truncate(reason, 2000),
		"turns":        countTurns(req.Messages),
		"input":        extractPromptSummary(req.Messages),
	}
	if cv := detectClientVersion(r); cv != "" {
		rdData["clientVersion"] = cv
	}
	rdBytes, _ := json.Marshal(rdData)
	if err := s.DB.SaveRequestDetail(&db.RequestDetail{
		ID:           rdID,
		Timestamp:    rdData["timestamp"].(string),
		Provider:     modelInfo.Provider,
		Model:        modelInfo.Model,
		ConnectionID: connID,
		Status:       statusStr,
		Data:         string(rdBytes),
	}); err != nil {
		slog.Warn("Failed to record abandoned request", "error", err, "model", modelInfo.Model)
		return
	}
	s.publishRequestEvent(r, RequestEvent{Type: "failed", Provider: modelInfo.Provider, Model: modelInfo.Model, Status: statusStr, Endpoint: endpoint, Client: client, LatencyMs: int64(latencyMs)})
}

// attemptSingleModelChat runs one request against one connection.
//
// retryable=true means this account failed in a way another account might not
// repeat (quota exhausted, throttled, transport error) and nothing has been
// written to w, so the caller may try again. retryable=false means the response
// is complete — either the body was proxied or a terminal error was written.
func (s *Server) attemptSingleModelChat(
	w http.ResponseWriter,
	r *http.Request,
	req ChatCompletionRequest,
	rawBody []byte,
	modelInfo model.ModelInfo,
	providerInfo provider.ProviderInfo,
	conn *model.ProviderConnection,
) (retryable bool, status int, errBody []byte) {
	// --- Special protocol paths: Qoder (COSY) & Antigravity (Cloud Code) ---
	if provider.IsQoder(modelInfo.Provider) {
		return s.handleQoderChat(w, r, req, rawBody, modelInfo, conn, providerInfo)
	}
	if modelInfo.Provider == "antigravity" {
		return s.handleAntigravityChat(w, r, req, rawBody, modelInfo, conn, providerInfo), 0, nil
	}

	upstreamStream := req.Stream || providerInfo.ForceStream
	loopGuard := s.loopGuardEnabledFor(modelInfo.Provider, req.Model, modelInfo.Model)
	upstreamReq, targetFormat, err := provider.PrepareUpstreamRequest(r.Context(),
		provider.ExecutionRequest{RawBody: rawBody, Stream: req.Stream, HasTools: req.Tools != nil, LoopGuardEnabled: loopGuard, AutoPromptCache: s.autoPromptCacheEnabled()},
		provider.ExecutionCandidate{Connection: conn, ModelInfo: modelInfo, ProviderInfo: providerInfo},
		func(body map[string]any, format string) {
			s.applyTokenSaver(body, format, modelInfo.Provider, req.Model, modelInfo.Model, r)
		},
	)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return false, 0, nil
	}

	slog.Info("Proxying request",
		slog.String("model", modelInfo.Model),
		slog.String("provider", modelInfo.Provider),
		slog.String("format", string(targetFormat)),
		slog.String("connection", conn.ID),
		slog.Bool("stream", req.Stream),
	)

	endpoint := resolveRequestEndpoint(r, "/v1/chat/completions")
	s.publishRequestEvent(r, RequestEvent{Type: "routing", Provider: modelInfo.Provider, Model: modelInfo.Model, Endpoint: endpoint, Status: "routing"})

	// Phase 9: Use proxy-aware HTTP client
	start := time.Now()
	clientTimeout := 5 * time.Minute
	if upstreamStream {
		clientTimeout = 0
	}
	client := s.getHTTPClient(clientTimeout)
	resp, err := client.Do(upstreamReq)
	if err != nil && r.Context().Err() == nil && provider.IsReplayableTransportError(err) {
		// In-place micro-retry for stale-socket transport errors only: replaying a
		// request the upstream edge never received preserves the prompt KV cache
		// and costs nothing, while anything that may already have reached the model
		// (response-header timeout, refused route) goes to cross-account failover
		// instead of risking a second billed completion.
		time.Sleep(200 * time.Millisecond)
		if retryReq, _, retryErr := provider.PrepareUpstreamRequest(r.Context(),
			provider.ExecutionRequest{RawBody: rawBody, Stream: req.Stream, HasTools: req.Tools != nil, LoopGuardEnabled: loopGuard, AutoPromptCache: s.autoPromptCacheEnabled()},
			provider.ExecutionCandidate{Connection: conn, ModelInfo: modelInfo, ProviderInfo: providerInfo},
			func(body map[string]any, format string) {
				s.applyTokenSaver(body, format, modelInfo.Provider, req.Model, modelInfo.Model, r)
			},
		); retryErr == nil {
			resp, err = client.Do(retryReq)
		}
	} else if err == nil && (resp.StatusCode == http.StatusBadGateway || resp.StatusCode == http.StatusGatewayTimeout || resp.StatusCode == http.StatusServiceUnavailable) && r.Context().Err() == nil {
		// In-place micro-retry for transient 5xx errors before failover
		resp.Body.Close()
		time.Sleep(200 * time.Millisecond)
		if retryReq, _, retryErr := provider.PrepareUpstreamRequest(r.Context(),
			provider.ExecutionRequest{RawBody: rawBody, Stream: req.Stream, HasTools: req.Tools != nil, LoopGuardEnabled: loopGuard, AutoPromptCache: s.autoPromptCacheEnabled()},
			provider.ExecutionCandidate{Connection: conn, ModelInfo: modelInfo, ProviderInfo: providerInfo},
			func(body map[string]any, format string) {
				s.applyTokenSaver(body, format, modelInfo.Provider, req.Model, modelInfo.Model, r)
			},
		); retryErr == nil {
			resp, err = client.Do(retryReq)
		}
	}
	if err != nil {
		if r.Context().Err() != nil {
			// The client hung up (closed tab, interrupted agent). Record it: a
			// canceled turn is exactly what an operator needs to see when asking
			// why a provider looks slow, and this path used to vanish silently.
			s.saveAbandonedRequestDetail(r, req, modelInfo, conn.ID, endpoint, start, 499,
				"client canceled while waiting for the upstream response: "+err.Error())
			return false, 0, nil
		}
		msg := sanitizeTransportError(err)
		slog.Error("Upstream request failed", "error", msg, "provider", modelInfo.Provider, "connection", conn.ID)
		latencyMs := time.Since(start).Milliseconds()
		s.publishRequestEvent(r, RequestEvent{Type: "failed", Provider: modelInfo.Provider, Model: modelInfo.Model, Status: "502", Endpoint: endpoint, LatencyMs: latencyMs})
		// Transport failures are per-account as often as per-network.
		return true, http.StatusBadGateway, []byte("upstream request failed: " + msg)
	}
	defer resp.Body.Close()
	// Phase 9: On-401 retry with token refresh
	if resp.StatusCode == http.StatusUnauthorized && conn.Data.RefreshToken != "" {
		errBody, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		resp.Body = io.NopCloser(bytes.NewReader(errBody))

		result, refreshErr := provider.RefreshCredentials(conn.Provider, conn, s.getHTTPClient(30*time.Second))
		if refreshErr == nil {
			if errUpdate := s.persistRefreshedCredentials(conn, result); errUpdate != nil {
				slog.Error("Failed to persist connection after 401 refresh", "provider", conn.Provider, "error", errUpdate)
			}

			retryReq, _, retryErr := provider.PrepareUpstreamRequest(r.Context(),
				provider.ExecutionRequest{RawBody: rawBody, Stream: req.Stream, HasTools: req.Tools != nil, LoopGuardEnabled: loopGuard, AutoPromptCache: s.autoPromptCacheEnabled()},
				provider.ExecutionCandidate{Connection: conn, ModelInfo: modelInfo, ProviderInfo: providerInfo},
				func(body map[string]any, format string) {
					s.applyTokenSaver(body, format, modelInfo.Provider, req.Model, modelInfo.Model, r)
				},
			)
			if retryErr == nil {
				slog.Info("Retrying after token refresh", slog.String("provider", modelInfo.Provider))
				resp, err = client.Do(retryReq)
				if err != nil {
					if r.Context().Err() != nil {
						return false, 0, nil
					}
					latencyMs := time.Since(start).Milliseconds()
					s.publishRequestEvent(r, RequestEvent{Type: "failed", Provider: modelInfo.Provider, Model: modelInfo.Model, Status: "502", Endpoint: endpoint, LatencyMs: latencyMs})
					return true, http.StatusBadGateway, []byte("upstream request failed after refresh: " + sanitizeTransportError(err))
				}
				defer resp.Body.Close()
			}
		}
	}

	// Handle upstream errors
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody, _ := io.ReadAll(resp.Body)
		slog.Warn("Upstream request returned error status",
			slog.String("provider", modelInfo.Provider),
			slog.String("model", modelInfo.Model),
			slog.Int("status", resp.StatusCode),
			slog.String("body", string(errBody)),
		)
		provider.ApplyErrorState(conn, resp.StatusCode, string(errBody))
		s.DB.UpdateConnectionHealth(conn.ID, conn.Data)
		// Record failed request detail for observability in "请求明细"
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
			"turns":        countTurns(req.Messages),
			"error":        string(errBody),
			"input":        extractPromptSummary(req.Messages),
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

		// Account-scoped failures (quota exhausted, throttled) are worth another
		// account; request-scoped 4xx are not.
		if provider.CheckFallbackError(resp.StatusCode, string(errBody), conn.Data.BackoffLevel).ShouldFallback {
			return true, resp.StatusCode, errBody
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(resp.StatusCode)
		// Wrap error with actionable hint (Phase 26 Error UX)
		w.Write(wrapErrorWithHint(resp.StatusCode, errBody, modelInfo.Provider))
		return false, 0, nil
	}

	// Zero-output guard (CLIProxyAPI zeroOutputGuard / Portkey NotNull parity):
	// CLI-backed upstreams occasionally answer 200 with an empty assistant
	// message and a non-final finish_reason. Delivering that as a clean turn
	// hides a broken account. Gate on the response's actual Content-Type, not
	// the request's stream flag: ForceStream providers may still answer plain
	// JSON, and a real SSE body must never be buffered here (TTFT). Qoder and
	// Antigravity already returned above with their own guards.
	// The account gets the transient cooldown so the pool walk moves on; when
	// every account is empty the client gets an honest 502 instead of a blank.
	if !strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
		respBytes, readErr := io.ReadAll(resp.Body)
		resp.Body.Close()
		if readErr == nil {
			if isZeroUsableContent(respBytes, resp.Header.Get("Content-Type")) {
				slog.Warn("Upstream returned HTTP 200 with zero usable content, failing over",
					slog.String("provider", modelInfo.Provider),
					slog.String("model", modelInfo.Model),
					slog.String("connection", conn.ID),
				)
				provider.ApplyErrorState(conn, http.StatusBadGateway, "upstream returned HTTP 200 with zero usable content")
				s.DB.UpdateConnectionHealth(conn.ID, conn.Data)
				s.publishRequestEvent(r, RequestEvent{Type: "fallback", Provider: modelInfo.Provider, Model: modelInfo.Model, Status: "fallback", Endpoint: endpoint})
				return true, http.StatusBadGateway, []byte(`{"error":{"message":"upstream returned HTTP 200 with zero usable content","type":"upstream_error"}}`)
			}
			resp.Body = io.NopCloser(bytes.NewReader(respBytes))
		} else {
			if r.Context().Err() != nil {
				s.saveAbandonedRequestDetail(r, req, modelInfo, conn.ID, endpoint, start, 499,
					"client canceled while reading upstream response: "+sanitizeTransportError(readErr))
				return false, 0, nil
			}
			// The body died mid-read: same class as a transport failure, never
			// a silent empty 200 to the client.
			return true, http.StatusBadGateway, []byte(`{"error":{"message":"failed to read upstream response","type":"upstream_error"}}`)
		}
	}

	// Response headers arrived; account health is cleared only once the stream or
	// body yields valid non-error output so frame-1 200 envelopes never reset backoff.
	s.publishRequestEvent(r, RequestEvent{Type: "upstream_connected", Provider: modelInfo.Provider, Model: modelInfo.Model, Status: "upstream_connected", Endpoint: endpoint})

	// Proxy the response with format translation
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
		Prompt:        extractPromptSummary(req.Messages),
		Turns:         countTurns(req.Messages),
	}
	if retryable, status, errBody := s.proxyResponseWithConn(w, r, resp, req.Stream, upstreamStream, targetFormat, modelInfo.Model, uc, conn); retryable {
		return true, status, errBody
	}
	return false, 0, nil
}

// proxyResponse handles streaming and non-streaming response proxying with format translation.
func (s *Server) proxyResponse(w http.ResponseWriter, r *http.Request, resp *http.Response, clientStream, upstreamStream bool, format translator.Format, model string, uc *usageContext) {
	_, _, _ = s.proxyResponseWithConn(w, r, resp, clientStream, upstreamStream, format, model, uc, nil)
}

func (s *Server) markAccountHealthy(conn *model.ProviderConnection) {
	if conn == nil {
		return
	}
	provider.ResetAccountState(conn)
	if s.DB != nil {
		_ = s.DB.UpdateConnectionHealth(conn.ID, conn.Data)
	}
}

func (s *Server) proxyResponseWithConn(w http.ResponseWriter, r *http.Request, resp *http.Response, clientStream, upstreamStream bool, format translator.Format, model string, uc *usageContext, conn *model.ProviderConnection) (bool, int, []byte) {
	isSSE := strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream")
	if isSSE && !clientStream {
		return s.aggregateSSEToNonStreamingWithConn(w, r, resp, format, model, uc, conn)
	}
	if !clientStream {
		return s.proxyNonStreamingWithConn(w, r, resp, format, model, uc, conn)
	}
	if !isSSE {
		// The client asked for SSE but the upstream ignored stream=true. Parsing a
		// plain JSON body as SSE would drop the answer and end with a bogus
		// "stream ended before completion" error, so synthesize one chunk instead.
		return s.streamFromJSONResponseWithConn(w, r, resp, format, model, uc, conn)
	}
	return s.proxyStreamingWithConn(w, r, resp, format, model, uc, conn)
}

// extractUsageByFormat pulls token accounting out of an upstream body regardless
// of the dialect it speaks.
func extractUsageByFormat(format translator.Format, body []byte) usage.Usage {
	switch format {
	case translator.FormatAnthropic:
		return usage.ExtractFromClaude(body)
	case translator.FormatGemini:
		return usage.ExtractFromGemini(body)
	case translator.FormatResponses:
		return usage.ExtractFromResponses(body)
	default:
		return usage.ExtractFromOpenAI(body)
	}
}

// streamFromJSONResponse converts a non-SSE upstream body into a single-chunk SSE
// stream so a streaming client still receives the answer.
func (s *Server) streamFromJSONResponseWithConn(w http.ResponseWriter, r *http.Request, resp *http.Response, format translator.Format, model string, uc *usageContext, conn *model.ProviderConnection) (bool, int, []byte) {
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		s.recordReadFailure(r, uc, usage.Usage{})
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "failed to read upstream response"})
		return false, 0, nil
	}
	u := extractUsageByFormat(format, body)
	var protocolError struct {
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal(body, &protocolError) == nil && len(protocolError.Error) > 0 && string(protocolError.Error) != "null" {
		if retry, st, eb := s.tryGenericPreHeaderFailover(conn, uc, mustJSON(map[string]json.RawMessage{"error": protocolError.Error})); retry {
			return true, st, eb
		}
		if uc != nil {
			uc.Status = http.StatusBadGateway
		}
		s.recordUsage(uc, u)
		flusher, _ := w.(http.Flusher)
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache, no-transform")
		w.Header().Set("Connection", "keep-alive")
		w.Header().Set("X-Accel-Buffering", "no")
		w.Header().Set("X-Cyrene-Served-Model", model)
		w.WriteHeader(http.StatusOK)
		fmt.Fprintf(w, "data: {\"error\":%s}\n\ndata: [DONE]\n\n", mustJSON(protocolError.Error))
		if flusher != nil {
			flusher.Flush()
		}
		return false, 0, nil
	}
	if format != translator.FormatOpenAI {
		translated, terr := translator.TranslateResponse(format, body, model)
		if terr != nil {
			s.recordReadFailure(r, uc, u)
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": "invalid upstream response: " + terr.Error()})
			return false, 0, nil
		}
		body = translated
		if ou := extractUsageByFormat(translator.FormatOpenAI, body); ou.TotalTokens > 0 {
			u = ou
		}
	}

	var full struct {
		ID      string `json:"id"`
		Created int64  `json:"created"`
		Model   string `json:"model"`
		Error   any    `json:"error"`
		Choices []struct {
			Index        int             `json:"index"`
			Message      json.RawMessage `json:"message"`
			FinishReason string          `json:"finish_reason"`
		} `json:"choices"`
		Usage json.RawMessage `json:"usage"`
	}
	unmarshalErr := json.Unmarshal(body, &full)
	if unmarshalErr == nil && full.Error != nil {
		if retry, st, eb := s.tryGenericPreHeaderFailover(conn, uc, mustJSON(map[string]any{"error": full.Error})); retry {
			return true, st, eb
		}
	}

	if ou := extractUsageByFormat(translator.FormatOpenAI, body); ou.TotalTokens > 0 {
		u = ou
	}
	if uc != nil {
		uc.Response = extractOpenAIMessageText(body)
	}
	s.recordUsage(uc, u)

	if unmarshalErr == nil && full.Error == nil {
		s.markAccountHealthy(conn)
	}
	flusher, _ := w.(http.Flusher)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache, no-transform")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.Header().Set("X-Cyrene-Served-Model", model)
	w.WriteHeader(http.StatusOK)

	if unmarshalErr != nil {
		fmt.Fprintf(w, "data: {\"error\":{\"message\":%q}}\n\ndata: [DONE]\n\n", "invalid upstream response: "+unmarshalErr.Error())
		if flusher != nil {
			flusher.Flush()
		}
		return false, 0, nil
	}
	if full.Error != nil {
		fmt.Fprintf(w, "data: {\"error\":%s}\n\ndata: [DONE]\n\n", mustJSON(full.Error))
		if flusher != nil {
			flusher.Flush()
		}
		return false, 0, nil
	}

	id := full.ID
	if id == "" {
		id = fmt.Sprintf("chatcmpl-%d", time.Now().UnixMilli())
	}
	created := full.Created
	if created == 0 {
		created = time.Now().Unix()
	}
	servedModel := full.Model
	if servedModel == "" {
		servedModel = model
	}

	for _, choice := range full.Choices {
		delta := map[string]any{"role": "assistant"}
		var msg struct {
			Content          json.RawMessage `json:"content"`
			ReasoningContent string          `json:"reasoning_content"`
			ToolCalls        json.RawMessage `json:"tool_calls"`
		}
		if len(choice.Message) > 0 {
			_ = json.Unmarshal(choice.Message, &msg)
		}
		if len(msg.Content) > 0 && string(msg.Content) != "null" {
			delta["content"] = msg.Content
		}
		if msg.ReasoningContent != "" {
			delta["reasoning_content"] = msg.ReasoningContent
		}
		if len(msg.ToolCalls) > 0 && string(msg.ToolCalls) != "null" {
			delta["tool_calls"] = msg.ToolCalls
		}
		chunk, _ := json.Marshal(map[string]any{
			"id": id, "object": "chat.completion.chunk", "created": created, "model": servedModel,
			"choices": []any{map[string]any{
				"index": choice.Index, "delta": delta, "finish_reason": choice.FinishReason,
			}},
		})
		fmt.Fprintf(w, "data: %s\n\n", chunk)
	}
	if len(full.Usage) > 0 && string(full.Usage) != "null" {
		chunk, _ := json.Marshal(map[string]any{
			"id": id, "object": "chat.completion.chunk", "created": created, "model": servedModel,
			"choices": []any{}, "usage": full.Usage,
		})
		fmt.Fprintf(w, "data: %s\n\n", chunk)
	}
	fmt.Fprint(w, "data: [DONE]\n\n")
	if flusher != nil {
		flusher.Flush()
	}
	return false, 0, nil
}

// extractOpenAIMessageText returns the assistant text of a non-streaming OpenAI
// body, used for usage bookkeeping.
func extractOpenAIMessageText(body []byte) string {
	var resp struct {
		Choices []struct {
			Message struct {
				Content any `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return ""
	}
	if len(resp.Choices) > 0 {
		if str, ok := resp.Choices[0].Message.Content.(string); ok {
			return str
		}
		return ""
	}
	if len(resp.Content) > 0 {
		return resp.Content[0].Text
	}
	return ""
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		return []byte("null")
	}
	return b
}

type chatStreamChunk struct {
	ID      string          `json:"id"`
	Created int64           `json:"created"`
	Error   json.RawMessage `json:"error"`
	Choices []struct {
		Index        int    `json:"index"`
		FinishReason string `json:"finish_reason"`
		Delta        struct {
			Content          string `json:"content"`
			ReasoningContent string `json:"reasoning_content"`
			ToolCalls        []struct {
				Index    int    `json:"index"`
				ID       string `json:"id"`
				Type     string `json:"type"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
	} `json:"choices"`
}

func (s *Server) tryGenericPreHeaderFailover(conn *model.ProviderConnection, uc *usageContext, errJSON []byte) (bool, int, []byte) {
	if conn == nil {
		return false, 0, nil
	}
	errStr := strings.TrimSpace(string(errJSON))
	status := http.StatusBadGateway
	var errCode struct {
		Code  json.RawMessage `json:"code"`
		Type  string          `json:"type"`
		Error *struct {
			Code json.RawMessage `json:"code"`
			Type string          `json:"type"`
		} `json:"error"`
	}
	parseCode := func(raw json.RawMessage) int {
		trimmed := strings.TrimSpace(string(raw))
		if trimmed == "" || trimmed == "null" {
			return 0
		}
		var n int
		if json.Unmarshal(raw, &n) == nil {
			return n
		}
		var str string
		if json.Unmarshal(raw, &str) == nil {
			if n, err := strconv.Atoi(strings.TrimSpace(str)); err == nil {
				return n
			}
		}
		return 0
	}
	if json.Unmarshal(errJSON, &errCode) == nil {
		if errCode.Error != nil {
			if c := parseCode(errCode.Error.Code); c >= 400 && c <= 599 {
				status = c
			} else if strings.EqualFold(errCode.Error.Type, "invalid_request_error") {
				status = http.StatusBadRequest
			}
		}
		if status == http.StatusBadGateway {
			if c := parseCode(errCode.Code); c >= 400 && c <= 599 {
				status = c
			} else if strings.EqualFold(errCode.Type, "invalid_request_error") {
				status = http.StatusBadRequest
			}
		}
	}
	if !provider.CheckFallbackError(status, errStr, conn.Data.BackoffLevel).ShouldFallback {
		return false, 0, nil
	}
	provider.ApplyErrorState(conn, status, errStr)
	if s.DB != nil {
		_ = s.DB.UpdateConnectionHealth(conn.ID, conn.Data)
		if uc != nil && uc.Endpoint != "" {
			rdID := fmt.Sprintf("%d-%s", nextRequestDetailStamp(), uc.Model)
			ts := time.Now().UTC().Format(time.RFC3339)
			lat := max(int(time.Since(uc.StartedAt).Milliseconds()), 0)
			st := fmt.Sprintf("%d", status)
			b, _ := json.Marshal(map[string]any{
				"id": rdID, "timestamp": ts, "provider": uc.Provider, "model": uc.Model,
				"connectionId": conn.ID, "status": st, "latencyMs": lat,
				"endpoint": uc.Endpoint, "client": uc.Client, "error": errStr,
				"turns": uc.Turns, "input": uc.Prompt,
			})
			_ = s.DB.SaveRequestDetail(&db.RequestDetail{
				ID: rdID, Timestamp: ts, Provider: uc.Provider, Model: uc.Model,
				ConnectionID: conn.ID, Status: st, Data: string(b),
			})
		}
	}
	return true, status, errJSON
}

func (s *Server) aggregateSSEToNonStreamingWithConn(w http.ResponseWriter, r *http.Request, resp *http.Response, format translator.Format, model string, uc *usageContext, conn *model.ProviderConnection) (bool, int, []byte) {
	stallReader := provider.NewStallTimeoutReader(resp.Body, provider.DefaultStreamStallTimeout)
	defer stallReader.Close()
	reader := provider.NewSSEReader(stallReader)
	streamTranslator := translator.NewSSETranslator(format, model)
	var lastUsage usage.Usage
	var chunkID string
	created := time.Now().Unix()
	type toolState struct {
		id, kind        string
		name, arguments strings.Builder
	}
	type choiceState struct {
		content, reasoning strings.Builder
		finishReason       string
		tools              map[int]*toolState
	}
	choices := make(map[int]*choiceState)
	ctx := r.Context()
	streamingPublished := false

	for {
		event, err := reader.ReadEvent(ctx)
		if err != nil {
			if ctx.Err() != nil {
				if uc != nil {
					s.publishRequestEvent(r, RequestEvent{RequestID: uc.RequestID, Type: "cancelled", Provider: uc.Provider, Model: uc.Model, Status: "cancelled", Endpoint: uc.Endpoint})
					uc.Status = 499
					if c0 := choices[0]; c0 != nil {
						uc.Response = c0.content.String()
					}
				}
				s.recordUsage(uc, lastUsage)
				return false, 0, nil
			}
			complete := len(choices) > 0
			for _, choice := range choices {
				complete = complete && choice.finishReason != ""
			}
			if !errors.Is(err, io.EOF) || !complete {
				if retry, st, eb := s.tryGenericPreHeaderFailover(conn, uc, mustJSON(map[string]any{"error": map[string]any{"message": "upstream stream ended before completion", "type": "upstream_error"}})); retry {
					return true, st, eb
				}
				if uc != nil {
					uc.Status = http.StatusBadGateway
				}
				s.recordUsage(uc, lastUsage)
				writeJSON(w, http.StatusBadGateway, map[string]string{"error": "upstream stream ended before completion"})
				return false, 0, nil
			}
			break
		}
		if len(event.Data) == 0 {
			continue
		}
		if strings.TrimSpace(string(event.Data)) == "[DONE]" {
			break
		}
		chunkData, done, err := streamTranslator.TranslateChunk(event.Data)
		if err != nil {
			if uc != nil {
				uc.Status = http.StatusBadGateway
			}
			s.recordUsage(uc, lastUsage)
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": "invalid upstream stream: " + err.Error()})
			return false, 0, nil
		}
		if len(chunkData) > 0 && string(chunkData) != "[DONE]" {
			if !streamingPublished && uc != nil {
				streamingPublished = true
				s.publishRequestEvent(r, RequestEvent{RequestID: uc.RequestID, Type: "streaming", Provider: uc.Provider, Model: uc.Model, Status: "streaming", Endpoint: uc.Endpoint})
			}
			var chunk chatStreamChunk
			if err := json.Unmarshal(chunkData, &chunk); err != nil {
				if uc != nil {
					uc.Status = http.StatusBadGateway
				}
				s.recordUsage(uc, lastUsage)
				writeJSON(w, http.StatusBadGateway, map[string]string{"error": "invalid upstream stream payload"})
				return false, 0, nil
			}
			if len(chunk.Error) > 0 && string(chunk.Error) != "null" {
				if retry, st, eb := s.tryGenericPreHeaderFailover(conn, uc, mustJSON(map[string]json.RawMessage{"error": chunk.Error})); retry {
					return true, st, eb
				}
				// A 502 the client was handed must still show up in usage, or the
				// failed request is invisible in stats and in the detail list.
				if uc != nil {
					uc.Status = http.StatusBadGateway
				}
				s.recordUsage(uc, lastUsage)
				writeJSON(w, http.StatusBadGateway, map[string]json.RawMessage{"error": chunk.Error})
				return false, 0, nil
			}
			if u := usage.ExtractFromSSELine(chunkData); u.TotalTokens > 0 {
				lastUsage = u
			}
			if chunk.ID != "" {
				chunkID = chunk.ID
			}
			if chunk.Created != 0 {
				created = chunk.Created
			}
			for _, delta := range chunk.Choices {
				choice := choices[delta.Index]
				if choice == nil {
					choice = &choiceState{tools: make(map[int]*toolState)}
					choices[delta.Index] = choice
				}
				choice.content.WriteString(delta.Delta.Content)
				choice.reasoning.WriteString(delta.Delta.ReasoningContent)
				if delta.FinishReason != "" {
					choice.finishReason = delta.FinishReason
				}
				for _, call := range delta.Delta.ToolCalls {
					tool := choice.tools[call.Index]
					if tool == nil {
						tool = &toolState{kind: "function"}
						choice.tools[call.Index] = tool
					}
					if call.ID != "" {
						tool.id = call.ID
					}
					if call.Type != "" {
						tool.kind = call.Type
					}
					tool.name.WriteString(call.Function.Name)
					tool.arguments.WriteString(call.Function.Arguments)
				}
			}
		}
		if done {
			break
		}
	}

	if len(choices) == 0 {
		if retry, st, eb := s.tryGenericPreHeaderFailover(conn, uc, mustJSON(map[string]any{"error": map[string]any{"message": "upstream stream contained no choices", "type": "upstream_error"}})); retry {
			return true, st, eb
		}
		if uc != nil {
			uc.Status = http.StatusBadGateway
		}
		s.recordUsage(uc, lastUsage)
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "upstream stream contained no choices"})
		return false, 0, nil
	}
	if chunkID == "" {
		chunkID = fmt.Sprintf("chatcmpl-%d", time.Now().UnixNano())
	}
	var output []any
	for _, index := range slices.Sorted(maps.Keys(choices)) {
		choice := choices[index]
		message := map[string]any{"role": "assistant", "content": choice.content.String()}
		if choice.reasoning.Len() > 0 {
			message["reasoning_content"] = choice.reasoning.String()
		}
		if len(choice.tools) > 0 {
			var calls []any
			for _, toolIndex := range slices.Sorted(maps.Keys(choice.tools)) {
				call := choice.tools[toolIndex]
				calls = append(calls, map[string]any{
					"id": call.id, "type": call.kind,
					"function": map[string]any{"name": call.name.String(), "arguments": call.arguments.String()},
				})
			}
			message["tool_calls"] = calls
			if choice.content.Len() == 0 {
				message["content"] = nil
			}
		}
		if choice.finishReason == "" {
			choice.finishReason = "stop"
			if len(choice.tools) > 0 {
				choice.finishReason = "tool_calls"
			}
		}
		output = append(output, map[string]any{"index": index, "message": message, "finish_reason": choice.finishReason})
		if uc != nil && index == 0 {
			uc.Response = choice.content.String()
		}
	}
	respObj := map[string]any{"id": chunkID, "object": "chat.completion", "created": created, "model": model, "choices": output}
	if lastUsage.TotalTokens > 0 {
		respObj["usage"] = lastUsage.OpenAI()
	}
	s.markAccountHealthy(conn)
	s.recordUsage(uc, lastUsage)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Cyrene-Served-Model", model)
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(respObj)
	return false, 0, nil
}

// proxyNonStreaming reads the full response, translates if needed, and writes it.
func (s *Server) proxyNonStreaming(w http.ResponseWriter, r *http.Request, resp *http.Response, format translator.Format, model string, uc *usageContext) {
	_, _, _ = s.proxyNonStreamingWithConn(w, r, resp, format, model, uc, nil)
}

func (s *Server) proxyNonStreamingWithConn(w http.ResponseWriter, r *http.Request, resp *http.Response, format translator.Format, model string, uc *usageContext, conn *model.ProviderConnection) (bool, int, []byte) {
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		s.recordReadFailure(r, uc, usage.Usage{})
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "failed to read upstream response"})
		return false, 0, nil
	}
	// Unwrap {success: true, data: {...}} envelope (Cline, ClinePass, proxy wrappers)
	var env struct {
		Success bool            `json:"success"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err == nil && env.Success && len(env.Data) > 0 {
		body = env.Data
	}

	// Extract usage before translation
	u := extractUsageByFormat(format, body)
	var protocolError struct {
		Error json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(body, &protocolError); err == nil && len(protocolError.Error) > 0 && string(protocolError.Error) != "null" {
		if retry, st, eb := s.tryGenericPreHeaderFailover(conn, uc, mustJSON(map[string]json.RawMessage{"error": protocolError.Error})); retry {
			return true, st, eb
		}
		s.recordReadFailure(r, uc, u)
		writeJSON(w, http.StatusBadGateway, map[string]json.RawMessage{"error": protocolError.Error})
		return false, 0, nil
	}
	if format != translator.FormatOpenAI {
		translated, err := translator.TranslateResponse(format, body, model)
		if err != nil {
			s.recordReadFailure(r, uc, u)
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": "invalid upstream response: " + err.Error()})
			return false, 0, nil
		}
		body = translated
		if err := json.Unmarshal(body, &protocolError); err == nil && len(protocolError.Error) > 0 && string(protocolError.Error) != "null" {
			if retry, st, eb := s.tryGenericPreHeaderFailover(conn, uc, mustJSON(map[string]json.RawMessage{"error": protocolError.Error})); retry {
				return true, st, eb
			}
			s.recordReadFailure(r, uc, u)
			writeJSON(w, http.StatusBadGateway, map[string]json.RawMessage{"error": protocolError.Error})
			return false, 0, nil
		}
	}
	if text := extractOpenAIMessageText(body); text != "" && uc != nil {
		uc.Response = text
	}

	if u.TotalTokens > 0 {
		slog.Info("Usage extracted",
			slog.String("model", model),
			slog.Int("prompt_tokens", u.PromptTokens),
			slog.Int("completion_tokens", u.CompletionTokens),
		)
	}
	s.markAccountHealthy(conn)
	s.recordUsage(uc, u)

	w.Header().Set("Content-Type", "application/json")
	// Extract upstream served model if available
	var modelObj struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(body, &modelObj); err == nil && modelObj.Model != "" {
		w.Header().Set("X-Cyrene-Served-Model", modelObj.Model)
	} else {
		w.Header().Set("X-Cyrene-Served-Model", model)
	}
	w.WriteHeader(resp.StatusCode)
	w.Write(body)
	return false, 0, nil
}

// proxyStreamingWithConn handles SSE streaming, deferring 200 header commit until
// the first non-error SSE event arrives so frame-1 quota/auth errors can fail over.
func (s *Server) proxyStreamingWithConn(w http.ResponseWriter, r *http.Request, resp *http.Response, format translator.Format, model string, uc *usageContext, conn *model.ProviderConnection) (bool, int, []byte) {
	flush := func() {
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
	}
	headersWritten := false
	ensureHeaders := func() {
		if headersWritten {
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache, no-transform")
		w.Header().Set("Connection", "keep-alive")
		w.Header().Set("X-Accel-Buffering", "no")
		w.Header().Set("X-Cyrene-Served-Model", model)
		w.WriteHeader(http.StatusOK)
		flush()
		headersWritten = true
	}
	ctx := r.Context()
	stallReader := provider.NewStallTimeoutReader(resp.Body, provider.DefaultStreamStallTimeout)
	defer stallReader.Close()
	reader := provider.NewSSEReader(stallReader)
	streamTranslator := translator.NewSSETranslator(format, model)
	var lastUsage usage.Usage
	var respBuilder strings.Builder
	streamingPublished := false
	healthyMarked := false
	markHealthy := func() {
		if healthyMarked {
			return
		}
		healthyMarked = true
		s.markAccountHealthy(conn)
	}
	finished := make(map[int]bool)
	fail := func(message string) {
		ensureHeaders()
		errChunk, _ := json.Marshal(map[string]any{"error": map[string]any{
			"message": message, "type": "upstream_error", "code": "upstream_error",
		}})
		fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", errChunk)
		flush()
	}

	for {
		event, err := reader.ReadEvent(ctx)
		if err != nil {
			if ctx.Err() != nil {
				if uc != nil {
					uc.Status = 499
					uc.Response = respBuilder.String()
				}
				s.recordUsage(uc, lastUsage)
				return false, 0, nil
			}
			complete := len(finished) > 0
			for _, done := range finished {
				complete = complete && done
			}
			if !errors.Is(err, io.EOF) || !complete {
				msg := "upstream stream ended before completion: " + err.Error()
				if !headersWritten {
					if retry, st, eb := s.tryGenericPreHeaderFailover(conn, uc, mustJSON(map[string]any{"error": map[string]any{"message": msg, "type": "upstream_error"}})); retry {
						return true, st, eb
					}
				}
				if uc != nil {
					uc.Status = http.StatusBadGateway
					uc.Response = respBuilder.String()
				}
				s.recordUsage(uc, lastUsage)
				fail(msg)
				return false, 0, nil
			}
			break
		}
		if len(event.Data) == 0 {
			continue
		}
		if strings.TrimSpace(string(event.Data)) == "[DONE]" {
			break
		}
		chunkData, done, err := streamTranslator.TranslateChunk(event.Data)
		if err != nil {
			if uc != nil {
				uc.Status = http.StatusBadGateway
				uc.Response = respBuilder.String()
			}
			s.recordUsage(uc, lastUsage)
			fail("invalid upstream stream: " + err.Error())
			return false, 0, nil
		}
		if len(chunkData) > 0 && string(chunkData) != "[DONE]" {
			if !streamingPublished && uc != nil {
				streamingPublished = true
				s.publishRequestEvent(r, RequestEvent{RequestID: uc.RequestID, Type: "streaming", Provider: uc.Provider, Model: uc.Model, Status: "streaming", Endpoint: uc.Endpoint})
			}
			var chunk chatStreamChunk
			if err := json.Unmarshal(chunkData, &chunk); err != nil {
				if uc != nil {
					uc.Status = http.StatusBadGateway
					uc.Response = respBuilder.String()
				}
				s.recordUsage(uc, lastUsage)
				fail("invalid upstream stream payload")
				return false, 0, nil
			}
			if len(chunk.Error) > 0 && string(chunk.Error) != "null" {
				if !headersWritten {
					if retry, st, eb := s.tryGenericPreHeaderFailover(conn, uc, mustJSON(map[string]json.RawMessage{"error": chunk.Error})); retry {
						return true, st, eb
					}
				}
				ensureHeaders()
				if format == translator.FormatOpenAI {
					_, _ = w.Write(provider.FormatSSEEvent(*event))
				} else {
					_, _ = fmt.Fprintf(w, "data: %s\n\n", chunkData)
				}
				// The upstream failed in-band: same status and bookkeeping as the
				// other upstream failures, so the row is not lost from usage.
				if uc != nil {
					uc.Status = http.StatusBadGateway
					uc.Response = respBuilder.String()
				}
				s.recordUsage(uc, lastUsage)
				fmt.Fprint(w, "data: [DONE]\n\n")
				flush()
				return false, 0, nil
			}
			markHealthy()
			ensureHeaders()
			if u := usage.ExtractFromSSELine(chunkData); u.TotalTokens > 0 {
				lastUsage = u
			}
			for _, choice := range chunk.Choices {
				finished[choice.Index] = finished[choice.Index] || choice.FinishReason != ""
				if respBuilder.Len() < 16384 {
					if choice.Delta.Content != "" {
						respBuilder.WriteString(choice.Delta.Content)
					} else if choice.Delta.ReasoningContent != "" {
						respBuilder.WriteString(choice.Delta.ReasoningContent)
					}
				}
			}
			var writeErr error
			if format == translator.FormatOpenAI {
				_, writeErr = w.Write(provider.FormatSSEEvent(*event))
			} else {
				_, writeErr = fmt.Fprintf(w, "data: %s\n\n", chunkData)
			}
			if writeErr != nil {
				if uc != nil {
					uc.Status = 499
					uc.Response = respBuilder.String()
				}
				s.recordUsage(uc, lastUsage)
				return false, 0, nil
			}
			flush()
		}
		if done {
			break
		}
	}
	markHealthy()
	ensureHeaders()
	if uc != nil {
		uc.Response = respBuilder.String()
	}
	s.recordUsage(uc, lastUsage)
	fmt.Fprint(w, "data: [DONE]\n\n")
	flush()
	return false, 0, nil
}

// extractRequestAPIKey extracts the caller credential for usage attribution.
// Delegates to the shared auth.ExtractAPIKey so every inbound protocol surface
// (OpenAI, Anthropic x-api-key, Gemini x-goog-api-key / ?key=) attributes
// consistently from one site (AGENTS.md §7).
func extractRequestAPIKey(r *http.Request) string {
	return auth.ExtractAPIKey(r)
}

// extractRequestAPIKeyIdentity returns the dispatching key's id and name.
//
// Prefers the authenticated key from context. Usage rows group on the id and
// display the name, so a renamed key updates every historical row, and a
// deleted key can at least be shown as deleted instead of as an opaque secret.
func extractRequestAPIKeyIdentity(r *http.Request) (id, name string) {
	if keyObj := auth.APIKeyFromContext(r.Context()); keyObj != nil {
		return keyObj.ID, keyObj.Name
	}
	return "", ""
}

// resolveRequestEndpoint extracts the original request endpoint, respecting
// proxy adapter overrides (e.g. X-Cyrene-Original-Endpoint) or default fallback.
func resolveRequestEndpoint(r *http.Request, defaultEndpoint string) string {
	if r == nil {
		return defaultEndpoint
	}
	if orig := r.Header.Get("X-Cyrene-Original-Endpoint"); orig != "" {
		return orig
	}
	if r.URL != nil && r.URL.Path != "" {
		return r.URL.Path
	}
	return defaultEndpoint
}
