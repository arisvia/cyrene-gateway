package provider

import (
	"encoding/json"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/arisvia/cyrene-gateway/internal/model"
)

// Model locks live in providerSpecificData under modelLock_<model>; account-wide sentinel
// is modelLock___all.
const (
	modelLockPrefix = "modelLock_"
	allModelsSuffix = "__all"
)

// Backoff configuration for rate limits.
const (
	BackoffBase     = 2 * time.Second
	BackoffMax      = 5 * time.Minute
	BackoffMaxLevel = 15

	TransientCooldown = 30 * time.Second

	CooldownLong  = 2 * time.Minute
	CooldownShort = 5 * time.Second

	// CooldownQuota parks an exhausted account: retrying seconds later cannot succeed, so
	// others carry the load.
	CooldownQuota = 15 * time.Minute

	// CooldownTOS parks a TOS-suspended account (Antigravity TOS_VIOLATION) 24h: retry
	// cannot succeed until appeal/re-auth.
	CooldownTOS = 24 * time.Hour
)

// ErrorRule classifies upstream errors. Code exactly matches a structured identifier;
// Text is a prose substring fallback. Code rules run first so a vendor rephrasing a
// message degrades the wording match, not the classification.
type ErrorRule struct {
	Code       string        // exact match on a structured error identifier
	Text       string        // substring match (case-insensitive) on error message
	Status     int           // HTTP status code match
	CooldownMs time.Duration // fixed cooldown
	Backoff    bool          // use exponential backoff
}

// ErrorRules are checked top-to-bottom: structured codes first, then text rules, then
// status rules.
var ErrorRules = []ErrorRule{
	// Non-fallback deterministic errors
	{Status: 400, CooldownMs: 0},
	{Status: 404, CooldownMs: 0},
	{Status: 422, CooldownMs: 0},

	// Quota-class identifiers stay ahead of throttle wording: out of credits means
	// minutes out of rotation, not a seconds-long retry; the prose rules below cover
	// bodies that carry no JSON at all.
	{Code: "resource_exhausted", CooldownMs: CooldownQuota},
	{Code: "ratelimitexceeded", CooldownMs: CooldownQuota},
	{Code: "rate_limit_exceeded", CooldownMs: CooldownQuota},
	{Code: "insufficient_quota", CooldownMs: CooldownQuota},
	{Code: "quota_exceeded", CooldownMs: CooldownQuota},
	{Code: "usage_limit_reached", CooldownMs: CooldownQuota},
	{Code: "billing_hard_limit_reached", CooldownMs: CooldownQuota},
	{Code: "exceeded_current_quota_error", CooldownMs: CooldownQuota},
	// Anthropic overloaded_error is a real throttle (saturated region), so backoff rather
	// than park.
	{Code: "overloaded_error", Backoff: true},
	{Code: "rate_limit_error", Backoff: true},

	// Text-based rules
	// TOS_VIOLATION suspension parks long instead of the generic 403 two-minute cooldown.
	{Text: "tos_violation", CooldownMs: CooldownTOS},
	{Text: "no credentials", CooldownMs: CooldownLong},
	{Text: "request not allowed", CooldownMs: CooldownShort},
	{Text: "improperly formed request", CooldownMs: 0}, // Non-fallback
	{Text: "freetiererror", CooldownMs: 0},             // Non-fallback: unauthenticated free tier blocked upstream
	{Text: "only be used from within opencode", CooldownMs: 0},

	// Vendor prose for bodies with no structured identifier (Antigravity gRPC wording,
	// CodeBuddy credits, Qoder/MiniMax plan limits).
	{Text: "resource_exhausted", CooldownMs: CooldownQuota},
	{Text: "resource exhausted", CooldownMs: CooldownQuota},
	{Text: "has been exhausted", CooldownMs: CooldownQuota},
	// Enum spelling parks; the spaced prose "rate limit exceeded" below usually means a
	// momentary throttle, so it backs off.
	{Text: "ratelimitexceeded", CooldownMs: CooldownQuota},
	{Text: "rate_limit_exceeded", CooldownMs: CooldownQuota},
	{Text: "quota exceeded", CooldownMs: CooldownQuota},
	{Text: "insufficient quota", CooldownMs: CooldownQuota},
	{Text: "usage limit", CooldownMs: CooldownQuota},
	{Text: "insufficient credit", CooldownMs: CooldownQuota},
	{Text: "insufficient balance", CooldownMs: CooldownQuota},
	{Text: "credit balance", CooldownMs: CooldownQuota},
	{Text: "out of credits", CooldownMs: CooldownQuota},
	{Text: "exceeded quota", CooldownMs: CooldownQuota},
	{Text: "daily limit", CooldownMs: CooldownQuota},
	{Text: "weekly limit", CooldownMs: CooldownQuota},
	{Text: "5-hour limit", CooldownMs: CooldownQuota},
	{Text: "plan limit", CooldownMs: CooldownQuota},
	{Text: `"pricingurl":"http`, CooldownMs: CooldownQuota},
	{Text: "arrears", CooldownMs: CooldownQuota},
	{Text: "额度不足", CooldownMs: CooldownQuota},
	{Text: "额度已用完", CooldownMs: CooldownQuota},
	{Text: "配额不足", CooldownMs: CooldownQuota},
	{Text: "配额已用完", CooldownMs: CooldownQuota},
	{Text: "余额不足", CooldownMs: CooldownQuota},

	{Text: "rate limit", Backoff: true},
	{Text: "too many requests", Backoff: true},
	{Text: "capacity", Backoff: true},
	{Text: "overloaded", Backoff: true},

	// Status-based rules
	{Status: 401, CooldownMs: CooldownLong},
	{Status: 402, CooldownMs: CooldownLong},
	{Status: 403, CooldownMs: CooldownLong},
	{Status: 429, Backoff: true},
}

