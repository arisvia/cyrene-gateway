package provider

import (
	"encoding/json"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/arisvia/cyrene-gateway/internal/model"
)

// Model locks are stored in providerSpecificData under modelLock_<model>; the
// account-wide sentinel is modelLock___all.
const (
	modelLockPrefix = "modelLock_"
	allModelsSuffix = "__all"
)

// Backoff configuration for rate limits (mirrors 9router errorConfig.js)
const (
	BackoffBase     = 2 * time.Second
	BackoffMax      = 5 * time.Minute
	BackoffMaxLevel = 15

	TransientCooldown = 30 * time.Second

	CooldownLong  = 2 * time.Minute
	CooldownShort = 5 * time.Second

	// CooldownQuota parks an account whose own quota is used up. Retrying it
	// seconds later cannot succeed, so it stays out of the rotation long enough
	// for the other accounts to carry the load.
	CooldownQuota = 15 * time.Minute

	// CooldownTOS parks an account suspended by upstream Terms-of-Service
	// enforcement (Antigravity TOS_VIOLATION). Retrying cannot succeed until
	// the account is appealed or re-authorized; a 24-hour park stops the
	// failover loop from hammering a banned credential every 2 minutes.
	CooldownTOS = 24 * time.Hour
)

// ErrorRule defines a classification rule for upstream errors.
//
// Code is an exact match against a machine-readable identifier the upstream put in
// its own error body (error.code, error.status, error.type and their top-level
// twins). Text is a substring match on the serialised error, kept for vendors whose
// only signal is prose. Code rules are consulted first: a vendor rephrasing a
// message then degrades the wording match, not the classification.
type ErrorRule struct {
	Code       string        // exact match on a structured error identifier
	Text       string        // substring match (case-insensitive) on error message
	Status     int           // HTTP status code match
	CooldownMs time.Duration // fixed cooldown
	Backoff    bool          // use exponential backoff
}

