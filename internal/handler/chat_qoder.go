package handler

// Qoder chat handler: COSY-signed requests to api3.qoder.sh with SSE
// envelope unwrapping. Ported from 9router executors/qoder.js.

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/arisvia/cyrene-gateway/internal/db"
	"github.com/arisvia/cyrene-gateway/internal/model"
	"github.com/arisvia/cyrene-gateway/internal/provider"
	"github.com/arisvia/cyrene-gateway/internal/usage"
)

// qoderPeekedBody rejoins a peeked SSE line (and any read-ahead bytes) with the
// live upstream body so downstream parsers see the byte stream unchanged.
type qoderPeekedBody struct {
	io.Reader
	io.Closer
}

// qoderQueueWaitBudget caps how long one request will sit inside Qoder's upstream
// queue before the gateway gives up on it. It also bounds how long a queued account
// stays parked for that model, so a parked account can never outlive the patience of
// the request that parked it.
var (
	qoderQueueWaitBudget  = 10 * time.Minute
	qoderMaxQueueAttempts = 40
)

// qoderCOSYBodySoftLimitBytes warns when encoded COSY payloads grow large enough
// to trigger upstream HTTP 500 body-size rejections.
const qoderCOSYBodySoftLimitBytes = 240 * 1024

func formatQoderQueueMeta(sig provider.QoderQueueSignal) string {
	var parts []string
	if sig.QueueType != "" {
		parts = append(parts, "queueType="+sig.QueueType)
	}
	if sig.QueueCount > 0 || sig.QueueType != "" {
		parts = append(parts, "queueCount="+strconv.Itoa(sig.QueueCount))
	}
	if sig.SubCode != "" {
		parts = append(parts, "subCode="+sig.SubCode)
	}
	return strings.Join(parts, ", ")
}

// qoderQueueYieldAfterSec is the suggested upstream wait from which a queued Qoder
// account stops being worth sleeping on. The observed waits split cleanly: 1 s is
// admission control on a busy-but-moving pool, while 28–300 s is a real queue
// (measured over one 54-minute window: 453 queue events, p50 wait 43.5 s, max
// 301.9 s, zero completions on the Intl account).
const qoderQueueYieldAfterSec = 15

// qoderQueueYield parks a queued account on exactly the model it is queued for and
// hands the request to another connection, returning true when the caller should
// fall over. Qoder's 10605 is a *pre-execution* queue — the completion has not
// started — so trying a sibling cannot double-bill, and the queue is per-account
// capacity: sleeping out the budget on one account while another idles is how a
// client's own retry budget runs out first.
//
// It deliberately declines, leaving the in-place wait as the answer, when nothing
// new would be gained: the response is already committed to the client, the
// suggested wait is a blip below qoderQueueYieldAfterSec, or no *other* connection
// of this provider can take the model right now. A single account has nowhere to
// hand off to, and a client that named this provider explicitly is never rerouted to
// a different provider on its behalf.
func (s *Server) qoderQueueYield(conn *model.ProviderConnection, modelInfo model.ModelInfo, retrySec int, headersCommitted, planRefusal bool) bool {
	if s.DB == nil || headersCommitted || (!planRefusal && retrySec < qoderQueueYieldAfterSec) {
		return false
	}
	siblings, err := s.DB.ListConnectionsByProvider(modelInfo.Provider)
	if err != nil {
		return false
	}
	alternatives := 0
	for _, c := range siblings {
		if !c.IsActive || c.ID == conn.ID || provider.IsAccountUnavailable(c.Data.RateLimitedUntil) ||
			provider.IsModelLockActive(&c, modelInfo.Model) {
			continue
		}
		alternatives++
	}
	if alternatives == 0 {
		return false
	}

	park := time.Duration(retrySec) * time.Second
	if planRefusal {
		// Plan refusals are account-tier blocks rather than short congestion blips,
		// so keep this account out of rotation across siblings for the quota window.
		if park < provider.CooldownQuota {
			park = provider.CooldownQuota
		}
	} else if park > qoderQueueWaitBudget {
		park = qoderQueueWaitBudget
	}
	until := time.Now().Add(park)
	patch := map[string]any{"modelLock_" + modelInfo.Model: until.UTC().Format(time.RFC3339)}
	if err := s.DB.UpdateConnectionProviderData(conn.ID, patch); err != nil {
		return false
	}
	// Keep the in-memory copy honest: this request's own bookkeeping must not treat
	// the account as free again.
	provider.SetModelLock(conn, modelInfo.Model, park)
	slog.Info("Qoder account unavailable for model; parking and failing over",
		slog.String("provider", modelInfo.Provider),
		slog.String("model", modelInfo.Model),
		slog.String("connection", conn.ID),
		slog.Bool("planRefusal", planRefusal),
		slog.Int("suggestedWaitSec", retrySec),
		slog.Int("alternatives", alternatives))
	return true
}

