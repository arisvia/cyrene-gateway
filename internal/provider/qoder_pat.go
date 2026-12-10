package provider

// Qoder PAT support. PATs (pt-) cannot sign COSY directly: exchange via openapi.qoder.sh
// for a short-lived job token (jt-) + userId. jt- traffic MUST hit api2.qoder.sh — api3
// rejects it with 403 "Login expired"; device tokens (dt-) stay on api3.

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/arisvia/cyrene-gateway/internal/model"
)

// PAT/job-token endpoints; vars so tests can point at a mock server.
var (
	QoderJobTokenExchangeURL   = "https://openapi.qoder.sh/api/v1/jobToken/exchange"
	QoderCnJobTokenExchangeURL = "https://openapi.qoder.com.cn/api/v1/jobToken/exchange"
	QoderPATUserInfoURL        = QoderUserinfoURL
	QoderCnPATUserInfoURL      = QoderCnUserinfoURL
)

const (
	QoderChatBaseAlt = "https://api2.qoder.sh" // jt- traffic (api3 rejects with 403)
	QoderChatSigPath = "/api/v2/service/pro/sse/agent_chat_generation"

	qoderPATRefreshBuffer = 5 * time.Minute
	qoderPATDefaultTTL    = 24 * time.Hour
)

// QoderPATPrefix identifies Personal Access Tokens.
const QoderPATPrefix = "pt-"

// QoderModelListURL: qoder-cn serves both token kinds from gateway.qoder.com.cn; Intl
// jt- must use api2 (api3 rejects with 403 "Login expired").
func QoderModelListURL(providerID, authToken string) string {
	if strings.Contains(providerID, "cn") {
		return "https://gateway.qoder.com.cn/algo/api/v2/model/list"
	}
	if strings.HasPrefix(authToken, "jt-") {
		return QoderChatBaseAlt + "/algo/api/v2/model/list"
	}
	return "https://api3.qoder.sh/algo/api/v2/model/list"
}

// QoderChatURLForToken resolves the chat endpoint for a token and provider.
func QoderChatURLForToken(providerID, authToken string) string {
	if strings.Contains(providerID, "cn") {
		return "https://gateway.qoder.com.cn/algo" + QoderChatSigPath + "?FetchKeys=llm_model_result&AgentId=agent_common&Encode=1"
	}
	base := "https://api3.qoder.sh"
	if strings.HasPrefix(authToken, "jt-") {
		base = QoderChatBaseAlt
	}
	return base + "/algo" + QoderChatSigPath + "?FetchKeys=llm_model_result&AgentId=agent_common&Encode=1"
}

// QoderChatURLForConnection resolves the chat endpoint respecting any custom BaseURL on the connection.
func QoderChatURLForConnection(conn *model.ProviderConnection, authToken string) string {
	if conn != nil && conn.Data.BaseURL != "" {
		base := strings.TrimRight(conn.Data.BaseURL, "/")
		if strings.Contains(base, "/algo") {
			return base
		}
		return base + "/algo" + QoderChatSigPath + "?FetchKeys=llm_model_result&AgentId=agent_common&Encode=1"
	}
	providerID := ""
	if conn != nil {
		providerID = conn.Provider
	}
	return QoderChatURLForToken(providerID, authToken)
}

// IsQoderPAT reports whether a token is a Qoder Personal Access Token.
func IsQoderPAT(token string) bool {
	return strings.HasPrefix(token, QoderPATPrefix)
}

// QoderResolvedCredential is the COSY-signable form of a qoder connection.
type QoderResolvedCredential struct {
	ExpiresAt   time.Time
	AccessToken string
	UserID      string
}

type qoderPATCacheEntry struct {
	cred     *QoderResolvedCredential
	expires  time.Time
	sharedMu *sync.Mutex
}

var (
	qoderPATMu    sync.Mutex
	qoderPATCache = make(map[string]*qoderPATCacheEntry)
)

// ResolveQoderCredential makes a token COSY-signable: PATs exchange to jt- + userId,
// cached until near-expiry; anything else passes through with userId from psd.
func ResolveQoderCredential(token, userID string, client *http.Client) (*QoderResolvedCredential, error) {
	return ResolveQoderCredentialFor("qoder", token, userID, client)
}

