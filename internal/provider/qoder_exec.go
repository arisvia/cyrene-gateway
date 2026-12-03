package provider

// Qoder chat executor logic ported from 9router (executors/qoder.js +
// services/qoderModels.js). Handles request body construction, live model
// config fetching, and SSE envelope unwrapping.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/arisvia/cyrene-gateway/internal/translator"
)

// --- Model config cache (from services/qoderModels.js) ---

type qoderCatalogEntry struct {
	expiresAt  time.Time
	rawConfigs map[string]map[string]any
}

var (
	qoderCatalogMu    sync.Mutex
	qoderCatalogCache = make(map[string]*qoderCatalogEntry)
)

const qoderCatalogTTL = time.Hour

func qoderCacheKey(providerID, userID string) string {
	if providerID == "" {
		providerID = "qoder"
	}
	return "qoder:" + providerID + ":" + userID
}

// SeedQoderCatalogForTest injects model configurations into the catalog cache for unit testing.
func SeedQoderCatalogForTest(userID string, configs map[string]map[string]any) {
	SeedQoderCatalogForProviderTest("qoder", userID, configs)
}

// SeedQoderCatalogForProviderTest injects model configurations for a specific Qoder provider ("qoder" or "qoder-cn").
func SeedQoderCatalogForProviderTest(providerID, userID string, configs map[string]map[string]any) {
	qoderCatalogMu.Lock()
	defer qoderCatalogMu.Unlock()
	qoderCatalogCache[qoderCacheKey(providerID, userID)] = &qoderCatalogEntry{
		expiresAt:  time.Now().Add(time.Hour),
		rawConfigs: configs,
	}
}

func qoderLookupModelConfig(rawConfigs map[string]map[string]any, modelKey string) map[string]any {
	if config, ok := rawConfigs[modelKey]; ok {
		out := make(map[string]any, len(config)+1)
		maps.Copy(out, config)
		out["key"] = modelKey
		return out
	}

	// Fuzzy match by model name / display name (e.g. Qwen3.7-Max -> qmodel_latest)
	lowerTarget := strings.ToLower(modelKey)
	for k, cfg := range rawConfigs {
		if name, ok := cfg["name"].(string); ok && strings.EqualFold(name, lowerTarget) {
			out := make(map[string]any, len(cfg)+1)
			maps.Copy(out, cfg)
			out["key"] = k
			return out
		}
	}

	return nil
}

// QoderModelConfig returns the server-published model_config for a model key,
// fetching the live catalog if needed. Returns nil when unavailable.
// Supports direct key match as well as display name / alias fuzzy matching.
func QoderModelConfig(creds QoderCosyCreds, modelKey string, client *http.Client) map[string]any {
	entry := qoderResolveCatalog(creds, client, false)
	if entry == nil {
		return nil
	}
	return qoderLookupModelConfig(entry.rawConfigs, modelKey)
}

