// Package middleware — inbound per-key token budget enforcement for /v1/* endpoints.
//
// Design: a key may carry a daily and/or monthly token budget (UTC day /
// calendar month). Before dispatch, the middleware sums the key's recorded
// prompt+completion tokens for the active window(s) and rejects with 429 once a
// budget is exhausted. It runs AFTER APIKeyAuth so only authenticated keys are
// checked, and keys without a budget pass through untouched (no query).
//
// Best-effort, like the RPM window: usage is recorded after a request completes,
// so concurrent in-flight requests may overshoot a budget slightly. A short
// per-key cache bounds the aggregation cost on busy gateways.
package middleware

import (
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/arisvia/cyrene-gateway/internal/auth"
)

// TokenUsageFn returns the tokens a key consumed since the given start. It is
// called only for keys that carry a budget.
type TokenUsageFn func(keyID, keySecret string, start time.Time) (int, error)

type budgetCacheEntry struct {
	tokens  int
	expires time.Time
}

// budgetCacheTTL bounds how stale a budget check may be. Short enough that an
// exhausted budget blocks promptly, long enough to coalesce bursts.
const budgetCacheTTL = 5 * time.Second

// APIKeyTokenBudget enforces per-key daily/monthly token budgets on /v1/* routes.
func APIKeyTokenBudget(usageFn TokenUsageFn) func(http.Handler) http.Handler {
	var mu sync.Mutex
	cache := map[string]budgetCacheEntry{}

	tokensSince := func(keyID, keySecret string, start time.Time) int {
		cacheKey := keyID + "|" + keySecret + "|" + start.Format(time.RFC3339)
		mu.Lock()
		if entry, ok := cache[cacheKey]; ok && time.Now().Before(entry.expires) {
			mu.Unlock()
			return entry.tokens
		}
		mu.Unlock()
		tokens, err := usageFn(keyID, keySecret, start)
		if err != nil {
			// A failed aggregation must not block traffic; treat as unknown and
			// let the request through (the next check retries).
			return 0
		}
		mu.Lock()
		cache[cacheKey] = budgetCacheEntry{tokens: tokens, expires: time.Now().Add(budgetCacheTTL)}
		// Opportunistic trim so the map cannot grow without bound across windows.
		if len(cache) > 4096 {
			now := time.Now()
			for k, e := range cache {
				if now.After(e.expires) {
					delete(cache, k)
				}
			}
		}
		mu.Unlock()
		return tokens
	}

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !isV1Path(r.URL.Path) {
				next.ServeHTTP(w, r)
				return
			}
			keyObj := auth.APIKeyFromContext(r.Context())
			if keyObj == nil || (keyObj.DailyTokenBudget <= 0 && keyObj.MonthlyTokenBudget <= 0) {
				next.ServeHTTP(w, r)
				return
			}

			now := time.Now().UTC()
			if keyObj.DailyTokenBudget > 0 {
				dayStart := now.Truncate(24 * time.Hour)
				if tokensSince(keyObj.ID, keyObj.Key, dayStart) >= keyObj.DailyTokenBudget {
					writeBudgetExceeded(w, "daily", keyObj.DailyTokenBudget, dayStart.Add(24*time.Hour))
					return
				}
			}
			if keyObj.MonthlyTokenBudget > 0 {
				monthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
				if tokensSince(keyObj.ID, keyObj.Key, monthStart) >= keyObj.MonthlyTokenBudget {
					writeBudgetExceeded(w, "monthly", keyObj.MonthlyTokenBudget, monthStart.AddDate(0, 1, 0))
					return
				}
			}
			next.ServeHTTP(w, r)
		})
	}
}

func isV1Path(path string) bool {
	return strings.HasPrefix(path, "/v1/") || strings.HasPrefix(path, "/v1beta/")
}

func writeBudgetExceeded(w http.ResponseWriter, period string, budget int, resetAt time.Time) {
	retryAfter := int(time.Until(resetAt).Seconds())
	if retryAfter < 1 {
		retryAfter = 1
	}
	w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusTooManyRequests)
	w.Write([]byte(`{"error":"` + period + ` token budget exceeded for this API key","budget":` + strconv.Itoa(budget) + `,"period":"` + period + `"}`))
}
