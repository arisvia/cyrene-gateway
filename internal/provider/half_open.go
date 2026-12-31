package provider

import (
	"sync"
	"time"

	"github.com/arisvia/cyrene-gateway/internal/model"
)

const (
	// halfOpenProbeTimeout bounds how long a single recovery probe can hold the gate so a
	// crashed or stalled caller can never wedge a recovering connection.
	halfOpenProbeTimeout = 60 * time.Second

	// Provider-level circuit breaker settings: only trips when >= 3 distinct accounts on
	// the same provider fail with 5xx/transport errors inside 30s (never on 429/401/403).
	providerBreakerWindow      = 30 * time.Second
	providerBreakerDistinctMin = 3
	providerBreakerOpenDur     = 20 * time.Second
)

type halfOpenEntry struct {
	readyAt      time.Time
	probing      bool
	probeStarted time.Time
}

type halfOpenRegistry struct {
	mu      sync.Mutex
	entries map[string]halfOpenEntry // key: connID + "|" + modelScope
}

var halfOpenGate = &halfOpenRegistry{entries: make(map[string]halfOpenEntry)}

func halfOpenKey(connID, modelScope string) string {
	return connID + "|" + modelScope
}

// RecordHalfOpenCooldown registers a cooldown expiry so that when the cooldown lifts,
// only one probe request is admitted until it succeeds or re-triggers cooldown.
func RecordHalfOpenCooldown(connID, modelScope string, until time.Time) {
	if connID == "" || until.IsZero() {
		return
	}
	halfOpenGate.mu.Lock()
	defer halfOpenGate.mu.Unlock()
	halfOpenGate.entries[halfOpenKey(connID, modelScope)] = halfOpenEntry{
		readyAt: until.UTC(),
		probing: false,
	}
}

func hasPersistedModelLock(conn *model.ProviderConnection, modelName string) bool {
	if conn == nil || modelName == "" || conn.Data.ProviderSpecificData == nil {
		return false
	}
	s, ok := conn.Data.ProviderSpecificData[modelLockPrefix+modelName].(string)
	return ok && s != ""
}

// IsHalfOpenProbing reports whether conn (account-wide or for modelName) is currently
// running its single post-cooldown recovery probe.
// If the persisted cooldown timestamp has been cleared (e.g. admin reset or fresh DB),
// any stale in-memory entry for that scope is evicted and does not block traffic.
func IsHalfOpenProbing(conn *model.ProviderConnection, modelName string, now time.Time) bool {
	if conn == nil || conn.ID == "" {
		return false
	}
	halfOpenGate.mu.Lock()
	defer halfOpenGate.mu.Unlock()

	acctKey := halfOpenKey(conn.ID, "")
	if conn.Data.RateLimitedUntil == "" {
		delete(halfOpenGate.entries, acctKey)
	} else if isEntryProbingLocked(acctKey, now) {
		return true
	}

	if modelName != "" {
		modelKey := halfOpenKey(conn.ID, modelName)
		if !hasPersistedModelLock(conn, modelName) {
			delete(halfOpenGate.entries, modelKey)
		} else if isEntryProbingLocked(modelKey, now) {
			return true
		}
	}
	return false
}

func isEntryProbingLocked(key string, now time.Time) bool {
	e, ok := halfOpenGate.entries[key]
	if !ok || !e.probing {
		return false
	}
	if now.Sub(e.probeStarted) >= halfOpenProbeTimeout {
		return false
	}
	return true
}

// TryAcquireHalfOpenProbe returns true if conn may serve a request right now.
// For healthy connections (no half-open entry), it returns true immediately.
// For connections whose cooldown just expired, it admits exactly one probe at a time.
func TryAcquireHalfOpenProbe(conn *model.ProviderConnection, modelName string, now time.Time) bool {
	if conn == nil || conn.ID == "" {
		return true
	}
	halfOpenGate.mu.Lock()
	defer halfOpenGate.mu.Unlock()

	var keys []string
	acctKey := halfOpenKey(conn.ID, "")
	if conn.Data.RateLimitedUntil == "" {
		delete(halfOpenGate.entries, acctKey)
	} else {
		keys = append(keys, acctKey)
	}
	if modelName != "" {
		modelKey := halfOpenKey(conn.ID, modelName)
		if !hasPersistedModelLock(conn, modelName) {
			delete(halfOpenGate.entries, modelKey)
		} else {
			keys = append(keys, modelKey)
		}
	}

	for _, k := range keys {
		e, ok := halfOpenGate.entries[k]
		if !ok {
			continue
		}
		if e.probing && now.Sub(e.probeStarted) < halfOpenProbeTimeout {
			return false
		}
	}
	for _, k := range keys {
		if e, ok := halfOpenGate.entries[k]; ok {
			e.probing = true
			e.probeStarted = now
			halfOpenGate.entries[k] = e
		}
	}
	return true
}