// FallbackResult is the outcome of error classification.
type FallbackResult struct {
	ShouldFallback    bool
	IsModelSaturation bool
	Cooldown          time.Duration
	NewBackoffLevel   int
}

// GetQuotaCooldown: exponential backoff 2s, 4s, 8s... capped at 5min.
func GetQuotaCooldown(backoffLevel int) time.Duration {
	level := max(backoffLevel-1, 0)
	cooldown := BackoffBase
	for range level {
		cooldown *= 2
		if cooldown >= BackoffMax {
			return BackoffMax
		}
	}
	return cooldown
}

type upstreamErrorEnvelope struct {
	Type    string          `json:"type"`
	Status  json.RawMessage `json:"status"`
	Code    json.RawMessage `json:"code"`
	Message string          `json:"message"`
	Msg     string          `json:"msg"`
	Error   json.RawMessage `json:"error"`
}

func collectEnvelopeSignals(env upstreamErrorEnvelope, signals map[string]bool) {
	add := func(s string) {
		s = strings.Trim(strings.TrimSpace(s), `"`)
		if s != "" && !strings.EqualFold(s, "null") {
			signals[strings.ToLower(s)] = true
		}
	}
	add(env.Type)
	add(string(env.Status))
	add(string(env.Code))
	if trimmedErr := strings.TrimSpace(string(env.Error)); strings.HasPrefix(trimmedErr, "{") {
		var nestedErr upstreamErrorEnvelope
		if json.Unmarshal([]byte(trimmedErr), &nestedErr) == nil {
			collectEnvelopeSignals(nestedErr, signals)
		}
	}
	// Some upstreams (e.g. Qoder) embed JSON objects/arrays inside stringified message fields.
	for _, msg := range []string{env.Message, env.Msg} {
		trimmed := strings.TrimSpace(msg)
		if strings.HasPrefix(trimmed, "{") {
			var nested upstreamErrorEnvelope
			if json.Unmarshal([]byte(trimmed), &nested) == nil {
				collectEnvelopeSignals(nested, signals)
			}
		} else if strings.HasPrefix(trimmed, "[") {
			var nestedArr []upstreamErrorEnvelope
			if json.Unmarshal([]byte(trimmed), &nestedArr) == nil {
				for _, item := range nestedArr {
					collectEnvelopeSignals(item, signals)
				}
			}
		}
	}
}

