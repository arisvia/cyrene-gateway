package handler

import (
	"net/http"
	"strings"
)

// Client identity is parsed from the UA's "Product/Version" shape, not matched against a
// tool catalog (a rule list is always one release behind and collapses new tools to
// "other"); wire value is the lowercased product token, missing UA is "unknown", no
// product token is "other".
const (
	clientIDUnknown = "unknown"
	clientIDOther   = "other"

	// Mozilla-prefixed UAs are platform strings whose later tokens are engine names, not
	// callers — report "browser", not "mozilla".
	clientIDBrowser = "browser"

	maxClientName    = 64
	maxClientVersion = 32
)

// parseUserAgent extracts product (first token) and version (numeric segment after a
// slash or a later token): "claude-cli/2.0.59 ..." → claude-cli 2.0.59, "Aider 0.74.1" →
// aider 0.74.1; no version reported when the UA carries none.
func parseUserAgent(ua string) (name string, version string) {
	ua = strings.TrimSpace(ua)
	if ua == "" {
		return "", ""
	}
	if strings.HasPrefix(strings.ToLower(ua), "mozilla/") {
		return clientIDBrowser, ""
	}

	fields := strings.Fields(ua)
	if len(fields) == 0 {
		return "", ""
	}
	head := fields[0]

	// Leading slash means no product token; without this guard "/1.2.3" trims down to a
	// version posing as a client name.
	if strings.HasPrefix(head, "/") {
		return "", ""
	}
	product, rest := head, ""
	if i := strings.IndexByte(head, '/'); i > 0 {
		product, rest = head[:i], head[i+1:]
	}
	product = sanitizeToken(product)
	if product == "" {
		return "", ""
	}

	if rest != "" && looksLikeVersion(rest) {
		version = sanitizeToken(rest)
	}
	// Version may follow as a later token ("Anthropic/Python 0.42.0", "Aider 0.74.1"):
	// scan for the first numeric-looking token, no product catalog needed.
	if version == "" {
		for _, field := range fields[1:] {
			tok := sanitizeToken(field)
			if looksLikeVersion(tok) {
				version = tok
				break
			}
		}
	}

	return product, truncate(version, maxClientVersion)
}

// sanitizeToken lowercases a UA token and trims separating punctuation so it is safe as a
// grouping key.
func sanitizeToken(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.Trim(s, "()[]{};,\"/")
	if s == "" || s == "/" {
		return ""
	}
	// Cut at the first character that cannot be part of a version (trailing
	// parentheticals leave dangling commas/spaces).
	if i := strings.IndexAny(s, " \t(),;"); i >= 0 {
		s = s[:i]
	}
	return truncate(s, maxClientName)
}

func looksLikeVersion(s string) bool {
	if s == "" {
		return false
	}
	return s[0] >= '0' && s[0] <= '9'
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max]
}

// detectClientAgent reports the calling product, e.g. "claude-cli".
func detectClientAgent(r *http.Request) string {
	name, _ := parseUserAgent(r.Header.Get("User-Agent"))
	if name == "" {
		if strings.TrimSpace(r.Header.Get("User-Agent")) == "" {
			return clientIDUnknown
		}
		return clientIDOther
	}
	return name
}

// detectClientVersion reports the version following the product token; empty when the UA
// carried none.
func detectClientVersion(r *http.Request) string {
	_, version := parseUserAgent(r.Header.Get("User-Agent"))
	return version
}

// rawUserAgent returns the capped raw UA, kept because parsing is a lossy convenience,
// not a source of truth.
func rawUserAgent(r *http.Request) string {
	const maxUA = 200
	ua := r.Header.Get("User-Agent")
	if len(ua) > maxUA {
		return ua[:maxUA] + "..."
	}
	return ua
}
