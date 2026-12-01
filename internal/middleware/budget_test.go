package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/arisvia/cyrene-gateway/internal/auth"
	"github.com/arisvia/cyrene-gateway/internal/model"
)

// A key with a daily budget is blocked once its recorded usage reaches the cap,
// and a key without a budget is never queried. The usage fn is stubbed so the
// test pins the middleware's window/threshold logic independently of the DB.
func TestAPIKeyTokenBudgetMiddleware(t *testing.T) {
	t.Run("daily budget blocks at cap", func(t *testing.T) {
		var calls int
		handler := APIKeyTokenBudget(func(keyID, keySecret string, start time.Time) (int, error) {
			calls++
			return 1000, nil // already at the cap
		})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))

		key := &model.APIKey{ID: "k1", Key: "secret", DailyTokenBudget: 1000}
		req := httptest.NewRequest("POST", "/v1/chat/completions", nil)
		req = req.WithContext(auth.WithAPIKey(req.Context(), key))
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)

		if w.Code != http.StatusTooManyRequests {
			t.Fatalf("at-cap daily budget must block, got %d", w.Code)
		}
		if w.Header().Get("Retry-After") == "" {
			t.Error("budget rejection must carry Retry-After until reset")
		}
		if calls == 0 {
			t.Error("usage fn must be consulted for a budgeted key")
		}
	})

	t.Run("under budget passes", func(t *testing.T) {
		handler := APIKeyTokenBudget(func(keyID, keySecret string, start time.Time) (int, error) {
			return 500, nil
		})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		key := &model.APIKey{ID: "k2", Key: "secret", DailyTokenBudget: 1000}
		req := httptest.NewRequest("POST", "/v1/chat/completions", nil)
		req = req.WithContext(auth.WithAPIKey(req.Context(), key))
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("under-budget key must pass, got %d", w.Code)
		}
	})

	t.Run("no budget never queries", func(t *testing.T) {
		var calls int
		handler := APIKeyTokenBudget(func(keyID, keySecret string, start time.Time) (int, error) {
			calls++
			return 999999, nil
		})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		key := &model.APIKey{ID: "k3", Key: "secret"}
		req := httptest.NewRequest("POST", "/v1/chat/completions", nil)
		req = req.WithContext(auth.WithAPIKey(req.Context(), key))
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("unbudgeted key must pass, got %d", w.Code)
		}
		if calls != 0 {
			t.Errorf("unbudgeted key must not trigger a usage query, got %d calls", calls)
		}
	})

	t.Run("monthly budget blocks independently", func(t *testing.T) {
		handler := APIKeyTokenBudget(func(keyID, keySecret string, start time.Time) (int, error) {
			// Distinguish the window by its start: month start is day 1.
			if start.Day() == 1 {
				return 5000, nil // monthly exhausted
			}
			return 0, nil // daily fresh
		})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		key := &model.APIKey{ID: "k4", Key: "secret", DailyTokenBudget: 1000, MonthlyTokenBudget: 5000}
		req := httptest.NewRequest("POST", "/v1/chat/completions", nil)
		req = req.WithContext(auth.WithAPIKey(req.Context(), key))
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != http.StatusTooManyRequests {
			t.Fatalf("exhausted monthly budget must block even with daily headroom, got %d", w.Code)
		}
	})

	t.Run("non-v1 path bypasses", func(t *testing.T) {
		var calls int
		handler := APIKeyTokenBudget(func(keyID, keySecret string, start time.Time) (int, error) {
			calls++
			return 999999, nil
		})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		key := &model.APIKey{ID: "k5", Key: "secret", DailyTokenBudget: 1}
		req := httptest.NewRequest("GET", "/api/health", nil)
		req = req.WithContext(auth.WithAPIKey(req.Context(), key))
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != http.StatusOK || calls != 0 {
			t.Fatalf("/api path must bypass budget check: code=%d calls=%d", w.Code, calls)
		}
	})
}
