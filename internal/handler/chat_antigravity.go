package handler

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/arisvia/cyrene-gateway/internal/db"
	"github.com/arisvia/cyrene-gateway/internal/model"
	"github.com/arisvia/cyrene-gateway/internal/provider"
	"github.com/arisvia/cyrene-gateway/internal/translator"
	"github.com/arisvia/cyrene-gateway/internal/usage"
)

// handleAntigravityChat handles inference requests via Google Cloud Code Assist (Antigravity).
// It returns retryable=true when the account itself failed in a way another
// account could survive (quota exhausted, rate limited). In that case nothing has
// been written to w yet, so the caller may retry with the next connection. A false
// return means the response is already complete.
func (s *Server) handleAntigravityChat(
	w http.ResponseWriter,
	r *http.Request,
	req ChatCompletionRequest,
	rawBody []byte,
	modelInfo model.ModelInfo,
	conn *model.ProviderConnection,
	providerInfo provider.ProviderInfo,
) (retryable bool) {
	token := conn.Data.AccessToken
	if token == "" && conn.Data.APIKey != "" {
		token = conn.Data.APIKey
	}
	if token == "" {
		// No usable credential on this account: another one may have one.
		slog.Warn("Antigravity connection has no usable credential, hopping", slog.String("connection", conn.ID))
		return true
	}

	clientTimeout := 3 * time.Minute
	if req.Stream {
		clientTimeout = 0
	}
	client := s.getHTTPClient(clientTimeout)
	projectID := conn.Data.Str("projectId")
	if projectID == "" {
		pid, err := s.EnsureAntigravityProject(r.Context(), conn, client)
		if err != nil {
			if r.Context().Err() != nil {
				return
			}
			slog.Warn("Antigravity project discovery failed", "error", err, "connection", conn.ID)
			if conn.Data.BaseURL == "" && providerInfo.BaseURL == "" {
				// Account-scoped failure (throttled/revoked entitlement on THIS
				// Google account): a sibling connection may carry a usable
				// project. Never surface a deterministic client-facing 400 for
				// it; let the pool walk proceed.
				return true
			}
		} else {
			projectID = pid
		}
	}

	// Transform OpenAI messages into Gemini contents format
	contents, systemInstruction := convertOpenAIToGeminiContentsWithLookup(req.Messages, modelInfo.Model, s.lookupAntigravityThoughtSignature)
	systemInstruction = sanitizeAntigravitySystemPrompt(systemInstruction)

	genConfig := map[string]any{}
	// Gemini 4 removes external sampling params (temperature/topP); forwarding them causes 400 INVALID_ARGUMENT (9router #4802 parity)
	if !isGemini4Model(modelInfo.Model) {
		if req.Temperature != nil {
			genConfig["temperature"] = *req.Temperature
		}
		if req.TopP != nil {
			genConfig["topP"] = *req.TopP
		}
	}
	if len(req.Stop) > 0 {
		genConfig["stopSequences"] = []string(req.Stop)
	}
	if mt := req.EffectiveMaxTokens(); mt > 0 {
		genConfig["maxOutputTokens"] = mt
	}
	sessionID := fmt.Sprintf("-%d", time.Now().UnixNano()%9000000000000000000)
	innerRequest := map[string]any{
		"contents":  contents,
		"sessionId": sessionID,
	}
	if len(systemInstruction) > 0 {
		innerRequest["systemInstruction"] = map[string]any{
			"parts": systemInstruction,
		}
	}
	// Forward tool definitions if present
	if len(req.Tools) > 0 {
		var rawTools []map[string]any
		if err := json.Unmarshal(req.Tools, &rawTools); err == nil && len(rawTools) > 0 {
			var declarations []any
			for _, t := range rawTools {
				var name, description string
				var params map[string]any

				if fn, ok := t["function"].(map[string]any); ok {
					name, _ = fn["name"].(string)
					description, _ = fn["description"].(string)
					params, _ = fn["parameters"].(map[string]any)
				}
				if name == "" {
					name, _ = t["name"].(string)
					description, _ = t["description"].(string)
					if p, ok := t["parameters"].(map[string]any); ok {
						params = p
					} else if s, ok := t["input_schema"].(map[string]any); ok {
						params = s
					}
				}
				if name != "" {
					if params != nil {
						params = translator.CleanJSONSchemaForGemini(params)
					}
					declarations = append(declarations, map[string]any{
						"name":        name,
						"description": description,
						"parameters":  params,
					})
				}
			}
			if len(declarations) > 0 {
				innerRequest["tools"] = []any{map[string]any{"functionDeclarations": declarations}}
			}
		}
	}
	if len(req.ToolChoice) > 0 {
		var rawTC any
		if err := json.Unmarshal(req.ToolChoice, &rawTC); err == nil {
			if toolCfg := translator.ConvertToolChoiceToGemini(rawTC); toolCfg != nil {
				innerRequest["toolConfig"] = toolCfg
			}
		}
	}

	effort := req.ReasoningEffort
	if strings.TrimSpace(effort) == "" {
		effort = extractAntigravityFallbackEffort(rawBody)
	}
	availableModels := s.getAntigravityAvailableModels()
	targetModel, thinkingLevel, shouldInjectThinking, isImage := resolveAntigravityModel(modelInfo.Model, effort, availableModels)

	if !isImage {
		s.applyLoopGuard(innerRequest, rawBody, "gemini", modelInfo.Provider, req.Model, modelInfo.Model, req.Tools != nil)
		s.applyTokenSaver(innerRequest, "gemini", modelInfo.Provider, req.Model, modelInfo.Model, r)
	}
	if isImage {
		genConfig["maxOutputTokens"] = 8192
		genConfig["imageConfig"] = map[string]any{"aspectRatio": "1:1"}
	} else if shouldInjectThinking && genConfig != nil && thinkingLevel > 0 {
		// The level is the enum upstream advertises for the resolved model id, so
		// a tier this build never compiled still runs at its advertised depth
		// instead of being downgraded to medium.
		genConfig["thinkingConfig"] = map[string]any{
			"thinkingLevel":   thinkingLevel,
			"includeThoughts": true,
		}
		// maxOutputTokens must strictly exceed the thinking budget or upstream
		// answers 400 INVALID_ARGUMENT (9router#3981). The reservation grows with
		// the level: the same prompt measured 592 thinking tokens at low and 2045
		// at xhigh on gemini-4-hydrogen, so mid tiers land in between.
		minBudget := 4096
		switch {
		case thinkingLevel >= 100:
			minBudget = 32768
		case thinkingLevel >= 3:
			minBudget = 16384
		case thinkingLevel >= 2:
			minBudget = 8192
		}
		if mt, ok := genConfig["maxOutputTokens"].(int); ok && mt <= minBudget {
			genConfig["maxOutputTokens"] = minBudget + 8192
		}
	}
	if len(genConfig) > 0 {
		innerRequest["generationConfig"] = genConfig
	}

	upstreamAction := "streamGenerateContent?alt=sse"
	if isImage {
		upstreamAction = "generateContent"
	}

	reqID := fmt.Sprintf("agent-%d-%s", time.Now().UnixMilli(), randomHex(4))
	envelope := map[string]any{
		"model":     targetModel,
		"request":   innerRequest,
		"userAgent": "antigravity",
		"requestId": reqID,
	}
	if projectID != "" {
		envelope["project"] = projectID
	}
	if isImage {
		envelope["requestType"] = "image_gen"
	}

	envelopeBytes, err := json.Marshal(envelope)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to encode antigravity request"})
		return
	}

	baseURL := provider.AntigravityBaseURL
	if conn.Data.BaseURL != "" {
		baseURL = strings.TrimRight(conn.Data.BaseURL, "/")
	} else if providerInfo.BaseURL != "" {
		baseURL = strings.TrimRight(providerInfo.BaseURL, "/")
	}
	upstreamURL := fmt.Sprintf("%s/v1internal:%s", baseURL, upstreamAction)
	upReq, err := http.NewRequestWithContext(r.Context(), "POST", upstreamURL, bytes.NewReader(envelopeBytes))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to create upstream request"})
		return
	}

	upReq.Header.Set("Authorization", "Bearer "+token)
	upReq.Header.Set("Content-Type", "application/json")
	upReq.Header.Set("Accept", "text/event-stream")
	upReq.Header.Set("User-Agent", provider.AntigravityUserAgent)

	endpoint := resolveRequestEndpoint(r, "/v1/chat/completions")
	start := time.Now()
	s.publishRequestEvent(r, RequestEvent{Type: "routing", Provider: conn.Provider, Model: modelInfo.Model, Endpoint: endpoint, Status: "routing"})
	resp, err := client.Do(upReq)
	if err != nil {
		if r.Context().Err() != nil {
			return false
		}
		// Transport failures are per-account as often as per-network; let the
		// caller try the next account before surfacing a 502.
		slog.Warn("Antigravity upstream connection failed", "error", err, "connection", conn.ID)
		return true
	}
	defer resp.Body.Close()

	// Phase 9: On-401 retry with token refresh for OAuth connections
	if resp.StatusCode == http.StatusUnauthorized && conn.Data.RefreshToken != "" {
		errBody, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		// Keep the original 401 body armed: any path that does not replace resp
		// (refresh failed, retry build/do failed) still records the real cause
		// instead of cooling the account on an empty error body.
		resp.Body = io.NopCloser(bytes.NewReader(errBody))
		slog.Warn("Antigravity upstream returned 401, attempting token refresh and retry",
			slog.String("provider", conn.Provider),
			slog.String("connection_id", conn.ID))
		refreshResult, refreshErr := provider.RefreshCredentials(conn.Provider, conn, s.getHTTPClient(30*time.Second))
		if refreshErr == nil {
			if err := s.persistRefreshedCredentials(conn, refreshResult); err != nil {
				slog.Error("Failed to persist refreshed Antigravity credentials", "error", err)
				return true
			}
			token = conn.Data.AccessToken
			retryReq, retryErr := http.NewRequestWithContext(r.Context(), "POST", upstreamURL, bytes.NewReader(envelopeBytes))
			if retryErr == nil {
				retryReq.Header.Set("Authorization", "Bearer "+token)
				retryReq.Header.Set("Content-Type", "application/json")
				retryReq.Header.Set("Accept", "text/event-stream")
				retryReq.Header.Set("User-Agent", provider.AntigravityUserAgent)
				if newResp, newErr := client.Do(retryReq); newErr == nil {
					resp = newResp
				}
			}
		}
	}

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(resp.Body)
		provider.ApplyErrorState(conn, resp.StatusCode, string(respBody))
		// Quota-class exhaustion is POOL-scoped on antigravity (Claude & GPT /
		// Gemini / Gemini-4-Argon are separate windows): park only this pool's
		// models so the account keeps serving its other pools, instead of a
		// global 15-min RateLimitedUntil meltdown.
		s.parkAntigravityQuota(conn, targetModel, modelInfo.Model, resp.StatusCode, string(respBody))
		if s.DB != nil {
			_ = s.DB.UpdateConnectionHealth(conn.ID, conn.Data)
		}
		latencyMs := time.Since(start).Milliseconds()
		if latencyMs < 0 {
			latencyMs = 0
		}
		statusStr := fmt.Sprintf("%d", resp.StatusCode)
		rdID := fmt.Sprintf("%d-%s", nextRequestDetailStamp(), modelInfo.Model)
		rdData := map[string]any{
			"id":           rdID,
			"timestamp":    time.Now().UTC().Format(time.RFC3339),
			"provider":     conn.Provider,
			"model":        modelInfo.Model,
			"connectionId": conn.ID,
			"status":       statusStr,
			"latencyMs":    latencyMs,
			"endpoint":     endpoint,
			"client":       detectClientAgent(r),
			"error":        string(respBody),
			"turns":        countTurns(req.Messages),
			"input":        extractPromptSummary(req.Messages),
		}
		rdBytes, _ := json.Marshal(rdData)
		if s.DB != nil {
			_ = s.DB.SaveRequestDetail(&db.RequestDetail{
				ID:           rdID,
				Timestamp:    rdData["timestamp"].(string),
				Provider:     conn.Provider,
				Model:        modelInfo.Model,
				ConnectionID: conn.ID,
				Status:       statusStr,
				Data:         string(rdBytes),
			})
		}
		if s.Metrics != nil {
			s.Metrics.ObserveRequest(conn.Provider, modelInfo.Model, endpoint, resp.StatusCode, time.Since(start).Seconds(), nil)
		}
		s.publishRequestEvent(r, RequestEvent{Type: "request", Provider: conn.Provider, Model: modelInfo.Model, Endpoint: endpoint, Status: statusStr, LatencyMs: latencyMs})

		// The account itself is out of quota or throttled: another account in the
		// pool may still serve this request, so let the caller retry before the
		// client sees the failure.
		if provider.CheckFallbackError(resp.StatusCode, string(respBody), conn.Data.BackoffLevel).ShouldFallback {
			return true
		}
		writeJSON(w, resp.StatusCode, map[string]any{
			"error": fmt.Sprintf("antigravity upstream error (HTTP %d): %s", resp.StatusCode, string(respBody)),
		})
		return false
	}

	// Response headers arrived: the account served us. Clear sticky error state
	// (testStatus/lastError/backoff) like every other executor does; without it
	// a single malformed-history 400 pinned these connections as "error" until
	// an admin re-test, and backoffLevel only ever grew.
	provider.ResetAccountState(conn)
	if s.DB != nil {
		_ = s.DB.UpdateConnectionHealth(conn.ID, conn.Data)
	}

	apiKeyID, apiKeyName := extractRequestAPIKeyIdentity(r)
	uc := &usageContext{
		Client:        detectClientAgent(r),
		ClientVersion: detectClientVersion(r),
		RawUA:         rawUserAgent(r),
		StartedAt:     start,
		Provider:      conn.Provider,
		Model:         modelInfo.Model,
		ConnectionID:  conn.ID,
		APIKey:        extractRequestAPIKey(r),
		APIKeyID:      apiKeyID,
		APIKeyName:    apiKeyName,
		Endpoint:      endpoint,
		Status:        http.StatusOK,
		Prompt:        extractPromptSummary(req.Messages),
		Turns:         countTurns(req.Messages),
	}

	if isImage || !req.Stream {
		if s.proxyAntigravityNonStreaming(w, r, resp, modelInfo.Model, uc, conn, isImage) {
			return true
		}
	} else {
		if s.proxyAntigravityStreaming(w, r, resp, modelInfo.Model, uc, conn) {
			return true
		}
	}
	return false
}