// ErrorRules are checked top-to-bottom: structured codes first, then text rules,
// then status rules.
var ErrorRules = []ErrorRule{
	// Non-fallback deterministic errors
	{Status: 400, CooldownMs: 0},
	{Status: 404, CooldownMs: 0},
	{Status: 422, CooldownMs: 0},

	// Quota-class identifiers. Kept ahead of the throttle wording below because an
	// account out of credits must leave the rotation for minutes, not retry in
	// seconds: Antigravity reports the gRPC status RESOURCE_EXHAUSTED or Google's
	// camelCase rateLimitExceeded, OpenAI its error.code insufficient_quota /
	// rate_limit_exceeded. The prose rules that follow stay for bodies that carry
	// no JSON at all.
	{Code: "resource_exhausted", CooldownMs: CooldownQuota},
	{Code: "ratelimitexceeded", CooldownMs: CooldownQuota},
	{Code: "rate_limit_exceeded", CooldownMs: CooldownQuota},
	{Code: "insufficient_quota", CooldownMs: CooldownQuota},
	{Code: "quota_exceeded", CooldownMs: CooldownQuota},
	{Code: "usage_limit_reached", CooldownMs: CooldownQuota},
	{Code: "billing_hard_limit_reached", CooldownMs: CooldownQuota},
	{Code: "exceeded_current_quota_error", CooldownMs: CooldownQuota},
	// Anthropic's stream/error type for a saturated region: a real throttle, so it
	// backs off rather than parks.
	{Code: "overloaded_error", Backoff: true},
	{Code: "rate_limit_error", Backoff: true},

	// Text-based rules
	// Account-level TOS suspension: the error body carries reason TOS_VIOLATION
	// and an appeal_url. Park long instead of the generic 403 two-minute cooldown.
	{Text: "tos_violation", CooldownMs: CooldownTOS},
	{Text: "no credentials", CooldownMs: CooldownLong},
	{Text: "request not allowed", CooldownMs: CooldownShort},
	{Text: "improperly formed request", CooldownMs: 0}, // Non-fallback
	{Text: "freetiererror", CooldownMs: 0},             // Non-fallback: unauthenticated free tier blocked upstream
	{Text: "only be used from within opencode", CooldownMs: 0},

	// Vendor wording, for error bodies that carry no structured identifier:
	// Antigravity's canonical gRPC prose "Resource has been exhausted (e.g. check
	// quota).", CodeBuddy's "usage limit" / "insufficient credits", the plan-limit
	// sentences Qoder and MiniMax put in plain messages.
	{Text: "resource_exhausted", CooldownMs: CooldownQuota},
	{Text: "resource exhausted", CooldownMs: CooldownQuota},
	{Text: "has been exhausted", CooldownMs: CooldownQuota},
	// Google reports the enum spelling without spaces; the prose form
	// "rate limit exceeded" stays on the backoff path below because it usually
	// means a momentary throttle rather than exhausted credits.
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

// GetQuotaCooldown calculates exponential backoff cooldown.
// Level 1: 2s, Level 2: 4s, Level 3: 8s... → max 5min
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

// upstreamErrorSignals collects the machine-readable identifiers an upstream put in
// its error body — gRPC status enums (RESOURCE_EXHAUSTED), Google's camelCase
// statuses (rateLimitExceeded), OpenAI/Anthropic error codes and types, and numeric
// vendor codes such as CodeBuddy's 14003 — lowercased for exact comparison. A body
// that is not JSON yields nothing and classification falls back to its prose rules.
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

	// Model-level saturation (e.g. CodeBuddy 14003 "Model busy. Please switch models
	// or retry later"): the upstream model pool is overloaded, which is not this
	// account being out of credits, so the account only steps aside briefly. The code
	// is matched exactly — as prose the same digits inside any other payload (a token
	// count, a request id) read as a saturated model.
	if signals["14003"] || strings.Contains(lowerErr, "model busy") {
		return FallbackResult{
			ShouldFallback:    true,
			IsModelSaturation: true,
			Cooldown:          15 * time.Second,
			NewBackoffLevel:   1,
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

	// 2. Text-based rules take precedence over status (e.g. quota exceeded on any
	// status code). Quota exhaustion is listed ahead of the generic rate-limit
	// wording: an account that is out of credits must leave the rotation for the
	// longer window instead of backing off for a couple of seconds.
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

	// 4. Request-scoped client errors that matched no rule above (context length overflow,
	// payload too large 413, invalid request body 400/422).
	// Cooling the account down for request-scoped errors unfairly locks healthy connections.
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

// QuotaChecker is a function that returns the current usage count for a connection
// within its quota period. If nil, quota checks are skipped.
type QuotaChecker func(connectionID string, period string) int

// SelectCredential picks the best available connection for a provider.
// It respects priority ordering, cooldown state, model locks, quota limits, and an exclude set.
func SelectCredential(conns []model.ProviderConnection, modelName string, excludeIDs map[string]bool) *model.ProviderConnection {
	return SelectCredentialWithQuota(conns, modelName, excludeIDs, nil)
}

// SelectCredentialWithQuota extends SelectCredential with quota awareness.
// For dual-auth providers (AuthModes includes both "oauth" and "apikey"),
// OAuth connections are preferred over API key connections (9router accountFallback parity).
//
// Connections are grouped into priority tiers (ascending). Only the first tier that
// still has an eligible connection is used, and requests rotate round-robin inside
// that tier so equal-priority accounts share the load instead of the first row
// absorbing all traffic.
func SelectCredentialWithQuota(conns []model.ProviderConnection, modelName string, excludeIDs map[string]bool, quotaFn QuotaChecker) *model.ProviderConnection {
	pool := eligiblePool(conns, modelName, excludeIDs, quotaFn, time.Now())
	return pickFromPool(pool)
}

// eligiblePool returns the active rotation pool: the first priority tier (OAuth
// prefix within it) that still holds eligible connections, or nil when none do.
func eligiblePool(conns []model.ProviderConnection, modelName string, excludeIDs map[string]bool, quotaFn QuotaChecker, now time.Time) []*model.ProviderConnection {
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

	// Order: OAuth ahead of API keys (dual-auth fallback parity), then ascending
	// priority. Sort is stable so the caller's ordering still breaks exact ties
	// deterministically.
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

	// The sort hoists OAuth, so inside a tier they form a prefix: rotate only among
	// OAuth accounts when the tier has any, otherwise among the API-key ones.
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

// pickFromPool rotates round-robin inside the active pool, but only among the
// accounts sharing the most urgent quota deadline. Exhaustible credits are lost
// when they expire, so an account refilling in 29 days must not absorb a request
// while a sibling refills in 4 days. Accounts with no known deadline form the
// back group, so grouping never lets an unmeasured account outrank a measured
// one.
//
// The round-robin key stays keyed on the stored priority: the deadline group is
// derived from data, not configuration, so counters must not jump when it moves.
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

// urgentGroup returns the leading run of accounts whose deadline falls within
// quotaDeadlineGroupSlack of the soonest one. Deadlines come from remote quota
// APIs and never agree to the second, so exact matching would let the single
// earliest account absorb every request while its siblings idle.
//
// With no known deadlines it is the whole pool, which reproduces the previous
// all-accounts rotation exactly.
func urgentGroup(ordered []*model.ProviderConnection, now time.Time) []*model.ProviderConnection {
	if len(ordered) == 0 {
		return nil
	}
	lead := effectiveDeadline(ordered[0], now)
	if lead.IsZero() {
		return ordered
	}
	// Outside the urgent window nothing is about to be wasted, so there is no
	// reason to narrow the rotation: 29-day and 30-day siblings must share the
	// load. Collapsing them onto one account halves throughput and pushes that
	// account into rate limits for no benefit.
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

// connEligible reports whether a connection may serve a request right now:
// not excluded (already tried), active, out of cooldown, unlocked for the
// model, and under its quota.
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

// SelectCredentialSticky is SelectCredentialWithQuota plus session affinity:
// consecutive turns of the same conversation resolve to the same account so the
// upstream prompt KV cache stays warm (the omnicell-router idea — most routers
// round-robin conversations apart and pay full prompt cost every turn).
//
// A binding only survives while the account is inside the ACTIVE priority-tier
// pool: if it cools down, locks, exhausts quota, or gets excluded mid-request,
// selection falls back to the normal ordering and rebinds. Crucially, when a
// higher tier recovers (its connections re-enter the pool), the conversation
// migrates back — priority semantics are never traded away for cache warmth,
// and the sliding TTL cannot strand a session on a backup tier forever.
func SelectCredentialSticky(conns []model.ProviderConnection, modelName string, excludeIDs map[string]bool, quotaFn QuotaChecker, sessionKey string) *model.ProviderConnection {
	if sessionKey == "" {
		return SelectCredentialWithQuota(conns, modelName, excludeIDs, quotaFn)
	}

	now := time.Now()
	pool := eligiblePool(conns, modelName, excludeIDs, quotaFn, now)
	if len(pool) == 0 {
		return nil
	}

	key := pool[0].Provider + "|" + sessionKey
	if id, ok := credentialAffinity.get(key, now); ok {
		for _, c := range pool {
			if c.ID == id {
				return c
			}
		}
	}

	chosen := pickFromPool(pool)
	credentialAffinity.bind(key, chosen.ID, now)
	return chosen
}

// Account routing strategies control whether multi-turn requests stick to one
// account (warm KV cache) or rotate per request (even quota consumption).
const (
	RoutingStrategyAffinity = "affinity"
	RoutingStrategyBalanced = "balanced"
)

// IsValidAccountRoutingStrategy reports whether strategy is empty (default)
// or a recognized multi-account scheduling mode.
func IsValidAccountRoutingStrategy(strategy string) bool {
	return strategy == "" || strategy == RoutingStrategyAffinity || strategy == RoutingStrategyBalanced
}

// SelectCredentialByStrategy picks between session-sticky KV-cache affinity
// and per-request balanced rotation based on the gateway's routing setting.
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
	result := CheckFallbackError(status, errorText, conn.Data.BackoffLevel)

	if result.Cooldown > 0 {
		conn.Data.RateLimitedUntil = time.Now().Add(result.Cooldown).UTC().Format(time.RFC3339)
	}
	if result.NewBackoffLevel > 0 {
		conn.Data.BackoffLevel = result.NewBackoffLevel
	}
	conn.Data.LastError = errorText
	conn.Data.TestStatus = "error"
}

// ResetAccountState clears cooldown and backoff after a successful request.
func ResetAccountState(conn *model.ProviderConnection) {
	conn.Data.RateLimitedUntil = ""
	conn.Data.BackoffLevel = 0
	conn.Data.LastError = ""
	conn.Data.TestStatus = "active"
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

// ModelLockRemovalPatch maps each model lock to nil so a targeted provider-data
// update deletes exactly those keys. Nil means the connection holds no locks.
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