// upstreamErrorSignals collects lowercased machine-readable identifiers (gRPC enums,
// Google camelCase statuses, OpenAI/Anthropic codes/types, numeric vendor codes like
// CodeBuddy 14003); non-JSON bodies fall back to prose rules.
func upstreamErrorSignals(errorText string) map[string]bool {
	trimmed := strings.TrimSpace(errorText)
	if !strings.Contains(trimmed, "{") {
		return nil
	}
	signals := map[string]bool{}
	if strings.HasPrefix(trimmed, "[") {
		var envelopes []upstreamErrorEnvelope
		if json.Unmarshal([]byte(trimmed), &envelopes) != nil {
			return nil
		}
		for _, env := range envelopes {
			collectEnvelopeSignals(env, signals)
		}
		return signals
	}
	var envelope upstreamErrorEnvelope
	if json.Unmarshal([]byte(trimmed), &envelope) != nil {
		return nil
	}
	collectEnvelopeSignals(envelope, signals)
	return signals
}

// CheckFallbackError classifies an upstream error and determines cooldown.
func CheckFallbackError(status int, errorText string, backoffLevel int) FallbackResult {
	lowerErr := strings.ToLower(errorText)
	signals := upstreamErrorSignals(errorText)

	// Model saturation (CodeBuddy 14003 "model busy") is an overloaded upstream pool, not
	// exhausted credits: brief step-aside. 14003 matches exactly — as prose the digits
	// false-positive on token counts and request ids.
	if signals["14003"] || strings.Contains(lowerErr, "model busy") {
		return FallbackResult{
			ShouldFallback:    true,
			IsModelSaturation: true,
			Cooldown:          15 * time.Second,
			NewBackoffLevel:   1,
		}
	}
	// CodeBuddy 11128 arrives as HTTP 400. A missing leading system message is a
	// deterministic request-shape bug (0 cooldown); WAF/channel rejections ("request
	// illegal") need exponential backoff + failover so repeated hits don't lock out
	// the account permanently.
	if signals["11128"] {
		if strings.Contains(lowerErr, "first message is not system prompt") {
			return FallbackResult{ShouldFallback: false, Cooldown: 0}
		}
		newLevel := min(backoffLevel+1, BackoffMaxLevel)
		return FallbackResult{
			ShouldFallback:  true,
			Cooldown:        GetQuotaCooldown(newLevel),
			NewBackoffLevel: newLevel,
		}
	}

	// One rule shape, three sources of evidence: structured code, prose, HTTP status.
	apply := func(rule ErrorRule) (FallbackResult, bool) {
		switch {
		case rule.CooldownMs == 0 && !rule.Backoff:
			return FallbackResult{ShouldFallback: false}, true
		case rule.Backoff:
			newLevel := min(backoffLevel+1, BackoffMaxLevel)
			return FallbackResult{
				ShouldFallback:  true,
				Cooldown:        GetQuotaCooldown(newLevel),
				NewBackoffLevel: newLevel,
			}, true
		default:
			return FallbackResult{ShouldFallback: true, Cooldown: rule.CooldownMs}, true
		}
	}

	// 1. Structured codes decide first.
	for _, rule := range ErrorRules {
		if rule.Code != "" && signals[rule.Code] {
			if res, ok := apply(rule); ok {
				return res
			}
		}
	}

	// 2. Text rules beat status; quota exhaustion is listed before generic rate-limit
	//    wording so an out-of-credits account leaves rotation for the longer window
	//    instead of backing off seconds.
	for _, rule := range ErrorRules {
		if rule.Text != "" && lowerErr != "" && strings.Contains(lowerErr, rule.Text) {
			if res, ok := apply(rule); ok {
				return res
			}
		}
	}

	// 3. Account-scoped status rules (401, 402, 403, 404, 429)
	for _, rule := range ErrorRules {
		if rule.Status != 0 && rule.Status == status {
			if res, ok := apply(rule); ok {
				return res
			}
		}
	}

	// 4. Unmatched request-scoped 4xx (context overflow, 413, bad body): cooling the
	//    account would lock healthy connections.
	if status >= 400 && status < 500 && status != 401 && status != 402 && status != 403 && status != 429 {
		return FallbackResult{ShouldFallback: false, Cooldown: 0}
	}

	// 5. Default: transient cooldown for unmatched server/network errors
	return FallbackResult{ShouldFallback: true, Cooldown: TransientCooldown}
}

