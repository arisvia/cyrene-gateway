package provider

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"os"
	"runtime"
	"strings"

	"github.com/arisvia/cyrene-gateway/internal/model"
	"github.com/google/uuid"
)

// Auth scheme constants.
const (
	// AuthBearer sends "Authorization: Bearer <token>".
	AuthBearer = "bearer"
	// AuthRaw sends the token verbatim in the configured header (e.g. x-api-key).
	AuthRaw = "raw"
	// AuthQuery sends the token as a URL query parameter (e.g. Gemini ?key=).
	AuthQuery = "query"
	// AuthCookie sends the token as a Cookie header (webCookie providers).
	AuthCookie = "cookie"
)

// AnthropicAPIVersion is the single Anthropic version header source for all claude-format
// providers.
const AnthropicAPIVersion = "2023-06-01"

// Transport is the per-request upstream HTTP configuration (endpoint, wire format, auth),
// resolved from registry + connection by ResolveTransport.
type Transport struct {
	// BaseURL is the upstream endpoint base (may already be a full endpoint).
	BaseURL string
	// Format is the wire format: "openai", "anthropic", or "gemini".
	Format string
	// Headers are extra headers sent on every request (e.g. anthropic-version).
	Headers map[string]string
	// URLSuffix is appended verbatim to the base URL (e.g. "?beta=true").
	URLSuffix string
	// Auth carries the credential injection descriptor.
	Auth AuthDescriptor
}

// AuthDescriptor describes credential attachment.
type AuthDescriptor struct {
	Header           string
	Scheme           string
	QueryParam       string
	Hooks            []string
	AnthropicVersion bool
}

// Credentials is the connection-data subset the transport layer needs for auth.
type Credentials struct {
	ProviderSpecificData map[string]any
	APIKey               string
	AccessToken          string
}

// ResolveCredentials projects a connection onto Credentials, applying model-level
// adaptations (OpenCode free-tier public routing).
func ResolveCredentials(conn *model.ProviderConnection, providerName, modelName string) Credentials {
	if conn == nil {
		return Credentials{}
	}
	creds := Credentials{
		APIKey:               conn.Data.APIKey,
		AccessToken:          conn.Data.AccessToken,
		ProviderSpecificData: conn.Data.ProviderSpecificData,
	}
	if (providerName == "opencode" || providerName == "opencode-go" || conn.Provider == "opencode" || conn.Provider == "opencode-go") &&
		IsOpenCodeFreeModel(modelName) {
		creds.APIKey = "public"
	}
	// Cline expects OAuth JWTs prefixed "workos:"; API keys ride through untouched
	// (ClineAccessToken).
	if providerName == "cline" || conn.Provider == "cline" {
		if creds.APIKey != "" {
			creds.APIKey = ClineAccessToken(creds.APIKey)
		} else {
			creds.AccessToken = ClineAccessToken(creds.AccessToken)
		}
	}
	return creds
}

func credentialsFromConn(conn *model.ProviderConnection) Credentials {
	return ResolveCredentials(conn, "", "")
}

// Token returns the normalized credential, preferring API key over OAuth access token.
func (c Credentials) Token() string {
	raw := c.APIKey
	if raw == "" {
		raw = c.AccessToken
	}
	t := strings.TrimSpace(raw)
	if strings.HasPrefix(strings.ToLower(t), "bearer ") {
		t = strings.TrimSpace(t[7:])
	}
	return t
}

func (c Credentials) token() string {
	return c.Token()
}

// ResolveTransport requires already-effective baseURL/apiType (auth-mode override plus
// user override) so the transport always agrees with the format the caller chose for
// translation.
func ResolveTransport(p ProviderInfo, baseURL, apiType string, conn *model.ProviderConnection) Transport {
	creds := credentialsFromConn(conn)
	// Clone default registry headers
	headers := make(map[string]string, len(p.Headers))
	for k, v := range p.Headers {
		headers[k] = v
	}
	// Apply connection-level custom header overrides (e.g. updated version headers)
	if conn != nil && conn.Data.ProviderSpecificData != nil {
		if customHeaders, ok := conn.Data.ProviderSpecificData["customHeaders"].(map[string]any); ok {
			for k, v := range customHeaders {
				if strVal, ok := v.(string); ok && strVal != "" {
					headers[k] = strVal
				}
			}
		}
	}

	t := Transport{
		BaseURL: baseURL,
		Format:  apiType,
		Headers: headers,
		// Default: derive auth from the effective format + credential type.
		Auth: deriveAuthDescriptor(apiType, creds),
	}
	// Explicit registry transport applies only on the provider's primary path (no
	// auth-mode or user base-URL override): kimi's OAuth path keeps x-api-key/kimiHeaders
	// while its apikey path (ApiKeyBaseURL -> moonshot) derives plain Bearer.
	if conn != nil && conn.Data.BaseURL == "" && !(creds.APIKey != "" && p.ApiKeyBaseURL != "") {
		if p.URLSuffix != "" {
			t.URLSuffix = p.URLSuffix
		}
		if p.AuthScheme != "" {
			t.Auth = AuthDescriptor{
				Header: p.AuthHeader,
				Scheme: p.AuthScheme,
				Hooks:  p.AuthHooks,
			}
		}
	}

	// AuthHooks always inherit from the registry even when the connection overrides
	// BaseURL.
	for _, h := range p.AuthHooks {
		found := false
		for _, existing := range t.Auth.Hooks {
			if existing == h {
				found = true
				break
			}
		}
		if !found {
			t.Auth.Hooks = append(t.Auth.Hooks, h)
		}
	}

	return t
}