// ClearHalfOpen removes all half-open recovery entries for connID after a successful call.
func ClearHalfOpen(connID string) {
	if connID == "" {
		return
	}
	prefix := connID + "|"
	halfOpenGate.mu.Lock()
	defer halfOpenGate.mu.Unlock()
	for k := range halfOpenGate.entries {
		if len(k) >= len(prefix) && k[:len(prefix)] == prefix {
			delete(halfOpenGate.entries, k)
		}
	}
}

// ResetHalfOpenGate clears all half-open entries. Test isolation helper.
func ResetHalfOpenGate() {
	halfOpenGate.mu.Lock()
	defer halfOpenGate.mu.Unlock()
	halfOpenGate.entries = make(map[string]halfOpenEntry)
}

// --- Provider-level consecutive 5xx circuit breaker ---

type providerCircuitState struct {
	recentFailures map[string]time.Time // connID -> last 5xx timestamp
	openUntil      time.Time
	probing        bool
	probeStarted   time.Time
}

type providerBreakerRegistry struct {
	mu     sync.Mutex
	states map[string]*providerCircuitState
}

var providerBreaker = &providerBreakerRegistry{states: make(map[string]*providerCircuitState)}

// RecordProviderOutageFailure records a 5xx/transport error for a provider connection.
// If >= 3 distinct connections on the same provider fail with 5xx inside 30s, the
// provider circuit opens for 20s to avoid cascading timeouts across large account pools.
func RecordProviderOutageFailure(providerID, connID string, status int, now time.Time) {
	if providerID == "" || connID == "" || status < 500 {
		return
	}
	if now.IsZero() {
		now = time.Now()
	}
	providerBreaker.mu.Lock()
	defer providerBreaker.mu.Unlock()

	st := providerBreaker.states[providerID]
	if st == nil {
		st = &providerCircuitState{recentFailures: make(map[string]time.Time)}
		providerBreaker.states[providerID] = st
	}
	// Prune stale failure entries outside the sliding window.
	for id, ts := range st.recentFailures {
		if now.Sub(ts) > providerBreakerWindow {
			delete(st.recentFailures, id)
		}
	}
	st.recentFailures[connID] = now

	if st.probing || len(st.recentFailures) >= providerBreakerDistinctMin {
		st.openUntil = now.Add(providerBreakerOpenDur)
		st.probing = false
		st.probeStarted = time.Time{}
	}
}

// RecordProviderSuccess closes any open/half-open circuit for providerID.
func RecordProviderSuccess(providerID string) {
	if providerID == "" {
		return
	}
	providerBreaker.mu.Lock()
	defer providerBreaker.mu.Unlock()
	delete(providerBreaker.states, providerID)
}

// IsProviderCircuitOpen reports whether providerID's circuit is currently open or
// already running a half-open probe.
func IsProviderCircuitOpen(providerID string, now time.Time) bool {
	if providerID == "" {
		return false
	}
	providerBreaker.mu.Lock()
	defer providerBreaker.mu.Unlock()
	st := providerBreaker.states[providerID]
	if st == nil || st.openUntil.IsZero() {
		return false
	}
	if now.Before(st.openUntil) {
		return true
	}
	if st.probing && now.Sub(st.probeStarted) < halfOpenProbeTimeout {
		return true
	}
	return false
}

// TryAcquireProviderCircuitProbe checks provider circuit state and, when transitioning
// from open to half-open, admits exactly one probe request.
func TryAcquireProviderCircuitProbe(providerID string, now time.Time) bool {
	if providerID == "" {
		return true
	}
	providerBreaker.mu.Lock()
	defer providerBreaker.mu.Unlock()
	st := providerBreaker.states[providerID]
	if st == nil || st.openUntil.IsZero() {
		return true
	}
	if now.Before(st.openUntil) {
		return false
	}
	if st.probing && now.Sub(st.probeStarted) < halfOpenProbeTimeout {
		return false
	}
	st.probing = true
	st.probeStarted = now
	return true
}

// ResetProviderBreaker clears all provider circuit states. Test isolation helper.
func ResetProviderBreaker() {
	providerBreaker.mu.Lock()
	defer providerBreaker.mu.Unlock()
	providerBreaker.states = make(map[string]*providerCircuitState)
}
