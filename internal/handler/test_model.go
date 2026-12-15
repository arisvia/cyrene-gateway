package handler

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/arisvia/cyrene-gateway/internal/model"
	"github.com/arisvia/cyrene-gateway/internal/provider"
	"github.com/google/uuid"
)

// handleTestModel tests whether a specific model is reachable through the gateway.
// POST /api/models/test
// Body: { "model": "provider/model-id" }
func (s *Server) handleTestModel(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Model        string `json:"model"`
		ConnectionID string `json:"connectionId,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Model == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "model is required"})
		return
	}

	modelInfo, err := provider.ResolveModel(req.Model, s.DB)
	if err != nil || modelInfo.Provider == "" {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": fmt.Sprintf("cannot resolve model: %s", req.Model)})
		return
	}

	providerInfo, ok := provider.GetProvider(modelInfo.Provider)
	if !ok {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": fmt.Sprintf("unknown provider: %s", modelInfo.Provider)})
		return
	}

	conns, err := s.DB.ListConnectionsByProvider(modelInfo.Provider)
	if err != nil || len(conns) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": "no connections for provider"})
		return
	}

	var conn *model.ProviderConnection
	if req.ConnectionID != "" {
		c, err := s.DB.GetConnection(req.ConnectionID)
		if err == nil && c != nil && c.IsActive {
			conn = c
		}
	}
	if conn == nil {
		conn = s.selectAvailableConnection(conns, modelInfo.Model, nil, "")
	}
	if conn == nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": "all connections rate-limited"})
		return
	}

	s.tryRefreshToken(conn)

	if conn.Provider == "antigravity" {
		start := time.Now()
		client := s.getHTTPClient(15 * time.Second)
		projID := conn.Data.Str("projectId")
		if projID == "" && conn.Data.BaseURL == "" {
			var err error
			projID, err = DiscoverAntigravityProject(r.Context(), client, conn.Data.AccessToken)
			if err != nil {
				writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": err.Error(), "latency": time.Since(start).String()})
				return
			}
			conn.Data.SetStr("projectId", projID)
			if err := s.DB.UpdateConnectionProviderData(conn.ID, map[string]any{"projectId": projID}); err != nil {
				writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": "failed to persist project discovery"})
				return
			}
		}

		availableModels := s.getAntigravityAvailableModels()
		targetModel, _, _, isImage := resolveAntigravityModel(modelInfo.Model, "", availableModels)
		upstreamAction := "streamGenerateContent?alt=sse"
		if isImage {
			upstreamAction = "generateContent"
		}
		innerReq := map[string]any{
			"contents": []map[string]any{
				{
					"role":  "user",
					"parts": []map[string]any{{"text": "Hi"}},
				},
			},
			"generationConfig": map[string]any{
				"maxOutputTokens": 5,
			},
		}
		envelope := map[string]any{
			"model":     targetModel,
			"request":   innerReq,
			"userAgent": "antigravity",
			"requestId": fmt.Sprintf("test-%d", time.Now().UnixMilli()),
		}
		if isImage {
			envelope["requestType"] = "image_gen"
		}
		if projID != "" {
			envelope["project"] = projID
		}
		envelopeBytes, _ := json.Marshal(envelope)
		baseURL := provider.AntigravityBaseURL
		if conn.Data.BaseURL != "" {
			baseURL = strings.TrimRight(conn.Data.BaseURL, "/")
		}
		upstreamURL := fmt.Sprintf("%s/v1internal:%s", baseURL, upstreamAction)
		upReq, err := http.NewRequestWithContext(r.Context(), "POST", upstreamURL, bytes.NewReader(envelopeBytes))
		if err != nil {
			writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": err.Error(), "latency": time.Since(start).String()})
			return
		}
		token := conn.Data.AccessToken
		if token == "" && conn.Data.APIKey != "" {
			token = conn.Data.APIKey
		}
		upReq.Header.Set("Authorization", "Bearer "+token)
		upReq.Header.Set("Content-Type", "application/json")
		upReq.Header.Set("Accept", "text/event-stream")
		upReq.Header.Set("User-Agent", provider.AntigravityUserAgent)
		resp, err := client.Do(upReq)
		latency := time.Since(start)
		if err != nil {
			writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": sanitizeTransportError(err), "latency": latency.String()})
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			if ok, errMsg := inspectTestSuccessResponse(resp); !ok {
				writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": errMsg, "latency": latency.String(), "code": resp.StatusCode})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "latency": latency.String(), "code": resp.StatusCode})
			return
		}
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		errMsg := parseUpstreamErrorMessage(resp.StatusCode, errBody)
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": errMsg, "latency": latency.String(), "code": resp.StatusCode})
		return
	}

	if provider.IsQoder(conn.Provider) {
		s.handleTestQoderModel(w, r, conn, modelInfo)
		return
	}

	// Build the probe through PrepareUpstreamRequest so every provider's sanitizer,
	// wire translation (OpenAI/Anthropic/Gemini/Responses), URL suffix, and
	// conversation/fingerprint headers match live traffic.
	rawBody, _ := json.Marshal(map[string]any{
		"model":      modelInfo.Model,
		"max_tokens": 16,
		"stream":     false,
		"messages":   []any{map[string]any{"role": "user", "content": "Hi"}},
	})
	upstreamReq, _, err := provider.PrepareUpstreamRequest(
		r.Context(),
		provider.ExecutionRequest{RawBody: rawBody, Stream: false},
		provider.ExecutionCandidate{
			Connection:   conn,
			ModelInfo:    modelInfo,
			ProviderInfo: providerInfo,
		},
		nil,
	)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": err.Error()})
		return
	}

	client := s.getHTTPClient(30 * time.Second)
	start := time.Now()
	resp, err := client.Do(upstreamReq)
	latency := time.Since(start)

	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": sanitizeTransportError(err), "latency": latency.String()})
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if ok, errMsg := inspectTestSuccessResponse(resp); !ok {
			writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": errMsg, "latency": latency.String(), "code": resp.StatusCode})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "latency": latency.String(), "code": resp.StatusCode})
		return
	}
	errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	errMsg := parseUpstreamErrorMessage(resp.StatusCode, errBody)
	writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": errMsg, "latency": latency.String(), "code": resp.StatusCode})
}

func (s *Server) handleTestQoderModel(w http.ResponseWriter, r *http.Request, conn *model.ProviderConnection, modelInfo model.ModelInfo) {
	start := time.Now()
	client := s.getHTTPClient(30 * time.Second)
	rawToken := conn.Data.AccessToken
	if rawToken == "" {
		rawToken = conn.Data.APIKey
	}
	if rawToken == "" {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": "Qoder credential missing"})
		return
	}
	psdUserID, machineID, organizationID, ideVersion, publicKeyPEM := "", "", "", "", ""
	if psd := conn.Data.ProviderSpecificData; psd != nil {
		psdUserID, _ = psd["userId"].(string)
		machineID, _ = psd["machineId"].(string)
		organizationID, _ = psd["organizationId"].(string)
		ideVersion, _ = psd["ideVersion"].(string)
		if ideVersion == "" {
			ideVersion, _ = psd["qoderIDEVersion"].(string)
		}
		publicKeyPEM, _ = psd["rsaPublicKeyPEM"].(string)
		if publicKeyPEM == "" {
			publicKeyPEM, _ = psd["publicKeyPEM"].(string)
		}
	}
	resolved, err := provider.ResolveQoderCredentialFor(conn.Provider, rawToken, psdUserID, client)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": "Qoder PAT exchange failed: " + err.Error(), "latency": time.Since(start).String()})
		return
	}
	if resolved.UserID == "" {
		resolved.UserID = psdUserID
	}
	creds := provider.QoderCosyCreds{
		ProviderID:     conn.Provider,
		UserID:         resolved.UserID,
		AuthToken:      resolved.AccessToken,
		Name:           conn.Name,
		Email:          conn.Email,
		MachineID:      machineID,
		OrganizationID: organizationID,
		IDEVersion:     ideVersion,
		PublicKeyPEM:   publicKeyPEM,
	}
	bodyMap := map[string]any{
		"model":      modelInfo.Model,
		"max_tokens": 5,
		"stream":     true,
		"messages":   []any{map[string]any{"role": "user", "content": "Hi"}},
	}
	encodedBody, qoderKey, modelSource, err := provider.BuildQoderRequestBody(modelInfo.Model, bodyMap, creds, client, uuid.NewString(), false)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": err.Error(), "latency": time.Since(start).String()})
		return
	}
	chatURL := provider.QoderChatURLForConnection(conn, resolved.AccessToken)
	cosyHeaders, err := provider.BuildQoderCosyHeaders(encodedBody, chatURL, creds)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": "Qoder COSY signing failed: " + err.Error(), "latency": time.Since(start).String()})
		return
	}
	upReq, err := http.NewRequestWithContext(r.Context(), "POST", chatURL, bytes.NewReader(encodedBody))
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": err.Error(), "latency": time.Since(start).String()})
		return
	}
	upReq.Header.Set("Content-Type", "application/json")
	upReq.Header.Set("Accept", "text/event-stream")
	upReq.Header.Set("Cache-Control", "no-cache")
	upReq.Header.Set("User-Agent", provider.QoderCLIUserAgent())
	upReq.Header.Set("X-Model-Key", qoderKey)
	upReq.Header.Set("X-Model-Source", modelSource)
	upReq.Header.Set("Accept-Encoding", "identity")
	for k, v := range cosyHeaders {
		upReq.Header.Set(k, v)
	}
	resp, err := client.Do(upReq)
	latency := time.Since(start)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": sanitizeTransportError(err), "latency": latency.String()})
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		errMsg := parseUpstreamErrorMessage(resp.StatusCode, errBody)
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": errMsg, "latency": latency.String(), "code": resp.StatusCode})
		return
	}
	// Peek until the first real unwrapped SSE chunk or terminal error, skipping SSE
	// metadata lines and Qoder control frames ([NOT_EXCEED_QUOTA], [NOTIFICATIONS]#...).
	scanner := bufio.NewScanner(io.LimitReader(resp.Body, 64*1024))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, ":") || strings.HasPrefix(line, "event:") || strings.HasPrefix(line, "id:") || strings.HasPrefix(line, "retry:") {
			continue
		}
		if sig := provider.ExtractQoderQueueSignalFromLine(line); sig.Queued {
			if sig.PlanRefusal() {
				writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": "Qoder plan refused model (subCode " + sig.SubCode + ")", "latency": latency.String(), "code": http.StatusServiceUnavailable})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "latency": latency.String(), "code": resp.StatusCode})
			return
		}
		data, done := provider.UnwrapQoderSSELine(line, "qoder/"+qoderKey)
		if done && data != "" {
			status, norm := normalizeQoderFailure(data)
			writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": parseUpstreamErrorMessage(status, []byte(norm)), "latency": latency.String(), "code": status})
			return
		}
		if done || data != "" {
			break
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "latency": latency.String(), "code": resp.StatusCode})
}

func isEventStreamContentType(contentType string) bool {
	return strings.Contains(strings.ToLower(contentType), "text/event-stream")
}

// inspectTestSuccessResponse peeks a 2xx probe body (or first SSE data frame) so
// in-band HTTP 200 error envelopes surface as failures without draining an open stream.
func inspectTestSuccessResponse(resp *http.Response) (bool, string) {
	if isEventStreamContentType(resp.Header.Get("Content-Type")) {
		scanner := bufio.NewScanner(io.LimitReader(resp.Body, 64*1024))
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if line == "" || strings.HasPrefix(line, ":") ||
				strings.HasPrefix(line, "event:") ||
				strings.HasPrefix(line, "id:") ||
				strings.HasPrefix(line, "retry:") {
				continue
			}
			if strings.HasPrefix(line, "data:") {
				payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
				if payload == "" || payload == "[DONE]" {
					return true, ""
				}
				return checkTestEnvelopeOK(resp.StatusCode, []byte(payload))
			}
			return checkTestEnvelopeOK(resp.StatusCode, []byte(line))
		}
		return true, ""
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
	return checkTestEnvelopeOK(resp.StatusCode, body)
}

func checkTestEnvelopeOK(statusCode int, body []byte) (bool, string) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return true, ""
	}
	var env struct {
		Error json.RawMessage `json:"error"`
		Code  json.RawMessage `json:"code"`
		Msg   string          `json:"msg"`
	}
	if err := json.Unmarshal(trimmed, &env); err != nil {
		return true, ""
	}
	if rawErr := string(bytes.TrimSpace(env.Error)); rawErr != "" {
		switch rawErr {
		case "null", "false", `""`, "{}", "[]":
		default:
			return false, parseUpstreamErrorMessage(statusCode, trimmed)
		}
	}
	code := strings.TrimSpace(strings.Trim(string(env.Code), `"`))
	if code != "" && code != "null" && code != "0" && code != "200" && env.Msg != "" {
		return false, parseUpstreamErrorMessage(statusCode, trimmed)
	}
	return true, ""
}