// defaultThinkingAgSignature is the base64-encoded dummy thought signature ("skip_thought_signature_validator")
// officially recognized by Google Gemini and Vertex AI to bypass thought signature validation for prior turns.
const defaultThinkingAgSignature = "c2tpcF90aG91Z2h0X3NpZ25hdHVyZV92YWxpZGF0b3I="

const (
	agThoughtSigTTL        = 2 * time.Hour
	agThoughtSigMaxEntries = 2048
)

type agThoughtSigEntry struct {
	sig       string
	expiresAt time.Time
}

func (s *Server) storeAntigravityThoughtSignature(callID, sig string) {
	if s == nil || callID == "" || sig == "" {
		return
	}
	now := time.Now()
	s.agThoughtSigMu.Lock()
	defer s.agThoughtSigMu.Unlock()
	if s.agThoughtSigCache == nil {
		s.agThoughtSigCache = make(map[string]agThoughtSigEntry)
	}
	if len(s.agThoughtSigCache) >= agThoughtSigMaxEntries {
		for k, entry := range s.agThoughtSigCache {
			if now.After(entry.expiresAt) {
				delete(s.agThoughtSigCache, k)
			}
		}
		if len(s.agThoughtSigCache) >= agThoughtSigMaxEntries {
			// Still full: evict half to keep memory strictly bounded.
			removed := 0
			target := agThoughtSigMaxEntries / 2
			for k := range s.agThoughtSigCache {
				delete(s.agThoughtSigCache, k)
				removed++
				if removed >= target {
					break
				}
			}
		}
	}
	s.agThoughtSigCache[callID] = agThoughtSigEntry{
		sig:       sig,
		expiresAt: now.Add(agThoughtSigTTL),
	}
}

func (s *Server) lookupAntigravityThoughtSignature(callID string) string {
	if s == nil || callID == "" {
		return ""
	}
	now := time.Now()
	s.agThoughtSigMu.Lock()
	defer s.agThoughtSigMu.Unlock()
	if len(s.agThoughtSigCache) == 0 {
		return ""
	}
	entry, ok := s.agThoughtSigCache[callID]
	if !ok {
		return ""
	}
	if now.After(entry.expiresAt) {
		delete(s.agThoughtSigCache, callID)
		return ""
	}
	return entry.sig
}