func qoderResolveCatalog(creds QoderCosyCreds, client *http.Client, force bool) *qoderCatalogEntry {
	key := qoderCacheKey(creds.ProviderID, creds.UserID)
	qoderCatalogMu.Lock()
	if !force {
		if entry, ok := qoderCatalogCache[key]; ok && time.Now().Before(entry.expiresAt) {
			qoderCatalogMu.Unlock()
			return entry
		}
	}
	qoderCatalogMu.Unlock()

	if client == nil {
		client = SafeHTTPClient(15*time.Second, false)
	}

	// Fetch model list with COSY signing (empty body).
	modelListURL := QoderModelListURL(creds.ProviderID, creds.AuthToken)
	headers, _ := BuildQoderCosyHeaders(nil, modelListURL, creds)

	req, err := http.NewRequest("GET", modelListURL, nil)
	if err != nil {
		return nil
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("User-Agent", QoderCLIUserAgent())
	for k, v := range headers {
		req.Header.Set(k, v)
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil
	}

	var catalog struct {
		Chat []map[string]any `json:"chat"`
	}
	if err := json.Unmarshal(body, &catalog); err != nil || len(catalog.Chat) == 0 {
		return nil
	}

	rawConfigs := make(map[string]map[string]any)
	for _, entry := range catalog.Chat {
		k, _ := entry["key"].(string)
		if k == "" {
			continue
		}
		rawConfigs[k] = entry
	}

	result := &qoderCatalogEntry{
		expiresAt:  time.Now().Add(qoderCatalogTTL),
		rawConfigs: rawConfigs,
	}

	qoderCatalogMu.Lock()
	qoderCatalogCache[key] = result
	qoderCatalogMu.Unlock()

	return result
}

// InvalidateQoderCatalog clears the cached catalog for a user.
func InvalidateQoderCatalog(userID string) {
	qoderCatalogMu.Lock()
	delete(qoderCatalogCache, qoderCacheKey("qoder", userID))
	delete(qoderCatalogCache, qoderCacheKey("qoder-cn", userID))
	qoderCatalogMu.Unlock()
}

// --- Request body construction (from executors/qoder.js) ---

// qoderSessionType matches @qoder-ai/qodercli regional session tagging.
func qoderSessionType(providerID string) string {
	if strings.Contains(providerID, "cn") {
		return "qoderclicn"
	}
	return "qodercli"
}

// parseQoderThinkingConfig inspects Qoder's catalog metadata for thinking capability,
// default activation, and default effort level across both legacy `is_reasoning` and
// newer `thinking_config` declarations (e.g. dfmodel/kmodel_latest).
func parseQoderThinkingConfig(raw map[string]any) (supportsThinking, defaultEnabled bool, defaultEffort string) {
	if raw == nil {
		return false, false, ""
	}
	if b, _ := raw["is_reasoning"].(bool); b {
		supportsThinking = true
	}
	if s, ok := raw["default_effort"].(string); ok {
		defaultEffort = strings.ToLower(strings.TrimSpace(s))
	}
	tc, _ := raw["thinking_config"].(map[string]any)
	if tc == nil {
		return supportsThinking, false, defaultEffort
	}
	enabledCfg, _ := tc["enabled"].(map[string]any)
	if enabledCfg == nil {
		return supportsThinking, false, defaultEffort
	}
	supportsThinking = true
	if def, _ := enabledCfg["is_default"].(bool); def {
		defaultEnabled = true
	}
	if efforts, _ := enabledCfg["efforts"].(map[string]any); efforts != nil {
		for k, v := range efforts {
			if em, _ := v.(map[string]any); em != nil {
				if isDef, _ := em["is_default"].(bool); isDef {
					defaultEffort = strings.ToLower(strings.TrimSpace(k))
					break
				}
			}
		}
	}
	return supportsThinking, defaultEnabled, defaultEffort
}

func qoderEffortFromBudget(budget int) string {
	switch {
	case budget <= 0:
		return "none"
	case budget <= 1024:
		return "low"
	case budget <= 8192:
		return "medium"
	case budget <= 24576:
		return "high"
	case budget <= 49152:
		return "xhigh"
	default:
		return "max"
	}
}

func resolveQoderRequestParams(body, modelConfig map[string]any, maxTokens int) (map[string]any, bool) {
	params := map[string]any{"max_tokens": maxTokens}

	for _, key := range []string{"temperature", "top_p", "top_k", "stop", "tool_choice"} {
		if v, ok := body[key]; ok && v != nil {
			params[key] = v
		}
	}

	effort := ""
	if rawEff, ok := body["reasoning_effort"].(string); ok {
		effort = strings.ToLower(strings.TrimSpace(rawEff))
	} else if rMap, ok := body["reasoning"].(map[string]any); ok {
		if rawEff, ok := rMap["effort"].(string); ok {
			effort = strings.ToLower(strings.TrimSpace(rawEff))
		}
	}
	if effort == "off" {
		effort = "none"
	}

	explicitDisabled := effort == "none"
	explicitEnabled := false
	budgetTokens := 0
	for _, key := range []string{"reasoning_budget_tokens", "thinking_budget"} {
		if b := toInt(body[key]); b > 0 {
			budgetTokens = b
			break
		}
	}

	if th, ok := body["thinking"].(map[string]any); ok {
		tType := strings.ToLower(strings.TrimSpace(fmt.Sprint(th["type"])))
		switch tType {
		case "disabled":
			explicitDisabled = true
			effort = "none"
		case "enabled":
			explicitEnabled = true
			if b := toInt(th["budget_tokens"]); b > 0 {
				budgetTokens = b
			}
			if effort == "" && budgetTokens > 0 {
				effort = qoderEffortFromBudget(budgetTokens)
			}
		case "adaptive":
			explicitEnabled = true
			if effort == "" {
				if rawEff, ok := th["effort"].(string); ok {
					effort = strings.ToLower(strings.TrimSpace(rawEff))
				}
			}
		}
	}

	if en, ok := body["enable_thinking"].(bool); ok {
		if !en {
			explicitDisabled = true
			effort = "none"
		} else {
			explicitEnabled = true
		}
	}

	supportsThinking, defaultEnabled, defaultEffort := parseQoderThinkingConfig(modelConfig)

	var isReasoning bool
	switch {
	case explicitDisabled:
		isReasoning = false
		params["reasoning_effort"] = "none"
		params["enable_thinking"] = false
	case effort != "" || explicitEnabled || budgetTokens > 0:
		if effort == "adaptive" {
			if defaultEffort != "" {
				effort = defaultEffort
			} else {
				effort = "high"
			}
		} else if effort == "" && defaultEffort != "" {
			effort = defaultEffort
		}
		isReasoning = supportsThinking || explicitEnabled || effort != ""
		if effort != "" {
			params["reasoning_effort"] = effort
		}
		params["enable_thinking"] = true
		if budgetTokens > 0 {
			params["reasoning_budget_tokens"] = budgetTokens
		}
	default:
		isReasoning = supportsThinking
		if defaultEnabled {
			params["enable_thinking"] = true
			if defaultEffort != "" {
				params["reasoning_effort"] = defaultEffort
			}
		}
	}

	if preserve, ok := body["preserve_thinking"].(bool); ok {
		params["preserve_thinking"] = preserve
	}
	return params, isReasoning
}

// BuildQoderRequestBody maps an OpenAI-style request into the shape Qoder
// expects. Returns the encoded body bytes (latin1) and the model key.
func BuildQoderRequestBody(model string, body map[string]any, creds QoderCosyCreds, client *http.Client, requestID string, isRetry bool) (encodedBody []byte, qoderKey string, modelSource string, err error) {
	qoderKey = strings.TrimPrefix(strings.TrimPrefix(model, "qoder-cn/"), "qoder/")

	// Fetch live model config
	modelConfig := QoderModelConfig(creds, qoderKey, client)
	if modelConfig == nil {
		// Force refresh once — cache may not be populated yet
		entry := qoderResolveCatalog(creds, client, true)
		if entry != nil {
			modelConfig = qoderLookupModelConfig(entry.rawConfigs, qoderKey)
		}
	}
	if modelConfig == nil {
		return nil, "", "", fmt.Errorf("qoder: model_config for %q not yet known (check upstream connectivity)", qoderKey)
	}

	messages, systemText := qoderNormalizeMessages(body)
	tools, _ := body["tools"].([]any)

	maxOutputTokens := toInt(modelConfig["max_output_tokens"])
	maxTokens := 32768
	if maxOutputTokens > 0 {
		maxTokens = maxOutputTokens
	}
	if v := toInt(body["max_tokens"]); v > 0 && v < maxTokens {
		maxTokens = v
	}
	if v := toInt(body["max_completion_tokens"]); v > 0 && v < maxTokens {
		maxTokens = v
	}

	params, isReasoning := resolveQoderRequestParams(body, modelConfig, maxTokens)

	lastUser := qoderLastUserText(messages)
	sessionID := stableShortHash("qoder-session", creds.UserID, qoderKey)
	recordID := qoderStableChatRecordID(qoderKey, messages, maxTokens)

	modelSource = "system"
	if s, ok := modelConfig["source"].(string); ok && s != "" {
		modelSource = s
	}
	// Official qodercli carries model_config.source alongside X-Model-Source;
	// omitting it causes upstream to fail route binding and fall back to an
	// unbilled non-reasoning "auto" stub.
	modelConfig["source"] = modelSource
	modelConfig["is_reasoning"] = isReasoning

	if requestID == "" {
		requestID = uuid.New().String()
	}
	payload := map[string]any{
		"request_id":       requestID,
		"request_set_id":   recordID,
		"chat_record_id":   recordID,
		"session_id":       sessionID,
		"stream":           true,
		"chat_task":        "FREE_INPUT",
		"is_reply":         true,
		"is_retry":         isRetry,
		"source":           1,
		"version":          "3",
		"session_type":     qoderSessionType(creds.ProviderID),
		"agent_id":         "agent_common",
		"task_id":          "common",
		"code_language":    "",
		"chat_prompt":      "",
		"image_urls":       nil,
		"aliyun_user_type": "",
		"system":           systemText,
		"messages":         messages,
		"tools":            tools,
		"parameters":       params,
		"chat_context": map[string]any{
			"chatPrompt": "",
			"imageUrls":  nil,
			"extra": map[string]any{
				"context":         []any{},
				"modelConfig":     map[string]any{"key": qoderKey, "is_reasoning": isReasoning},
				"originalContent": lastUser,
			},
			"features": []any{},
			"text":     lastUser,
		},
		"model_config": modelConfig,
		"business": map[string]any{
			"product":  "cli",
			"version":  "1.0.0",
			"type":     "agent",
			"stage":    "start",
			"id":       uuid.New().String(),
			"name":     qoderTruncate(lastUser, 30),
			"begin_at": time.Now().UnixMilli(),
		},
	}

	plainBody, err := json.Marshal(payload)
	if err != nil {
		return nil, "", "", fmt.Errorf("qoder: failed to marshal payload: %w", err)
	}

	encoded := QoderEncodeBody(plainBody)
	return []byte(encoded), qoderKey, modelSource, nil
}

// qoderNormalizeMessages hoists system messages out of the array (Qoder
// rejects system in messages) and flattens multipart content.
func qoderNormalizeMessages(body map[string]any) (messages []map[string]any, systemText string) {
	raw, _ := body["messages"].([]any)
	var systemParts []string

	for _, m := range raw {
		msg, ok := m.(map[string]any)
		if !ok {
			continue
		}
		text := messageContentText(msg["content"])
		role, _ := msg["role"].(string)
		if role == "system" || role == "developer" {
			if text != "" {
				systemParts = append(systemParts, text)
			}
			continue
		}
		cloned := make(map[string]any, len(msg))
		maps.Copy(cloned, msg)
		cloned["content"] = text
		messages = append(messages, cloned)
	}
	return messages, strings.Join(systemParts, "\n\n")
}

// messageContentText flattens a message's content — a bare string or typed text
// blocks — into plain text. Package-wide: Qoder's request builder and the
// CodeBuddy WAF neutralizer both match on text, not on the inbound shape.
func messageContentText(content any) string {
	switch v := content.(type) {
	case string:
		return v
	case nil:
		return ""
	case []any:
		var parts []string
		for _, item := range v {
			if m, ok := item.(map[string]any); ok {
				if t, ok := m["text"].(string); ok {
					parts = append(parts, t)
				}
			}
		}
		return strings.Join(parts, "\n")
	case map[string]any:
		// A single typed block sent bare (not wrapped in an array) is legal client
		// input; take its text rather than forwarding a Go formatting dump.
		if t, ok := v["text"].(string); ok {
			return t
		}
		return ""
	case float64, bool:
		// Malformed input, but it used to be forwarded in string form; flattening
		// a scalar to "" turns a weird-but-working request into an empty-content
		// message that upstream may reject outright.
		return fmt.Sprint(v)
	default:
		// JSON-decoded content is only ever string, array, object, number, bool or
		// null; anything left here has no text to extract.
		return ""
	}
}

func qoderLastUserText(messages []map[string]any) string {
	for _, message := range slices.Backward(messages) {
		if message["role"] == "user" {
			if s, ok := message["content"].(string); ok {
				return s
			}
		}
	}
	return ""
}

func qoderStableChatRecordID(model string, messages []map[string]any, maxTokens int) string {
	h := sha256.New()
	h.Write([]byte("qoder-record\x00"))
	h.Write([]byte(model))
	for _, m := range messages {
		if role, ok := m["role"].(string); ok {
			h.Write([]byte{0})
			h.Write([]byte(role))
		}
		if content, ok := m["content"].(string); ok && content != "" {
			h.Write([]byte{0})
			h.Write([]byte(content))
		}
	}
	h.Write([]byte(fmt.Sprintf("\x00mt=%d", maxTokens)))
	return hex.EncodeToString(h.Sum(nil))[:16]
}

func qoderTruncate(s string, n int) string {
	if len(s) > n {
		return s[:n] + "..."
	}
	return s
}

func toInt(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case float32:
		return int(n)
	case int:
		return n
	case int64:
		return int(n)
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return int(i)
		}
	}
	return 0
}

