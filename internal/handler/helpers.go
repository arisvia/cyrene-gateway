package handler

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/url"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	"github.com/arisvia/cyrene-gateway/internal/model"
	"github.com/arisvia/cyrene-gateway/internal/provider"
	"github.com/google/uuid"
)

// version is set via ldflags at build time: -ldflags "-X .../handler.version=v0.3.0"
var version string

// Version returns ldflags / git-tag / "dev", with the leading "v" stripped so the UI can
// add its own.
func Version() string {
	v := version
	if v == "" {
		if info, ok := debug.ReadBuildInfo(); ok {
			if info.Main.Version != "" && info.Main.Version != "(devel)" {
				v = info.Main.Version
			}
		}
	}
	if v == "" {
		return "dev"
	}
	return strings.TrimPrefix(v, "v")
}

func generateID() string {
	id := uuid.New()
	return hex.EncodeToString(id[:])
}

// wrapErrorWithHint enriches upstream error responses with actionable hints and normalizes
// non-standard error payloads into an OpenAI-compatible error envelope.
func wrapErrorWithHint(statusCode int, errBody []byte, providerID string) []byte {
	return normalizeErrorBody("openai", statusCode, errBody, providerID, time.Time{})
}

func errorHintForStatus(statusCode int, providerID string) string {
	switch statusCode {
	case 401:
		return "Authentication failed. Reconnect your account or update the API key for " + providerID + "."
	case 403:
		return "Access denied. This may be a geo/IP restriction or insufficient permissions for " + providerID + "."
	case 429:
		return "Rate limited. The connection is in cooldown and will retry automatically."
	case 529:
		return "Provider overloaded. Try again in a moment or switch to a different provider."
	default:
		return ""
	}
}

func openAIErrorTypeForStatus(status int) string {
	switch status {
	case http.StatusBadRequest, http.StatusUnprocessableEntity:
		return "invalid_request_error"
	case http.StatusUnauthorized:
		return "authentication_error"
	case http.StatusForbidden:
		return "permission_error"
	case http.StatusNotFound:
		return "not_found_error"
	case http.StatusTooManyRequests:
		return "rate_limit_error"
	default:
		if status >= 500 {
			return "server_error"
		}
		return "api_error"
	}
}

func geminiStatusForHTTP(status int) string {
	switch status {
	case http.StatusBadRequest, http.StatusUnprocessableEntity:
		return "INVALID_ARGUMENT"
	case http.StatusUnauthorized:
		return "UNAUTHENTICATED"
	case http.StatusForbidden:
		return "PERMISSION_DENIED"
	case http.StatusNotFound:
		return "NOT_FOUND"
	case http.StatusTooManyRequests:
		return "RESOURCE_EXHAUSTED"
	case http.StatusServiceUnavailable:
		return "UNAVAILABLE"
	case http.StatusGatewayTimeout:
		return "DEADLINE_EXCEEDED"
	default:
		return "INTERNAL"
	}
}

// extractErrorSummary pulls a human-readable message and optional vendor error code from
// heterogeneous upstream JSON (OpenAI, Anthropic, Gemini, CodeBuddy/Qoder) or raw text.
func extractErrorSummary(errBody []byte, statusCode int) (message string, code any) {
	trimmed := bytes.TrimSpace(errBody)
	var obj map[string]any
	if len(trimmed) > 0 && json.Unmarshal(trimmed, &obj) == nil && obj != nil {
		if errObj, ok := obj["error"].(map[string]any); ok {
			if m, ok := errObj["message"].(string); ok && strings.TrimSpace(m) != "" {
				message = m
			} else if m, ok := errObj["msg"].(string); ok && strings.TrimSpace(m) != "" {
				message = m
			}
			if c, ok := errObj["code"]; ok && c != nil {
				code = c
			}
		} else if errStr, ok := obj["error"].(string); ok && strings.TrimSpace(errStr) != "" {
			message = errStr
		}
		if message == "" {
			if m, ok := obj["message"].(string); ok && strings.TrimSpace(m) != "" {
				message = m
			} else if m, ok := obj["msg"].(string); ok && strings.TrimSpace(m) != "" {
				message = m
			}
		}
		if code == nil {
			if c, ok := obj["code"]; ok && c != nil {
				code = c
			}
		}
	}
	if message == "" {
		message = string(trimmed)
	}
	if message == "" {
		message = http.StatusText(statusCode)
	}
	return message, code
}

