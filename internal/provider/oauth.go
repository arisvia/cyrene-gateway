package provider

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/arisvia/cyrene-gateway/internal/model"
)

// RefreshLeadTime is the default pre-expiry buffer for proactive refresh.
const RefreshLeadTime = 5 * time.Minute

// Per-provider refresh lead overrides.
var refreshLeadOverrides = map[string]time.Duration{
	"openai":       5 * 24 * time.Hour,
	"kimi":         5 * time.Minute,
	"xai":          5 * time.Minute,
	"google":       5 * time.Minute,
	"grok-cli":     5 * time.Minute,
	"github":       5 * time.Minute,
	"codebuddy":    5 * time.Minute,
	"codebuddy-cn": 5 * time.Minute,
}

// GetRefreshLead returns the pre-expiry buffer for a provider.
func GetRefreshLead(providerID string) time.Duration {
	if d, ok := refreshLeadOverrides[providerID]; ok {
		return d
	}
	return RefreshLeadTime
}

// ShouldRefresh checks if a connection's token is about to expire.
func ShouldRefresh(conn *model.ProviderConnection) bool {
	if conn.Data.RefreshToken == "" {
		return false
	}
	if conn.Data.ExpiresAt == "" {
		return false
	}
	expiresAt, err := time.Parse(time.RFC3339, conn.Data.ExpiresAt)
	if err != nil {
		return false
	}
	remaining := time.Until(expiresAt)
	if remaining <= 0 {
		// Expired tokens always refresh immediately.
		return true
	}
	lead := GetRefreshLead(conn.Provider)
	if remaining >= lead {
		return false
	}
	// Proportional backoff guard: if a previous refresh returned an unexpired token
	// still inside the proactive lead window (e.g. a short-tailed session), defer until
	// nextRefreshAfter to avoid hot-looping refresh storms on every request.
	if conn.Data.ProviderSpecificData != nil {
		if raw, ok := conn.Data.ProviderSpecificData["nextRefreshAfter"].(string); ok && raw != "" {
			if nextAfter, err := time.Parse(time.RFC3339, raw); err == nil && time.Now().Before(nextAfter) {
				return false
			}
		}
	}
	return true
}

// RefreshResult holds the outcome of a token refresh.
type RefreshResult struct {
	Extra        map[string]any `json:"extra,omitempty"`
	AccessToken  string         `json:"access_token"`
	RefreshToken string         `json:"refresh_token"`
	IDToken      string         `json:"id_token,omitempty"`
	ExpiresIn    int            `json:"expires_in"`
}

// --- Error Classification ---

// RefreshError classifies an OAuth refresh failure.
type RefreshError struct {
	Code        string
	Description string
	Status      int
	Permanent   bool
	// Transient marks a pre-send failure (transport error, zero-byte or
	// unparseable response, 5xx/429): the auth server never gave a verdict on
	// the credential, so the account must not be punished for it and the
	// refresh stays eligible for an immediate retry.
	Transient bool
}

func (e *RefreshError) Error() string {
	return fmt.Sprintf("oauth refresh failed (status=%d, code=%s, permanent=%v, transient=%v): %s", e.Status, e.Code, e.Permanent, e.Transient, e.Description)
}

// ClassifyRefreshError determines if a refresh failure is permanent (re-auth needed).
func ClassifyRefreshError(body string, status int) *RefreshError {
	var parsed map[string]any
	if body != "" {
		json.Unmarshal([]byte(body), &parsed)
	}

	code := ""
	description := body
	if parsed != nil {
		if v, ok := parsed["error"].(string); ok {
			code = v
		}
		if v, ok := parsed["error_code"].(string); ok && code == "" {
			code = v
		}
		if v, ok := parsed["error_description"].(string); ok {
			description = v
		} else if v, ok := parsed["message"].(string); ok {
			description = v
		}
	}

	combined := strings.ToLower(code + " " + description)
	permanent := strings.Contains(combined, "refresh_token_expired") ||
		strings.Contains(combined, "refresh_token_reused") ||
		strings.Contains(combined, "refresh_token_invalidated") ||
		strings.Contains(combined, "invalid_grant")

	return &RefreshError{
		Status:      status,
		Code:        code,
		Description: description,
		Permanent:   permanent,
		// A 5xx/429 or an empty body is the auth server failing to answer, not
		// a verdict on the credential. Keep it retryable.
		Transient: !permanent && (status == 0 || status == http.StatusTooManyRequests || status >= 500 || strings.TrimSpace(body) == ""),
	}
}