// IsAccountUnavailable checks if a connection is currently in cooldown.
func IsAccountUnavailable(rateLimitedUntil string) bool {
	if rateLimitedUntil == "" {
		return false
	}
	until, err := time.Parse(time.RFC3339, rateLimitedUntil)
	if err != nil {
		return false
	}
	return until.After(time.Now())
}

// IsTOSSuspended reports whether a connection's recorded failure is a Terms-of-Service
// suspension, which must never be auto-cleared by a quota refresh.
func IsTOSSuspended(conn *model.ProviderConnection) bool {
	if conn == nil {
		return false
	}
	return strings.Contains(strings.ToLower(conn.Data.LastError), "tos_violation")
}

// IsQuotaOrRateLimitCooldown reports whether a connection is currently parked due to
// rate-limiting, model saturation, or quota exhaustion (and NOT TOS/auth errors).
func IsQuotaOrRateLimitCooldown(conn *model.ProviderConnection) bool {
	if conn == nil || !IsAccountUnavailable(conn.Data.RateLimitedUntil) || IsTOSSuspended(conn) {
		return false
	}
	// CodeBuddy 11128 WAF/channel rejections use exponential backoff, not quota exhaustion;
	// a healthy quota read must never wipe an active WAF backoff.
	if signals := upstreamErrorSignals(conn.Data.LastError); signals["11128"] {
		return false
	}
	lowerErr := strings.ToLower(conn.Data.LastError)
	// Status 0 evaluates only structured codes and text rules so auth/4xx prose isn't misclassified.
	res := CheckFallbackError(0, conn.Data.LastError, 0)
	if res.Cooldown == CooldownQuota || res.NewBackoffLevel > 0 || res.IsModelSaturation {
		return true
	}
	if res.Cooldown == CooldownLong || res.Cooldown == CooldownTOS {
		return false
	}
	if strings.Contains(lowerErr, "http 401") ||
		strings.Contains(lowerErr, "http 402") ||
		strings.Contains(lowerErr, "http 403") ||
		strings.Contains(lowerErr, "unauthorized") ||
		strings.Contains(lowerErr, "invalid api key") {
		return false
	}
	return conn.Data.BackoffLevel > 0
}

// IsModelLockActive checks if a model-specific or account-wide lock is still active.
func IsModelLockActive(conn *model.ProviderConnection, modelName string) bool {
	data := conn.Data.ProviderSpecificData
	return lockBlocks(data, modelLockPrefix+modelName) || lockBlocks(data, modelLockPrefix+allModelsSuffix)
}

func lockBlocks(data map[string]any, key string) bool {
	expiryStr, ok := data[key].(string)
	if !ok || expiryStr == "" {
		return false
	}
	t, err := time.Parse(time.RFC3339, expiryStr)
	return err == nil && t.After(time.Now())
}

// QuotaChecker returns a connection's usage within its quota period; nil skips quota
// checks.
type QuotaChecker func(connectionID string, period string) int

// SelectCredential picks the best connection respecting priority, cooldowns, model locks,
// quota, and the exclude set.
func SelectCredential(conns []model.ProviderConnection, modelName string, excludeIDs map[string]bool) *model.ProviderConnection {
	return SelectCredentialWithQuota(conns, modelName, excludeIDs, nil)
}

// SelectCredentialWithQuota adds quota awareness; dual-auth providers prefer OAuth over
// API keys. Only the first priority tier with eligible connections serves, rotating
// round-robin inside it so equal-priority accounts share load.
func SelectCredentialWithQuota(conns []model.ProviderConnection, modelName string, excludeIDs map[string]bool, quotaFn QuotaChecker) *model.ProviderConnection {
	now := time.Now()
	pool := eligiblePool(conns, modelName, excludeIDs, quotaFn, now)
	return acquireCandidate(pool, nil, modelName, now)
}

