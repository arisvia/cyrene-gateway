package provider

import "strings"

// ProviderInfo defines a known provider's configuration
type ProviderInfo struct {
	// Extra headers sent on every upstream request (e.g. x-opencode-client)
	Headers map[string]string `json:"headers,omitempty"`
	// ModelsHeaders overrides Headers for the catalog fetch only: CodeBuddy Intl chats as
	// the IDE product but its /v3/config model list is populated only under the CLI
	// identity.
	ModelsHeaders map[string]string `json:"modelsHeaders,omitempty"`
	ID            string            `json:"id"`
	Name          string            `json:"name"`
	BaseURL       string            `json:"baseUrl"`
	APIType       string            `json:"apiType"`  // "openai", "anthropic", "gemini"
	AuthType      string            `json:"authType"` // "api-key", "oauth"
	// Category and auth metadata.
	Category string `json:"category"` // "apikey", "oauth", "freeTier", "custom"
	// Brand/Region grouping: brand siblings (glm/glm-cn) render as one panel card with a
	// region switcher; IDs stay stable.
	Brand  string `json:"brand,omitempty"`
	Region string `json:"region,omitempty"` // "intl" | "cn"
	// AuthHint is a human credential hint for the panel, e.g. qoder's PAT source.
	AuthHint string `json:"authHint,omitempty"`
	// ModelsURL/ModelsAuth: explicit catalog endpoint when not derivable from BaseURL;
	// ModelsAuth is "none" or "bearer" (default); empty ModelsURL derives via
	// BuildModelsURL.
	ModelsURL  string `json:"modelsUrl,omitempty"`
	ModelsAuth string `json:"modelsAuth,omitempty"`
	// Display metadata
	Color    string `json:"color,omitempty"`
	Website  string `json:"website,omitempty"`
	Icon     string `json:"icon,omitempty"`
	TextIcon string `json:"textIcon,omitempty"`
	// APIKeyURL is the panel's "Get API Key" link.
	APIKeyURL string `json:"apiKeyUrl,omitempty"`
	// OAuth configuration
	DeviceCodeURL string `json:"deviceCodeUrl,omitempty"`
	TokenURL      string `json:"tokenUrl,omitempty"`
	AuthorizeURL  string `json:"authorizeUrl,omitempty"`
	ClientID      string `json:"clientId,omitempty"`
	// ClientSecret is a credential: excluded from JSON so /api/registry cannot leak it;
	// OAuth runs server-side, so nothing needs it across the API boundary.
	ClientSecret string `json:"-"`
	LoginURL     string `json:"loginUrl,omitempty"` // browser-based device login page (qoder)
	// Auth-mode-specific overrides: api-key auth on an OAuth-primary provider routes to a
	// different base URL/API type.
	ApiKeyBaseURL string `json:"apiKeyBaseUrl,omitempty"`
	ApiKeyAPIType string `json:"apiKeyApiType,omitempty"`
	OAuthBaseURL  string `json:"oauthBaseUrl,omitempty"`
	OAuthAPIType  string `json:"oauthApiType,omitempty"`
	// Transport config: overrides format-derived defaults in ResolveTransport.
	URLSuffix  string `json:"urlSuffix,omitempty"`  // appended to base URL (e.g. "?beta=true")
	AuthHeader string `json:"authHeader,omitempty"` // header carrying the token (e.g. "x-api-key")
	AuthScheme string `json:"authScheme,omitempty"` // "bearer" | "raw" | "query"
	// ValidateURL is the endpoint used for connection testing.
	ValidateURL string   `json:"validateUrl,omitempty"`
	AuthModes   []string `json:"authModes,omitempty"` // supported auth modes
	AuthHooks   []string `json:"authHooks,omitempty"` // provider header overlays (e.g. "kimiHeaders")
	Priority    int      `json:"priority,omitempty"`  // lower = higher priority
	Hidden      bool     `json:"hidden,omitempty"`
	HasFree     bool     `json:"hasFree,omitempty"`
	// ForceStream forces streaming even when the client requests non-stream.
	ForceStream bool `json:"forceStream,omitempty"`
	// CampaignKind selects the promo-claim adapter ("qoder" campaigns API, "codebuddy"
	// daily check-in); empty = none.
	CampaignKind string `json:"campaignKind,omitempty"`
	// Models lists static/curated model entries for providers without a dynamic /models endpoint.
	Models []ModelRef `json:"models,omitempty"`
}

