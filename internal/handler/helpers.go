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

// Version returns the build version from ldflags, git tag (via build info), or "dev".
// The leading "v" prefix (from git tags) is stripped so the UI can add its own.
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

// wrapErrorWithHint enriches upstream error responses with actionable hints (Phase 26 Error UX).
func wrapErrorWithHint(statusCode int, errBody []byte, providerID string) []byte {
	hint := ""
	switch statusCode {
	case 401:
		hint = "Authentication failed. Reconnect your account or update the API key for " + providerID + "."
	case 403:
		hint = "Access denied. This may be a geo/IP restriction or insufficient permissions for " + providerID + "."
	case 429:
		hint = "Rate limited. The connection is in cooldown and will retry automatically."
	case 529:
		hint = "Provider overloaded. Try again in a moment or switch to a different provider."
	}

	if hint == "" {
		return errBody
	}

	// Try to inject hint into existing JSON error object
	var obj map[string]any
	if err := json.Unmarshal(errBody, &obj); err == nil && obj != nil {
		if errObj, ok := obj["error"].(map[string]any); ok {
			errObj["hint"] = hint
		} else {
			obj["hint"] = hint
		}
		out, _ := json.Marshal(obj)
		return out
	}

	// Fallback: wrap raw body
	out, _ := json.Marshal(map[string]any{
		"error": map[string]any{
			"message": string(errBody),
			"code":    statusCode,
			"hint":    hint,
		},
	})
	return out
}

// sanitizeTransportError strips URL query parameters (such as AuthQuery API keys)
// from upstream transport errors before surfacing or persisting them.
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

// cloneJSONMap returns a deep copy of a decoded JSON object so passthrough
// attempts can mutate headers/payload fields without poisoning fallback paths.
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

// writeModelNotFoundError emits the OpenAI-shaped 404 SDKs classify as terminal.
// A model no catalog knows, or a provider with zero enabled connections, is a
// persistent state — answering 503/400 there made SDKs retry a request that can
// never succeed (new-api#8480 parity). Transient pool exhaustion stays 503.
func writeModelNotFoundError(w http.ResponseWriter, message string) {
	writeJSON(w, http.StatusNotFound, map[string]any{
		"error": map[string]string{
			"message": message,
			"type":    "invalid_request_error",
			"code":    "model_not_found",
		},
	})
}

// poolRetryAfter computes the soonest cooldown expiry across an active pool,
// so a fully cooling pool can tell the client when retrying makes sense.
// Zero means no account carries a future expiry (quota/model locks): the
// caller falls back to the transient-cooldown hint instead.
func poolRetryAfter(conns []model.ProviderConnection) time.Duration {
	var soonest time.Time
	now := time.Now()
	for i := range conns {
		until, err := time.Parse(time.RFC3339, conns[i].Data.RateLimitedUntil)
		if err != nil || !until.After(now) {
			continue
		}
		if soonest.IsZero() || until.Before(soonest) {
			soonest = until
		}
	}
	if soonest.IsZero() {
		return 0
	}
	return soonest.Sub(now)
}

// setPoolRetryAfter stamps Retry-After from the soonest cooldown expiry across
// the pool, capped at the backoff ceiling — a TOS-parked account must not tell
// clients to come back in 24 hours. No future expiry (quota/model locks only)
// falls back to the transient-cooldown hint. Protocol-specific writers own the
// body; this helper only speaks the shared header.
func setPoolRetryAfter(w http.ResponseWriter, conns []model.ProviderConnection) {
	wait := poolRetryAfter(conns)
	if wait <= 0 {
		wait = provider.TransientCooldown
	}
	if wait > provider.BackoffMax {
		wait = provider.BackoffMax
	}
	w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(wait.Seconds()))))
}

// writePoolUnavailable503 answers "every account is cooling down": a transient
// state, so 503 + Retry-After pointing at the soonest recovery.
func writePoolUnavailable503(w http.ResponseWriter, message string, conns []model.ProviderConnection) {
	setPoolRetryAfter(w, conns)
	writeJSON(w, http.StatusServiceUnavailable, map[string]any{
		"error": map[string]string{
			"message": message,
			"type":    "server_error",
			"code":    "accounts_unavailable",
		},
	})
}

// isSSEComment reports whether an SSE line is a comment/keepalive frame, i.e. it
// starts with ':' (": ping", ": keepalive"). Proxies must forward these so an
// idle-looking stream is not mistaken for a dead origin.
func isSSEComment(line []byte) bool {
	trimmed := bytes.TrimSpace(line)
	return len(trimmed) > 0 && trimmed[0] == ':'
}

// forwardSSEComment relays an SSE comment/keepalive frame to the client and
// flushes immediately. The terminating blank line is appended here because the
// adapter loops consume lines one at a time; without it the frame would be
// unterminated and buffered by the edge until the next real event.
func forwardSSEComment(w http.ResponseWriter, flusher http.Flusher, line []byte) error {
	if _, err := w.Write(append(append([]byte{}, bytes.TrimSpace(line)...), '\n', '\n')); err != nil {
		return err
	}
	if flusher != nil {
		flusher.Flush()
	}
	return nil
}

// maxSSELineBytes caps a single SSE line. Upstreams occasionally emit one huge
// frame (a multi-megabyte tool argument or reasoning blob); a 1MB cap made the
// scanner abort silently and the stream just stopped, so allow more headroom.
const maxSSELineBytes = 8 * 1024 * 1024

// captureResponseWriter records a handler's status, headers and body in memory so
// one protocol surface can delegate to another in-process (Gemini embedContent →
// /v1/embeddings) without a loopback HTTP round trip.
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