// handleQoderChat executes a chat request against Qoder's COSY-signed endpoint.
// It returns retryable=true when this account failed in a way another account
// could survive and nothing has been written to w yet, so the caller may retry
// with the next connection.
func (s *Server) handleQoderChat(w http.ResponseWriter, r *http.Request, req ChatCompletionRequest, rawBody []byte, modelInfo model.ModelInfo, conn *model.ProviderConnection, providerInfo provider.ProviderInfo) (retryable bool, status int, errBody []byte) {
	psd := conn.Data.ProviderSpecificData
	userID := ""
	machineID := ""
	organizationID := ""
	if psd != nil {
		userID, _ = psd["userId"].(string)
		machineID, _ = psd["machineId"].(string)
		organizationID, _ = psd["organizationId"].(string)
	}

	rawToken := conn.Data.AccessToken
	if rawToken == "" {
		rawToken = conn.Data.APIKey
	}
	if rawToken == "" {
		// Missing credential on this account only; another may be usable.
		return true, 0, nil
	}

	clientTimeout := 5 * time.Minute
	if req.Stream {
		clientTimeout = 0
	}
	client := s.getHTTPClient(clientTimeout)

	// PAT (pt-...) → exchange for short-lived job token + resolve userId so
	// COSY signing works (9router@9c9dd7b1, @d433c0b2). Device/job tokens
	// pass through unchanged.
	resolved, err := provider.ResolveQoderCredentialFor(conn.Provider, rawToken, userID, client)
	if err != nil {
		slog.Warn("Qoder PAT exchange failed", slog.String("connection", conn.ID), "error", err)
		return true, 0, nil
	}
	if resolved.UserID == "" {
		resolved.UserID = userID
	}
	if resolved.UserID == "" {
		return true, 0, nil
	}

	ideVersion, _ := conn.Data.ProviderSpecificData["ideVersion"].(string)
	if ideVersion == "" {
		ideVersion, _ = conn.Data.ProviderSpecificData["qoderIDEVersion"].(string)
	}
	publicKeyPEM, _ := conn.Data.ProviderSpecificData["rsaPublicKeyPEM"].(string)
	if publicKeyPEM == "" {
		publicKeyPEM, _ = conn.Data.ProviderSpecificData["publicKeyPEM"].(string)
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

	// Build the request body map from the raw body to preserve unknown fields
	var bodyMap map[string]any
	json.Unmarshal(rawBody, &bodyMap)
	s.applyLoopGuard(bodyMap, rawBody, "openai", modelInfo.Provider, req.Model, modelInfo.Model, req.Tools != nil)
	s.applyTokenSaver(bodyMap, "openai", modelInfo.Provider, req.Model, modelInfo.Model, r)

	start := time.Now()
	endpoint := resolveRequestEndpoint(r, "/v1/chat/completions")
	s.publishRequestEvent(r, RequestEvent{Type: "routing", Provider: modelInfo.Provider, Model: modelInfo.Model, Endpoint: endpoint, Status: "routing"})

	queueWaited := time.Duration(0)
	attemptRequestID := uuid.New().String()
	attemptsUsed := 0

	var (
		resp             *http.Response
		qoderKey         string
		lastQueueSig     provider.QoderQueueSignal
		lastEncodedBytes int
	)

	// The upstream model key only exists once the first attempt has built the
	// body, so audit text falls back to the requested model for a cancel before
	// any attempt reported back.
	queueLabel := func() string {
		if qoderKey != "" {
			return qoderKey
		}
		return modelInfo.Model
	}

	// Send helper that preserves the logical request_id across queue retries
	// while updating is_retry and re-signing fresh COSY headers on each attempt.
	sendAttempt := func(isRetry bool) (*http.Response, string, error) {
		encodedBody, key, modelSource, err := provider.BuildQoderRequestBody(modelInfo.Model, bodyMap, creds, client, attemptRequestID, isRetry)
		if err != nil {
			return nil, "", fmt.Errorf("failed to build request body: %w", err)
		}
		lastEncodedBytes = len(encodedBody)
		if lastEncodedBytes > qoderCOSYBodySoftLimitBytes {
			slog.Warn("Qoder encoded request body approaches/exceeds HTTP COSY ~256 KiB limit",
				slog.String("model", key),
				slog.String("connection", conn.ID),
				slog.Int("encodedBytes", lastEncodedBytes),
			)
		}
		chatURL := provider.QoderChatURLForConnection(conn, resolved.AccessToken)
		cosyHeaders, err := provider.BuildQoderCosyHeaders(encodedBody, chatURL, creds)
		if err != nil {
			return nil, "", fmt.Errorf("qoder cosy signing failed: %w", err)
		}
		upstreamReq, err := http.NewRequestWithContext(r.Context(), "POST", chatURL, bytes.NewReader(encodedBody))
		if err != nil {
			return nil, "", fmt.Errorf("failed to create upstream request: %w", err)
		}
		upstreamReq.Header.Set("Content-Type", "application/json")
		upstreamReq.Header.Set("Accept", "text/event-stream")
		upstreamReq.Header.Set("Cache-Control", "no-cache")
		// Without this Go sends "Go-http-client/2.0", which names the relay to
		// Qoder's channel check; the COSY headers alone do not cover the UA.
		upstreamReq.Header.Set("User-Agent", provider.QoderCLIUserAgent())
		upstreamReq.Header.Set("X-Model-Key", key)
		upstreamReq.Header.Set("X-Model-Source", modelSource)
		upstreamReq.Header.Set("Accept-Encoding", "identity")
		for k, v := range cosyHeaders {
			upstreamReq.Header.Set(k, v)
		}

		slog.Info("Proxying Qoder request",
			slog.String("model", key),
			slog.String("connection", conn.ID),
			slog.Bool("retry", isRetry),
		)
		r, err := client.Do(upstreamReq)
		return r, key, err
	}

	flusher, isStreaming := w.(http.Flusher)
	isStreaming = isStreaming && req.Stream
	headersCommitted := false

	commitStreamingHeaders := func() {
		if isStreaming && !headersCommitted {
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Cache-Control", "no-cache, no-transform")
			w.Header().Set("Connection", "keep-alive")
			w.Header().Set("X-Accel-Buffering", "no")
			w.WriteHeader(http.StatusOK)
			flusher.Flush()
			headersCommitted = true
		}
	}

	emitKeepalive := func(msg string) {
		if isStreaming && headersCommitted {
			fmt.Fprintf(w, ": %s\n\n", msg)
			flusher.Flush()
		}
	}

	// waitQueue blocks for the upstream-suggested interval, emitting one
	// keepalive per second so neither the client nor an intermediate proxy
	// times the idle stream out. Returns false when the client went away.
	//
	// Non-streaming callers cannot be kept alive by comment frames (they are
	// waiting on a single JSON body), so a queue wait would leave the connection
	// silent until the edge gives up with a 524. They get an immediate 503 with
	// Retry-After instead.
	waitQueue := func(sig provider.QoderQueueSignal, attempt int) bool {
		retrySec := sig.RetryAfterSec
		if retrySec <= 0 {
			retrySec = provider.DefaultQoderQueueRetrySeconds
		}
		meta := formatQoderQueueMeta(sig)
		metaBracket := ""
		metaComma := ""
		if meta != "" {
			metaBracket = " (" + meta + ")"
			metaComma = ", " + meta
		}
		if !isStreaming {
			w.Header().Set("Retry-After", strconv.Itoa(retrySec))
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{
				"error": map[string]any{
					"message": fmt.Sprintf("qoder model %s is queued upstream%s; retry in %ds", qoderKey, metaBracket, retrySec),
					"type":    "qoder_queue_wait",
					"code":    503,
				},
			})
			return false
		}
		commitStreamingHeaders()
		slog.Info("Qoder model queued, waiting before transparent retry",
			slog.String("model", qoderKey),
			slog.String("connection", conn.ID),
			slog.Int("attempt", attempt+1),
			slog.Int("waitSec", retrySec),
			slog.String("queueType", sig.QueueType),
			slog.Int("queueCount", sig.QueueCount),
			slog.String("subCode", sig.SubCode),
			slog.Bool("serviceAvailable", !sig.ServiceUnavailable),
		)
		emitKeepalive(fmt.Sprintf("qoder model %s queued (code 10605%s), waiting %ds then retry (%d/%d)",
			qoderKey, metaComma, retrySec, attempt+1, qoderMaxQueueAttempts))

		waitDur := time.Duration(retrySec) * time.Second
		deadline := time.NewTimer(waitDur)
		defer deadline.Stop()
		keepalive := time.NewTicker(time.Second)
		defer keepalive.Stop()
		for {
			select {
			case <-r.Context().Done():
				return false
			case <-keepalive.C:
				emitKeepalive("ping - queue waiting")
			case <-deadline.C:
				queueWaited += waitDur
				return true
			}
		}
	}

	// emitPlanRefusal answers a serviceAvailable=false handshake without
	// sleeping: upstream phrases it as a queue, but the queue semantics are a
	// lie — the account's plan is being refused (subCode RESOURCE_LIMIT on
	// the observed envelopes). Consuming the wait budget here only burns the
	// client's patience; the fix lives on the account, not in this request.
	emitPlanRefusal := func(sig provider.QoderQueueSignal) {
		retrySec := sig.RetryAfterSec
		if retrySec <= 0 {
			retrySec = provider.DefaultQoderQueueRetrySeconds
		}
		sub := sig.SubCode
		if sub == "" {
			sub = "unspecified"
		}
		msg := fmt.Sprintf("qoder model %s is plan-refused upstream (subCode %s, serviceAvailable=false): this is not congestion, waiting will not help; upgrade the plan or add a served connection. Advisory retry in %ds",
			queueLabel(), sub, retrySec)
		slog.Warn("Qoder account plan-refused; skipping queue wait",
			slog.String("model", qoderKey),
			slog.String("connection", conn.ID),
			slog.String("subCode", sub),
			slog.String("queueType", sig.QueueType),
			slog.Int("queueCount", sig.QueueCount),
			slog.Int("advisoryRetrySec", retrySec),
		)
		if headersCommitted {
			// The stream was already 200-committed; a second header block is
			// impossible, so terminate with an SSE error event instead.
			fmt.Fprintf(w, "event: error\ndata: {\"error\":{\"message\":%q,\"type\":\"qoder_resource_limit\",\"code\":503}}\n\n", msg)
			flusher.Flush()
		} else {
			w.Header().Set("Retry-After", strconv.Itoa(retrySec))
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{
				"error": map[string]any{"message": msg, "type": "qoder_resource_limit", "code": 503},
			})
		}
		s.saveAbandonedRequestDetail(r, req, modelInfo, conn.ID, endpoint, start, 503, msg)
	}

	for attempt := 0; attempt < qoderMaxQueueAttempts; attempt++ {
		if r.Context().Err() != nil {
			s.saveAbandonedRequestDetail(r, req, modelInfo, conn.ID, endpoint, start, 499,
				fmt.Sprintf("client canceled after %s while qoder model %s was queued", queueWaited.Round(time.Second), queueLabel()))
			return false, 0, nil
		}
		attemptsUsed = attempt + 1
		res, key, err := sendAttempt(attempt > 0)
		if err != nil {
			if r.Context().Err() != nil {
				s.saveAbandonedRequestDetail(r, req, modelInfo, conn.ID, endpoint, start, 499,
					"client canceled during qoder upstream request")
				return false, 0, nil
			}
			errDetail := sanitizeTransportError(err)
			slog.Error("Qoder upstream request failed", "error", errDetail, "connection", conn.ID)
			msg := "qoder upstream request failed: " + errDetail
			if headersCommitted {
				fmt.Fprintf(w, "event: error\ndata: {\"error\":{\"message\":%q,\"type\":\"upstream_error\",\"code\":502}}\n\n", msg)
				flusher.Flush()
				s.saveAbandonedRequestDetail(r, req, modelInfo, conn.ID, endpoint, start, 502, msg)
				return false, 0, nil
			}
			// Transport failure is per-account as often as per-network.
			return true, http.StatusBadGateway, []byte(msg)
		}

		qoderKey = key

		// Check if the response is an explicit HTTP error
		if res.StatusCode < 200 || res.StatusCode >= 300 {
			errBody, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
			res.Body.Close()

			// Check if this error status represents queue waiting (10605 / isQueued).
			// Detect unconditionally so exhausting the wait budget exits cleanly to
			// resp == nil instead of falling through to ApplyErrorState(403).
			if sig := provider.ExtractQoderQueueSignalFromLine(string(errBody)); sig.Queued {
				lastQueueSig = sig
				// A sibling account can answer now: park this one for the model it is
				// queued on and hand the request over, instead of spending the client's
				// patience on a queue that may not drain for minutes.
				if s.qoderQueueYield(conn, modelInfo, sig.RetryAfterSec, headersCommitted, sig.PlanRefusal()) {
					return true, http.StatusServiceUnavailable, errBody
				}
				// A plan refusal on the only (or first-picked) account is not
				// congestion: say so immediately instead of holding the budget.
				if sig.PlanRefusal() {
					emitPlanRefusal(sig)
					return false, 0, nil
				}
				if attempt >= qoderMaxQueueAttempts-1 || queueWaited >= qoderQueueWaitBudget {
					break
				}
				if !waitQueue(sig, attempt) {
					abortStatus, abortReason := 503, fmt.Sprintf("qoder model %s queued upstream: %ds suggested wait, %s waited, non-streaming client cannot be held",
						queueLabel(), sig.RetryAfterSec, queueWaited.Round(time.Second))
					if r.Context().Err() != nil {
						abortStatus, abortReason = 499, "client canceled after "+queueWaited.Round(time.Second).String()+" of qoder queue waiting"
					}
					s.saveAbandonedRequestDetail(r, req, modelInfo, conn.ID, endpoint, start, abortStatus, abortReason)
					return false, 0, nil
				}
				continue
			}

			// Genuine non-queue error
			errDetail := string(errBody)
			if res.StatusCode == http.StatusInternalServerError && lastEncodedBytes > qoderCOSYBodySoftLimitBytes {
				slog.Warn("Qoder HTTP 500 on oversized COSY payload",
					slog.String("model", qoderKey),
					slog.String("connection", conn.ID),
					slog.Int("encodedBytes", lastEncodedBytes),
				)
				errDetail += fmt.Sprintf(" (encoded body %d bytes exceeds ~256 KiB Qoder HTTP COSY limit)", lastEncodedBytes)
			}
			s.persistQoderFailure(r, modelInfo.Provider, modelInfo.Model, conn, endpoint, start, res.StatusCode, string(errBody), errDetail, extractPromptSummary(req.Messages), countTurns(req.Messages))

			if headersCommitted {
				_, norm := normalizeQoderFailure(string(errBody))
				norm = strings.ReplaceAll(strings.ReplaceAll(norm, "\r", ""), "\n", " ")
				fmt.Fprintf(w, "event: error\ndata: %s\n\n", norm)
				flusher.Flush()
				return false, 0, nil
			}
			// Account-scoped failure: another account may still serve this.
			if provider.CheckFallbackError(res.StatusCode, string(errBody), conn.Data.BackoffLevel).ShouldFallback {
				return true, res.StatusCode, errBody
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(res.StatusCode)
			w.Write(errBody)
			return false, 0, nil
		}

		// Status is 200: peek the first data frame to detect an in-stream
		// 10605 envelope. bufio.Reader keeps read-ahead bytes recoverable via
		// Reader(), whereas bufio.Scanner would discard every chunk it had
		// already buffered past the peeked line.
		peekReader := bufio.NewReaderSize(res.Body, 64*1024)
		var peeked strings.Builder // every byte consumed while peeking, verbatim
		var rawLine string
		hasLine := false
		for {
			if r.Context().Err() != nil {
				res.Body.Close()
				return false, 0, nil
			}
			line, readErr := peekReader.ReadString('\n')
			peeked.WriteString(line)
			// Only the emptiness check trims; rawLine keeps the original bytes so
			// detection cannot be confused by whitespace or a CRLF terminator.
			if strings.TrimSpace(line) != "" {
				rawLine = line
				hasLine = true
				break
			}
			if readErr != nil {
				break
			}
		}

		if hasLine {
			// Detect 10605 unconditionally so exhausting the wait budget exits the
			// retry loop with resp == nil instead of falling through to
			// proxyQoderStreaming (which treats a swallowed 10605 frame + EOF as
			// 502 "upstream closed without response" and poisons testStatus).
			if sig := provider.ExtractQoderQueueSignalFromLine(rawLine); sig.Queued {
				res.Body.Close()
				lastQueueSig = sig
				// Same hand-off as the non-streaming path, but only while nothing has
				// been written to the client yet: after the 200 event-stream headers the
				// request belongs to this account.
				if s.qoderQueueYield(conn, modelInfo, sig.RetryAfterSec, headersCommitted, sig.PlanRefusal()) {
					return true, http.StatusServiceUnavailable, []byte(rawLine)
				}
				// No sibling, or the stream is already committed: a plan refusal still
				// must not consume the wait budget. With committed headers the only
				// honest answer left is the terminal SSE error event.
				if sig.PlanRefusal() {
					emitPlanRefusal(sig)
					return false, 0, nil
				}
				if attempt >= qoderMaxQueueAttempts-1 || queueWaited >= qoderQueueWaitBudget {
					break
				}
				if !waitQueue(sig, attempt) {
					// On a streaming request waitQueue only returns false when the client
					// hung up during the sleep — a non-streaming client is answered with
					// 503 + Retry-After before it ever sleeps. Keep the fallback wording
					// free of that claim so the audit row does not misdescribe the client.
					abortStatus, abortReason := 503, fmt.Sprintf("qoder model %s queued upstream: %ds suggested wait, %s waited, queue hand-off unavailable",
						queueLabel(), sig.RetryAfterSec, queueWaited.Round(time.Second))
					if r.Context().Err() != nil {
						abortStatus, abortReason = 499, "client canceled after "+queueWaited.Round(time.Second).String()+" of qoder queue waiting"
					}
					s.saveAbandonedRequestDetail(r, req, modelInfo, conn.ID, endpoint, start, abortStatus, abortReason)
					return false, 0, nil
				}
				continue
			}
		}

		// Replay every peeked byte (blank separator lines included) ahead of the
		// untouched remainder of res.Body so downstream parsers see the stream
		// exactly as the upstream wrote it.
		res.Body = &qoderPeekedBody{
			Reader: io.MultiReader(strings.NewReader(peeked.String()), peekReader),
			Closer: res.Body,
		}

		resp = res
		break
	}

	if resp == nil {
		meta := formatQoderQueueMeta(lastQueueSig)
		metaSuffix := ""
		if meta != "" {
			metaSuffix = ", " + meta
		}
		msg := fmt.Sprintf("qoder model %s still queued after %d attempts (%s of waiting%s), giving up", queueLabel(), attemptsUsed, queueWaited.Round(time.Second), metaSuffix)
		if headersCommitted {
			// Headers are already 200 text/event-stream, so the client needs a
			// terminal error event; closing silently would look like a hang.
			fmt.Fprintf(w, "event: error\ndata: {\"error\":{\"message\":%q,\"type\":\"qoder_queue_timeout\",\"code\":503}}\n\n", msg)
			flusher.Flush()
			s.saveAbandonedRequestDetail(r, req, modelInfo, conn.ID, endpoint, start, 503, msg)
			return false, 0, nil
		}
		// Queued out on this account; another account may have capacity.
		return true, http.StatusServiceUnavailable, []byte(msg)
	}
	defer resp.Body.Close()

	apiKeyID, apiKeyName := extractRequestAPIKeyIdentity(r)
	uc := &usageContext{
		Client:        detectClientAgent(r),
		ClientVersion: detectClientVersion(r),
		RawUA:         rawUserAgent(r),
		Provider:      modelInfo.Provider,
		Model:         modelInfo.Model,
		ConnectionID:  conn.ID,
		APIKey:        extractRequestAPIKey(r),
		APIKeyID:      apiKeyID,
		APIKeyName:    apiKeyName,
		Endpoint:      endpoint,
		StartedAt:     start,
		Status:        resp.StatusCode,
		Prompt:        extractPromptSummary(req.Messages),
		Turns:         countTurns(req.Messages),
	}
	// 非流式请求（OpenAI 契约 stream 默认 false）：上游只有 SSE，
	// 在网关侧聚合 chunks 后拼成标准 chat.completion JSON 返回。
	if !req.Stream {
		return s.proxyQoderNonStreaming(w, r, resp, qoderKey, uc, conn)
	}

	// Stream with envelope unwrapping
	return s.proxyQoderStreaming(w, r, resp, qoderKey, uc, conn)
}