func parseMessageContent(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var str string
	if err := json.Unmarshal(raw, &str); err == nil {
		return str
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &parts); err == nil {
		var b strings.Builder
		for _, p := range parts {
			if p.Type == "text" || p.Text != "" {
				b.WriteString(p.Text)
			}
		}
		return b.String()
	}
	return string(raw)
}

// contentPartsForGemini flattens an OpenAI message's content into Gemini parts,
// carrying base64 image_url items as inlineData. Text-only flattening silently
// dropped vision input (the model answered about images it never received) and
// could leave an image-only turn with zero parts, which the turn normalizer
// deletes — producing an empty-contents 400 upstream.
func contentPartsForGemini(raw json.RawMessage) []map[string]any {
	if len(raw) == 0 {
		return nil
	}
	var str string
	if err := json.Unmarshal(raw, &str); err == nil {
		if str == "" {
			return nil
		}
		return []map[string]any{{"text": str}}
	}
	var items []struct {
		Type     string `json:"type"`
		Text     string `json:"text"`
		ImageURL struct {
			URL string `json:"url"`
		} `json:"image_url"`
	}
	if err := json.Unmarshal(raw, &items); err != nil {
		return []map[string]any{{"text": string(raw)}}
	}
	var out []map[string]any
	for _, it := range items {
		if it.ImageURL.URL != "" {
			if mt, data, ok := splitBase64DataURI(it.ImageURL.URL); ok {
				out = append(out, map[string]any{
					"inlineData": map[string]any{"mimeType": mt, "data": data},
				})
			}
			continue
		}
		if it.Type == "text" || it.Text != "" {
			out = append(out, map[string]any{"text": it.Text})
		}
	}
	return out
}

func splitBase64DataURI(u string) (string, string, bool) {
	if !strings.HasPrefix(u, "data:") {
		return "", "", false
	}
	comma := strings.IndexByte(u, ',')
	semi := strings.IndexByte(u, ';')
	if comma < 0 || semi < 5 || semi > comma {
		return "", "", false
	}
	return u[5:semi], u[comma+1:], true
}

func convertOpenAIToGeminiContents(messages []Message, targetModel ...string) ([]map[string]any, []map[string]any) {
	modelName := ""
	if len(targetModel) > 0 {
		modelName = targetModel[0]
	}
	return convertOpenAIToGeminiContentsWithLookup(messages, modelName, nil)
}

func convertOpenAIToGeminiContentsWithLookup(messages []Message, targetModel string, lookupSig func(string) string) ([]map[string]any, []map[string]any) {
	var contents []map[string]any
	var systemParts []map[string]any
	isGemini4 := targetModel != "" && isGemini4Model(targetModel)
	toolCallNames := make(map[string]string)
	// cloudcode-pa turns functionCall parts into Anthropic tool_use blocks where
	// id is REQUIRED (missing → 400 "messages.N.content.M.tool_use.id: Field
	// required"). OpenAI leaves tool_call_id optional, so calls without one get
	// a synthesized id here; the matching tool turn is paired back to it.
	callIDsBySeq := make(map[int]string)
	callSeq := 0
	for _, msg := range messages {
		if len(msg.ToolCalls) > 0 {
			var tcs []struct {
				ID       string `json:"id"`
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			}
			if err := json.Unmarshal(msg.ToolCalls, &tcs); err == nil {
				for _, tc := range tcs {
					id := tc.ID
					if id == "" {
						id = fmt.Sprintf("call_%s", randomHex(8))
						callIDsBySeq[callSeq] = id
					}
					if tc.Function.Name != "" {
						toolCallNames[id] = tc.Function.Name
					}
					callSeq++
				}
			}
		}
	}
	callSeq = 0 // reuse the counter for the emission pass below (same order)

	for _, msg := range messages {
		role := strings.ToLower(msg.Role)
		text := parseMessageContent(msg.Content)

		if role == "system" || role == "developer" {
			if text != "" {
				systemParts = append(systemParts, map[string]any{"text": text})
			}
			continue
		}
		if role == "tool" {
			fnName := toolCallNames[msg.ToolCallID]
			if fnName == "" {
				fnName = msg.ToolCallID
			}
			var resp any
			dec := json.NewDecoder(strings.NewReader(text))
			dec.UseNumber() // keep bare-number tool outputs exact (no float64 mangling)
			if err := dec.Decode(&resp); err != nil || resp == nil {
				resp = map[string]any{"result": text}
			}
			respMap, ok := resp.(map[string]any)
			if !ok {
				respMap = map[string]any{"result": resp}
			}
			// Echo the call id so the backend can bind the tool_result back
			// to its tool_use.
			frBody := map[string]any{
				"name":     fnName,
				"response": respMap,
			}
			if msg.ToolCallID != "" {
				frBody["id"] = msg.ToolCallID
			}
			contents = append(contents, map[string]any{
				"role": "user",
				"parts": []map[string]any{
					{"functionResponse": frBody},
				},
			})
			continue
		}
		if role == "assistant" {
			role = "model"
		}

		var parts []map[string]any
		parts = append(parts, contentPartsForGemini(msg.Content)...)

		// Backfill thoughtSignature for tool calling history on Gemini 3+
		if len(msg.ToolCalls) > 0 {
			var toolCalls []struct {
				ID       string `json:"id"`
				Type     string `json:"type"`
				Function struct {
					Name      string          `json:"name"`
					Arguments json.RawMessage `json:"arguments"`
				} `json:"function"`
			}
			if err := json.Unmarshal(msg.ToolCalls, &toolCalls); err == nil && len(toolCalls) > 0 {
				for i, tc := range toolCalls {
					fcID := tc.ID
					if fcID == "" {
						fcID = callIDsBySeq[callSeq]
					}
					callSeq++
					var args map[string]any
					// Accept both string-encoded and object-shaped arguments so a
					// Mistral-style body doesn't fail the whole turn's unmarshal and
					// silently orphan its functionResponses.
					var asStr string
					if len(tc.Function.Arguments) > 0 {
						if err := json.Unmarshal(tc.Function.Arguments, &asStr); err == nil {
							_ = json.Unmarshal([]byte(asStr), &args)
						} else {
							_ = json.Unmarshal(tc.Function.Arguments, &args)
						}
					}
					if args == nil {
						args = map[string]any{}
					}
					fcPart := map[string]any{
						"functionCall": map[string]any{
							"id":   fcID,
							"name": tc.Function.Name,
							"args": args,
						},
					}
					cachedSig := ""
					if lookupSig != nil {
						cachedSig = lookupSig(fcID)
					}
					if cachedSig != "" {
						fcPart["thoughtSignature"] = cachedSig
					} else if i == 0 {
						fcPart["thoughtSignature"] = defaultThinkingAgSignature
					}
					parts = append(parts, fcPart)
				}
			}
		}

		contents = append(contents, map[string]any{
			"role":  role,
			"parts": parts,
		})
	}

	// Normalization: merge adjacent same-role turns and ensure functionResponse is placed last in user turns for Gemini 4
	contents = normalizeAntigravityContents(contents, isGemini4)

	return contents, systemParts
}

// antigravityRFCGlossary matches the exact system-prompt text combinations that
// Google's Cloud Code content screen rejects with 429 RESOURCE_EXHAUSTED even on
// quota-healthy accounts. Controlled A/B tests (oh-my-pi#12655 @Bosaidonio,
// @Omnividente) proved the trigger is the surface form, not the semantics:
// removing the colon, removing <conventions> tags, or rephrasing all yield 200.
var antigravityRFCGlossary = regexp.MustCompile(
	`RFC 2119\s*(?:keywords\s*)?:\s*MUST,\s*REQUIRED,\s*SHOULD,\s*RECOMMENDED,\s*MAY,\s*OPTIONAL\.?`)

// antigravityAliasRewrite matches the backtick-quoted alias definitions that
// accompany the RFC glossary in coding-agent system prompts.
var antigravityAliasRewrite = regexp.MustCompile(
	"`NEVER`\\s*=\\s*`MUST NOT`;\\s*`AVOID`\\s*=\\s*`SHOULD NOT`\\.?")