// IsUnrecoverableRefreshError checks if a refresh result indicates permanent failure.
func IsUnrecoverableRefreshError(err error) bool {
	if re, ok := err.(*RefreshError); ok {
		return re.Permanent
	}
	return false
}

// IsTransientRefreshError reports whether a refresh failure is a pre-send /
// no-verdict failure worth retrying once before giving up. Transport errors
// wrapped by RefreshCredentials are unwrapped via errors.As.
func IsTransientRefreshError(err error) bool {
	var re *RefreshError
	if errors.As(err, &re) {
		return re.Transient
	}
	return false
}

// transientRefreshError wraps a transport-level failure (the request never got
// an HTTP verdict) as a retryable RefreshError.
func transientRefreshError(format string, args ...any) *RefreshError {
	return &RefreshError{Description: fmt.Sprintf(format, args...), Transient: true}
}

// --- Per-Provider Refresh Profiles ---

// refreshProfile describes how a provider's token refresh request is built.
type refreshProfile struct {
	extraHeaders        func(conn *model.ProviderConnection) map[string]string
	parse               func(raw map[string]any) map[string]any
	url                 string
	bodyFormat          string
	clientSecret        string
	includeClientSecret bool
}

var refreshProfiles = map[string]refreshProfile{
	"claude": {
		url:        "https://console.anthropic.com/v1/oauth/token",
		bodyFormat: "json",
	},
	"kimi": {
		extraHeaders: kimiRefreshHeaders,
	},
	"xai": {
		// xAI uses OIDC discovery; URL resolved dynamically.
	},
	"openai": {
		bodyFormat: "json",
	},
	"gemini": {
		clientSecret: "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",
	},
	"antigravity": {
		clientSecret: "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",
	},
	"github": {
		url: "https://github.com/login/oauth/access_token",
	},
	"codebuddy": {
		// CodeBuddy (Intl) uses X-Refresh-Token header, handled separately.
	},
	"codebuddy-cn": {
		// CodeBuddy CN uses X-Refresh-Token header, handled separately.
	},
	"cline": {
		url: "https://api.cline.bot/api/v1/auth/refresh",
	},
}

// kimiRefreshHeaders builds X-Msh-* headers for kimi token refresh.
func kimiRefreshHeaders(conn *model.ProviderConnection) map[string]string {
	seed := conn.Data.AccessToken
	if seed == "" {
		seed = conn.Data.RefreshToken
	}
	deviceID := kimiDeviceID(conn.Data.ProviderSpecificData, seed)
	h := make(http.Header, 6)
	applyKimiHeaders(h, deviceID)
	h.Set("X-Msh-Device-Name", deviceName())
	h.Set("X-Msh-Device-Model", deviceModel())
	out := make(map[string]string, len(h))
	for k := range h {
		out[k] = h.Get(k)
	}
	return out
}

// --- xAI OIDC Discovery ---

// xaiTokenURL memoizes OIDC discovery; a transient failure pins the static
// fallback for the process lifetime, as the previous sync.Once did.
var xaiTokenURL = sync.OnceValue(func() string {
	fallback := "https://auth.x.ai/oauth2/token"
	client := SafeHTTPClient(10*time.Second, false)
	resp, err := client.Get("https://auth.x.ai/.well-known/openid-configuration")
	if err != nil {
		return fallback
	}
	defer resp.Body.Close()
	var data struct {
		TokenEndpoint string `json:"token_endpoint"`
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&data) != nil ||
		!strings.Contains(data.TokenEndpoint, "x.ai") {
		return fallback
	}
	return data.TokenEndpoint
})

// --- Core Refresh Engine ---