// deriveAuthDescriptor is the default when the registry declares no explicit auth
// (pre-Phase-30 behavior): api-key follows the format convention (x-api-key claude, ?key
// gemini, Bearer otherwise); OAuth defaults to Bearer.
func deriveAuthDescriptor(apiType string, creds Credentials) AuthDescriptor {
	if creds.APIKey != "" {
		switch apiType {
		case "anthropic":
			return AuthDescriptor{Header: "x-api-key", Scheme: AuthRaw, AnthropicVersion: true}
		case "gemini":
			return AuthDescriptor{Scheme: AuthQuery, QueryParam: "key"}
		}
	}
	return AuthDescriptor{Header: "Authorization", Scheme: AuthBearer}
}

// BuildTransportURL handles urlSuffix, gemini model/verb paths, and already-full endpoint
// URLs.
func BuildTransportURL(t Transport, modelName string, stream bool) string {
	base := strings.TrimRight(t.BaseURL, "/")
	if base == "" {
		return ""
	}
	if t.URLSuffix != "" {
		return base + t.URLSuffix
	}
	if t.Format == "gemini" {
		return BuildGeminiURL(base, modelName, stream)
	}
	if t.Format == "responses" {
		return BuildResponsesURL(base)
	}
	return BuildChatURL(base, t.Format)
}

// ApplyAuth attaches auth per the descriptor; hooks run first so dynamic overlays cannot
// clobber the token.
func ApplyAuth(req *http.Request, t Transport, creds Credentials) {
	for _, hook := range t.Auth.Hooks {
		if fn, ok := authHooks[hook]; ok {
			fn(req.Header, creds)
		}
	}

	token := creds.token()
	if token == "" {
		return
	}

	switch t.Auth.Scheme {
	case AuthQuery:
		param := t.Auth.QueryParam
		if param == "" {
			param = "key"
		}
		q := req.URL.Query()
		q.Set(param, token)
		req.URL.RawQuery = q.Encode()
	case AuthRaw:
		if t.Auth.Header != "" {
			req.Header.Set(t.Auth.Header, token)
		}
		if t.Auth.AnthropicVersion && req.Header.Get("anthropic-version") == "" {
			req.Header.Set("anthropic-version", AnthropicAPIVersion)
		}
	case AuthCookie:
		req.Header.Set("Cookie", token)
	default: // AuthBearer
		header := t.Auth.Header
		if header == "" {
			header = "Authorization"
		}
		req.Header.Set(header, "Bearer "+token)
	}
}

// authHooks: provider header overlays.
var authHooks = map[string]func(http.Header, Credentials){
	"kimiHeaders":    kimiHeadersHook,
	"claudeCLIUA":    claudeCLIUAHook,
	"codebuddyCLIUA": codebuddyCLIUAHook,
	"codebuddyIDEUA": codebuddyIDEUAHook,
	"copilotHeaders": copilotHeadersHook,
}

// claudeCLIUAHook stamps the live CLI fingerprint per request: Anthropic gates new models
// on a minimum CLI version, so the npm-refreshed tracker value must win over the registry
// map's package-init floor snapshot.
func claudeCLIUAHook(h http.Header, _ Credentials) {
	h.Set("User-Agent", ClaudeCodeUserAgent())
}

func codebuddyCLIUAHook(h http.Header, _ Credentials) {
	h.Set("User-Agent", CodebuddyCLIUA())
}

func codebuddyIDEUAHook(h http.Header, _ Credentials) {
	h.Set("User-Agent", CodebuddyIDEUA())
}

func copilotHeadersHook(h http.Header, _ Credentials) {
	h.Set("User-Agent", CopilotUserAgent())
	h.Set("Editor-Version", CopilotEditorVersion())
	h.Set("Editor-Plugin-Version", CopilotEditorPluginVersion())
	h.Set("x-github-api-version", CopilotAPIVersion())
}

func stableShortHash(prefix string, parts ...string) string {
	h := sha256.New()
	h.Write([]byte(prefix))
	for _, p := range parts {
		h.Write([]byte{0})
		h.Write([]byte(p))
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// kimiDeviceID prefers the stored deviceId, else derives one from the credential token so
// one account's requests/refreshes never look like a new device each call.
func kimiDeviceID(psd map[string]any, seed string) string {
	if psd != nil {
		if id, ok := psd["deviceId"].(string); ok && strings.TrimSpace(id) != "" {
			return strings.TrimSpace(id)
		}
	}
	if strings.TrimSpace(seed) != "" {
		return "kimi-" + stableShortHash("kimi-device", seed)
	}
	return "kimi-" + uuid.New().String()[:16]
}

// kimiHeadersHook injects the X-Msh-* fingerprint the Kimi coding endpoint requires;
// device ID is stored per connection or derived deterministically from the token.
func kimiHeadersHook(h http.Header, c Credentials) {
	// The backend gates on UA prefix and reads X-Msh-*: both must name the official CLI,
	// not this gateway.
	applyKimiHeaders(h, kimiDeviceID(c.ProviderSpecificData, c.Token()))
	h.Set("X-Msh-Device-Name", deviceName())
	h.Set("X-Msh-Device-Model", deviceModel())
}

func deviceModel() string {
	switch runtime.GOOS {
	case "darwin":
		return "macOS " + runtime.GOARCH
	case "windows":
		return "Windows " + runtime.GOARCH
	case "linux":
		return "Linux " + runtime.GOARCH
	default:
		return runtime.GOOS + " " + runtime.GOARCH
	}
}

func deviceName() string {
	if hn, err := os.Hostname(); err == nil && hn != "" {
		return hn
	}
	return "unknown"
}