// sanitizeAntigravitySystemPrompt rewrites known content-filter trigger patterns
// in system instruction text before forwarding to upstream. The rewrite preserves
// semantics (same RFC 2119 meanings) while changing the surface form that triggers
// Google's content screen. Only systemInstruction is sanitized; user messages are
// never modified.
func sanitizeAntigravitySystemPrompt(parts []map[string]any) []map[string]any {
	for i, part := range parts {
		text, ok := part["text"].(string)
		if !ok || text == "" {
			continue
		}
		sanitized := antigravityRFCGlossary.ReplaceAllString(text,
			"Use RFC 2119 meanings for requirements (MUST, REQUIRED), recommendations (SHOULD, RECOMMENDED), and permissions (MAY, OPTIONAL).")
		sanitized = antigravityAliasRewrite.ReplaceAllString(sanitized,
			"NEVER means MUST NOT; AVOID means SHOULD NOT.")
		if sanitized != text {
			parts[i] = map[string]any{"text": sanitized}
		}
	}
	return parts
}

// antigravityFinishToOpenAI maps a lowercased cloudcode-pa finishReason onto
// the OpenAI enum that the downstream Claude adapter keys on ("length"→
// max_tokens, "content_filter"→refusal). Passing raw gemini tokens through
// made truncated output look like a clean end_turn/tool_use completion.
func antigravityFinishToOpenAI(fr string) string {
	switch fr {
	case "max_tokens":
		return "length"
	case "safety", "recitation", "prohibited_content", "blocklist":
		return "content_filter"
	default:
		return "stop"
	}
}

// antigravityQuotaPoolID reports the upstream quota window a model draws from, as
// the catalog snapshot states it: fetchAvailableModels.quotaInfo.resetTime. Models
// whose current window resets at the same instant are drained by the same window,
// and that equality is the only pool evidence a model entry carries upstream — no
// entry names its bucket, and retrieveUserQuotaSummary lists buckets without
// members. Verified live: the 16-model Gemini family shares one instant, the
// Claude/GPT-OSS group another, Gemini 4 Argon a third (its own weekly window).
// "" means the snapshot has nothing to say about the model (cold cache, or an entry
// upstream sends no quotaInfo for) and the park then stops at what actually failed.
func antigravityQuotaPoolID(models []model.ModelMetadata, targetModel string) string {
	for _, m := range models {
		if m.ID == targetModel {
			return m.QuotaResetAt
		}
	}
	return ""
}

// parkAntigravityQuota converts an account-wide quota park into window-scoped model
// locks. Must be called AFTER ApplyErrorState: it clears the global
// RateLimitedUntil, locks every model that shares the exhausted window, and returns
// once the locks are applied (chat AND media traffic for those models is then
// skipped by the selector; sibling windows keep serving).
func (s *Server) parkAntigravityQuota(conn *model.ProviderConnection, poolModel, requestedModel string, status int, errorText string) bool {
	// The media and combo walks call this for every provider, and only an
	// Antigravity account has shared quota windows to reason about: elsewhere the
	// account-level park ApplyErrorState already applied is the correct one.
	if conn == nil || !strings.HasPrefix(conn.Provider, "antigravity") {
		return false
	}
	cooldown := provider.CheckFallbackError(status, errorText, conn.Data.BackoffLevel).Cooldown
	// Window-scoped parking is for quota exhaustion only. An account-level TOS
	// suspension (CooldownTOS) keeps its account-wide park instead of being
	// downgraded to a short per-model lock that expires and re-hammers the ban.
	if cooldown < provider.CooldownQuota || cooldown >= provider.CooldownTOS {
		return false
	}
	models := s.getAntigravityAvailableModels()
	pool := antigravityQuotaPoolID(models, poolModel)
	if pool == "" {
		pool = antigravityQuotaPoolID(models, requestedModel)
	}
	conn.Data.RateLimitedUntil = ""
	if lockPatch := antigravityWindowLock(conn, pool, models, poolModel, requestedModel); lockPatch != nil && s.DB != nil {
		_ = s.DB.UpdateConnectionProviderData(conn.ID, lockPatch)
	}
	return true
}

// antigravityWindowLock builds the provider-data patch that parks an exhausted
// quota window through the existing model-lock mechanism (the credential selector
// already skips locked models per request). The models that just failed are always
// locked; every catalog model sharing their reset instant goes with them, so one
// drained window neither melts down the whole account nor leaves its siblings to be
// retried one by one. Returns nil when there is nothing to lock.
func antigravityWindowLock(conn *model.ProviderConnection, pool string, models []model.ModelMetadata, failed ...string) map[string]any {
	until := time.Now().Add(provider.CooldownQuota).UTC().Format(time.RFC3339)
	patch := map[string]any{}
	lock := func(name string) {
		if name != "" {
			patch["modelLock_"+name] = until
		}
	}
	for _, name := range failed {
		lock(name)
	}
	if pool != "" {
		for _, m := range models {
			if m.QuotaResetAt == pool {
				lock(m.ID)
			}
		}
	}
	if len(patch) == 0 {
		return nil
	}
	if conn.Data.ProviderSpecificData == nil {
		conn.Data.ProviderSpecificData = make(map[string]any)
	}
	for k, v := range patch {
		conn.Data.ProviderSpecificData[k] = v
	}
	return patch
}

// isGemini4Model reports whether a model name refers to Google Gemini 4 (Argon architecture).
func isGemini4Model(model string) bool {
	m := strings.ToLower(model)
	if slash := strings.LastIndex(m, "/"); slash >= 0 {
		m = m[slash+1:]
	}
	return strings.HasPrefix(m, "gemini-4") || strings.Contains(m, "/gemini-4")
}

// normalizeAntigravityContents merges adjacent turns of the same role and places functionResponse last for Gemini 4
func normalizeAntigravityContents(contents []map[string]any, isGemini4 bool) []map[string]any {
	if len(contents) == 0 {
		return contents
	}
	var merged []map[string]any
	for _, c := range contents {
		role, _ := c["role"].(string)
		parts, _ := c["parts"].([]map[string]any)
		if len(parts) == 0 {
			continue
		}
		if len(merged) > 0 && merged[len(merged)-1]["role"] == role {
			lastParts, _ := merged[len(merged)-1]["parts"].([]map[string]any)
			lastParts = append(lastParts, parts...)
			if role == "user" {
				if prev := precedingAntigravityModelParts(merged); len(prev) > 0 {
					lastParts = reorderAntigravityFRToCallOrder(prev, lastParts)
				}
				if isGemini4 {
					lastParts = moveFunctionResponsesLast(lastParts)
				}
			}
			merged[len(merged)-1]["parts"] = lastParts
			continue
		}
		if role == "user" {
			if prev := precedingAntigravityModelParts(merged); len(prev) > 0 {
				parts = reorderAntigravityFRToCallOrder(prev, parts)
			}
			if isGemini4 {
				parts = moveFunctionResponsesLast(parts)
			}
		}
		merged = append(merged, map[string]any{
			"role":  role,
			"parts": parts,
		})
	}
	return merged
}

func moveFunctionResponsesLast(parts []map[string]any) []map[string]any {
	var nonFR []map[string]any
	var fr []map[string]any
	for _, p := range parts {
		if _, ok := p["functionResponse"]; ok {
			fr = append(fr, p)
		} else {
			nonFR = append(nonFR, p)
		}
	}
	if len(fr) == 0 {
		return parts
	}
	return append(nonFR, fr...)
}

// precedingAntigravityModelParts returns the nearest preceding model turn's parts.
func precedingAntigravityModelParts(merged []map[string]any) []map[string]any {
	for i := len(merged) - 1; i >= 0; i-- {
		if merged[i]["role"] == "model" {
			parts, _ := merged[i]["parts"].([]map[string]any)
			return parts
		}
	}
	return nil
}

// reorderAntigravityFRToCallOrder adapts the shared translator reorder to the
// typed parts the Antigravity normalizer carries, so parallel tool results are
// aligned with their call order on this path too (CLIProxyAPI #8578 parity).
func reorderAntigravityFRToCallOrder(callParts, responseParts []map[string]any) []map[string]any {
	toAny := func(in []map[string]any) []any {
		out := make([]any, len(in))
		for i, p := range in {
			out[i] = p
		}
		return out
	}
	reordered := translator.ReorderFunctionResponsesToCallOrder(toAny(callParts), toAny(responseParts))
	out := make([]map[string]any, 0, len(reordered))
	for _, p := range reordered {
		if pm, ok := p.(map[string]any); ok {
			out = append(out, pm)
		}
	}
	return out
}

type antigravityCandidatePart struct {
	Text             string `json:"text"`
	Thought          bool   `json:"thought"`
	ThoughtSignature string `json:"thoughtSignature,omitempty"`
	FunctionCall     *struct {
		ID   string         `json:"id,omitempty"`
		Name string         `json:"name"`
		Args map[string]any `json:"args"`
	} `json:"functionCall,omitempty"`
}