// proxyQoderNonStreaming aggregates the upstream SSE envelope into a single
// OpenAI chat.completion JSON object for stream=false clients.
func (s *Server) proxyQoderNonStreaming(w http.ResponseWriter, r *http.Request, resp *http.Response, model string, uc *usageContext, conn *model.ProviderConnection) (bool, int, []byte) {
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), maxSSELineBytes)

	var lastUsage usage.Usage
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
	id, created := "", int64(0)
	complete := false
	skipUsage := false
	defer func() {
		if skipUsage {
			return
		}
		if uc != nil {
			if choice := choices[0]; choice != nil {
				uc.Response = choice.content.String()
				if uc.Response == "" {
					uc.Response = choice.reasoning.String()
				}
			}
		}
		s.recordUsage(uc, lastUsage)
	}()

	failOrRetry := func(rawErr string) (bool, int, []byte) {
		if ok, st, body := s.tryQoderPreHeaderFailover(r, uc, conn, rawErr); ok {
			skipUsage = true
			return true, st, body
		}
		s.writeQoderFailure(w, conn, uc, rawErr, false)
		return false, 0, nil
	}

	for scanner.Scan() {
		if r.Context().Err() != nil {
			if uc != nil {
				uc.Status = 499
			}
			return false, 0, nil
		}
		data, done := provider.UnwrapQoderSSELine(scanner.Text(), "qoder/"+model)
		if done {
			if data != "" {
				return failOrRetry(data)
			}
			complete = true
			break
		}
		if data == "" {
			continue
		}
		if u := usage.ExtractFromSSELine([]byte(data)); u.TotalTokens > 0 {
			lastUsage = u
		}
		var chunk chatStreamChunk
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			return failOrRetry("invalid qoder SSE chunk")
		}
		if chunk.ID != "" {
			id = chunk.ID
		}
		if chunk.Created > 0 {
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
	if r.Context().Err() != nil {
		if uc != nil {
			uc.Status = 499
		}
		return false, 0, nil
	}
	if !complete {
		message := "qoder stream ended before completion"
		if err := scanner.Err(); err != nil {
			message = "failed to read qoder stream: " + err.Error()
		}
		return failOrRetry(message)
	}
	s.markAccountHealthy(conn)
	if id == "" {
		id = "chatcmpl-qoder-" + generateID()[:12]
	}
	if created == 0 {
		created = time.Now().Unix()
	}
	var output []map[string]any
	for _, index := range slices.Sorted(maps.Keys(choices)) {
		choice := choices[index]
		msg := map[string]any{"role": "assistant", "content": choice.content.String()}
		if choice.reasoning.Len() > 0 {
			msg["reasoning_content"] = choice.reasoning.String()
		}
		if len(choice.tools) > 0 {
			var calls []map[string]any
			for _, toolIndex := range slices.Sorted(maps.Keys(choice.tools)) {
				tool := choice.tools[toolIndex]
				calls = append(calls, map[string]any{
					"id": tool.id, "type": tool.kind,
					"function": map[string]any{"name": tool.name.String(), "arguments": tool.arguments.String()},
				})
			}
			msg["tool_calls"] = calls
		}
		output = append(output, map[string]any{"index": index, "message": msg, "finish_reason": choice.finishReason})
	}
	respBody := map[string]any{
		"id": id, "object": "chat.completion", "created": created,
		"model": model, "choices": output,
		"usage": lastUsage.OpenAI(),
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(respBody)
	return false, 0, nil
}

// proxyQoderStreaming unwraps Qoder's {statusCodeValue, body} SSE envelope
// into plain OpenAI SSE chunks.
func (s *Server) proxyQoderStreaming(w http.ResponseWriter, r *http.Request, resp *http.Response, model string, uc *usageContext, conn *model.ProviderConnection) (bool, int, []byte) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		if uc != nil {
			uc.Status = http.StatusInternalServerError
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "streaming unsupported"})
		s.recordUsage(uc, usage.Usage{})
		return false, 0, nil
	}

	ctx := r.Context()
	stallReader := provider.NewStallTimeoutReader(resp.Body, provider.DefaultStreamStallTimeout)
	defer stallReader.Close()
	scanner := bufio.NewScanner(stallReader)
	scanner.Buffer(make([]byte, 0, 64*1024), maxSSELineBytes)

	var (
		lastUsage   usage.Usage
		respBuilder strings.Builder
	)
	skipUsage := false
	defer func() {
		if skipUsage {
			return
		}
		if uc != nil {
			uc.Response = respBuilder.String()
		}
		s.recordUsage(uc, lastUsage)
	}()

	// Peek the first data line before committing HTTP 200 headers
	var (
		firstData string
		firstDone bool
		hasFirst  bool
	)
	for scanner.Scan() {
		if ctx.Err() != nil {
			if uc != nil {
				uc.Status = 499
			}
			return false, 0, nil
		}
		text := scanner.Text()
		data, done := provider.UnwrapQoderSSELine(text, "qoder/"+model)
		if !done && data == "" {
			continue
		}
		firstData = data
		firstDone = done
		hasFirst = true
		break
	}

	failOrRetryPreHeader := func(rawErr string) (bool, int, []byte) {
		if w.Header().Get("Content-Type") == "" {
			if ok, st, body := s.tryQoderPreHeaderFailover(r, uc, conn, rawErr); ok {
				skipUsage = true
				return true, st, body
			}
		}
		s.writeQoderFailure(w, conn, uc, rawErr, true)
		return false, 0, nil
	}

	if !hasFirst {
		if scanErr := scanner.Err(); scanErr != nil {
			return failOrRetryPreHeader(scanErr.Error())
		}
		return failOrRetryPreHeader("upstream closed without response")
	}

	// First-frame upstream error: fail over before committing headers when eligible
	if firstDone && firstData != "" {
		return failOrRetryPreHeader(firstData)
	}

	// Stream is healthy: clear stale error state and commit HTTP 200 headers
	s.markAccountHealthy(conn)
	if w.Header().Get("Content-Type") == "" {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache, no-transform")
		w.Header().Set("Connection", "keep-alive")
		w.Header().Set("X-Accel-Buffering", "no")
		w.WriteHeader(http.StatusOK)
		flusher.Flush()
	}
	if firstDone {
		fmt.Fprintf(w, "data: [DONE]\n\n")
		flusher.Flush()
		return false, 0, nil
	}

	if firstData != "" {
		if u := usage.ExtractFromSSELine([]byte(firstData)); u.TotalTokens > 0 {
			lastUsage = u
		}
		var chunk chatStreamChunk
		if err := json.Unmarshal([]byte(firstData), &chunk); err != nil {
			s.writeQoderFailure(w, conn, uc, "invalid qoder SSE chunk", true)
			return false, 0, nil
		}
		for _, choice := range chunk.Choices {
			if respBuilder.Len() < 16384 {
				if choice.Delta.Content != "" {
					respBuilder.WriteString(choice.Delta.Content)
				} else if choice.Delta.ReasoningContent != "" {
					respBuilder.WriteString(choice.Delta.ReasoningContent)
				}
			}
		}
		if _, err := fmt.Fprintf(w, "data: %s\n\n", firstData); err != nil {
			if uc != nil {
				uc.Status = 499
			}
			return false, 0, nil
		}
		flusher.Flush()
	}

	for scanner.Scan() {
		if ctx.Err() != nil {
			if uc != nil {
				uc.Status = 499
			}
			return false, 0, nil
		}

		data, done := provider.UnwrapQoderSSELine(scanner.Text(), "qoder/"+model)
		if done {
			if data != "" {
				s.writeQoderFailure(w, conn, uc, data, true)
				return false, 0, nil
			}
			fmt.Fprintf(w, "data: [DONE]\n\n")
			flusher.Flush()
			// Qoder keeps the socket open after [DONE]; stop reading immediately.
			return false, 0, nil
		}
		if data == "" {
			continue
		}
		if u := usage.ExtractFromSSELine([]byte(data)); u.TotalTokens > 0 {
			lastUsage = u
		}
		var chunk chatStreamChunk
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			s.writeQoderFailure(w, conn, uc, "invalid qoder SSE chunk", true)
			return false, 0, nil
		}
		for _, choice := range chunk.Choices {
			if respBuilder.Len() < 16384 {
				if choice.Delta.Content != "" {
					respBuilder.WriteString(choice.Delta.Content)
				} else if choice.Delta.ReasoningContent != "" {
					respBuilder.WriteString(choice.Delta.ReasoningContent)
				}
			}
		}

		if _, err := fmt.Fprintf(w, "data: %s\n\n", data); err != nil {
			if uc != nil {
				uc.Status = 499
			}
			return false, 0, nil
		}
		flusher.Flush()
	}
	if ctx.Err() != nil {
		if uc != nil {
			uc.Status = 499
		}
		return false, 0, nil
	}
	message := "qoder stream ended before completion"
	if err := scanner.Err(); err != nil {
		message = "failed to read qoder stream: " + err.Error()
	}
	s.writeQoderFailure(w, conn, uc, message, true)
	return false, 0, nil
}

