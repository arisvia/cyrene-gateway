package provider

import (
	"sort"
	"time"

	"github.com/arisvia/cyrene-gateway/internal/model"
)

// Account quota deadline = soonest reset among buckets that still have headroom;
// exhausted buckets are ignored because their early reset says nothing about value left.
// Persisted into providerSpecificData so selection reads it without calling the provider;
// freshness is capped at the last quota fetch — quota is not polled per request.
const (
	quotaDeadlineKey = "quotaDeadline"

	// quotaDeadlineUrgentWindow: a bucket refilling within two days has almost nothing to
	// lose by being drained now.
	quotaDeadlineUrgentWindow = 48 * time.Hour

	// quotaDeadlineGroupSlack: remote quota APIs never agree to the second, so exact
	// equality would give one account all traffic; credits move on a day scale, hence a
	// day-wide "same deadline" window.
	quotaDeadlineGroupSlack = 24 * time.Hour
)

// QuotaBucket mirrors usage.Quota's wire fields without importing it, keeping selection
// free of the fetcher package.
type QuotaBucket struct {
	Remaining           float64
	RemainingPercentage float64
	ResetAt             string
	Unlimited           bool
}

// hasHeadroom: providers report absolute remainder or only a percentage, so either being
// positive counts.
func (b QuotaBucket) hasHeadroom() bool {
	return b.Remaining > 0 || b.RemainingPercentage > 0
}

// QuotaDeadline returns the soonest reset among buckets with headroom; zero means
// "unknown, do not prioritise".
func QuotaDeadline(buckets []QuotaBucket, now time.Time) time.Time {
	var soonest time.Time
	for _, b := range buckets {
		if b.Unlimited || !b.hasHeadroom() {
			continue
		}
		t, err := time.Parse(time.RFC3339, b.ResetAt)
		if err != nil {
			continue
		}
		// A past reset means a stale snapshot; keeping it would sort first forever and
		// pin traffic to an unknown-state account.
		if !t.After(now) {
			continue
		}
		if soonest.IsZero() || t.Before(soonest) {
			soonest = t
		}
	}
	return soonest.UTC()
}

// SetQuotaDeadline records the deadline; zero clears the key so "unknown" and "already
// passed" stay distinguishable.
func SetQuotaDeadline(conn *model.ProviderConnection, deadline time.Time) bool {
	if conn == nil {
		return false
	}
	desired := ""
	if !deadline.IsZero() {
		desired = deadline.UTC().Format(time.RFC3339)
	}
	current, _ := conn.Data.ProviderSpecificData[quotaDeadlineKey].(string)
	if current == desired {
		return false
	}
	if desired == "" {
		if conn.Data.ProviderSpecificData == nil {
			return false // nothing stored, nothing to clear
		}
		conn.Data.ProviderSpecificData[quotaDeadlineKey] = nil
		return true
	}
	if conn.Data.ProviderSpecificData == nil {
		conn.Data.ProviderSpecificData = make(map[string]any)
	}
	conn.Data.ProviderSpecificData[quotaDeadlineKey] = desired
	return true
}

// QuotaDeadlinePatch returns the persistence patch (nil = unchanged); a nil value deletes
// the key per UpdateConnectionProviderData's convention.
func QuotaDeadlinePatch(conn *model.ProviderConnection, deadline time.Time) map[string]any {
	if !SetQuotaDeadline(conn, deadline) {
		return nil
	}
	value := any(nil)
	if v, ok := conn.Data.ProviderSpecificData[quotaDeadlineKey].(string); ok && v != "" {
		value = v
	}
	return map[string]any{quotaDeadlineKey: value}
}

// quotaDeadlineOf reads the stored deadline; zero when absent or unparseable.
func quotaDeadlineOf(c *model.ProviderConnection) time.Time {
	raw, _ := c.Data.ProviderSpecificData[quotaDeadlineKey].(string)
	if raw == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return time.Time{}
	}
	return t
}

// effectiveDeadline degrades a passed stored instant to unknown (stale snapshot) instead
// of sorting first forever.
func effectiveDeadline(c *model.ProviderConnection, now time.Time) time.Time {
	d := quotaDeadlineOf(c)
	if !d.IsZero() && !d.After(now) {
		return time.Time{}
	}
	return d
}

// orderByQuotaDeadline puts soonest-expiring accounts first; unknown deadlines keep
// relative order at the back — unknown urgency must never outrank measured. Permutes only
// within the pool: tiers, OAuth prefix and affinity intact.
func orderByQuotaDeadline(pool []*model.ProviderConnection, now time.Time) []*model.ProviderConnection {
	if len(pool) < 2 {
		return pool
	}
	type ranked struct {
		conn     *model.ProviderConnection
		deadline time.Time
	}
	ranks := make([]ranked, len(pool))
	any := false
	for i, c := range pool {
		d := effectiveDeadline(c, now)
		ranks[i] = ranked{conn: c, deadline: d}
		if !d.IsZero() {
			any = true
		}
	}
	if !any {
		return pool
	}
	sort.SliceStable(ranks, func(i, j int) bool {
		iKnown, jKnown := !ranks[i].deadline.IsZero(), !ranks[j].deadline.IsZero()
		if iKnown != jKnown {
			return iKnown
		}
		if !iKnown {
			return false
		}
		return ranks[i].deadline.Before(ranks[j].deadline)
	})
	out := make([]*model.ProviderConnection, len(pool))
	for i := range ranks {
		out[i] = ranks[i].conn
	}
	return out
}

// QuotaDeadlineIsUrgent reports whether a deadline is inside the urgent window (panel
// explains drain-first ordering).
func QuotaDeadlineIsUrgent(deadline, now time.Time) bool {
	if deadline.IsZero() {
		return false
	}
	return deadline.Sub(now) <= quotaDeadlineUrgentWindow
}