func parseUpstreamErrorMessage(statusCode int, body []byte) string {
	defaultMsg := fmt.Sprintf("HTTP %d", statusCode)
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return defaultMsg
	}
	format := func(code, msg string) string {
		code = strings.TrimSpace(strings.Trim(code, `"`))
		msg = strings.TrimSpace(msg)
		if code == "" || code == "null" || code == "0" || code == fmt.Sprintf("%d", statusCode) {
			if msg != "" {
				return fmt.Sprintf("HTTP %d: %s", statusCode, msg)
			}
			return defaultMsg
		}
		if msg != "" {
			return fmt.Sprintf("HTTP %d (code %s): %s", statusCode, code, msg)
		}
		return fmt.Sprintf("HTTP %d (code %s)", statusCode, code)
	}
	if trimmed[0] == '[' {
		var arr []json.RawMessage
		if json.Unmarshal(trimmed, &arr) == nil && len(arr) > 0 {
			trimmed = bytes.TrimSpace(arr[0])
		}
	}
	var errObj struct {
		Code    json.RawMessage `json:"code"`
		Error   any             `json:"error"`
		Message string          `json:"message"`
		Msg     string          `json:"msg"`
	}
	if err := json.Unmarshal(trimmed, &errObj); err == nil {
		topCode := strings.TrimSpace(string(errObj.Code))
		if msg, ok := errObj.Error.(string); ok && msg != "" {
			return format(topCode, msg)
		} else if errMap, ok := errObj.Error.(map[string]any); ok {
			nestedCode := topCode
			if c, ok := errMap["code"]; ok && c != nil {
				if f, ok := c.(float64); ok && f == float64(int64(f)) {
					nestedCode = fmt.Sprintf("%d", int64(f))
				} else {
					nestedCode = fmt.Sprintf("%v", c)
				}
			}
			if m, ok := errMap["message"].(string); ok && m != "" {
				return format(nestedCode, m)
			}
			if m, ok := errMap["msg"].(string); ok && m != "" {
				return format(nestedCode, m)
			}
			if nestedCode != "" {
				return format(nestedCode, "")
			}
		} else if errObj.Message != "" {
			return format(topCode, errObj.Message)
		} else if errObj.Msg != "" {
			return format(topCode, errObj.Msg)
		} else if topCode != "" {
			return format(topCode, "")
		}
	}
	// HTML error pages (CDN/WAF/reverse-proxy): extract <title> if available instead of raw markup.
	lowerTrimmed := strings.ToLower(string(trimmed))
	if strings.HasPrefix(lowerTrimmed, "<!doctype html") || strings.HasPrefix(lowerTrimmed, "<html") {
		if title := extractHTMLTitle(string(trimmed)); title != "" {
			return fmt.Sprintf("HTTP %d: %s", statusCode, truncateUTF8(title, 200))
		}
		return defaultMsg
	}
	// Non-JSON plain-text body (WAF / proxy / gateway): surface a compact snippet.
	snippet := strings.Join(strings.Fields(string(trimmed)), " ")
	if len(snippet) > 200 {
		snippet = truncateUTF8(snippet, 200) + "..."
	}
	if snippet != "" {
		return fmt.Sprintf("HTTP %d: %s", statusCode, snippet)
	}
	return defaultMsg
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes || maxBytes <= 0 {
		return s
	}
	cut := maxBytes
	for cut > 0 && (s[cut]&0xC0) == 0x80 {
		cut--
	}
	return s[:cut]
}

func extractHTMLTitle(html string) string {
	lower := strings.ToLower(html)
	start := strings.Index(lower, "<title")
	if start < 0 {
		return ""
	}
	gt := strings.IndexByte(lower[start:], '>')
	if gt < 0 {
		return ""
	}
	bodyStart := start + gt + 1
	end := strings.Index(lower[bodyStart:], "</title>")
	if end < 0 {
		return ""
	}
	return strings.Join(strings.Fields(html[bodyStart:bodyStart+end]), " ")
}