// acquireCandidate picks a connection from pool (preferring preferred if non-nil) and
// enforces Half-Open single-probe admission on recovering connections and open provider
// circuits so concurrent traffic cannot stampede a freshly recovered credential.
func acquireCandidate(pool []*model.ProviderConnection, preferred *model.ProviderConnection, modelName string, now time.Time) *model.ProviderConnection {
	if len(pool) == 0 {
		return nil
	}
	if !TryAcquireProviderCircuitProbe(pool[0].Provider, now) {
		return nil
	}
	first := preferred
	if first == nil {
		first = pickFromPool(pool)
	}
	if first != nil && TryAcquireHalfOpenProbe(first, modelName, now) {
		return first
	}
	for _, c := range pool {
		if c == first {
			continue
		}
		if TryAcquireHalfOpenProbe(c, modelName, now) {
			return c
		}
	}
	return nil
}

// eligiblePool returns the first priority tier (OAuth prefix within it) still holding
// eligible connections, or nil.
func eligiblePool(conns []model.ProviderConnection, modelName string, excludeIDs map[string]bool, quotaFn QuotaChecker, now time.Time) []*model.ProviderConnection {
	if len(conns) > 0 && IsProviderCircuitOpen(conns[0].Provider, now) {
		return nil
	}
	eligible := make([]*model.ProviderConnection, 0, len(conns))
	for i := range conns {
		c := &conns[i]
		if connEligible(c, modelName, excludeIDs, quotaFn, now) {
			eligible = append(eligible, c)
		}
	}

	if len(eligible) == 0 {
		return nil
	}

	// OAuth ahead of API keys, then ascending priority; stable sort keeps caller order
	// breaking exact ties.
	sort.SliceStable(eligible, func(i, j int) bool {
		iOAuth, jOAuth := isOAuthConnection(eligible[i]), isOAuthConnection(eligible[j])
		if iOAuth != jOAuth {
			return iOAuth
		}
		return eligible[i].Priority < eligible[j].Priority
	})

	tier := eligible[0].Priority
	tierEnd := 1
	for tierEnd < len(eligible) && eligible[tierEnd].Priority == tier {
		tierEnd++
	}
	tierConns := eligible[:tierEnd]

	// Sort hoists OAuth into a tier prefix: rotate among OAuth accounts when the tier has
	// any, else among API-key ones.
	pool := tierConns
	oauthCount := 0
	for oauthCount < len(tierConns) && isOAuthConnection(tierConns[oauthCount]) {
		oauthCount++
	}
	if oauthCount > 0 {
		pool = tierConns[:oauthCount]
	}
	return pool
}

// pickFromPool rotates round-robin only among accounts sharing the most urgent quota
// deadline: expiring credits are lost if unused, so a 29-day refill must not absorb
// requests while a sibling refills in 4 days. Unknown deadlines form the back group. The
// round-robin key stays on stored priority — the data-derived deadline group must not
// move counters.
func pickFromPool(pool []*model.ProviderConnection) *model.ProviderConnection {
	if len(pool) == 0 {
		return nil
	}
	if len(pool) == 1 {
		return pool[0]
	}
	now := time.Now()
	ordered := orderByQuotaDeadline(pool, now)
	group := urgentGroup(ordered, now)
	key := ordered[0].Provider + "|" + strconv.Itoa(ordered[0].Priority)
	return group[credentialRoundRobin.next(key, len(group))]
}

// urgentGroup returns the leading run within quotaDeadlineGroupSlack of the soonest
// deadline: remote quota APIs never agree to the second, so exact matching would starve
// siblings. No known deadlines means the whole pool (legacy rotation).
func urgentGroup(ordered []*model.ProviderConnection, now time.Time) []*model.ProviderConnection {
	if len(ordered) == 0 {
		return nil
	}
	lead := effectiveDeadline(ordered[0], now)
	if lead.IsZero() {
		return ordered
	}
	// Outside the urgent window nothing is about to be wasted; narrowing rotation would
	// halve throughput and rate-limit one account for no benefit.
	if !QuotaDeadlineIsUrgent(lead, now) {
		return ordered
	}
	end := 1
	for end < len(ordered) {
		d := effectiveDeadline(ordered[end], now)
		if d.IsZero() || d.Sub(lead) > quotaDeadlineGroupSlack {
			break
		}
		end++
	}
	return ordered[:end]
}

