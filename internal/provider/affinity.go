package provider

import (
	"crypto/sha1"
	"encoding/hex"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Session affinity pins a conversation to one upstream account so provider-side prompt KV
// caches stay warm; round-robin would re-warm (or miss) the prefix cache every turn and
// inflate token cost.
const (
	sessionAffinityTTL      = 30 * time.Minute
	sessionAffinityMaxEntry = 8192
)

type affinityEntry struct {
	connID string
	seen   time.Time
}

type sessionAffinity struct {
	mu      sync.Mutex
	entries map[string]affinityEntry
}

var credentialAffinity = &sessionAffinity{entries: make(map[string]affinityEntry)}

// get returns the bound connection with a sliding TTL: every hit refreshes expiry while
// the conversation stays active.
func (a *sessionAffinity) get(key string, now time.Time) (string, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	e, ok := a.entries[key]
	if !ok {
		return "", false
	}
	if now.Sub(e.seen) > sessionAffinityTTL {
		delete(a.entries, key)
		return "", false
	}
	e.seen = now
	a.entries[key] = e
	return e.connID, true
}

func (a *sessionAffinity) bind(key, connID string, now time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	// Rebinding an existing session never grows the table; skip the eviction sweep.
	if _, exists := a.entries[key]; !exists && len(a.entries) >= sessionAffinityMaxEntry {
		a.evictLocked(now)
	}
	a.entries[key] = affinityEntry{connID: connID, seen: now}
}

// evictLocked drops expired entries first, then least-recently-seen ones until there is
// room.
func (a *sessionAffinity) evictLocked(now time.Time) {
	for k, e := range a.entries {
		if now.Sub(e.seen) > sessionAffinityTTL {
			delete(a.entries, k)
		}
	}
	for len(a.entries) >= sessionAffinityMaxEntry {
		var oldestKey string
		var oldest time.Time
		for k, e := range a.entries {
			if oldestKey == "" || e.seen.Before(oldest) {
				oldestKey, oldest = k, e.seen
			}
		}
		delete(a.entries, oldestKey)
	}
}

// ResetSessionAffinity clears all bindings. Test isolation helper.
func ResetSessionAffinity() {
	credentialAffinity.mu.Lock()
	defer credentialAffinity.mu.Unlock()
	credentialAffinity.entries = make(map[string]affinityEntry)
}

// SessionKeyFromBodyMap extracts ONLY declared session fields
// (prompt_cache_key/session_id/conversation_id/user, then Anthropic metadata.user_id); ""
// when none. Header sniffing and content fingerprinting live in the handler
// (requestSessionKey), which owns tenant scope — this stays a pure body extractor.
func SessionKeyFromBodyMap(bodyMap map[string]any) string {
	for _, key := range []string{"prompt_cache_key", "session_id", "conversation_id", "user"} {
		if val, ok := bodyMap[key].(string); ok && val != "" {
			return BoundSessionKey("pk:" + val)
		}
	}
	if meta, ok := bodyMap["metadata"].(map[string]any); ok {
		if uid, ok := meta["user_id"].(string); ok && uid != "" {
			return BoundSessionKey("mu:" + uid)
		}
	}
	return ""
}

// sessionHeaders allowlists session-identity headers only; request-level ids
// (x-request-id...) change every turn and would pin each turn to a fresh account — worse
// than no affinity at all.
var sessionHeaders = []string{"X-Session-Id", "X-Conversation-Id", "X-Grok-Conv-Id"}

// SessionKeyFromHeaders accepts only 4-128 chars of [0-9A-Za-z._:@-] so the routing table
// is keyed on sane opaque tokens, never spaces, control bytes, blobs, or PII sentences.
func SessionKeyFromHeaders(h http.Header) string {
	for _, name := range sessionHeaders {
		if v := h.Get(name); validSessionToken(v) {
			return BoundSessionKey("hd:" + strings.ToLower(name) + "|" + v)
		}
	}
	return ""
}

func validSessionToken(v string) bool {
	if len(v) < 4 || len(v) > 128 {
		return false
	}
	return strings.IndexFunc(v, func(r rune) bool {
		switch {
		case r >= '0' && r <= '9', r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z':
			return false
		case r == '.' || r == '_' || r == ':' || r == '@' || r == '-':
			return false
		}
		return true
	}) < 0
}

// SessionKeyFromContentFallback hashes the immutable prefix (system + first user message)
// under a tenant scope, reaching agent clients that send no session field/header. The
// per-tenant scope (API key id, or client address in open mode) prevents cross-tenant
// collisions; within a tenant, identical openings share a prefix anyway and mis-pinning
// costs balance, never correctness. Only the SHA-1 enters the table; the fingerprint
// never leaves the process.
func SessionKeyFromContentFallback(bodyMap map[string]any, scope string) string {
	sys := sessionSystemText(bodyMap)
	user := FirstUserText(bodyMap)
	if sys == "" && user == "" {
		return ""
	}
	h := sha1.Sum([]byte(scope + "\x00" + sys + "\x00" + user))
	return "c:" + hex.EncodeToString(h[:])
}

// sessionSystemText reads system/instructions text in any wire shape: Anthropic top-level
// system, OpenAI instructions, or the leading system/developer message.
func sessionSystemText(bodyMap map[string]any) string {
	if s := joinTextBlocks(bodyMap["system"]); s != "" {
		return s
	}
	if ins, ok := bodyMap["instructions"].(string); ok {
		return ins
	}
	// Gemini REST / google-genai SDK systemInstruction / system_instruction
	for _, k := range []string{"systemInstruction", "system_instruction"} {
		if raw, ok := bodyMap[k]; ok {
			if sysMap, ok := raw.(map[string]any); ok {
				if t := joinTextBlocks(sysMap["parts"]); t != "" {
					return t
				}
			} else if t := joinTextBlocks(raw); t != "" {
				return t
			}
		}
	}
	msgs, _ := bodyMap["messages"].([]any)
	for _, m := range msgs {
		msgMap, ok := m.(map[string]any)
		if !ok {
			continue
		}
		if role, _ := msgMap["role"].(string); role == "system" || role == "developer" {
			if t := joinTextBlocks(msgMap["content"]); t != "" {
				return t
			}
		}
	}
	return ""
}

// joinTextBlocks renders a plain string or an array of {text:...} blocks
// (Gemini/Claude/OpenAI multi-part styles).
func joinTextBlocks(v any) string {
	switch c := v.(type) {
	case string:
		return c
	case []any:
		var parts []string
		for _, b := range c {
			if bMap, ok := b.(map[string]any); ok {
				if text, ok := bMap["text"].(string); ok && text != "" {
					parts = append(parts, text)
				}
			}
		}
		return strings.Join(parts, "\n")
	}
	return ""
}

// FirstUserText returns the first user message's text (string or blocks, messages or
// Responses input); used for CodeBuddy X-Conversation-ID tagging and the
// content-fingerprint affinity fallback.
func FirstUserText(bodyMap map[string]any) string {
	if msgs, ok := bodyMap["messages"].([]any); ok && len(msgs) > 0 {
		for _, m := range msgs {
			msgMap, ok := m.(map[string]any)
			if !ok {
				continue
			}
			if role, _ := msgMap["role"].(string); !strings.EqualFold(role, "user") {
				continue
			}
			if txt := joinTextBlocks(msgMap["content"]); txt != "" {
				return txt
			}
		}
		return ""
	}
	switch inp := bodyMap["input"].(type) {
	case string:
		if strings.TrimSpace(inp) != "" {
			return inp
		}
	case []any:
		for _, item := range inp {
			itemMap, ok := item.(map[string]any)
			if !ok {
				continue
			}
			role, _ := itemMap["role"].(string)
			if strings.EqualFold(role, "user") || role == "" {
				if txt := joinTextBlocks(itemMap["content"]); txt != "" {
					return txt
				}
				if txt, ok := itemMap["text"].(string); ok && strings.TrimSpace(txt) != "" {
					return txt
				}
			}
		}
	}
	// Gemini native contents: [{role: "user", parts: [{text: "..."}]}]
	if contents, ok := bodyMap["contents"].([]any); ok && len(contents) > 0 {
		for _, c := range contents {
			cm, ok := c.(map[string]any)
			if !ok {
				continue
			}
			role, _ := cm["role"].(string)
			if role == "" || strings.EqualFold(role, "user") {
				if txt := joinTextBlocks(cm["parts"]); txt != "" {
					return txt
				}
			}
		}
	}
	return ""
}

// BoundSessionKey caps oversized client identifiers so long keys cannot bloat the
// affinity table.
func BoundSessionKey(k string) string {
	if len(k) <= 160 {
		return k
	}
	h := sha1.Sum([]byte(k))
	return k[:128] + ":" + hex.EncodeToString(h[:4])
}