// RefreshCredentials attempts to refresh the OAuth token for a connection.
// Dispatches to per-provider logic based on the provider ID.
func RefreshCredentials(providerID string, conn *model.ProviderConnection, client *http.Client) (*RefreshResult, error) {
	if conn.Data.RefreshToken == "" {
		return nil, fmt.Errorf("no refresh token available")
	}
	if client == nil {
		client = SafeHTTPClient(30*time.Second, false)
	}

	// Providers with no refresh support (long-lived tokens or device-code only).
	switch providerID {
	case "cursor", "kilocode":
		return nil, fmt.Errorf("provider %s does not support token refresh (long-lived credential)", providerID)
	}

	// CodeBuddy CN/intl use X-Refresh-Token header (not standard OAuth2 body).
	if providerID == "codebuddy-cn" || providerID == "codebuddy" {
		return refreshCodebuddy(providerID, conn, client)
	}

	info, ok := GetProvider(providerID)
	if !ok {
		return nil, fmt.Errorf("unknown provider: %s", providerID)
	}

	profile := refreshProfiles[providerID]

	// Resolve token URL.
	tokenURL := profile.url
	if tokenURL == "" {
		tokenURL = info.TokenURL
	}
	if providerID == "xai" || providerID == "grok-cli" {
		tokenURL = xaiTokenURL()
	}
	if tokenURL == "" {
		return nil, fmt.Errorf("no token URL configured for provider: %s", providerID)
	}

	// Build request body.
	bodyFormat := profile.bodyFormat
	if bodyFormat == "" {
		bodyFormat = "form"
	}

	var reqBody io.Reader
	var contentType string

	switch bodyFormat {
	case "json":
		payload := map[string]string{
			"grant_type":    "refresh_token",
			"refresh_token": conn.Data.RefreshToken,
			"client_id":     info.ClientID,
		}
		if profile.includeClientSecret && profile.clientSecret != "" {
			payload["client_secret"] = profile.clientSecret
		}
		bodyBytes, _ := json.Marshal(payload)
		reqBody = strings.NewReader(string(bodyBytes))
		contentType = "application/json"
	default: // "form"
		params := url.Values{
			"grant_type":    {"refresh_token"},
			"refresh_token": {conn.Data.RefreshToken},
		}
		if info.ClientID != "" {
			params.Set("client_id", info.ClientID)
		}
		if profile.includeClientSecret && profile.clientSecret != "" {
			params.Set("client_secret", profile.clientSecret)
		}
		// Google needs client_secret
		if profile.clientSecret != "" && (providerID == "gemini" || providerID == "antigravity") {
			params.Set("client_secret", profile.clientSecret)
		}
		reqBody = strings.NewReader(params.Encode())
		contentType = "application/x-www-form-urlencoded"
	}

	req, err := http.NewRequest("POST", tokenURL, reqBody)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Accept", "application/json")

	// Apply extra headers (kimi X-Msh-*, iflow Basic auth).
	if profile.extraHeaders != nil {
		for k, v := range profile.extraHeaders(conn) {
			req.Header.Set(k, v)
		}
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, transientRefreshError("refresh request failed: %v", err)
	}
	defer resp.Body.Close()

	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))

	if resp.StatusCode != http.StatusOK {
		refreshErr := ClassifyRefreshError(string(respBody), resp.StatusCode)
		if refreshErr.Permanent {
			slog.Error("OAuth refresh permanently failed — re-auth required",
				slog.String("provider", providerID),
				slog.String("code", refreshErr.Code),
			)
		}
		return nil, refreshErr
	}

	var raw map[string]any
	if err := json.Unmarshal(respBody, &raw); err != nil {
		return nil, transientRefreshError("failed to decode refresh response: %v", err)
	}

	accessToken, _ := raw["access_token"].(string)
	if accessToken == "" {
		// Kiro social returns accessToken (camelCase)
		accessToken, _ = raw["accessToken"].(string)
	}
	if accessToken == "" {
		return nil, fmt.Errorf("refresh response missing access_token")
	}

	result := &RefreshResult{
		AccessToken: accessToken,
	}

	if rt, _ := raw["refresh_token"].(string); rt != "" {
		result.RefreshToken = rt
	} else if rt, _ := raw["refreshToken"].(string); rt != "" {
		result.RefreshToken = rt
	} else {
		result.RefreshToken = conn.Data.RefreshToken
	}

	if v, ok := raw["expires_in"].(float64); ok {
		result.ExpiresIn = int(v)
	} else if v, ok := raw["expiresIn"].(float64); ok {
		result.ExpiresIn = int(v)
	}

	if idt, _ := raw["id_token"].(string); idt != "" {
		result.IDToken = idt
	}

	// Provider-specific extra data extraction.
	if profile.parse != nil {
		result.Extra = profile.parse(raw)
	}

	return result, nil
}

// --- Special refresh implementations ---