// connEligible: not excluded, active, out of cooldown, model-unlocked, and under quota.
func connEligible(c *model.ProviderConnection, modelName string, excludeIDs map[string]bool, quotaFn QuotaChecker, now time.Time) bool {
	// Skip excluded connections (already tried and failed)
	if excludeIDs != nil && excludeIDs[c.ID] {
		return false
	}

	// Skip inactive
	if !c.IsActive {
		return false
	}

	// Skip rate-limited (cooldown not expired)
	if c.Data.RateLimitedUntil != "" {
		until, err := time.Parse(time.RFC3339, c.Data.RateLimitedUntil)
		if err == nil && until.After(now) {
			return false
		}
	}

	// Skip model-locked connections
	if modelName != "" && IsModelLockActive(c, modelName) {
		return false
	}

	// Skip connections currently running a Half-Open post-cooldown recovery probe
	if IsHalfOpenProbing(c, modelName, now) {
		return false
	}

	// Skip over-quota connections
	if c.Data.QuotaLimit > 0 && quotaFn != nil {
		period := c.Data.QuotaPeriod
		if period == "" {
			period = "daily"
		}
		if used := quotaFn(c.ID, period); used >= c.Data.QuotaLimit {
			return false
		}
	}

	return true
}

// SelectCredentialSticky adds session affinity so consecutive turns hit the same account
// and keep the upstream KV cache warm. A binding lives only while the account stays in
// the ACTIVE priority-tier pool; when a higher tier recovers the session migrates back —
// priority is never traded for cache warmth, and the sliding TTL cannot strand a session
// on a backup tier.
func SelectCredentialSticky(conns []model.ProviderConnection, modelName string, excludeIDs map[string]bool, quotaFn QuotaChecker, sessionKey string) *model.ProviderConnection {
	if sessionKey == "" {
		return SelectCredentialWithQuota(conns, modelName, excludeIDs, quotaFn)
	}

	now := time.Now()
	pool := eligiblePool(conns, modelName, excludeIDs, quotaFn, now)
	if len(pool) == 0 {
		return nil
	}

	var preferred *model.ProviderConnection
	key := pool[0].Provider + "|" + sessionKey
	if id, ok := credentialAffinity.get(key, now); ok {
		for _, c := range pool {
			if c.ID == id {
				preferred = c
				break
			}
		}
	}

	chosen := acquireCandidate(pool, preferred, modelName, now)
	if chosen == nil {
		return nil
	}
	credentialAffinity.bind(key, chosen.ID, now)
	return chosen
}

// Routing strategies: stick to one account (warm KV cache) vs rotate per request (even
// quota consumption).
const (
	RoutingStrategyAffinity = "affinity"
	RoutingStrategyBalanced = "balanced"
)

// IsValidAccountRoutingStrategy accepts empty (default) or a recognized scheduling mode.
func IsValidAccountRoutingStrategy(strategy string) bool {
	return strategy == "" || strategy == RoutingStrategyAffinity || strategy == RoutingStrategyBalanced
}

// SelectCredentialByStrategy picks session-sticky affinity vs balanced rotation per the
// gateway's routing setting.
func SelectCredentialByStrategy(conns []model.ProviderConnection, modelName string, excludeIDs map[string]bool, quotaFn QuotaChecker, sessionKey, strategy string) *model.ProviderConnection {
	if strategy == RoutingStrategyBalanced || sessionKey == "" {
		return SelectCredentialWithQuota(conns, modelName, excludeIDs, quotaFn)
	}
	return SelectCredentialSticky(conns, modelName, excludeIDs, quotaFn, sessionKey)
}

func isOAuthConnection(c *model.ProviderConnection) bool {
	return c.AuthType == "oauth" || c.AuthType == "access_token"
}

// ApplyErrorState updates a connection's data after an upstream error.
func ApplyErrorState(conn *model.ProviderConnection, status int, errorText string) {
	ApplyErrorStateWithContext(conn, "", status, nil, errorText)
}