func toFloat(v any) float64 {
	switch n := v.(type) {
	case float64:
		return n
	case float32:
		return float64(n)
	case int:
		return float64(n)
	case int64:
		return float64(n)
	case json.Number:
		if f, err := n.Float64(); err == nil {
			return f
		}
	}
	return 0
}

// --- SSE envelope unwrapping (from executors/qoder.js wrapQoderSSE) ---

func isQoderControlFrame(s string) bool {
	return s == "[NOT_EXCEED_QUOTA]" ||
		strings.HasPrefix(s, "[EXCEED_QUOTA]") ||
		strings.HasPrefix(s, "[NOTIFICATIONS]#")
}

// UnwrapQoderSSELine processes one upstream SSE line from Qoder's
// {statusCodeValue, body} envelope. Returns:
//   - data: the unwrapped OpenAI chunk JSON (empty if line should be skipped)
//   - done: true for a terminal frame; empty data means normal [DONE], while
//     non-empty data is a protocol error that MUST be handled before completion.
func UnwrapQoderSSELine(line, _ string) (data string, done bool) {
	payload, isDone, ok := translator.ParseSSEDataLineString(line)
	if !ok {
		return "", false
	}
	if isDone {
		return "", true
	}
	if isQoderControlFrame(strings.TrimSpace(payload)) {
		return "", false
	}

	terminalError := func(status int, errType, message string) (string, bool) {
		if errType == "" {
			errType = "upstream_error"
		}
		if len(message) > 200 {
			cut := 200
			for cut > 0 && (message[cut]&0xC0) == 0x80 {
				cut--
			}
			message = message[:cut]
		}
		data, _ := json.Marshal(map[string]any{"error": map[string]any{
			"message": message, "type": errType, "code": status,
		}})
		return string(data), true
	}
	var envelope struct {
		Body            string `json:"body"`
		StatusCodeValue int    `json:"statusCodeValue"`
	}
	if err := json.Unmarshal([]byte(payload), &envelope); err != nil {
		return terminalError(http.StatusBadGateway, "", "invalid qoder SSE envelope")
	}

	statusVal := envelope.StatusCodeValue
	if statusVal == 0 {
		statusVal = http.StatusOK
	}
	inner := strings.TrimSpace(envelope.Body)

	// Qoder upstream queueing handshake frame: {"isQueued":true,...} or code 10605.
	// Upstream returns status 403 or 200 with an isQueued payload and then closes
	// the socket; the handler re-issues the request after the hinted backoff.
	if ExtractQoderQueueSignal(inner).Queued {
		return "", false
	}
	if statusVal != http.StatusOK {
		if inner == "" {
			inner = fmt.Sprintf("upstream status %d", statusVal)
		}
		return terminalError(statusVal, "", inner)
	}
	if inner == "" {
		return "", false
	}
	if inner == "[DONE]" {
		return "", true
	}
	// Official qodercli skips quota and notification control frames on the SSE wire.
	if isQoderControlFrame(inner) {
		return "", false
	}
	var chunk map[string]json.RawMessage
	if err := json.Unmarshal([]byte(inner), &chunk); err != nil || chunk == nil {
		return terminalError(http.StatusBadGateway, "", "invalid qoder SSE chunk")
	}
	if isQoderBillingBlock(chunk) {
		return terminalError(http.StatusForbidden, "insufficient_quota", inner)
	}

	// Strip embedded newlines so the SSE frame stays a single event.
	sanitized := strings.NewReplacer("\r\n", "", "\n", "", "\r", "").Replace(inner)
	return sanitized, len(chunk["error"]) > 0 && string(chunk["error"]) != "null"
}

