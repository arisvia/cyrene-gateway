package handler

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/arisvia/cyrene-gateway/internal/media"
	"github.com/arisvia/cyrene-gateway/internal/model"
	"github.com/arisvia/cyrene-gateway/internal/provider"
)

// handleTestBatch tests connections in parallel: POST /api/providers/test-batch, body {
// "ids": [...] } (empty = all active).
func (s *Server) handleTestBatch(w http.ResponseWriter, r *http.Request) {
	var req struct {
		IDs []string `json:"ids"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON"})
		return
	}

	conns, err := s.DB.ListConnections()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to list connections"})
		return
	}

	// Filter to requested IDs or all active
	idSet := make(map[string]bool, len(req.IDs))
	for _, id := range req.IDs {
		idSet[id] = true
	}

	type result struct {
		ID      string `json:"id"`
		Name    string `json:"name"`
		Latency string `json:"latency,omitempty"`
		Error   string `json:"error,omitempty"`
		Code    int    `json:"code,omitempty"`
		OK      bool   `json:"ok"`
	}

	var targets []string
	for _, c := range conns {
		if len(idSet) > 0 {
			if idSet[c.ID] {
				targets = append(targets, c.ID)
			}
		} else if c.IsActive {
			targets = append(targets, c.ID)
		}
	}

	if len(targets) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"results": []result{}, "total": 0})
		return
	}

	// Parallel test with concurrency limit
	const maxConcurrent = 10
	sem := make(chan struct{}, maxConcurrent)
	results := make([]result, len(targets))
	var wg sync.WaitGroup

	for i, id := range targets {
		wg.Add(1)
		go func(idx int, connID string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			conn, err := s.DB.GetConnection(connID)
			if err != nil {
				results[idx] = result{ID: connID, OK: false, Error: "not found"}
				return
			}

			name := conn.Name
			if name == "" {
				name = conn.Provider
			}

			res := s.testConnection(r, conn, s.getHTTPClient(30*time.Second))
			results[idx] = result{
				ID:      connID,
				Name:    name,
				OK:      res.OK,
				Latency: res.Latency,
				Code:    res.Code,
				Error:   res.Error,
			}
		}(i, id)
	}
	wg.Wait()

	passed := 0
	for _, res := range results {
		if res.OK {
			passed++
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"results": results,
		"total":   len(results),
		"passed":  passed,
		"failed":  len(results) - passed,
	})
}

// testResult is the internal result of a single connection test.
type testResult struct {
	Latency   string
	Error     string
	LatencyMS int64
	Code      int
	OK        bool
}

// probeModel picks a model this connection really serves (synced catalog + custom models;
// "" = unknown, keep the built-in default) instead of a hard-named id that upstream
// retirement would misreport as a broken credential; skips image/TTS/embedding entries
// (probe sends chat contents) and prefers plain chat models because a few-token budget
// can vanish entirely into reasoning.
func (s *Server) probeModel(conn *model.ProviderConnection) string {
	if s.DB == nil || conn == nil {
		return ""
	}
	type candidate struct {
		id   string
		chat bool
		lean bool
	}
	var candidates []candidate

	cached, _ := s.cachedProviderModels(conn.Provider)
	for _, m := range cached {
		if m.ID == "" {
			continue
		}
		candidates = append(candidates, candidate{
			id:   m.ID,
			chat: len(m.Capabilities) == 0 || slices.Contains(m.Capabilities, "chat"),
			lean: !slices.Contains(m.Capabilities, "reasoning"),
		})
	}
	for _, cm := range s.loadCustomModels(conn.ID) {
		if cm.ID != "" {
			candidates = append(candidates, candidate{id: cm.ID, chat: true, lean: true})
		}
	}

	lean, any := "", ""
	for _, c := range candidates {
		if !c.chat || provider.IsModelDisabled(conn.Provider+"/"+c.id, s.DB) {
			continue
		}
		if any == "" {
			any = c.id
		}
		if c.lean && lean == "" {
			lean = c.id
		}
	}
	if lean != "" {
		return lean
	}
	return any
}

// testConnection performs a single provider connection test with the caller's transport.
func (s *Server) testConnection(r *http.Request, conn *model.ProviderConnection, client *http.Client) testResult {
	providerInfo, ok := provider.GetProvider(conn.Provider)
	if !ok {
		// Check if it is a pure media provider
		if mp, isMedia := media.Registry[conn.Provider]; isMedia {
			return s.testMediaConnection(r, conn, mp)
		}
		return testResult{Error: "unknown provider: " + conn.Provider}
	}
	if conn.Provider == "antigravity" {
		s.tryRefreshToken(conn)
		start := time.Now()
		client := s.getHTTPClient(15 * time.Second)
		projID, err := DiscoverAntigravityProject(r.Context(), client, conn.Data.AccessToken)
		latency := time.Since(start)
		if err != nil {
			// Persist here because this branch returns before the final status block;
			// otherwise a recovered account shows its old failure forever.
			conn.Data.TestStatus = "error"
			conn.Data.LastError = err.Error()
			if conn.ID != "" {
				s.DB.UpdateConnectionHealth(conn.ID, conn.Data)
			}
			return testResult{OK: false, Latency: latency.String(), LatencyMS: latency.Milliseconds(), Error: err.Error()}
		}
		conn.Data.SetStr("projectId", projID)
		if conn.ID != "" {
			if err := s.DB.UpdateConnectionProviderData(conn.ID, map[string]any{"projectId": projID}); err != nil {
				return testResult{OK: false, Latency: latency.String(), LatencyMS: latency.Milliseconds(), Error: "failed to persist project discovery"}
			}
		}
		// Generation-surface probe: loadCodeAssist can return 200 while generateContent
		// is TOS-blocked (surface-scoped enforcement), so prove inference with a minimal
		// request.
		genModel := s.probeModel(conn)
		if genModel == "" {
			genModel = "gemini-3-flash"
		}
		targetModel, _, _, isImage := resolveAntigravityModel(genModel, "", s.getAntigravityAvailableModels())
		upstreamAction := "streamGenerateContent?alt=sse"
		if isImage {
			upstreamAction = "generateContent"
		}
		envelope := map[string]any{
			"project":   projID,
			"model":     targetModel,
			"userAgent": "antigravity",
			"requestId": fmt.Sprintf("probe-%d", time.Now().UnixMilli()),
			"request": map[string]any{
				"contents":         []any{map[string]any{"role": "user", "parts": []any{map[string]any{"text": "ping"}}}},
				"generationConfig": map[string]any{"maxOutputTokens": 1},
			},
		}
		if isImage {
			envelope["requestType"] = "image_gen"
		}
		genBody, _ := json.Marshal(envelope)
		genBase := provider.AntigravityBaseURL
		if conn.Data.BaseURL != "" {
			genBase = strings.TrimRight(conn.Data.BaseURL, "/")
		}
		genURL := fmt.Sprintf("%s/v1internal:%s", genBase, upstreamAction)
		genReq, genErr := http.NewRequestWithContext(r.Context(), "POST", genURL, bytes.NewReader(genBody))
		if genErr != nil {
			return testResult{OK: false, Error: "failed to create generation probe"}
		}
		genReq.Header.Set("Authorization", "Bearer "+conn.Data.AccessToken)
		genReq.Header.Set("Content-Type", "application/json")
		if !isImage {
			genReq.Header.Set("Accept", "text/event-stream")
		}
		genReq.Header.Set("User-Agent", provider.AntigravityUserAgent)
		genResp, genErr := client.Do(genReq)
		if genErr != nil {
			conn.Data.TestStatus = "error"
			conn.Data.LastError = "generation probe: " + genErr.Error()
			if conn.ID != "" {
				s.DB.UpdateConnectionHealth(conn.ID, conn.Data)
			}
			return testResult{OK: false, Latency: latency.String(), LatencyMS: latency.Milliseconds(), Error: conn.Data.LastError}
		}
		defer genResp.Body.Close()
		if genResp.StatusCode != http.StatusOK {
			genRespBody, _ := io.ReadAll(io.LimitReader(genResp.Body, 4096))
			errMsg := parseUpstreamErrorMessage(genResp.StatusCode, genRespBody)
			conn.Data.TestStatus = "error"
			conn.Data.LastError = errMsg
			if conn.ID != "" {
				s.DB.UpdateConnectionHealth(conn.ID, conn.Data)
			}
			return testResult{OK: false, Latency: latency.String(), LatencyMS: latency.Milliseconds(), Code: genResp.StatusCode, Error: errMsg}
		}
		if ok, errMsg := inspectTestSuccessResponse(genResp); !ok {
			latency = time.Since(start)
			conn.Data.TestStatus = "error"
			conn.Data.LastError = errMsg
			if conn.ID != "" {
				s.DB.UpdateConnectionHealth(conn.ID, conn.Data)
			}
			return testResult{OK: false, Latency: latency.String(), LatencyMS: latency.Milliseconds(), Code: genResp.StatusCode, Error: errMsg}
		}
		latency = time.Since(start)
		// Mirror the 2xx path: a live probe clears the account's error state and parked
		// model locks.
		provider.ResetAccountState(conn)
		lockPatch := provider.ModelLockRemovalPatch(conn.Data.ProviderSpecificData)
		provider.ClearModelLocks(conn)
		if conn.ID != "" {
			conn.Data.TestStatus = "ok"
			conn.Data.LastError = ""
			s.DB.UpdateConnectionHealth(conn.ID, conn.Data)
			if len(lockPatch) > 0 {
				_ = s.DB.UpdateConnectionProviderData(conn.ID, lockPatch)
			}
		}
		return testResult{OK: true, Latency: latency.String(), LatencyMS: latency.Milliseconds(), Code: http.StatusOK}
	}

	baseURL, effectiveAPIType := providerInfo.EffectiveBaseURL(conn.AuthType, conn.Data.APIKey != "")
	if conn.Data.BaseURL != "" {
		baseURL = conn.Data.BaseURL
		effectiveAPIType = providerInfo.APIType
	}
	if baseURL == "" {
		return testResult{Error: "no base URL configured"}
	}

	s.tryRefreshToken(conn)

	// Resolve the provider transport for both URL building and auth injection so tests
	// exercise the real upstream path.
	transport := provider.ResolveTransport(providerInfo, baseURL, effectiveAPIType, conn)
	creds := provider.Credentials{
		APIKey:               conn.Data.APIKey,
		AccessToken:          conn.Data.AccessToken,
		ProviderSpecificData: conn.Data.ProviderSpecificData,
	}
	if (conn.Provider == "opencode" || conn.Provider == "opencode-go") && strings.TrimSpace(creds.Token()) == "" {
		return testResult{OK: false, Error: "API key is required for OpenCode"}
	}

	var targetURL string
	var testBody []byte
	var qoderCredential *provider.QoderResolvedCredential
	var preparedReq *http.Request
	var extraHeaders map[string]string
	// Prefer a model this account really has; the literals are cold-cache defaults.
	probe := func(fallback string) string {
		if m := s.probeModel(conn); m != "" {
			return m
		}
		return fallback
	}
	switch effectiveAPIType {
	case "anthropic":
		chatModel := probe("claude-3-haiku-20240307")
		targetURL = provider.BuildTransportURL(transport, chatModel, false)
		testBody, _ = json.Marshal(map[string]any{
			"model":      chatModel,
			"max_tokens": 5,
			"messages":   []any{map[string]any{"role": "user", "content": "Hi"}},
		})
	case "gemini":
		chatModel := probe("gemini-2.0-flash")
		targetURL = provider.BuildTransportURL(transport, chatModel, false)
		testBody, _ = json.Marshal(map[string]any{
			"contents": []any{map[string]any{"role": "user", "parts": []any{map[string]any{"text": "Hi"}}}},
		})
	default:
		if provider.IsQoder(conn.Provider) {
			// Probe the COSY-signed model list like the chat path (dt-... passes through
			// with stored userId, pt-... exchanges for job token + userId); the registry
			// base URL is the SSE chat endpoint and a probe URL derived from it always
			// 404s.
			rawToken := conn.Data.AccessToken
			if rawToken == "" {
				rawToken = creds.APIKey
			}
			if rawToken == "" {
				return testResult{OK: false, Error: "Qoder credential missing: add a PAT or re-authorize via OAuth"}
			}
			psdUserID := ""
			if conn.Data.ProviderSpecificData != nil {
				psdUserID, _ = conn.Data.ProviderSpecificData["userId"].(string)
			}
			resolved, err := provider.ResolveQoderCredentialFor(conn.Provider, rawToken, psdUserID, client)
			if err != nil {
				return testResult{OK: false, Error: "Qoder PAT 兑换失败: " + err.Error()}
			}
			if resolved.UserID == "" {
				resolved.UserID = psdUserID
			}
			qoderCredential = resolved
			targetURL = provider.QoderModelListURL(conn.Provider, resolved.AccessToken)
			testBody = nil
		} else if conn.Provider == "codebuddy-cn" {
			// CodeBuddy CN only accepts streaming chat completions with the full
			// CLI fingerprint, leading system prompt, and conversation/request ID
			// header family; reuse PrepareUpstreamRequest so probes stay in sync.
			prep, prepErr := prepareProbeRequest(r, conn, providerInfo, probe("glm-5.3-flash"))
			if prepErr != nil {
				return testResult{OK: false, Error: prepErr.Error()}
			}
			preparedReq = prep
		} else if effectiveAPIType == "responses" && conn.Provider == "openai" && conn.Data.BaseURL == "" {
			// OpenAI OAuth (Codex) uses chatgpt.com/backend-api/codex/responses
			// and has no /models endpoint; probe with a minimal Responses request.
			prep, prepErr := prepareProbeRequest(r, conn, providerInfo, probe("gpt-5.1-codex-mini"))
			if prepErr != nil {
				return testResult{OK: false, Error: prepErr.Error()}
			}
			preparedReq = prep
		} else if conn.Provider == "codebuddy" && providerInfo.ModelsURL != "" {
			// CodeBuddy Intl has no /models on its chat base: probe the account catalog
			// (/v3/config) model sync uses; a user base-URL override wins, derived like
			// handleRefreshModels.
			targetURL = providerInfo.ModelsURL
			if conn.Data.BaseURL != "" {
				targetURL = provider.BuildModelsURL(baseURL)
			} else {
				extraHeaders = provider.ModelsFetchFor(providerInfo).Headers
			}
			testBody = nil
		} else if conn.Provider == "opencode" || conn.Provider == "opencode-go" {
			targetURL = baseURL
			if !strings.HasSuffix(targetURL, "/chat/completions") {
				targetURL = strings.TrimRight(targetURL, "/") + "/chat/completions"
			}
			testModel := probe("big-pickle")
			creds = provider.ResolveCredentials(conn, conn.Provider, testModel)
			testBody, _ = json.Marshal(map[string]any{
				"model":      testModel,
				"max_tokens": 1,
				"messages":   []any{map[string]any{"role": "user", "content": "ping"}},
			})
		} else {
			// For OpenAI-compatible providers, test via the models endpoint.
			targetURL = provider.BuildModelsURL(baseURL)
			if transport.URLSuffix != "" {
				targetURL = strings.TrimRight(baseURL, "/") + transport.URLSuffix
			}
			testBody = nil
		}
	}

	var req *http.Request
	var err error
	if preparedReq != nil {
		req = preparedReq
	} else {
		if testBody != nil {
			req, err = http.NewRequestWithContext(r.Context(), "POST", targetURL, bytes.NewReader(testBody))
		} else {
			req, err = http.NewRequestWithContext(r.Context(), "GET", targetURL, nil)
		}
		if err != nil {
			return testResult{Error: "failed to create test request"}
		}

		for k, v := range transport.Headers {
			req.Header.Set(k, v)
		}
		if qoderCredential != nil {
			var machineID, organizationID string
			if conn.Data.ProviderSpecificData != nil {
				machineID, _ = conn.Data.ProviderSpecificData["machineId"].(string)
				organizationID, _ = conn.Data.ProviderSpecificData["organizationId"].(string)
			}
			headers, err := provider.BuildQoderCosyHeaders(nil, targetURL, provider.QoderCosyCreds{
				ProviderID:     conn.Provider,
				UserID:         qoderCredential.UserID,
				AuthToken:      qoderCredential.AccessToken,
				Name:           conn.Name,
				Email:          conn.Email,
				MachineID:      machineID,
				OrganizationID: organizationID,
			})
			if err != nil {
				return testResult{OK: false, Error: "Qoder COSY signing failed: " + err.Error()}
			}
			for k, v := range headers {
				req.Header.Set(k, v)
			}
			req.Header.Set("User-Agent", provider.QoderCLIUserAgent())
		} else {
			provider.ApplyAuth(req, transport, creds)
		}
		for k, v := range extraHeaders {
			req.Header.Set(k, v)
		}
		req.Header.Set("Content-Type", "application/json")
	}
	start := time.Now()
	resp, err := client.Do(req)
	latency := time.Since(start)

	if err != nil {
		conn.Data.TestStatus = "error"
		conn.Data.LastError = err.Error()
		if conn.ID != "" {
			s.DB.UpdateConnectionHealth(conn.ID, conn.Data)
		}
		return testResult{OK: false, Latency: latency.String(), LatencyMS: latency.Milliseconds(), Error: err.Error()}
	}
	defer resp.Body.Close()
	isSSE := isEventStreamContentType(resp.Header.Get("Content-Type"))
	if resp.StatusCode >= 200 && resp.StatusCode < 300 && isSSE {
		if ok, errMsg := inspectTestSuccessResponse(resp); !ok {
			conn.Data.TestStatus = "error"
			conn.Data.LastError = errMsg
			if conn.ID != "" {
				s.DB.UpdateConnectionHealth(conn.ID, conn.Data)
			}
			return testResult{OK: false, Latency: latency.String(), LatencyMS: latency.Milliseconds(), Code: resp.StatusCode, Error: errMsg}
		}
	}
	var bodyBytes []byte
	if !isSSE || resp.StatusCode < 200 || resp.StatusCode >= 300 {
		bodyBytes, _ = io.ReadAll(io.LimitReader(resp.Body, 4096))
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 && !isSSE {
		if ok, errMsg := checkTestEnvelopeOK(resp.StatusCode, bodyBytes); !ok {
			conn.Data.TestStatus = "error"
			conn.Data.LastError = errMsg
			if conn.ID != "" {
				s.DB.UpdateConnectionHealth(conn.ID, conn.Data)
			}
			return testResult{OK: false, Latency: latency.String(), LatencyMS: latency.Milliseconds(), Code: resp.StatusCode, Error: errMsg}
		}
	}

	if conn.Provider == "opencode" || conn.Provider == "opencode-go" {
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			errMsg := "invalid OpenCode API key"
			var errResp struct {
				Error struct {
					Message string `json:"message"`
				} `json:"error"`
			}
			if json.Unmarshal(bodyBytes, &errResp) == nil && errResp.Error.Message != "" {
				errMsg = errResp.Error.Message
			}
			conn.Data.TestStatus = "error"
			conn.Data.LastError = errMsg
			if conn.ID != "" {
				s.DB.UpdateConnectionHealth(conn.ID, conn.Data)
			}
			return testResult{OK: false, Latency: latency.String(), LatencyMS: latency.Milliseconds(), Code: resp.StatusCode, Error: errMsg}
		}
	}

	if (resp.StatusCode >= 200 && resp.StatusCode < 300) ||
		((conn.Provider == "opencode" || conn.Provider == "opencode-go") && resp.StatusCode < 500) {
		provider.ResetAccountState(conn)
		lockPatch := provider.ModelLockRemovalPatch(conn.Data.ProviderSpecificData)
		provider.ClearModelLocks(conn)
		if conn.ID != "" {
			conn.Data.TestStatus = "ok"
			conn.Data.LastError = ""
			s.DB.UpdateConnectionHealth(conn.ID, conn.Data)
			if len(lockPatch) > 0 {
				if err := s.DB.UpdateConnectionProviderData(conn.ID, lockPatch); err != nil {
					return testResult{Error: "failed to reset model locks"}
				}
			}
		}
		return testResult{OK: true, Latency: latency.String(), LatencyMS: latency.Milliseconds(), Code: resp.StatusCode}
	}

	errMsg := parseUpstreamErrorMessage(resp.StatusCode, bodyBytes)
	conn.Data.TestStatus = "error"
	conn.Data.LastError = errMsg
	if conn.ID != "" {
		s.DB.UpdateConnectionHealth(conn.ID, conn.Data)
	}
	return testResult{OK: false, Latency: latency.String(), LatencyMS: latency.Milliseconds(), Code: resp.StatusCode, Error: errMsg}
}

func prepareProbeRequest(r *http.Request, conn *model.ProviderConnection, providerInfo provider.ProviderInfo, chatModel string) (*http.Request, error) {
	rawBody, _ := json.Marshal(map[string]any{
		"model":      chatModel,
		"max_tokens": 16,
		"stream":     true,
		"messages":   []any{map[string]any{"role": "user", "content": "Hi"}},
	})
	prep, _, err := provider.PrepareUpstreamRequest(
		r.Context(),
		provider.ExecutionRequest{Model: chatModel, RawBody: rawBody, Stream: true},
		provider.ExecutionCandidate{
			Connection:   conn,
			ModelInfo:    model.ModelInfo{Provider: conn.Provider, Model: chatModel},
			ProviderInfo: providerInfo,
		},
		nil,
	)
	return prep, err
}

// testMediaConnection tests connectivity and credentials for a media provider.
func (s *Server) testMediaConnection(r *http.Request, conn *model.ProviderConnection, mp *media.MediaProviderInfo) testResult {
	start := time.Now()
	token := conn.Data.APIKey
	if token == "" {
		token = conn.Data.AccessToken
	}
	creds := media.Credentials{APIKey: token}

	ok, code, err := s.MediaClient.TestCredentials(r.Context(), conn.Provider, creds, conn.Data.BaseURL)
	latency := time.Since(start)
	if err != nil || !ok {
		errMsg := "test failed"
		if err != nil {
			errMsg = err.Error()
		}
		return testResult{
			OK:        false,
			Code:      code,
			Error:     errMsg,
			Latency:   latency.String(),
			LatencyMS: latency.Milliseconds(),
		}
	}

	return testResult{
		OK:        true,
		Code:      code,
		Latency:   latency.String(),
		LatencyMS: latency.Milliseconds(),
	}
}