// ApplyErrorStateWithContext updates a connection's cooldown or model-scoped lock using
// upstream status, response headers, and body. When the upstream explicitly scopes a rate
// limit to the requested model (e.g. CodeBuddy 6004), it locks only that model and
// returns the providerSpecificData patch to persist, leaving sibling models on the same
// account unaffected.
func ApplyErrorStateWithContext(conn *model.ProviderConnection, modelName string, status int, headers http.Header, errorText string) map[string]any {
	now := time.Now()
	result := CheckFallbackError(status, errorText, conn.Data.BackoffLevel)
	cooldown := result.Cooldown
	if result.ShouldFallback {
		if parsedWait, _ := ParseRetryReset(headers, errorText, time.Now()); parsedWait > cooldown {
			cooldown = parsedWait
		}
	}
	if status >= 500 {
		RecordProviderOutageFailure(conn.Provider, conn.ID, status, now)
	}

	if modelName != "" && cooldown > 0 && IsModelScopedRateLimit(status, errorText) {
		until := now.Add(cooldown).UTC()
		SetModelLock(conn, modelName, cooldown)
		RecordHalfOpenCooldown(conn.ID, modelName, until)
		conn.Data.LastError = errorText
		key := modelLockPrefix + modelName
		return map[string]any{key: conn.Data.ProviderSpecificData[key]}
	}

	if cooldown > 0 {
		until := now.Add(cooldown).UTC()
		conn.Data.RateLimitedUntil = until.Format(time.RFC3339)
		RecordHalfOpenCooldown(conn.ID, "", until)
	}
	if result.NewBackoffLevel > 0 {
		conn.Data.BackoffLevel = result.NewBackoffLevel
	} else if cooldown > 0 {
		conn.Data.BackoffLevel = 0
	}
	conn.Data.LastError = errorText
	conn.Data.TestStatus = "error"
	return nil
}

// ResetAccountState clears cooldown and backoff after a successful request.
func ResetAccountState(conn *model.ProviderConnection) {
	conn.Data.RateLimitedUntil = ""
	conn.Data.BackoffLevel = 0
	conn.Data.LastError = ""
	conn.Data.TestStatus = "active"
	ClearHalfOpen(conn.ID)
	RecordProviderSuccess(conn.Provider)
}

// SetModelLock sets a model-specific lock on a connection.
func SetModelLock(conn *model.ProviderConnection, modelName string, cooldown time.Duration) {
	if conn.Data.ProviderSpecificData == nil {
		conn.Data.ProviderSpecificData = make(map[string]any)
	}
	key := modelLockPrefix + modelName
	conn.Data.ProviderSpecificData[key] = time.Now().Add(cooldown).UTC().Format(time.RFC3339)
}

// ModelLockKeys lists every stored model lock key in deterministic order.
func ModelLockKeys(data map[string]any) []string {
	var keys []string
	for key := range data {
		if strings.HasPrefix(key, modelLockPrefix) {
			keys = append(keys, key)
		}
	}
	slices.Sort(keys)
	return keys
}

// ModelLockRemovalPatch maps each lock key to nil for targeted deletion; nil means the
// connection holds no locks.
func ModelLockRemovalPatch(data map[string]any) map[string]any {
	keys := ModelLockKeys(data)
	if len(keys) == 0 {
		return nil
	}
	patch := make(map[string]any, len(keys))
	for _, key := range keys {
		patch[key] = nil
	}
	return patch
}

// ClearModelLocks removes all model locks from a connection.
func ClearModelLocks(conn *model.ProviderConnection) {
	data := conn.Data.ProviderSpecificData
	for _, key := range ModelLockKeys(data) {
		delete(data, key)
	}
}

// FormatRetryAfter formats a rateLimitedUntil timestamp to human-readable string.
func FormatRetryAfter(rateLimitedUntil string) string {
	if rateLimitedUntil == "" {
		return ""
	}
	until, err := time.Parse(time.RFC3339, rateLimitedUntil)
	if err != nil {
		return ""
	}
	diff := time.Until(until)
	if diff <= 0 {
		return "reset after 0s"
	}

	totalSec := int(diff.Seconds()) + 1
	h := totalSec / 3600
	m := (totalSec % 3600) / 60
	s := totalSec % 60

	var parts []string
	if h > 0 {
		parts = append(parts, formatDurationPart(h, "h"))
	}
	if m > 0 {
		parts = append(parts, formatDurationPart(m, "m"))
	}
	if s > 0 || len(parts) == 0 {
		parts = append(parts, formatDurationPart(s, "s"))
	}
	return "reset after " + strings.Join(parts, " ")
}

func formatDurationPart(v int, unit string) string {
	return strconv.Itoa(v) + unit
}