func normalizeQoderFailure(data string) (int, string) {
	status := http.StatusBadGateway
	var payload struct {
		Error json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal([]byte(data), &payload); err != nil || len(payload.Error) == 0 {
		encoded, _ := json.Marshal(map[string]any{"error": map[string]any{
			"message": data, "type": "upstream_error", "code": status,
		}})
		return status, string(encoded)
	}
	var upstream struct {
		Code int `json:"code"`
	}
	if json.Unmarshal(payload.Error, &upstream) == nil && upstream.Code >= 400 && upstream.Code <= 599 {
		status = upstream.Code
	}
	return status, data
}

func (s *Server) persistQoderFailure(r *http.Request, providerName, modelName string, conn *model.ProviderConnection, endpoint string, start time.Time, statusCode int, errText, errDetail, prompt string, turns int) {
	if conn != nil {
		provider.ApplyErrorState(conn, statusCode, errText)
		if s.DB != nil {
			_ = s.DB.UpdateConnectionHealth(conn.ID, conn.Data)
		}
	}
	latencyMs := int(time.Since(start).Milliseconds())
	if latencyMs < 0 {
		latencyMs = 0
	}
	statusStr := fmt.Sprintf("%d", statusCode)
	connID := ""
	if conn != nil {
		connID = conn.ID
	}
	rdID := fmt.Sprintf("%d-%s", nextRequestDetailStamp(), modelName)
	rdData := map[string]any{
		"id":           rdID,
		"timestamp":    time.Now().UTC().Format(time.RFC3339),
		"provider":     providerName,
		"model":        modelName,
		"connectionId": connID,
		"status":       statusStr,
		"latencyMs":    latencyMs,
		"endpoint":     endpoint,
		"client":       detectClientAgent(r),
		"error":        errDetail,
		"turns":        turns,
		"input":        prompt,
	}
	rdBytes, _ := json.Marshal(rdData)
	if s.DB != nil {
		_ = s.DB.SaveRequestDetail(&db.RequestDetail{
			ID:           rdID,
			Timestamp:    rdData["timestamp"].(string),
			Provider:     providerName,
			Model:        modelName,
			ConnectionID: connID,
			Status:       statusStr,
			Data:         string(rdBytes),
		})
	}
	if s.Metrics != nil {
		s.Metrics.ObserveRequest(providerName, modelName, endpoint, statusCode, time.Since(start).Seconds(), nil)
	}
	s.publishRequestEvent(r, RequestEvent{Type: "request", Provider: providerName, Model: modelName, Status: statusStr, Endpoint: endpoint, LatencyMs: int64(latencyMs)})
}

func (s *Server) tryQoderPreHeaderFailover(r *http.Request, uc *usageContext, conn *model.ProviderConnection, rawErr string) (bool, int, []byte) {
	if conn == nil || r.Context().Err() != nil {
		return false, 0, nil
	}
	status, normalized := normalizeQoderFailure(rawErr)
	if !provider.CheckFallbackError(status, normalized, conn.Data.BackoffLevel).ShouldFallback {
		return false, 0, nil
	}
	providerName, modelName, endpoint, start, prompt, turns := conn.Provider, "", "/v1/chat/completions", time.Now(), "", 0
	if uc != nil {
		if uc.Provider != "" {
			providerName = uc.Provider
		}
		modelName = uc.Model
		if uc.Endpoint != "" {
			endpoint = uc.Endpoint
		}
		if !uc.StartedAt.IsZero() {
			start = uc.StartedAt
		}
		prompt = uc.Prompt
		turns = uc.Turns
	}
	s.persistQoderFailure(r, providerName, modelName, conn, endpoint, start, status, normalized, normalized, prompt, turns)
	return true, status, []byte(normalized)
}

// writeQoderFailure preserves upstream protocol errors, never completion text.
// Streaming headers may already be committed, so report failure as an SSE event.
//
// Qoder wraps auth/quota failures inside an HTTP 200 SSE envelope
// (e.g. 403 {"code":"112","pricingUrl":...}), so the transport-level status
// branch in handleQoderChat never sees them. Applying the same error-state
// classification here keeps cooldown/backoff and the panel's connection health
// in sync with what the upstream actually reported.
func (s *Server) writeQoderFailure(w http.ResponseWriter, conn *model.ProviderConnection, uc *usageContext, data string, stream bool) {
	status, data := normalizeQoderFailure(data)
	if conn != nil {
		provider.ApplyErrorState(conn, status, data)
		if s.DB != nil {
			_ = s.DB.UpdateConnectionHealth(conn.ID, conn.Data)
		}
	}
	if uc != nil {
		uc.Status = status
	}
	if stream {
		if w.Header().Get("Content-Type") == "" {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(status)
		}
		data = strings.ReplaceAll(strings.ReplaceAll(data, "\r", ""), "\n", " ")
		fmt.Fprintf(w, "event: error\ndata: %s\n\n", data)
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
	} else {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		fmt.Fprintln(w, data)
	}
}