type antigravityCandidateItem struct {
	Content struct {
		Parts []antigravityCandidatePart `json:"parts"`
	} `json:"content"`
	FinishReason string `json:"finishReason"`
}

type antigravityChunkPayload struct {
	Response struct {
		Candidates []antigravityCandidateItem `json:"candidates"`
	} `json:"response"`
	Candidates []antigravityCandidateItem `json:"candidates"`
	// cloudcode-pa sometimes places the terminal signal at the payload root
	// instead of inside a candidate (recorded upstream samples prove both).
	FinishReason string `json:"finishReason"`
	// In-band error frames arrive on an HTTP 200 SSE; ignoring them made a
	// failed turn look like a clean empty completion.
	Error *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Status  string `json:"status"`
	} `json:"error,omitempty"`
}

func (p *antigravityChunkPayload) getCandidates() []antigravityCandidateItem {
	if len(p.Response.Candidates) > 0 {
		return p.Response.Candidates
	}
	return p.Candidates
}

// Antigravity may wrap Gemini's response, or put usageMetadata at the root.
func extractAntigravityUsage(data []byte) usage.Usage {
	// Detect whether usageMetadata is actually present (not absent/null).
	rootHas := hasNonNullField(data, "usageMetadata")

	var envelopeHas bool
	var responseRaw json.RawMessage
	var env struct {
		Response json.RawMessage `json:"response"`
	}
	if err := json.Unmarshal(data, &env); err == nil && len(env.Response) > 0 && string(env.Response) != "null" {
		responseRaw = env.Response
		envelopeHas = hasNonNullField(responseRaw, "usageMetadata")
	}

	var u usage.Usage
	if envelopeHas {
		u = usage.ExtractFromGemini(responseRaw)
	} else if rootHas {
		u = usage.ExtractFromGemini(data)
	}
	if u.TotalTokens == 0 {
		u.TotalTokens = u.PromptTokens + u.CompletionTokens
	}
	if envelopeHas || rootHas {
		u.Known = true
	}
	return u
}

// hasNonNullField reports whether obj contains key with a non-null value.
func hasNonNullField(obj json.RawMessage, key string) bool {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(obj, &m); err != nil {
		return false
	}
	raw, ok := m[key]
	return ok && len(raw) > 0 && string(raw) != "null" && string(raw) != "{}"
}

func (s *Server) proxyAntigravityStreaming(w http.ResponseWriter, r *http.Request, resp *http.Response, model string, uc *usageContext, conn *model.ProviderConnection) (retryable bool) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		if uc != nil {
			uc.Status = http.StatusInternalServerError
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "streaming unsupported"})
		s.recordUsage(uc, usage.Usage{})
		return false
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
		flusher.Flush()
		headersWritten = true
	}

	stallReader := provider.NewStallTimeoutReader(resp.Body, provider.DefaultStreamStallTimeout)
	defer stallReader.Close()
	scanner := bufio.NewScanner(stallReader)
	scanner.Buffer(make([]byte, 1024*1024), 5*1024*1024)

	chatCmpleID := fmt.Sprintf("chatcmpl-%d", time.Now().UnixMilli())
	var lastUsage usage.Usage
	var outBuilder strings.Builder
	var reasoningBuilder strings.Builder
	// Monotonic tool-call slot across the whole stream: antigravity delivers each
	// functionCall as its own complete part, often in separate SSE events. Reusing
	// the per-event part offset would make clients (and the OpenAI→Claude stream
	// adapter) merge parallel calls into one with concatenated arguments.
	toolCallSeq := 0
	sawDone := false
	// A terminal finish_reason chunk actually written to the client; suppresses
	// the abort paths after a served end-of-turn (e.g. SAFETY refusal with zero parts).
	sawFinish := false
	ctx := r.Context()
	for scanner.Scan() {
		select {
		case <-ctx.Done():
			slog.Info("Client disconnected during Antigravity stream", slog.String("model", model))
			finalOutput := outBuilder.String()
			if finalOutput == "" && reasoningBuilder.Len() > 0 {
				finalOutput = reasoningBuilder.String()
			}
			if uc != nil {
				uc.Status = 499
				uc.Response = finalOutput
			}
			s.recordUsage(uc, lastUsage)
			return false
		default:
		}
		line := scanner.Bytes()
		if isSSEComment(line) {
			ensureHeaders()
			if err := forwardSSEComment(w, flusher, line); err != nil {
				s.markAntigravityClientGone(uc, &outBuilder, &reasoningBuilder)
				s.recordUsage(uc, lastUsage)
				return false
			}
			continue
		}
		data, isDone, ok := translator.ParseSSEDataLineString(scanner.Text())
		if isDone {
			sawDone = true
			continue
		}
		if !ok {
			continue
		}

		var payload antigravityChunkPayload
		if err := json.Unmarshal([]byte(data), &payload); err != nil {
			continue
		}
		if u := extractAntigravityUsage([]byte(data)); u.Known || u.TotalTokens > 0 {
			// Never let a present-but-zeroed trailing frame wipe good usage.
			if u.TotalTokens > 0 || lastUsage.TotalTokens == 0 {
				lastUsage = u
			}
		}
		if payload.Error != nil && (payload.Error.Message != "" || payload.Error.Status != "" || payload.Error.Code >= 400) {
			errMsg := payload.Error.Message
			if errMsg == "" {
				errMsg = fmt.Sprintf("antigravity in-band error (code %d, status %s)", payload.Error.Code, payload.Error.Status)
			}
			if payload.Error.Status != "" && !strings.Contains(errMsg, payload.Error.Status) {
				// Carry the RPC enum into the classified text so the quota rule
				// (resource_exhausted → 15-min park) fires just like it does for
				// a real non-200 body; prose alone ("exhausted (e.g. check quota)")
				// would regress the account to a 30s transient park.
				errMsg += " (" + payload.Error.Status + ")"
			}
			errStatus := antigravityInBandStatus(payload.Error.Code, payload.Error.Status)
			if !headersWritten && conn != nil {
				provider.ApplyErrorState(conn, errStatus, errMsg)
				s.parkAntigravityQuota(conn, model, model, errStatus, errMsg)
				if s.DB != nil {
					_ = s.DB.UpdateConnectionHealth(conn.ID, conn.Data)
				}
				if provider.CheckFallbackError(errStatus, errMsg, conn.Data.BackoffLevel).ShouldFallback {
					return true
				}
			}
			ensureHeaders()
			s.abortAntigravityStream(w, flusher, uc, conn, model, &outBuilder, &reasoningBuilder, lastUsage, errMsg, errStatus)
			return false
		}

		ensureHeaders()

		textChunk := ""
		reasoningChunk := ""
		finishReason := ""
		var toolCallsDelta []any
		for _, cand := range payload.getCandidates() {
			if cand.FinishReason != "" {
				finishReason = strings.ToLower(cand.FinishReason)
				sawFinish = true
			}
			lastThoughtSig := ""
			for _, part := range cand.Content.Parts {
				if part.ThoughtSignature != "" {
					lastThoughtSig = part.ThoughtSignature
				}
				if part.Thought {
					reasoningChunk += part.Text
				} else if part.FunctionCall != nil {
					tcIdx := toolCallSeq
					toolCallSeq++
					callID := part.FunctionCall.ID
					if callID == "" {
						callID = fmt.Sprintf("call_%s_%d", randomHex(8), tcIdx)
					}
					sig := part.ThoughtSignature
					if sig == "" {
						sig = lastThoughtSig
					}
					if sig != "" {
						s.storeAntigravityThoughtSignature(callID, sig)
					}
					argsBytes, _ := json.Marshal(part.FunctionCall.Args)
					argsStr := string(argsBytes)
					if argsStr == "null" || argsStr == "" {
						// Zero-argument calls must stay JSON objects; "null"
						// becomes tool_use.input:null and breaks Anthropic clients.
						argsStr = "{}"
					}
					toolCallsDelta = append(toolCallsDelta, map[string]any{
						"index": tcIdx,
						"id":    callID,
						"type":  "function",
						"function": map[string]any{
							"name":      part.FunctionCall.Name,
							"arguments": argsStr,
						},
					})
				} else {
					textChunk += part.Text
				}
			}
		}

		if finishReason == "" && payload.FinishReason != "" {
			// Root-level terminal signal (recorded upstream shape).
			finishReason = strings.ToLower(payload.FinishReason)
		}

		if textChunk == "" && reasoningChunk == "" && len(toolCallsDelta) == 0 && finishReason == "" {
			continue
		}

		delta := map[string]any{}
		if textChunk != "" {
			delta["content"] = textChunk
			if outBuilder.Len() < 16384 {
				outBuilder.WriteString(textChunk)
			}
		}
		if reasoningChunk != "" {
			delta["reasoning_content"] = reasoningChunk
			if reasoningBuilder.Len() < 16384 {
				reasoningBuilder.WriteString(reasoningChunk)
			}
		}
		if len(toolCallsDelta) > 0 {
			delta["tool_calls"] = toolCallsDelta
		}

		var fr any = nil
		if finishReason != "" {
			fr = antigravityFinishToOpenAI(finishReason)
			if fr == "stop" && toolCallSeq > 0 {
				fr = "tool_calls"
			}
		}
		chunk := map[string]any{
			"id":      chatCmpleID,
			"object":  "chat.completion.chunk",
			"created": time.Now().Unix(),
			"model":   model,
			"choices": []map[string]any{
				{
					"index":         0,
					"delta":         delta,
					"finish_reason": fr,
				},
			},
		}

		chunkBytes, _ := json.Marshal(chunk)
		if _, writeErr := fmt.Fprintf(w, "data: %s\n\n", string(chunkBytes)); writeErr != nil {
			s.markAntigravityClientGone(uc, &outBuilder, &reasoningBuilder)
			s.recordUsage(uc, lastUsage)
			return
		}
		if fr != nil {
			sawFinish = true
		}
	}

	if r.Context().Err() != nil {
		// Client hung up: book 499 and never cool the account for it.
		s.markAntigravityClientGone(uc, &outBuilder, &reasoningBuilder)
		s.recordUsage(uc, lastUsage)
		return false
	}

	if scanErr := scanner.Err(); scanErr != nil && !sawDone && !sawFinish {
		// Stalled mid-turn: without a terminal frame the client only sees the
		// stream stop and cannot distinguish truncation from a clean end.
		msg := fmt.Sprintf("antigravity stream interrupted: %v", scanErr)
		if !headersWritten && conn != nil {
			provider.ApplyErrorState(conn, http.StatusBadGateway, msg)
			if s.DB != nil {
				_ = s.DB.UpdateConnectionHealth(conn.ID, conn.Data)
			}
			return true
		}
		ensureHeaders()
		s.abortAntigravityStream(w, flusher, uc, conn, model, &outBuilder, &reasoningBuilder, lastUsage,
			msg, http.StatusBadGateway)
		return false
	}
	if !sawDone && !sawFinish && outBuilder.Len() == 0 && reasoningBuilder.Len() == 0 && toolCallSeq == 0 {
		// Upstream closed after headers without a single delta and without
		// [DONE]. A tool-only turn legitimately ends on EOF without
		// finishReason, so emptiness — not the missing terminal frame — is
		// the truncation signal here.
		const emptyMsg = "antigravity stream produced no content before closing"
		if !headersWritten && conn != nil {
			provider.ApplyErrorState(conn, http.StatusBadGateway, emptyMsg)
			if s.DB != nil {
				_ = s.DB.UpdateConnectionHealth(conn.ID, conn.Data)
			}
			return true
		}
		ensureHeaders()
		s.abortAntigravityStream(w, flusher, uc, conn, model, &outBuilder, &reasoningBuilder, lastUsage,
			emptyMsg, http.StatusBadGateway)
		return false
	}

	ensureHeaders()

	if toolCallSeq > 0 && !sawFinish {
		endChunk, _ := json.Marshal(map[string]any{
			"id":      chatCmpleID,
			"object":  "chat.completion.chunk",
			"created": time.Now().Unix(),
			"model":   model,
			"choices": []map[string]any{
				{
					"index":         0,
					"delta":         map[string]any{},
					"finish_reason": "tool_calls",
				},
			},
		})
		if _, writeErr := fmt.Fprintf(w, "data: %s\n\n", string(endChunk)); writeErr != nil {
			s.markAntigravityClientGone(uc, &outBuilder, &reasoningBuilder)
			s.recordUsage(uc, lastUsage)
			return false
		}
		sawFinish = true
	}

	if lastUsage.Known || lastUsage.TotalTokens > 0 {
		chunk, _ := json.Marshal(map[string]any{
			"id": chatCmpleID, "object": "chat.completion.chunk", "created": time.Now().Unix(),
			"model": model, "choices": []any{}, "usage": lastUsage.OpenAI(),
		})
		if _, writeErr := fmt.Fprintf(w, "data: %s\n\n", chunk); writeErr != nil {
			s.markAntigravityClientGone(uc, &outBuilder, &reasoningBuilder)
			s.recordUsage(uc, lastUsage)
			return false
		}
	}
	// Send final [DONE]
	if _, writeErr := fmt.Fprintf(w, "data: [DONE]\n\n"); writeErr != nil {
		s.markAntigravityClientGone(uc, &outBuilder, &reasoningBuilder)
		s.recordUsage(uc, lastUsage)
		return false
	}
	flusher.Flush()

	finalOutput := outBuilder.String()
	if finalOutput == "" && reasoningBuilder.Len() > 0 {
		finalOutput = reasoningBuilder.String()
	}
	if uc != nil {
		uc.Response = finalOutput
	}
	s.recordUsage(uc, lastUsage)
	return false
}

