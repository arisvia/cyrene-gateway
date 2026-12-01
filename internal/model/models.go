package model

import (
	"strings"
	"time"
)

// ProviderConnection represents a provider account/connection
type ProviderConnection struct {
	ID        string         `json:"id"`
	Provider  string         `json:"provider"`
	AuthType  string         `json:"authType"`
	Name      string         `json:"name,omitempty"`
	Email     string         `json:"email,omitempty"`
	Data      ConnectionData `json:"data"`
	CreatedAt time.Time      `json:"createdAt"`
	UpdatedAt time.Time      `json:"updatedAt"`
	Priority  int            `json:"priority"`
	IsActive  bool           `json:"isActive"`
}

type ConnectionData struct {
	APIKey               string         `json:"apiKey,omitempty"`
	AccessToken          string         `json:"accessToken,omitempty"`
	RefreshToken         string         `json:"refreshToken,omitempty"`
	ExpiresAt            string         `json:"expiresAt,omitempty"`
	BaseURL              string         `json:"baseUrl,omitempty"`
	TestStatus           string         `json:"testStatus,omitempty"`
	LastError            string         `json:"lastError,omitempty"`
	RateLimitedUntil     string         `json:"rateLimitedUntil,omitempty"`
	BackoffLevel         int            `json:"backoffLevel,omitempty"`
	QuotaLimit           int            `json:"quotaLimit,omitempty"`
	QuotaPeriod          string         `json:"quotaPeriod,omitempty"` // daily, weekly, monthly
	ProviderSpecificData map[string]any `json:"providerSpecificData,omitempty"`
}

// ProviderString reads a string entry from a providerSpecificData map, tolerating
// a nil map and a wrong-typed value — the two checks every hand-written
// assertion had to repeat.
func ProviderString(psd map[string]any, key string) string {
	s, _ := psd[key].(string)
	return s
}

// PutProviderString writes a string entry, creating the map on first use, and
// returns it so callers holding the map by value can reassign.
func PutProviderString(psd map[string]any, key, value string) map[string]any {
	if psd == nil {
		psd = make(map[string]any)
	}
	psd[key] = value
	return psd
}

// Str reads a string entry from ProviderSpecificData, tolerating the nil map and
// the absent/wrong-typed cases that every hand-written assertion had to repeat.
func (d *ConnectionData) Str(key string) string {
	if d == nil {
		return ""
	}
	return ProviderString(d.ProviderSpecificData, key)
}

// SetStr writes a string entry, creating the map on first use.
func (d *ConnectionData) SetStr(key, value string) {
	d.ProviderSpecificData = PutProviderString(d.ProviderSpecificData, key, value)
}

// ProviderNode represents a custom compatible endpoint
type ProviderNode struct {
	ID        string    `json:"id"`
	Type      string    `json:"type"`
	Name      string    `json:"name"`
	Data      NodeData  `json:"data"`
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
}

type NodeData struct {
	Prefix  string `json:"prefix,omitempty"`
	APIType string `json:"apiType,omitempty"`
	BaseURL string `json:"baseUrl,omitempty"`
	APIKey  string `json:"apiKey,omitempty"`
}

// Combo represents a model fallback combination
type Combo struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Kind      string    `json:"kind,omitempty"`
	Models    []string  `json:"models"`
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// APIKey represents a local API key
type APIKey struct {
	ID            string    `json:"id"`
	Key           string    `json:"key"`
	Name          string    `json:"name,omitempty"`
	MachineID     string    `json:"machineId,omitempty"`
	SystemPrompt  string    `json:"systemPrompt,omitempty"`
	ExpiresAt     string    `json:"expiresAt,omitempty"`
	AllowedModels []string  `json:"allowedModels,omitempty"`
	CreatedAt     time.Time `json:"createdAt"`
	RPM           int       `json:"rpm,omitempty"`
	// DailyTokenBudget / MonthlyTokenBudget cap the prompt+completion tokens a
	// key may consume per UTC day / calendar month. 0 = unlimited. Enforced
	// before dispatch from the aggregated usage history (best-effort: concurrent
	// requests may overshoot slightly, the same trade-off the RPM window makes).
	DailyTokenBudget   int  `json:"dailyTokenBudget,omitempty"`
	MonthlyTokenBudget int  `json:"monthlyTokenBudget,omitempty"`
	IsActive           bool `json:"isActive"`
}