// EffectiveBaseURL applies auth-mode overrides: an API-key connection prefers
// ApiKeyBaseURL over the default.
func (p ProviderInfo) EffectiveBaseURL(connAuthType string, hasAPIKey bool) (baseURL, apiType string) {
	baseURL = p.BaseURL
	apiType = p.APIType
	if connAuthType == "oauth" && p.OAuthBaseURL != "" {
		baseURL = p.OAuthBaseURL
		if p.OAuthAPIType != "" {
			apiType = p.OAuthAPIType
		}
		return baseURL, apiType
	}
	if hasAPIKey && p.ApiKeyBaseURL != "" {
		baseURL = p.ApiKeyBaseURL
		if p.ApiKeyAPIType != "" {
			apiType = p.ApiKeyAPIType
		}
	}
	return baseURL, apiType
}

// Registry is the static provider registry, populated in init() by registry_data.go
var Registry map[string]ProviderInfo

// GetProvider returns provider info by id; one spelling per provider, so an unknown key
// is a miss, not an alias.
func GetProvider(id string) (ProviderInfo, bool) {
	p, ok := Registry[id]
	return p, ok
}

// IsQoder covers both Qoder (COSY-signed) surfaces: they share catalog, PAT exchange,
// delegation and quota shape, so checks are always a pair, never a single id.
func IsQoder(id string) bool {
	return id == "qoder" || id == "qoder-cn"
}

// IsSubscriptionChannel reports whether a channel's DEFAULT auth mode bills a flat
// subscription: every registry OAuth channel is an already-paid CLI/IDE product, so token
// cost is a list-price equivalent, used to label the figure, not withhold it. Unknown ids
// are metered — guessing otherwise mislabels real spend. Prefer IsSubscriptionConnection:
// seven channels accept a metered api-key despite an oauth default.
func IsSubscriptionChannel(id string) bool {
	p, ok := GetProvider(id)
	return ok && p.AuthType == "oauth"
}

// IsSubscriptionConnection uses the connection's own auth mode, not the channel default:
// seven dual-mode channels (claude, codebuddy[-cn], kimi, qoder[-cn], xai) meter their
// api-key path (kimi routes it off /coding/, xai to the pay-per-token console), while
// openai defaults api-key but its OAuth routes to the ChatGPT subscription. Reading the
// default miscounted real spend as equivalent, or vice versa. Unknown channels are
// metered — the same safe direction.
func IsSubscriptionConnection(id, authType string) bool {
	p, ok := GetProvider(id)
	if !ok {
		return false
	}
	switch authType {
	case "oauth", "access_token":
		return true
	case "api-key":
		return false
	}
	// No auth type recorded (legacy row): fall back to the channel default rather than
	// guessing.
	return p.AuthType == "oauth"
}

// RegistryByCategory groups providers by category with counts
type RegistryByCategory struct {
	Category  string         `json:"category"`
	Providers []ProviderInfo `json:"providers"`
	Count     int            `json:"count"`
}

// GetRegistryByCategory returns providers grouped by category
func GetRegistryByCategory() []RegistryByCategory {
	catMap := make(map[string][]ProviderInfo)
	for _, p := range Registry {
		catMap[p.Category] = append(catMap[p.Category], p)
	}

	// Fixed category order
	order := []string{"apikey", "oauth", "freeTier", "custom"}
	result := make([]RegistryByCategory, 0, len(order))
	for _, cat := range order {
		if providers, ok := catMap[cat]; ok {
			result = append(result, RegistryByCategory{
				Category:  cat,
				Count:     len(providers),
				Providers: providers,
			})
		}
	}
	return result
}

// modelPrefixProviders maps model name prefixes to providers
var modelPrefixProviders = []struct {
	prefix   string
	provider string
}{
	{"claude-", "anthropic"},
	{"gemini-", "gemini"},
	{"gpt-", "openai"},
	{"o1-", "openai"},
	{"o3-", "openai"},
	{"o4-", "openai"},
	{"deepseek-", "deepseek"},
	{"grok-", "xai"},
	{"llama-", "openrouter"},
	{"kimi-", "kimi"},
	{"glm-", "glm"},
	{"minimax-", "minimax"},
}

// InferProviderFromModel is the last-resort prefix rule after ResolveModel finds nothing
// in any synced catalog. Unrecognised ids return "" rather than guessing "openai" — that
// guess misrouted models to whatever OpenAI credential existed, or produced a confusing
// "no active credentials for provider: openai".
func InferProviderFromModel(modelName string) string {
	lower := strings.ToLower(modelName)
	for _, mp := range modelPrefixProviders {
		if strings.HasPrefix(lower, mp.prefix) {
			return mp.provider
		}
	}
	return ""
}