// normalizeErrorBody ensures downstream clients always receive a protocol-compliant error
// envelope (OpenAI, Anthropic, or Gemini) with actionable hints and optional reset_at.
func normalizeErrorBody(protocol string, statusCode int, errBody []byte, providerID string, resetAt time.Time) []byte {
	hint := errorHintForStatus(statusCode, providerID)
	if statusCode == http.StatusTooManyRequests && !resetAt.IsZero() {
		hint = "Rate limited. Resets at " + resetAt.UTC().Format(time.RFC3339) + "."
	}

	var obj map[string]any
	parsedOK := json.Unmarshal(errBody, &obj) == nil && obj != nil

	switch protocol {
	case "anthropic":
		if parsedOK && obj["type"] == "error" {
			if errObj, ok := obj["error"].(map[string]any); ok {
				if hint != "" {
					errObj["hint"] = hint
				}
				if !resetAt.IsZero() {
					errObj["reset_at"] = resetAt.Unix()
				}
				out, _ := json.Marshal(obj)
				return out
			}
		}
		msg, _ := extractErrorSummary(errBody, statusCode)
		errObj := map[string]any{
			"type":    anthropicErrorTypeForStatus(statusCode),
			"message": msg,
		}
		if hint != "" {
			errObj["hint"] = hint
		}
		if !resetAt.IsZero() {
			errObj["reset_at"] = resetAt.Unix()
		}
		out, _ := json.Marshal(map[string]any{
			"type":  "error",
			"error": errObj,
		})
		return out

	case "gemini":
		if parsedOK {
			if errObj, ok := obj["error"].(map[string]any); ok {
				if _, hasStatus := errObj["status"]; hasStatus {
					if hint != "" {
						errObj["hint"] = hint
					}
					if !resetAt.IsZero() {
						errObj["reset_at"] = resetAt.Unix()
					}
					out, _ := json.Marshal(obj)
					return out
				}
			}
		}
		msg, _ := extractErrorSummary(errBody, statusCode)
		errObj := map[string]any{
			"code":    statusCode,
			"message": msg,
			"status":  geminiStatusForHTTP(statusCode),
		}
		if hint != "" {
			errObj["hint"] = hint
		}
		if !resetAt.IsZero() {
			errObj["reset_at"] = resetAt.Unix()
		}
		out, _ := json.Marshal(map[string]any{"error": errObj})
		return out

	default: // "openai"
		if parsedOK {
			if errObj, ok := obj["error"].(map[string]any); ok {
				if _, hasType := errObj["type"]; !hasType {
					errObj["type"] = openAIErrorTypeForStatus(statusCode)
				}
				if hint != "" {
					errObj["hint"] = hint
				}
				if !resetAt.IsZero() {
					errObj["reset_at"] = resetAt.Unix()
				}
				out, _ := json.Marshal(obj)
				return out
			}
		}
		// Non-OpenAI JSON (e.g. CodeBuddy {"code":6004,"msg":"...","resetAt":...}) or
		// plain text: wrap into standard OpenAI {"error":{message,type,code,...}}.
		msg, code := extractErrorSummary(errBody, statusCode)
		if code == nil {
			code = statusCode
		}
		errObj := map[string]any{
			"message": msg,
			"type":    openAIErrorTypeForStatus(statusCode),
			"code":    code,
		}
		if hint != "" {
			errObj["hint"] = hint
		}
		if !resetAt.IsZero() {
			errObj["reset_at"] = resetAt.Unix()
		}
		out, _ := json.Marshal(map[string]any{"error": errObj})
		return out
	}
}

// writeUpstreamError standardizes an upstream error response for the given client
// protocol ("openai", "anthropic", or "gemini") and stamps Retry-After / X-RateLimit-Reset
// headers when the error is a rate limit or transient overload.
func writeUpstreamError(w http.ResponseWriter, protocol string, statusCode int, errBody []byte, providerID, modelName string, conns []model.ProviderConnection) {
	var resetAt time.Time
	if statusCode == http.StatusTooManyRequests || statusCode == http.StatusServiceUnavailable || statusCode == 529 {
		wait, poolReset := poolSoonestRecovery(conns, modelName)
		if wait <= 0 {
			wait, poolReset = provider.ParseRetryReset(nil, string(errBody), time.Now())
		}
		if wait > 0 {
			capped := min(wait, provider.BackoffMax)
			if w.Header().Get("Retry-After") == "" {
				w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(capped.Seconds()))))
			}
			if !poolReset.IsZero() {
				resetAt = poolReset
				if w.Header().Get("X-RateLimit-Reset") == "" {
					w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(poolReset.Unix(), 10))
				}
			}
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	w.Write(normalizeErrorBody(protocol, statusCode, errBody, providerID, resetAt))
}

