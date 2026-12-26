package provider

import (
	"encoding/json"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// MaxParsedResetCooldown caps upstream-reported reset timestamps so clock skew or
// malformed values cannot lock a connection out indefinitely.
const MaxParsedResetCooldown = 24 * time.Hour

// ParseRetryReset extracts a retry/reset delay from upstream HTTP headers and/or error
// JSON body. Headers take precedence over body fields; returns (0, zero) when no valid
// future reset hint is found.
func ParseRetryReset(headers http.Header, body string, now time.Time) (time.Duration, time.Time) {
	if now.IsZero() {
		now = time.Now()
	}
	if wait := parseRetryResetHeaders(headers, now); wait > 0 {
		wait = clampResetDuration(wait)
		return wait, now.Add(wait).UTC()
	}
	if wait := parseRetryResetBody(body, now); wait > 0 {
		wait = clampResetDuration(wait)
		return wait, now.Add(wait).UTC()
	}
	return 0, time.Time{}
}

func clampResetDuration(d time.Duration) time.Duration {
	if d < time.Second {
		return time.Second
	}
	if d > MaxParsedResetCooldown {
		return MaxParsedResetCooldown
	}
	return d
}

func parseRetryResetHeaders(h http.Header, now time.Time) time.Duration {
	if len(h) == 0 {
		return 0
	}
	// 1. Standard Retry-After (integer seconds or HTTP-date).
	if raw := strings.TrimSpace(h.Get("Retry-After")); raw != "" {
		if d := parseRetryAfterValue(raw, now); d > 0 {
			return d
		}
	}

	// 2. Vendor rate-limit reset headers (Anthropic RFC3339, OpenAI/Groq Go-duration,
	//    generic Unix timestamp). Take the longest positive wait across present headers.
	resetHeaders := []string{
		"anthropic-ratelimit-requests-reset",
		"anthropic-ratelimit-tokens-reset",
		"anthropic-ratelimit-input-tokens-reset",
		"anthropic-ratelimit-output-tokens-reset",
		"x-ratelimit-reset-requests",
		"x-ratelimit-reset-tokens",
		"x-ratelimit-reset",
	}
	var best time.Duration
	for _, key := range resetHeaders {
		raw := strings.TrimSpace(h.Get(key))
		if raw == "" {
			continue
		}
		if d := parseFlexibleResetValue(raw, now); d > best {
			best = d
		}
	}
	return best
}

func parseRetryAfterValue(raw string, now time.Time) time.Duration {
	if secs, err := strconv.ParseFloat(raw, 64); err == nil && !math.IsNaN(secs) && !math.IsInf(secs, 0) {
		if secs <= 0 {
			return 0
		}
		return time.Duration(math.Ceil(secs)) * time.Second
	}
	if ts, err := http.ParseTime(raw); err == nil {
		if diff := ts.Sub(now); diff > 0 {
			return diff
		}
	}
	return parseTimestampString(raw, now)
}

func parseFlexibleResetValue(raw string, now time.Time) time.Duration {
	// Go-style duration (e.g. "6m0s", "1s", "450ms", "1h2m3s") used by OpenAI/Groq/Google.
	if d, err := time.ParseDuration(raw); err == nil && d > 0 {
		return d
	}
	// RFC3339 / HTTP-date timestamp.
	if d := parseTimestampString(raw, now); d > 0 {
		return d
	}
	// Numeric Unix timestamp (seconds or milliseconds) or relative seconds.
	if n, err := strconv.ParseFloat(raw, 64); err == nil && !math.IsNaN(n) && !math.IsInf(n, 0) && n > 0 {
		return interpretNumericReset(n, now, false)
	}
	return 0
}

func parseTimestampString(raw string, now time.Time) time.Duration {
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, http.TimeFormat} {
		if ts, err := time.Parse(layout, raw); err == nil {
			if diff := ts.Sub(now); diff > 0 {
				return diff
			}
			return 0
		}
	}
	return 0
}