func isQoderBillingBlock(chunk map[string]json.RawMessage) bool {
	if len(chunk["choices"]) > 0 {
		return false
	}
	var upstreamError map[string]json.RawMessage
	if json.Unmarshal(chunk["error"], &upstreamError) == nil && upstreamError != nil {
		chunk = upstreamError
	}
	var code string
	if json.Unmarshal(chunk["code"], &code) != nil {
		code = string(chunk["code"])
	}
	switch code {
	case "110", "112":
		return true
	}
	var pricingURL, message string
	_ = json.Unmarshal(chunk["pricingUrl"], &pricingURL)
	_ = json.Unmarshal(chunk["message"], &message)
	lower := strings.ToLower(message)
	return pricingURL != "" || strings.Contains(lower, "insufficient") || strings.Contains(lower, "arrears")
}

// DefaultQoderQueueRetrySeconds is the backoff used when the upstream queue
// envelope omits retryAfterSeconds.
const DefaultQoderQueueRetrySeconds = 3

// QoderQueueSignal is the decoded 10605 pre-execution queue handshake.
type QoderQueueSignal struct {
	// Queued marks the frame as a queue handshake at all.
	Queued bool
	// RetryAfterSec is the upstream-suggested wait before re-admission.
	RetryAfterSec int
	// ServiceUnavailable is set only by an explicit "serviceAvailable": false.
	// Measured on production (2026-11): a plan-tier refusal on a hot model
	// reports isQueued=true with serviceAvailable=false and queueCount=0 in
	// the same envelope shape as real congestion — it reads as a queue but
	// is not one, and no amount of in-request waiting dequeues it. Malformed
	// or older envelopes that omit the key are NOT refusals: they keep the
	// honest wait semantics.
	ServiceUnavailable bool
	// SubCode carries the upstream reason tag when present (observed:
	// "RESOURCE_LIMIT" for plan-tier refusal). Advisory; the boolean above
	// is what gates behavior.
	SubCode string
	// QueueType carries the upstream lane tag when present (e.g. "p2", "p4").
	QueueType string
	// QueueCount carries the upstream reported queue depth.
	QueueCount int
}