// applyUpstreamErrorState updates connection cooldown or model-scoped lock from upstream
// status, headers, and body, persisting both health fields and any model lock patch.
func (s *Server) applyUpstreamErrorState(conn *model.ProviderConnection, modelName string, status int, headers http.Header, errorText string) {
	lockPatch := provider.ApplyErrorStateWithContext(conn, modelName, status, headers, errorText)
	if s.DB != nil {
		_ = s.DB.UpdateConnectionHealth(conn.ID, conn.Data)
		if len(lockPatch) > 0 {
			_ = s.DB.UpdateConnectionProviderData(conn.ID, lockPatch)
		}
	}
}

// sanitizeTransportError strips URL query parameters (e.g. AuthQuery API keys) from
// transport errors before surfacing or persisting.
func sanitizeTransportError(err error) string {
	if err == nil {
		return ""
	}
	var ue *url.Error
	if !errors.As(err, &ue) || ue.URL == "" {
		return err.Error()
	}
	return strings.ReplaceAll(ue.Error(), ue.URL, "[redacted-url]")
}

// cloneJSONMap deep-copies a decoded JSON object so passthrough mutations cannot poison
// fallback paths.
func cloneJSONMap(src map[string]any) map[string]any {
	if src == nil {
		return map[string]any{}
	}
	raw, err := json.Marshal(src)
	if err != nil {
		cp := make(map[string]any, len(src))
		for k, v := range src {
			cp[k] = v
		}
		return cp
	}
	var dst map[string]any
	if err := json.Unmarshal(raw, &dst); err != nil || dst == nil {
		return map[string]any{}
	}
	return dst
}

// writeModelNotFoundError emits the OpenAI-shaped terminal 404 for persistent states
// (unknown model, zero enabled connections) so SDKs do not retry forever; transient pool
// exhaustion stays 503.
func writeModelNotFoundError(w http.ResponseWriter, message string) {
	writeJSON(w, http.StatusNotFound, map[string]any{
		"error": map[string]string{
			"message": message,
			"type":    "invalid_request_error",
			"code":    "model_not_found",
		},
	})
}

// poolSoonestRecovery returns the soonest future recovery duration and timestamp across
// connection-level cooldowns and (when modelName is non-empty) model-specific locks.
func poolSoonestRecovery(conns []model.ProviderConnection, modelName string) (time.Duration, time.Time) {
	var soonest time.Time
	now := time.Now()
	consider := func(raw string) {
		if raw == "" {
			return
		}
		until, err := time.Parse(time.RFC3339, raw)
		if err != nil || !until.After(now) {
			return
		}
		if soonest.IsZero() || until.Before(soonest) {
			soonest = until
		}
	}
	for i := range conns {
		consider(conns[i].Data.RateLimitedUntil)
		if modelName != "" && conns[i].Data.ProviderSpecificData != nil {
			if raw, ok := conns[i].Data.ProviderSpecificData["modelLock_"+modelName].(string); ok {
				consider(raw)
			}
			if raw, ok := conns[i].Data.ProviderSpecificData["modelLock___all"].(string); ok {
				consider(raw)
			}
		}
	}
	if soonest.IsZero() {
		return 0, time.Time{}
	}
	return soonest.Sub(now), soonest.UTC()
}

// poolRetryAfter returns the soonest cooldown expiry in the pool; zero (no future expiry,
// only quota/model locks) means the caller uses the transient-cooldown hint.
func poolRetryAfter(conns []model.ProviderConnection) time.Duration {
	wait, _ := poolSoonestRecovery(conns, "")
	return wait
}

// setPoolRetryAfter stamps Retry-After from the soonest pool expiry capped at the backoff
// ceiling (a TOS park must not tell clients to return in 24h); no future expiry falls
// back to the transient hint; only the header — protocol writers own the body.
func setPoolRetryAfter(w http.ResponseWriter, conns []model.ProviderConnection) {
	setPoolRetryAfterForModel(w, conns, "")
}

