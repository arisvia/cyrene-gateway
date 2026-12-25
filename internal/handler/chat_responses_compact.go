package handler

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/arisvia/cyrene-gateway/internal/auth"
	"github.com/arisvia/cyrene-gateway/internal/model"
	"github.com/arisvia/cyrene-gateway/internal/provider"
	"github.com/arisvia/cyrene-gateway/internal/usage"
)

// handleResponsesCompact proxies OpenAI's POST /v1/responses/compact endpoint directly to
// the resolved provider's /responses/compact endpoint, preserving auth, beta headers,
// 401 token refresh, account failover, and usage accounting.
func (s *Server) handleResponsesCompact(w http.ResponseWriter, r *http.Request) {
	rawBody, err := readRequestBody(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "failed to read request body"})
		return
	}

	var reqBody map[string]any
	if err := unmarshalJSONNoDupKeys(rawBody, &reqBody); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
		return
	}

	modelStr, _ := reqBody["model"].(string)
	if modelStr == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "model is required"})
		return
	}
	cleanModel, _ := provider.ExtractModelReasoningEffort(modelStr)

	keyObj := auth.APIKeyFromContext(r.Context())
	if !keyAllowsModel(keyObj, cleanModel) {
		writeJSON(w, http.StatusForbidden, map[string]string{
			"error": fmt.Sprintf("model '%s' is not allowed for this API key", cleanModel),
		})
		return
	}

	modelInfo, err := provider.ResolveModel(cleanModel, s.DB)
	if err != nil || modelInfo.Provider == "" {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": fmt.Sprintf("cannot resolve model: %s", cleanModel)})
		return
	}
	if provider.IsModelDisabled(cleanModel, s.DB) || provider.IsModelDisabled(modelInfo.Provider+"/"+modelInfo.Model, s.DB) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": fmt.Sprintf("model is disabled: %s", cleanModel)})
		return
	}

	providerInfo, ok := provider.GetProvider(modelInfo.Provider)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": fmt.Sprintf("unknown provider: %s", modelInfo.Provider)})
		return
	}

	conns, err := s.DB.ListConnectionsByProvider(modelInfo.Provider)
	if err != nil || len(conns) == 0 {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": fmt.Sprintf("no active credentials for provider: %s", modelInfo.Provider)})
		return
	}

	var activeConns []model.ProviderConnection
	for _, c := range conns {
		if c.IsActive {
			activeConns = append(activeConns, c)
		}
	}
	if len(activeConns) == 0 {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": fmt.Sprintf("no active credentials for provider: %s", modelInfo.Provider)})
		return
	}

	sessionKey := resolveSessionKey(r, reqBody)
	pinned := s.resolvePinnedConnection(activeConns, r)
	conn := pinned
	if conn == nil {
		conn = s.selectAvailableConnection(activeConns, modelInfo.Model, nil, sessionKey)
	}
	if conn == nil {
		writePoolUnavailable503(w, fmt.Sprintf("all accounts rate-limited for provider: %s", modelInfo.Provider), activeConns)
		return
	}
	s.tryRefreshToken(conn)

	requestID := ensureRequestID(r)
	w.Header().Set(requestIDHeader, requestID)

	workBody := cloneJSONMap(reqBody)
	workBody["model"] = modelInfo.Model
	payloadBytes, err := json.Marshal(workBody)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to encode compact request"})
		return
	}

	endpoint := resolveRequestEndpoint(r, "/v1/responses/compact")
	prompt, turns := extractResponsesPrompt(workBody)

	tried := map[string]bool{conn.ID: true}
	var lastStatus int
	var lastBody []byte

	for cur := conn; cur != nil; {
		retryable, status, errBody := s.attemptResponsesCompact(w, r, payloadBytes, modelInfo, providerInfo, cur, endpoint, prompt, turns)
		if !retryable {
			return
		}
		lastStatus, lastBody = status, errBody
		if pinned != nil {
			break
		}
		if provider.CheckFallbackError(status, string(errBody), cur.Data.BackoffLevel).IsModelSaturation {
			break
		}
		next := s.selectAvailableConnection(activeConns, modelInfo.Model, tried, sessionKey)
		if next != nil {
			tried[next.ID] = true
			s.tryRefreshToken(next)
		}
		cur = next
	}

	if lastStatus == 0 {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error": fmt.Sprintf("no eligible accounts for provider: %s", modelInfo.Provider),
		})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(lastStatus)
	w.Write(wrapErrorWithHint(lastStatus, lastBody, modelInfo.Provider))
}