// markAntigravityClientGone books a client-cancelled stream as 499 without
// touching account health (parity with chat_messages.go / media_walk.go).
func (s *Server) markAntigravityClientGone(uc *usageContext, out, reasoning *strings.Builder) {
	finalOutput := out.String()
	if finalOutput == "" && reasoning.Len() > 0 {
		finalOutput = reasoning.String()
	}
	if uc != nil {
		uc.Status = 499
		uc.Response = finalOutput
	}
}

// abortAntigravityStream terminates an upstream-failed stream with an in-band
// error chunk (the OpenAI→Claude adapters render {"error":{...}} chunks as a
// proper Anthropic event:error) instead of a misleading [DONE], books the
// failure status, and records account error state.
func (s *Server) abortAntigravityStream(w http.ResponseWriter, flusher http.Flusher, uc *usageContext, conn *model.ProviderConnection, poolModel string, out, reasoning *strings.Builder, lastUsage usage.Usage, message string, status int) {
	slog.Warn("Antigravity stream aborted", slog.String("message", message), slog.Int("status", status))
	payload, _ := json.Marshal(map[string]any{
		"error": map[string]any{
			"type":    anthropicErrorTypeForStatus(status),
			"message": message,
			"status":  status,
		},
	})
	fmt.Fprintf(w, "data: %s\n\n", payload)
	flusher.Flush()

	if uc != nil {
		finalOutput := out.String()
		if finalOutput == "" && reasoning.Len() > 0 {
			finalOutput = reasoning.String()
		}
		uc.Status = status
		uc.Response = finalOutput
	}
	if conn != nil {
		provider.ApplyErrorState(conn, status, message)
		s.parkAntigravityQuota(conn, poolModel, poolModel, status, message)
		if s.DB != nil {
			_ = s.DB.UpdateConnectionHealth(conn.ID, conn.Data)
		}
	}
	s.recordUsage(uc, lastUsage)
}

// antigravityInBandStatus derives an HTTP-equivalent status from an in-band
// error frame. cloudcode-pa often carries only the RPC enum, so a
// Code==0 RESOURCE_EXHAUSTED frame must still surface as 429 for both the
// client-visible error type and the fallback/quota rules.
func antigravityInBandStatus(code int, status string) int {
	if code >= 400 && code <= 599 {
		return code
	}
	switch strings.ToUpper(status) {
	case "RESOURCE_EXHAUSTED", "RATE_LIMIT_EXCEEDED":
		return http.StatusTooManyRequests
	case "UNAVAILABLE":
		return http.StatusServiceUnavailable
	case "INTERNAL", "DATA_LOSS", "UNKNOWN":
		return http.StatusInternalServerError
	case "PERMISSION_DENIED", "FAILED_PRECONDITION":
		return http.StatusForbidden
	case "UNAUTHENTICATED":
		return http.StatusUnauthorized
	case "INVALID_ARGUMENT":
		return http.StatusBadRequest
	}
	return http.StatusBadGateway
}