// refreshCodebuddy handles CodeBuddy CN/intl token refresh via X-Refresh-Token
// header (not standard OAuth2 body). Response: { code: 0, data: { accessToken, refreshToken, expiresIn } }.
func refreshCodebuddy(providerID string, conn *model.ProviderConnection, client *http.Client) (*RefreshResult, error) {
	var refreshURL, domain string
	switch providerID {
	case "codebuddy-cn":
		refreshURL = "https://copilot.tencent.com/v2/plugin/auth/token/refresh"
		domain = "copilot.tencent.com"
	default: // codebuddy (intl) — refresh must carry the same IDE identity it enrolled with
		refreshURL = "https://www.codebuddy.ai/v2/plugin/auth/token/refresh"
		domain = "www.codebuddy.ai"
	}

	req, err := http.NewRequest("POST", refreshURL, strings.NewReader("{}"))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", CodebuddyUserAgent(providerID))
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	req.Header.Set("X-Domain", domain)
	req.Header.Set("X-Refresh-Token", conn.Data.RefreshToken)
	req.Header.Set("X-Auth-Refresh-Source", "plugin")
	req.Header.Set("X-Product", "SaaS")

	resp, err := client.Do(req)
	if err != nil {
		if providerID == "codebuddy" && (strings.Contains(err.Error(), "EOF") || strings.Contains(err.Error(), "connection reset") || strings.Contains(err.Error(), "refused")) {
			return nil, transientRefreshError("codebuddy refresh request failed (%v): codebuddy.ai blocks US/Western proxy nodes via GeoDNS; please use direct connection, Asia-Pacific proxy (HK/SG), or switch to CodeBuddy (CN)", err)
		}
		return nil, transientRefreshError("codebuddy refresh request failed: %v", err)
	}
	defer resp.Body.Close()

	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return nil, ClassifyRefreshError(string(respBody), resp.StatusCode)
	}

	var data struct {
		Msg  string `json:"msg"`
		Data struct {
			AccessToken  string `json:"accessToken"`
			RefreshToken string `json:"refreshToken"`
			ExpiresIn    int    `json:"expiresIn"`
		} `json:"data"`
		Code int `json:"code"`
	}
	if err := json.Unmarshal(respBody, &data); err != nil {
		return nil, transientRefreshError("codebuddy decode failed: %v", err)
	}
	if data.Code != 0 || data.Data.AccessToken == "" {
		return nil, ClassifyRefreshError(string(respBody), resp.StatusCode)
	}

	rt := data.Data.RefreshToken
	if rt == "" {
		rt = conn.Data.RefreshToken
	}
	return &RefreshResult{
		AccessToken:  data.Data.AccessToken,
		RefreshToken: rt,
		ExpiresIn:    data.Data.ExpiresIn,
	}, nil
}

// --- Copilot Multi-Step Token Exchange ---

// CopilotTokenURL is the endpoint that exchanges a GitHub OAuth token for a short-lived
// Copilot API token.
const CopilotTokenURL = "https://api.github.com/copilot_internal/v2/token"

// ExchangeCopilotToken exchanges a GitHub OAuth access token for a short-lived
// Copilot API token. This is the multi-step exchange: GitHub device code →
// GitHub OAuth token → Copilot token.
func ExchangeCopilotToken(githubAccessToken string, client *http.Client) (*RefreshResult, error) {
	if githubAccessToken == "" {
		return nil, fmt.Errorf("github access token is required")
	}
	if client == nil {
		client = SafeHTTPClient(30*time.Second, false)
	}

	req, err := http.NewRequest("GET", CopilotTokenURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "token "+githubAccessToken)
	req.Header.Set("User-Agent", CopilotUserAgent())
	req.Header.Set("Editor-Version", CopilotEditorVersion())
	req.Header.Set("Editor-Plugin-Version", CopilotEditorPluginVersion())
	req.Header.Set("Accept", "application/json")
	req.Header.Set("x-github-api-version", CopilotAPIVersion())

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("copilot token exchange failed: %w", err)
	}
	defer resp.Body.Close()

	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return nil, ClassifyRefreshError(string(respBody), resp.StatusCode)
	}

	var data struct {
		Token     string `json:"token"`
		ExpiresAt int64  `json:"expires_at"`
	}
	if err := json.Unmarshal(respBody, &data); err != nil {
		return nil, fmt.Errorf("copilot token decode failed: %w", err)
	}
	if data.Token == "" {
		return nil, fmt.Errorf("copilot token exchange returned no token")
	}

	expiresIn := max(int(time.Until(time.Unix(data.ExpiresAt, 0)).Seconds()), 1)

	return &RefreshResult{
		AccessToken: data.Token,
		ExpiresIn:   expiresIn,
	}, nil
}