// ResolveQoderCredentialFor converts a regional qoder token into COSY-signable form.
func ResolveQoderCredentialFor(providerID, token, userID string, client *http.Client) (*QoderResolvedCredential, error) {
	if !IsQoderPAT(token) {
		return &QoderResolvedCredential{AccessToken: token, UserID: userID}, nil
	}
	if token == "" {
		return nil, fmt.Errorf("qoder: empty credential")
	}

	if client == nil {
		client = SafeHTTPClient(30*time.Second, false)
	}

	cacheKey := providerID + ":" + token

	// Fast path: cached and not near expiry.
	qoderPATMu.Lock()
	if entry, ok := qoderPATCache[cacheKey]; ok && time.Until(entry.expires) > qoderPATRefreshBuffer {
		copy := *entry.cred
		qoderPATMu.Unlock()
		return &copy, nil
	}
	// Serialize concurrent exchanges for the same PAT.
	entry, ok := qoderPATCache[cacheKey]
	if !ok || entry.sharedMu == nil {
		entry = &qoderPATCacheEntry{sharedMu: &sync.Mutex{}}
		qoderPATCache[cacheKey] = entry
	}
	mu := entry.sharedMu
	qoderPATMu.Unlock()

	mu.Lock()
	defer mu.Unlock()

	// Double-check after acquiring the per-PAT lock.
	qoderPATMu.Lock()
	if cached, ok := qoderPATCache[cacheKey]; ok && cached.cred != nil && time.Until(cached.expires) > qoderPATRefreshBuffer {
		copy := *cached.cred
		qoderPATMu.Unlock()
		return &copy, nil
	}
	qoderPATMu.Unlock()

	jobToken, expiresAt, err := qoderExchangeJobToken(providerID, token, client)
	if err != nil {
		return nil, err
	}
	resolvedUserID := qoderFetchUserID(providerID, jobToken, client)

	cred := &QoderResolvedCredential{
		AccessToken: jobToken,
		UserID:      resolvedUserID,
		ExpiresAt:   expiresAt,
	}

	qoderPATMu.Lock()
	qoderPATCache[cacheKey] = &qoderPATCacheEntry{cred: cred, expires: expiresAt, sharedMu: mu}
	qoderPATMu.Unlock()

	copy := *cred
	return &copy, nil
}

// qoderExchangeJobToken is a plain JSON POST — NOT COSY-signed.
func qoderExchangeJobToken(providerID, pat string, client *http.Client) (jobToken string, expiresAt time.Time, err error) {
	exchangeURL := QoderJobTokenExchangeURL
	if strings.Contains(providerID, "cn") {
		exchangeURL = QoderCnJobTokenExchangeURL
	}
	body, _ := json.Marshal(map[string]string{"personal_token": pat})
	req, err := http.NewRequest("POST", exchangeURL, strings.NewReader(string(body)))
	if err != nil {
		return "", time.Time{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", QoderCLIUserAgent())
	req.Header.Set(QoderCosyVersionHeader, QoderIDEVersion)
	req.Header.Set("Cosy-ClientType", QoderClientType)

	resp, err := client.Do(req)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("qoder PAT exchange failed: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		msg := strings.TrimSpace(string(raw))
		if len(msg) > 200 {
			msg = msg[:200]
		}
		return "", time.Time{}, fmt.Errorf("qoder PAT exchange failed: %d %s", resp.StatusCode, msg)
	}

	var data struct {
		ExpiresIn    any    `json:"expires_in"`
		Token        string `json:"token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresAt    string `json:"expires_at"`
	}
	if err := json.Unmarshal(raw, &data); err != nil {
		return "", time.Time{}, fmt.Errorf("qoder PAT exchange returned invalid JSON")
	}
	if data.Token == "" {
		return "", time.Time{}, fmt.Errorf("qoder PAT exchange returned no job token")
	}

	expiresAt = time.Now().Add(qoderPATDefaultTTL)
	if data.ExpiresAt != "" {
		if t, perr := time.Parse(time.RFC3339, data.ExpiresAt); perr == nil {
			expiresAt = t
		}
	} else if n, ok := data.ExpiresIn.(float64); ok && n > 0 {
		// This endpoint returns expires_in in milliseconds.
		expiresAt = time.Now().Add(time.Duration(n) * time.Millisecond)
	}
	return data.Token, expiresAt, nil
}

// qoderFetchUserID resolves the userId COSY signing needs; "" on failure so callers fall
// back to the stored one.
func qoderFetchUserID(providerID, jobToken string, client *http.Client) string {
	userInfoURL := QoderPATUserInfoURL
	if strings.Contains(providerID, "cn") {
		userInfoURL = QoderCnPATUserInfoURL
	}
	req, err := http.NewRequest("GET", userInfoURL, nil)
	if err != nil {
		return ""
	}
	req.Header.Set("Authorization", "Bearer "+jobToken)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", QoderCLIUserAgent())

	resp, err := client.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	var info struct {
		ID      string `json:"id"`
		UserID  string `json:"userId"`
		UserID2 string `json:"user_id"`
	}
	if json.NewDecoder(resp.Body).Decode(&info) != nil {
		return ""
	}
	if info.ID != "" {
		return info.ID
	}
	if info.UserID != "" {
		return info.UserID
	}
	return info.UserID2
}

// InvalidateQoderPATCache clears a PAT's cached job token (test hook / credential
// rotation).
func InvalidateQoderPATCache(pat string) {
	qoderPATMu.Lock()
	delete(qoderPATCache, pat)
	delete(qoderPATCache, "qoder:"+pat)
	delete(qoderPATCache, "qoder-cn:"+pat)
	qoderPATMu.Unlock()
}