func (s *Server) proxyAntigravityNonStreaming(w http.ResponseWriter, r *http.Request, resp *http.Response, model string, uc *usageContext, conn *model.ProviderConnection, isImage bool) (retryable bool) {
	respBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		s.recordReadFailure(r, uc, usage.Usage{})
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "failed to read antigravity response: " + err.Error()})
		return false
	}

	fullText := ""
	reasoningText := ""
	var toolCalls []any
	var lastUsage usage.Usage
	upstreamFinish := ""
	upstreamErr := ""
	upstreamErrCode := 0
	upstreamErrStatus := ""

	extractParts := func(data []byte) {
		var payload antigravityChunkPayload
		if err := json.Unmarshal(data, &payload); err != nil {
			return
		}
		if u := extractAntigravityUsage(data); u.Known || u.TotalTokens > 0 {
			if u.TotalTokens > 0 || lastUsage.TotalTokens == 0 {
				lastUsage = u
			}
		}
		if payload.Error != nil && (payload.Error.Message != "" || payload.Error.Status != "" || payload.Error.Code >= 400) {
			upstreamErr = payload.Error.Message
			if upstreamErr == "" {
				upstreamErr = fmt.Sprintf("antigravity in-band error (code %d, status %s)", payload.Error.Code, payload.Error.Status)
			}
			if payload.Error.Status != "" && !strings.Contains(upstreamErr, payload.Error.Status) {
				upstreamErr += " (" + payload.Error.Status + ")"
			}
			upstreamErrCode = payload.Error.Code
			upstreamErrStatus = payload.Error.Status
		}
		for _, cand := range payload.getCandidates() {
			if cand.FinishReason != "" {
				upstreamFinish = strings.ToLower(cand.FinishReason)
			}
			if upstreamFinish == "" && payload.FinishReason != "" {
				upstreamFinish = strings.ToLower(payload.FinishReason)
			}
			lastThoughtSig := ""
			for i, part := range cand.Content.Parts {
				if part.ThoughtSignature != "" {
					lastThoughtSig = part.ThoughtSignature
				}
				if part.Thought {
					reasoningText += part.Text
				} else if part.FunctionCall != nil {
					callID := part.FunctionCall.ID
					if callID == "" {
						callID = fmt.Sprintf("call_%s_%d", randomHex(8), i)
					}
					sig := part.ThoughtSignature
					if sig == "" {
						sig = lastThoughtSig
					}
					if sig != "" {
						s.storeAntigravityThoughtSignature(callID, sig)
					}
					argsBytes, _ := json.Marshal(part.FunctionCall.Args)
					argsStr := string(argsBytes)
					if argsStr == "null" || argsStr == "" {
						argsStr = "{}"
					}
					toolCalls = append(toolCalls, map[string]any{
						"id":   callID,
						"type": "function",
						"function": map[string]any{
							"name":      part.FunctionCall.Name,
							"arguments": argsStr,
						},
					})
				} else {
					fullText += part.Text
				}
			}
		}
	}

	trimmed := bytes.TrimSpace(respBytes)
	if bytes.HasPrefix(trimmed, []byte("{")) {
		extractParts(trimmed)
	} else {
		scanner := bufio.NewScanner(bytes.NewReader(respBytes))
		scanner.Buffer(make([]byte, 1024*1024), 5*1024*1024)
		for scanner.Scan() {
			data, isDone, ok := translator.ParseSSEDataLineString(scanner.Text())
			if !ok || isDone {
				continue
			}
			extractParts([]byte(data))
		}
	}

	// Any in-band error frame fails the non-streaming turn: nothing has been
	// written to w yet, so quota/throttle classes hand off to the sibling
	// connection, and the rest surface honestly instead of fabricating a
	// clean "stop" completion out of a truncated partial buffer (F21).
	if upstreamErr != "" {
		status := antigravityInBandStatus(upstreamErrCode, upstreamErrStatus)
		if conn != nil {
			provider.ApplyErrorState(conn, status, upstreamErr)
			s.parkAntigravityQuota(conn, model, model, status, upstreamErr)
			if s.DB != nil {
				_ = s.DB.UpdateConnectionHealth(conn.ID, conn.Data)
			}
			if provider.CheckFallbackError(status, upstreamErr, conn.Data.BackoffLevel).ShouldFallback {
				return true
			}
		}
		if uc != nil {
			uc.Status = status
		}
		s.recordUsage(uc, lastUsage)
		writeJSON(w, status, map[string]any{
			"error": map[string]any{
				"type":    anthropicErrorTypeForStatus(status),
				"message": upstreamErr,
			},
		})
		return false
	}

	// Zero-output guard: Cloud Code sometimes answers 200 with no text, no
	// tool call and no thought (a stalled queue or a silently dropped turn).
	// Fabricating a clean "stop" completion out of that hides a broken account.
	// Image turns are exempt — their payload rides parts this text extractor
	// does not model, so "no text" is not evidence of failure there.
	if !isImage && strings.TrimSpace(fullText) == "" && strings.TrimSpace(reasoningText) == "" && len(toolCalls) == 0 {
		slog.Warn("Antigravity returned HTTP 200 with zero usable content, failing over",
			slog.String("model", model), slog.String("connection", conn.ID))
		if conn != nil {
			provider.ApplyErrorState(conn, http.StatusBadGateway, "antigravity returned HTTP 200 with zero usable content")
			if s.DB != nil {
				_ = s.DB.UpdateConnectionHealth(conn.ID, conn.Data)
			}
		}
		return true
	}

	finishReason := "stop"
	if upstreamFinish != "" {
		finishReason = antigravityFinishToOpenAI(upstreamFinish)
	}
	if finishReason == "stop" && len(toolCalls) > 0 {
		finishReason = "tool_calls"
	}

	respObj := map[string]any{
		"id":      fmt.Sprintf("chatcmpl-%d", time.Now().UnixMilli()),
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   model,
		"choices": []map[string]any{
			{
				"index": 0,
				"message": func() map[string]any {
					m := map[string]any{
						"role":    "assistant",
						"content": fullText,
					}
					if reasoningText != "" {
						m["reasoning_content"] = reasoningText
					}
					if len(toolCalls) > 0 {
						m["tool_calls"] = toolCalls
					}
					return m
				}(),
				"finish_reason": finishReason,
			},
		},
	}

	if lastUsage.Known || lastUsage.TotalTokens > 0 {
		respObj["usage"] = lastUsage.OpenAI()
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Cyrene-Served-Model", model)
	json.NewEncoder(w).Encode(respObj)
	finalResp := fullText
	if finalResp == "" && reasoningText != "" {
		finalResp = reasoningText
	}
	if uc != nil {
		uc.Response = finalResp
	}
	s.recordUsage(uc, lastUsage)
	return false
}
func randomHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return fmt.Sprintf("%x", b)
}

func (s *Server) getAntigravityAvailableModels() []model.ModelMetadata {
	cached, _ := s.cachedProviderModels("antigravity")
	return cached
}

// antigravityThinkingTiers pairs each tier suffix upstream spells in a model id
// with the thinkingLevel enum it advertises for that id (live
// fetchAvailableModels: -low=1, -medium=2, -high=3, -xhigh=100). Suffix and enum
// are two names for one upstream axis, so this table only stands in when no
// catalog entry describes the id (cold cache); whenever the catalog has the
// model, its declared level wins and a tier this build never heard of needs no
// code change. Note the axis has gaps: "-tiered" is a variant, not a thinking
// level, and upstream rejects thinkingLevel "tiered" outright with a 400.
var antigravityThinkingTiers = []struct {
	name  string
	level int
}{
	{"low", 1},
	{"medium", 2},
	{"high", 3},
	{"xhigh", 100},
}

// defaultAntigravityThinkingLevel is the mid tier — what upstream's own client
// runs when the caller expresses no reasoning preference.
const defaultAntigravityThinkingLevel = 2

func antigravityTierByName(name string) (int, bool) {
	for _, t := range antigravityThinkingTiers {
		if t.name == strings.ToLower(strings.TrimSpace(name)) {
			return t.level, true
		}
	}
	return 0, false
}

func antigravityTierName(level int) (string, bool) {
	for _, t := range antigravityThinkingTiers {
		if t.level == level {
			return t.name, true
		}
	}
	return "", false
}

// antigravityGoogleEngine reports whether a catalog entry is served by Google's own
// Gemini API surface — the one whose generateContent schema owns thinkingConfig and
// Google Search grounding. Upstream says so directly in apiProvider
// (API_PROVIDER_GOOGLE_GEMINI, versus API_PROVIDER_ANTHROPIC_VERTEX and
// API_PROVIDER_OPENAI_VERTEX for the third-party rows on the same account), so this
// does not assume Google keeps naming its models gemini-*. With a cold catalog the
// id prefix is the only hint left, which is also when the reasoning depth falls back
// to the tier suffix.
func antigravityGoogleEngine(apiProvider, id string) bool {
	if apiProvider != "" {
		return strings.Contains(strings.ToUpper(apiProvider), "GOOGLE")
	}
	return strings.HasPrefix(strings.ToLower(id), "gemini-")
}