// interpretNumericReset distinguishes Unix timestamps (seconds >= 1e9, ms >= 1e12) from
// relative delays in seconds. When timestampOnly is true, small numbers are ignored.
func interpretNumericReset(val float64, now time.Time, timestampOnly bool) time.Duration {
	if val >= 1e12 {
		ts := time.UnixMilli(int64(val))
		if diff := ts.Sub(now); diff > 0 {
			return diff
		}
		return 0
	}
	if val >= 1e9 {
		ts := time.Unix(int64(val), 0)
		if diff := ts.Sub(now); diff > 0 {
			return diff
		}
		return 0
	}
	if timestampOnly || val <= 0 {
		return 0
	}
	return time.Duration(math.Ceil(val)) * time.Second
}

func parseRetryResetBody(body string, now time.Time) time.Duration {
	trimmed := strings.TrimSpace(body)
	if trimmed == "" || (trimmed[0] != '{' && trimmed[0] != '[') {
		return 0
	}
	var root any
	if err := json.Unmarshal([]byte(trimmed), &root); err != nil {
		return 0
	}
	return scanJSONForReset(root, now, 0)
}

func scanJSONForReset(node any, now time.Time, depth int) time.Duration {
	if depth > 4 || node == nil {
		return 0
	}
	switch v := node.(type) {
	case map[string]any:
		var best time.Duration
		for k, val := range v {
			kl := strings.ToLower(k)
			var d time.Duration
			switch kl {
			case "resetat", "reset_at", "resets_at", "resetsat", "quotaresettimestamp", "quota_reset_at":
				d = extractResetField(val, now, true)
			case "retryafterseconds", "retry_after_seconds", "retryafter", "retry_after", "retrydelay", "quotaresetdelay":
				d = extractResetField(val, now, false)
			default:
				if sub, ok := val.(map[string]any); ok {
					d = scanJSONForReset(sub, now, depth+1)
				} else if arr, ok := val.([]any); ok {
					d = scanJSONForReset(arr, now, depth+1)
				}
			}
			if d > best {
				best = d
			}
		}
		return best
	case []any:
		var best time.Duration
		for _, item := range v {
			if d := scanJSONForReset(item, now, depth+1); d > best {
				best = d
			}
		}
		return best
	}
	return 0
}

func extractResetField(val any, now time.Time, timestampOnly bool) time.Duration {
	switch t := val.(type) {
	case float64:
		if math.IsNaN(t) || math.IsInf(t, 0) || t <= 0 {
			return 0
		}
		return interpretNumericReset(t, now, timestampOnly)
	case string:
		s := strings.TrimSpace(t)
		if s == "" {
			return 0
		}
		if timestampOnly {
			if d := parseTimestampString(s, now); d > 0 {
				return d
			}
			if n, err := strconv.ParseFloat(s, 64); err == nil && n > 0 {
				return interpretNumericReset(n, now, true)
			}
			return 0
		}
		return parseFlexibleResetValue(s, now)
	}
	return 0
}

// IsModelScopedRateLimit reports whether an upstream rate-limit/quota error explicitly
// scopes the limit to the requested model rather than the entire account (e.g., CodeBuddy
// code 6004 "您也可以切换其他模型继续使用", or vendor messages specifying "on this model").
// Locking only that model preserves sibling models on the same account.
func IsModelScopedRateLimit(status int, errorText string) bool {
	if status != http.StatusTooManyRequests && status != http.StatusServiceUnavailable {
		return false
	}
	lower := strings.ToLower(errorText)
	signals := upstreamErrorSignals(errorText)
	if signals["6004"] {
		return true
	}
	modelScopedHints := []string{
		"切换其他模型",
		"switch to another model",
		"switch to other models",
		"on this model",
		"for this model",
		"model rate limit",
		"model quota",
	}
	for _, hint := range modelScopedHints {
		if strings.Contains(lower, hint) {
			return true
		}
	}
	return false
}