// IsModelAllowed matches a client's model string against the key's allowlist. The
// comparisons are case-insensitive throughout, because routing resolves model ids
// case-insensitively and a key must not be refused a model it can reach. A pattern
// without a slash is provider-agnostic by operator intent: "gpt-4o" means that model
// id under any connected provider — which is exactly what the key can already call by
// sending the bare name, since the router attributes it in registry order. Matching
// such a pattern only against a bare string used to hide every qualified entry the
// same key could serve, so /v1/models and /v1/chat/completions disagreed.
func (k *APIKey) IsModelAllowed(model string) bool {
	if k == nil || len(k.AllowedModels) == 0 {
		return true
	}
	lower := strings.ToLower(model)
	for _, pattern := range k.AllowedModels {
		pattern = strings.TrimSpace(pattern)
		if pattern == "" || pattern == "*" {
			return true
		}
		lowerPattern := strings.ToLower(pattern)
		if prefix, isProvider := strings.CutSuffix(lowerPattern, "/*"); isProvider {
			if strings.HasPrefix(lower, prefix+"/") && len(lower) > len(prefix)+1 {
				return true
			}
			continue
		}
		if prefix, isGlob := strings.CutSuffix(lowerPattern, "*"); isGlob {
			if strings.HasPrefix(lower, prefix) {
				return true
			}
			continue
		}
		if strings.EqualFold(pattern, model) {
			return true
		}
		// Bare pattern: also match the model part of a qualified id.
		if !strings.Contains(pattern, "/") {
			if _, bare, ok := strings.Cut(model, "/"); ok && strings.EqualFold(pattern, bare) {
				return true
			}
		}
	}
	return false
}

// IsExpired reports whether the API key has expired.
func (k *APIKey) IsExpired() bool {
	if k == nil || k.ExpiresAt == "" {
		return false
	}
	t, err := time.Parse(time.RFC3339, k.ExpiresAt)
	if err != nil {
		return false
	}
	return time.Now().UTC().After(t)
}

// ModelInfo represents resolved model routing info
type ModelInfo struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
}

// ProxyPool represents an outbound proxy configuration
type ProxyPool struct {
	ID         string        `json:"id"`
	TestStatus string        `json:"testStatus,omitempty"`
	Data       ProxyPoolData `json:"data"`
	CreatedAt  time.Time     `json:"createdAt"`
	UpdatedAt  time.Time     `json:"updatedAt"`
	IsActive   bool          `json:"isActive"`
}

type ProxyPoolData struct {
	Name        string `json:"name"`
	ProxyURL    string `json:"proxyUrl"`
	StrictProxy bool   `json:"strictProxy"`
	// Type is derived from the ProxyURL scheme at write time (http/https/socks5).
	Type string `json:"type"`
}

// UsageEntry represents a single usage record
type UsageEntry struct {
	ID               int64     `json:"id,omitempty"`
	Timestamp        time.Time `json:"timestamp"`
	Provider         string    `json:"provider"`
	Model            string    `json:"model"`
	ConnectionID     string    `json:"connectionId,omitempty"`
	APIKey           string    `json:"apiKey,omitempty"`
	Endpoint         string    `json:"endpoint,omitempty"`
	PromptTokens     int       `json:"promptTokens"`
	CompletionTokens int       `json:"completionTokens"`
	Cost             float64   `json:"cost"`
	Status           string    `json:"status"`
}