// splitAntigravityTier peels a known tier suffix off a model id:
// "gemini-4-hydrogen-xhigh" -> ("gemini-4-hydrogen", 100, true).
func splitAntigravityTier(id string) (string, int, bool) {
	i := strings.LastIndex(id, "-")
	if i <= 0 {
		return id, 0, false
	}
	if level, ok := antigravityTierByName(id[i+1:]); ok {
		return id[:i], level, true
	}
	return id, 0, false
}

func antigravityEffortLevel(effort string) (int, bool) {
	switch strings.ToLower(strings.TrimSpace(effort)) {
	case "minimal":
		return 1, true
	case "max":
		return 100, true
	default:
		return antigravityTierByName(effort)
	}
}

// extractAntigravityFallbackEffort inspects raw request payloads for Anthropic `thinking`
// or Gemini `thinkingConfig` when standard OpenAI `reasoning_effort` is absent.
func extractAntigravityFallbackEffort(rawBody []byte) string {
	if len(rawBody) == 0 {
		return ""
	}
	var body map[string]any
	if err := json.Unmarshal(rawBody, &body); err != nil {
		return ""
	}
	budgetToEffort := func(budget float64) string {
		switch {
		case budget == 0:
			return "none"
		case budget < 0:
			return "medium"
		case budget <= 2048:
			return "low"
		case budget <= 8192:
			return "medium"
		case budget <= 16384:
			return "high"
		default:
			return "xhigh"
		}
	}
	if thinking, ok := body["thinking"].(map[string]any); ok {
		tType, _ := thinking["type"].(string)
		switch strings.ToLower(tType) {
		case "disabled":
			return "none"
		case "adaptive":
			return "medium"
		case "enabled":
			if b, ok := thinking["budget_tokens"].(float64); ok && b > 0 {
				return budgetToEffort(b)
			}
			return "medium"
		}
	}
	tc, _ := body["thinkingConfig"].(map[string]any)
	if tc == nil {
		tc, _ = body["thinking_config"].(map[string]any)
	}
	if tc == nil {
		if gc, ok := body["generationConfig"].(map[string]any); ok {
			tc, _ = gc["thinkingConfig"].(map[string]any)
		}
	}
	if tc != nil {
		if b, ok := tc["thinkingBudget"].(float64); ok {
			return budgetToEffort(b)
		}
		switch lv := tc["thinkingLevel"].(type) {
		case string:
			switch strings.ToLower(strings.TrimSpace(lv)) {
			case "minimal", "low", "medium", "high", "xhigh", "none":
				return strings.ToLower(strings.TrimSpace(lv))
			}
		case float64:
			switch {
			case lv >= 100:
				return "xhigh"
			case lv >= 3:
				return "high"
			case lv == 2:
				return "medium"
			case lv == 1:
				return "low"
			}
		}
	}
	return ""
}

// resolveAntigravityModel maps a requested model plus reasoning_effort onto the
// upstream model id to call and the thinkingLevel to request from it. Tiers come
// from the live catalog, so upstream renaming a tier or adding a new depth needs
// no code change here.
func resolveAntigravityModel(
	rawModel string,
	reasoningEffort string,
	availableModels []model.ModelMetadata,
) (targetModel string, thinkingLevel int, shouldInjectThinking bool, isImage bool) {
	cleanModel := strings.TrimPrefix(strings.TrimSpace(rawModel), "antigravity/")
	cleanModel = strings.TrimSpace(cleanModel)

	if strings.Contains(strings.ToLower(cleanModel), "image") {
		return cleanModel, 0, false, true
	}

	availMap := make(map[string]model.ModelMetadata, len(availableModels))
	for _, m := range availableModels {
		availMap[m.ID] = m
	}
	exists := func(id string) bool { _, ok := availMap[id]; return ok }

	effort := strings.ToLower(strings.TrimSpace(reasoningEffort))

	// A tier baked into the model id outranks a generic reasoning_effort: the
	// caller named that exact model.
	base, ownLevel := cleanModel, 0
	if b, level, ok := splitAntigravityTier(cleanModel); ok {
		base, ownLevel = b, level
	}

	if ownLevel == 0 && (effort == "none" || effort == "off") {
		if exists(cleanModel) {
			targetModel = cleanModel
		} else if len(availMap) > 0 {
			type sibling struct {
				id    string
				level int
			}
			var candidates []sibling
			for id, meta := range availMap {
				if strings.HasPrefix(id, base+"-") {
					candidates = append(candidates, sibling{id, meta.ThinkingLevel})
				}
			}
			sort.Slice(candidates, func(i, j int) bool {
				if candidates[i].level != candidates[j].level {
					return candidates[i].level < candidates[j].level
				}
				return candidates[i].id < candidates[j].id
			})
			if len(candidates) > 0 {
				targetModel = candidates[0].id
			} else {
				targetModel = cleanModel
			}
		} else {
			targetModel = cleanModel
		}
		return targetModel, 0, false, false
	}

	chosen := ownLevel
	if chosen == 0 {
		chosen, _ = antigravityEffortLevel(effort)
	}

	// 1. The id as given, then the effort spelled as a catalog suffix (this is
	//    what routes tiers absent from the table above), then the effort
	//    normalized to its enum name.
	switch {
	case exists(cleanModel):
		targetModel = cleanModel
	case effort != "" && exists(cleanModel+"-"+effort):
		targetModel = cleanModel + "-" + effort
	}
	if targetModel == "" && chosen > 0 {
		if name, ok := antigravityTierName(chosen); ok && exists(base+"-"+name) {
			targetModel = base + "-" + name
		}
	}

	// 2. Nothing matched: take the family sibling whose declared level sits
	//    closest to the mid tier (the cheaper one wins ties, then id so the
	//    choice never depends on map order).
	if targetModel == "" && len(availMap) > 0 {
		type sibling struct {
			id    string
			dist  int
			level int
		}
		var candidates []sibling
		for id, meta := range availMap {
			if !strings.HasPrefix(id, base+"-") {
				continue
			}
			dist := meta.ThinkingLevel - defaultAntigravityThinkingLevel
			if dist < 0 {
				dist = -dist
			}
			candidates = append(candidates, sibling{id, dist, meta.ThinkingLevel})
		}
		sort.Slice(candidates, func(i, j int) bool {
			a, b := candidates[i], candidates[j]
			if a.dist != b.dist {
				return a.dist < b.dist
			}
			if a.level != b.level {
				return a.level < b.level
			}
			return a.id < b.id
		})
		if len(candidates) > 0 {
			targetModel = candidates[0].id
		}
	}

	// 3. Catalog miss (cold cache or retired family): keep the caller's spelling,
	//    defaulting to the mid tier when nothing was expressed.
	if targetModel == "" {
		if chosen == 0 {
			chosen = defaultAntigravityThinkingLevel
		}
		name, _ := antigravityTierName(chosen)
		if name == "" {
			// An effort outside the enum vocabulary: append it verbatim so a
			// future tier still reaches upstream as the suffix it advertises.
			name = effort
		}
		if name != "" && !strings.HasSuffix(cleanModel, "-"+name) {
			targetModel = cleanModel + "-" + name
		} else {
			targetModel = cleanModel
		}
	}

	// The depth to request comes from the catalog entry for the resolved id; the
	// suffix table is only the cold-cache stand-in.
	if meta, ok := availMap[targetModel]; ok {
		thinkingLevel = meta.ThinkingLevel
	}
	if thinkingLevel == 0 {
		if _, level, ok := splitAntigravityTier(targetModel); ok {
			thinkingLevel = level
		}
	}

	// Only models served by Google's own Gemini surface take thinkingConfig; the
	// Claude and GPT-OSS rows on the same account must never receive it. The catalog
	// states that surface per model, so the decision is not a guess about Google's
	// naming. "reasoning" is upstream's own supportsThinking flag.
	if thinkingLevel > 0 {
		if meta, known := availMap[targetModel]; known {
			shouldInjectThinking = antigravityGoogleEngine(meta.APIProvider, targetModel) &&
				slices.Contains(meta.Capabilities, "reasoning")
		} else {
			shouldInjectThinking = antigravityGoogleEngine("", targetModel)
		}
	}

	return targetModel, thinkingLevel, shouldInjectThinking, false
}