// ApplyRefreshResult updates connection data with refreshed credentials.
func ApplyRefreshResult(conn *model.ProviderConnection, result *RefreshResult) {
	conn.Data.AccessToken = result.AccessToken
	conn.Data.RefreshToken = result.RefreshToken
	if result.ExpiresIn > 0 {
		now := time.Now()
		ttl := time.Duration(result.ExpiresIn) * time.Second
		expiresAt := now.Add(ttl)
		conn.Data.ExpiresAt = expiresAt.UTC().Format(time.RFC3339)
		lead := GetRefreshLead(conn.Provider)
		if ttl < lead {
			// Upstream returned a token whose full TTL is inside our proactive lead window;
			// wait half its remaining lifetime (min 30s, clamped before expiry) before
			// proactively refreshing again.
			backoff := max(ttl/2, 30*time.Second)
			if ttl > 30*time.Second && backoff > ttl-15*time.Second {
				backoff = ttl - 15*time.Second
			}
			if conn.Data.ProviderSpecificData == nil {
				conn.Data.ProviderSpecificData = make(map[string]any)
			}
			conn.Data.ProviderSpecificData["nextRefreshAfter"] = now.Add(backoff).UTC().Format(time.RFC3339)
		} else if conn.Data.ProviderSpecificData != nil {
			delete(conn.Data.ProviderSpecificData, "nextRefreshAfter")
		}
	}
	// Merge extra data into ProviderSpecificData.
	if result.Extra != nil {
		if conn.Data.ProviderSpecificData == nil {
			conn.Data.ProviderSpecificData = make(map[string]any)
		}
		maps.Copy(conn.Data.ProviderSpecificData, result.Extra)
	}
	slog.Info("Token refreshed",
		slog.String("provider", conn.Provider),
		slog.String("connection", conn.ID),
	)
}

// --- Token Refresh Dedup Lock ---

type refreshEntry struct {
	expiresAt time.Time
	err       error
	doneChan  chan struct{}
	result    *RefreshResult
	mu        sync.Mutex
	done      bool
}

var (
	refreshMapLock  sync.Mutex
	refreshDedupMap = make(map[string]*refreshEntry)
)

const refreshResultTTL = 10 * time.Second

// DedupRefresh ensures only one refresh runs per provider+token combination.
// Concurrent callers with the same key will wait for the in-flight refresh to complete.
func DedupRefresh(providerID string, oldToken string, fn func() (*RefreshResult, error)) (*RefreshResult, error) {
	if oldToken == "" {
		return fn()
	}
	key := providerID + ":" + oldToken

	refreshMapLock.Lock()
	entry, exists := refreshDedupMap[key]
	if exists {
		entry.mu.Lock()
		if entry.done && time.Now().Before(entry.expiresAt) {
			res, err := entry.result, entry.err
			entry.mu.Unlock()
			refreshMapLock.Unlock()
			return res, err
		}
		if !entry.done {
			// Another goroutine is refreshing this token; wait for it
			waitCh := entry.doneChan
			entry.mu.Unlock()
			refreshMapLock.Unlock()
			<-waitCh
			entry.mu.Lock()
			res, err := entry.result, entry.err
			entry.mu.Unlock()
			return res, err
		}
		// Expired entry, replace it
		entry.mu.Unlock()
	}

	// Start a new refresh
	newEntry := &refreshEntry{
		doneChan: make(chan struct{}),
	}
	refreshDedupMap[key] = newEntry
	refreshMapLock.Unlock()
	defer func() {
		panicked := false
		newEntry.mu.Lock()
		if !newEntry.done {
			newEntry.done = true
			close(newEntry.doneChan)
			panicked = true
		}
		newEntry.mu.Unlock()

		if panicked {
			refreshMapLock.Lock()
			if refreshDedupMap[key] == newEntry {
				delete(refreshDedupMap, key)
			}
			refreshMapLock.Unlock()
		}
	}()

	result, err := fn()

	newEntry.mu.Lock()
	newEntry.result = result
	newEntry.err = err
	newEntry.expiresAt = time.Now().Add(refreshResultTTL)
	newEntry.done = true
	close(newEntry.doneChan)
	newEntry.mu.Unlock()

	if err != nil {
		refreshMapLock.Lock()
		if refreshDedupMap[key] == newEntry {
			delete(refreshDedupMap, key)
		}
		refreshMapLock.Unlock()
	} else {
		// Clean up expired dedup entries after TTL to prevent unbounded memory growth
		time.AfterFunc(refreshResultTTL, func() {
			refreshMapLock.Lock()
			if refreshDedupMap[key] == newEntry {
				delete(refreshDedupMap, key)
			}
			refreshMapLock.Unlock()
		})
	}
	return result, err
}