func setPoolRetryAfterForModel(w http.ResponseWriter, conns []model.ProviderConnection, modelName string) {
	wait, resetAt := poolSoonestRecovery(conns, modelName)
	if wait <= 0 {
		wait = provider.TransientCooldown
	}
	if wait > provider.BackoffMax {
		wait = provider.BackoffMax
	}
	w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(wait.Seconds()))))
	if !resetAt.IsZero() {
		w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(resetAt.Unix(), 10))
	}
}

// writePoolUnavailable503 answers a fully cooling pool as transient: 503 + Retry-After at
// the soonest recovery.
func writePoolUnavailable503(w http.ResponseWriter, message string, conns []model.ProviderConnection) {
	writePoolUnavailable503ForModel(w, message, conns, "")
}

func writePoolUnavailable503ForModel(w http.ResponseWriter, message string, conns []model.ProviderConnection, modelName string) {
	setPoolRetryAfterForModel(w, conns, modelName)
	writeJSON(w, http.StatusServiceUnavailable, map[string]any{
		"error": map[string]string{
			"message": message,
			"type":    "server_error",
			"code":    "accounts_unavailable",
		},
	})
}

// writeGeminiPoolUnavailable503 answers a fully cooling pool on Gemini native routes with
// a Gemini-shaped error envelope plus Retry-After / X-RateLimit-Reset headers.
func writeGeminiPoolUnavailable503(w http.ResponseWriter, message string, conns []model.ProviderConnection, modelName string) {
	setPoolRetryAfterForModel(w, conns, modelName)
	writeJSON(w, http.StatusServiceUnavailable, map[string]any{
		"error": map[string]any{
			"code":    http.StatusServiceUnavailable,
			"message": message,
			"status":  "UNAVAILABLE",
		},
	})
}

// parseResetHeader extracts a Unix timestamp from X-RateLimit-Reset if already stamped on h.
func parseResetHeader(h http.Header) time.Time {
	raw := strings.TrimSpace(h.Get("X-RateLimit-Reset"))
	if raw == "" {
		return time.Time{}
	}
	if sec, err := strconv.ParseInt(raw, 10, 64); err == nil && sec > 0 {
		return time.Unix(sec, 0).UTC()
	}
	return time.Time{}
}

// isSSEComment matches ':'-prefixed keepalive frames, which proxies must forward so an
// idle-looking stream is not mistaken for a dead origin.
func isSSEComment(line []byte) bool {
	trimmed := bytes.TrimSpace(line)
	return len(trimmed) > 0 && trimmed[0] == ':'
}

// forwardSSEComment relays and flushes a keepalive frame, appending the terminating blank
// line itself (adapter loops consume single lines; without it the edge buffers the
// unterminated frame).
func forwardSSEComment(w http.ResponseWriter, flusher http.Flusher, line []byte) error {
	if _, err := w.Write(append(append([]byte{}, bytes.TrimSpace(line)...), '\n', '\n')); err != nil {
		return err
	}
	if flusher != nil {
		flusher.Flush()
	}
	return nil
}

// maxSSELineBytes caps one SSE line with headroom for multi-MB tool-argument/reasoning
// frames; a smaller cap silently aborts the scanner and stops the stream.
const maxSSELineBytes = 8 * 1024 * 1024

// captureResponseWriter records status/headers/body in memory for in-process protocol
// delegation (Gemini embedContent → /v1/embeddings) without a loopback round trip.
type captureResponseWriter struct {
	header http.Header
	body   bytes.Buffer
	status int
}

func newCaptureResponseWriter() *captureResponseWriter {
	return &captureResponseWriter{header: make(http.Header)}
}

func (c *captureResponseWriter) Header() http.Header { return c.header }

func (c *captureResponseWriter) WriteHeader(status int) {
	if c.status == 0 {
		c.status = status
	}
}

func (c *captureResponseWriter) Write(p []byte) (int, error) {
	if c.status == 0 {
		c.status = http.StatusOK
	}
	return c.body.Write(p)
}

// Status returns the recorded status, defaulting to 200 like net/http.
func (c *captureResponseWriter) Status() int {
	if c.status == 0 {
		return http.StatusOK
	}
	return c.status
}