// PlanRefusal reports the handshake as a plan-tier refusal dressed as a
// queue: queued, and the upstream explicitly says it will not serve this
// account. Sleeping or re-polling on this account cannot change the answer.
func (s QoderQueueSignal) PlanRefusal() bool { return s.Queued && s.ServiceUnavailable }

// ExtractQoderQueueSignal reports whether inner is a Qoder queue handshake
// (code 10605 / isQueued: true) and decodes the fields that decide what a
// wait could accomplish. Completion chunks carrying "choices" are never
// treated as queue frames, so answers that merely mention isQueued pass
// through untouched.
func ExtractQoderQueueSignal(inner string) QoderQueueSignal {
	if strings.Contains(inner, `"choices"`) {
		return QoderQueueSignal{}
	}
	if !strings.Contains(inner, "isQueued") && !strings.Contains(inner, "10605") {
		return QoderQueueSignal{}
	}

	sig := QoderQueueSignal{RetryAfterSec: DefaultQoderQueueRetrySeconds}

	// The queue payload may be nested through stringified `message` fields
	// (upstream double-encodes: {"code":"403","message":"{\"code\":\"10605\"…}"}).
	var walk func(m map[string]any)
	walk = func(m map[string]any) {
		if q, ok := m["isQueued"].(bool); ok && q {
			sig.Queued = true
		}
		if code, ok := m["code"].(string); ok && code == "10605" {
			sig.Queued = true
		} else if code, ok := m["code"].(float64); ok && code == 10605 {
			sig.Queued = true
		}
		for _, key := range []string{"retryAfterSeconds", "retry_after_seconds"} {
			if v, ok := m[key].(float64); ok && v > 0 {
				sig.RetryAfterSec = int(v)
			}
		}
		if v, ok := m["serviceAvailable"].(bool); ok && !v {
			sig.ServiceUnavailable = true
		}
		if sc, ok := m["subCode"].(string); ok && sc != "" {
			sig.SubCode = sc
		}
		if qt, ok := m["queueType"].(string); ok && qt != "" {
			sig.QueueType = qt
		}
		if qc, ok := m["queueCount"].(float64); ok && qc >= 0 {
			sig.QueueCount = int(qc)
		}
		if msg, ok := m["message"].(string); ok && msg != "" {
			var nested map[string]any
			if json.Unmarshal([]byte(msg), &nested) == nil && nested != nil {
				walk(nested)
			}
		}
	}

	var obj map[string]any
	if json.Unmarshal([]byte(inner), &obj) == nil && obj != nil {
		walk(obj)
	}
	if !sig.Queued {
		// Malformed or partially escaped envelope: the marker itself is the signal.
		sig.Queued = true
	}
	return sig
}

// ExtractQoderQueueSignalFromLine accepts either a raw SSE `data:` line or a
// bare error body and unwraps the {statusCodeValue, body} envelope when present.
func ExtractQoderQueueSignalFromLine(line string) QoderQueueSignal {
	trimmed := strings.TrimSpace(strings.TrimSuffix(line, "\r"))
	if !strings.HasPrefix(trimmed, "data:") {
		return ExtractQoderQueueSignal(trimmed)
	}
	payload := strings.TrimSpace(strings.TrimPrefix(trimmed, "data:"))
	if payload == "" || payload == "[DONE]" {
		return QoderQueueSignal{}
	}
	var envelope struct {
		Body string `json:"body"`
	}
	if err := json.Unmarshal([]byte(payload), &envelope); err == nil {
		return ExtractQoderQueueSignal(strings.TrimSpace(envelope.Body))
	}
	return ExtractQoderQueueSignal(payload)
}