func buildResponsesCompactURL(baseURL string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if trimmed == "" {
		return ""
	}
	switch {
	case strings.HasSuffix(trimmed, "/responses/compact"):
		return trimmed
	case strings.HasSuffix(trimmed, "/responses"):
		return trimmed + "/compact"
	case strings.HasSuffix(trimmed, "/chat/completions"):
		return strings.TrimSuffix(trimmed, "/chat/completions") + "/responses/compact"
	case strings.HasSuffix(trimmed, "/v1") || strings.Contains(trimmed, "/backend-api/codex"):
		return trimmed + "/responses/compact"
	default:
		return trimmed + "/v1/responses/compact"
	}
}

func (s *Server) attemptResponsesCompact(
	w http.ResponseWriter,
	r *http.Request,
	payloadBytes []byte,
	modelInfo model.ModelInfo,
	providerInfo provider.ProviderInfo,
	conn *model.ProviderConnection,
	endpoint, prompt string,
	turns int,
) (retryable bool, status int, errBody []byte) {
	baseURL, _ := effectiveProviderTarget(providerInfo, conn)
	transport := provider.ResolveTransport(providerInfo, baseURL, "responses", conn)
	targetURL := buildResponsesCompactURL(baseURL)
	if targetURL == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "provider has no upstream base URL"})
		return false, 0, nil
	}

	allowPrivate := s.Config != nil && s.Config.AllowPrivateNetworks
	if _, err := provider.ValidateUpstreamURL(targetURL, allowPrivate); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid upstream URL"})
		return false, 0, nil
	}

	buildReq := func() (*http.Request, error) {
		upReq, reqErr := http.NewRequestWithContext(r.Context(), "POST", targetURL, bytes.NewReader(payloadBytes))
		if reqErr != nil {
			return nil, reqErr
		}
		for k, v := range transport.Headers {
			upReq.Header.Set(k, v)
		}
		if v := r.Header.Get("OpenAI-Service-Tier"); v != "" && upReq.Header.Get("OpenAI-Service-Tier") == "" {
			upReq.Header.Set("OpenAI-Service-Tier", v)
		}
		if v := r.Header.Get("OpenAI-Beta"); v != "" && upReq.Header.Get("OpenAI-Beta") == "" {
			upReq.Header.Set("OpenAI-Beta", v)
		}
		creds := provider.ResolveCredentials(conn, modelInfo.Provider, modelInfo.Model)
		provider.ApplyAuth(upReq, transport, creds)
		upReq.Header.Set("Content-Type", "application/json")
		return upReq, nil
	}

	start := time.Now()
	resp, err := s.doPassthroughWith401Refresh(r, s.getHTTPClient(2*time.Minute), conn, buildReq)
	if err != nil {
		if r.Context().Err() != nil {
			return false, 0, nil
		}
		msg := sanitizeTransportError(err)
		provider.ApplyErrorState(conn, http.StatusBadGateway, msg)
		_ = s.DB.UpdateConnectionHealth(conn.ID, conn.Data)
		return true, http.StatusBadGateway, []byte("upstream request failed: " + msg)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		provider.ApplyErrorState(conn, resp.StatusCode, string(body))
		_ = s.DB.UpdateConnectionHealth(conn.ID, conn.Data)
		s.recordPassthroughError(r, modelInfo, conn.ID, endpoint, start, resp.StatusCode, body, turns, prompt)
		if provider.CheckFallbackError(resp.StatusCode, string(body), conn.Data.BackoffLevel).ShouldFallback {
			return true, resp.StatusCode, body
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(resp.StatusCode)
		w.Write(wrapErrorWithHint(resp.StatusCode, body, modelInfo.Provider))
		return false, 0, nil
	}

	provider.ResetAccountState(conn)
	_ = s.DB.UpdateConnectionHealth(conn.ID, conn.Data)
	uc := s.newPassthroughUsageContext(r, modelInfo, conn.ID, conn.AuthType, endpoint, start, resp.StatusCode, turns, prompt)
	s.proxyNativeJSON(w, r, resp, modelInfo.Model, uc, usage.ExtractFromResponses, extractResponsesOutputText)
	return false, 0, nil
}
