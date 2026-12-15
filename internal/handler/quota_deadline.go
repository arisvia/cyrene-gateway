package handler

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/arisvia/cyrene-gateway/internal/model"
	"github.com/arisvia/cyrene-gateway/internal/provider"
	"github.com/arisvia/cyrene-gateway/internal/usage"
)

// QuotaDeadlineRefreshInterval is how stale a stored credit deadline may get
// before selection is working from a lie. Credits are counted in days, not
// minutes, and every miss only costs ordering preference — so an hourly sweep
// is already generous, and far cheaper than per-request fetches.
const QuotaDeadlineRefreshInterval = time.Hour

// StartBackgroundQuotaDeadlineSync refreshes the stored per-account credit
// deadline for providers whose quota API we can read. Without it the deadline
// only moves when someone opens the quota panel, which would silently disable
// expiry-aware selection for unattended deployments.
func (s *Server) StartBackgroundQuotaDeadlineSync(ctx context.Context, interval time.Duration) {
	go func() {
		// Let startup traffic settle first; this is housekeeping, not hot path.
		select {
		case <-ctx.Done():
			return
		case <-time.After(30 * time.Second):
		}
		s.syncAllQuotaDeadlines(ctx)

		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.syncAllQuotaDeadlines(ctx)
			}
		}
	}()
}

// syncAllQuotaDeadlines walks every connection that exposes a quota API and
// stores its derived deadline. Providers without a quota endpoint are skipped
// entirely rather than probed and failed.
func (s *Server) syncAllQuotaDeadlines(ctx context.Context) {
	conns, err := s.DB.ListConnections()
	if err != nil {
		return
	}
	client := s.getHTTPClient(20 * time.Second)
	for i := range conns {
		if ctx.Err() != nil {
			return
		}
		conn := &conns[i]
		if !conn.IsActive || !usage.QuotaSupported(conn.Provider) {
			continue
		}
		if conn.Data.AccessToken == "" && conn.Data.APIKey == "" {
			continue
		}
		// Same precondition the panel path uses: a stale access token makes the
		// quota call fail, which would silently freeze the deadline at its old
		// value instead of reporting a fresh one.
		s.tryRefreshToken(conn)

		orgName := conn.Data.Str("organizationName")
		projectID := conn.Data.Str("projectId")
		// Antigravity scopes its quota call to a project; without one the fetch
		// returns no buckets, which under the rule above leaves the deadline
		// untouched forever.
		if conn.Provider == "antigravity" && projectID == "" {
			projectID, _ = s.EnsureAntigravityProject(ctx, conn, client)
		}
		res := usage.FetchQuota(ctx, client, usage.QuotaCredentials{
			Provider:     conn.Provider,
			APIKey:       conn.Data.APIKey,
			AccessToken:  conn.Data.AccessToken,
			ProjectID:    projectID,
			Organization: orgName,
			BaseURL:      conn.Data.BaseURL,
		})
		s.persistQuotaDeadline(conn, res)
		s.reconcileQuotaRecovery(conn, res)
	}
}

// quotaBucketsOf adapts a fetched quota result to the selection layer's bucket
// shape. A zero Remaining with a positive Total means the provider reported only
// usage, not remainder, so the difference is used instead.
func quotaBucketsOf(res usage.QuotaResult) []provider.QuotaBucket {
	buckets := make([]provider.QuotaBucket, 0, len(res.Quotas))
	for _, q := range res.Quotas {
		remaining := q.Remaining
		if remaining == 0 && q.Total > 0 {
			remaining = q.Total - q.Used
		}
		if q.Unlimited {
			remaining = 1
		}
		buckets = append(buckets, provider.QuotaBucket{
			Remaining:           remaining,
			RemainingPercentage: q.RemainingPercentage,
			ResetAt:             q.ResetAt,
			Unlimited:           q.Unlimited,
		})
	}
	return buckets
}

// reconcileQuotaRecovery releases active 429/quota cooldowns and eligible model locks as
// soon as a fresh upstream quota read proves headroom is back, avoiding stale 15-minute
// parks after a reset. TOS suspensions and non-quota auth errors are never cleared.
func (s *Server) reconcileQuotaRecovery(conn *model.ProviderConnection, res usage.QuotaResult) {
	if conn == nil || s.DB == nil || len(res.Quotas) == 0 || provider.IsTOSSuspended(conn) {
		return
	}

	quotaHasHeadroom := func(q usage.Quota) bool {
		if q.Unlimited || q.Remaining > 0 || q.RemainingPercentage > 0 {
			return true
		}
		return q.Total > 0 && q.Total > q.Used
	}

	anyHeadroom := false
	allHeadroom := true
	resetHeadroom := make(map[string]bool, len(res.Quotas))
	for _, q := range res.Quotas {
		has := quotaHasHeadroom(q)
		if has {
			anyHeadroom = true
		} else {
			allHeadroom = false
		}
		if q.ResetAt != "" {
			resetHeadroom[q.ResetAt] = resetHeadroom[q.ResetAt] || has
		}
	}
	if !anyHeadroom {
		return
	}

	releasedCooldown := false
	if provider.IsQuotaOrRateLimitCooldown(conn) {
		provider.ResetAccountState(conn)
		if err := s.DB.UpdateConnectionHealth(conn.ID, conn.Data); err == nil {
			releasedCooldown = true
		}
	}

	lockKeys := provider.ModelLockKeys(conn.Data.ProviderSpecificData)
	if len(lockKeys) == 0 {
		if releasedCooldown {
			slog.Info("Released rate-limit/quota cooldown after fresh quota confirmed headroom",
				slog.String("provider", conn.Provider), slog.String("connection", conn.ID))
		}
		return
	}

	// Qoder model locks track plan refusals or queue parks, which can coexist with free
	// account credits; do not clear them on a generic quota read.
	if provider.IsQoder(conn.Provider) {
		if releasedCooldown {
			slog.Info("Released rate-limit/quota cooldown after fresh quota confirmed headroom",
				slog.String("provider", conn.Provider), slog.String("connection", conn.ID))
		}
		return
	}

	var unlockPatch map[string]any
	if strings.HasPrefix(conn.Provider, "antigravity") {
		// Antigravity has independent per-pool windows: unlock a model only when its own
		// bucket (direct id or shared reset instant) shows headroom, or when every pool
		// on the account has headroom.
		catalogModels := s.getAntigravityAvailableModels()
		unlockPatch = make(map[string]any)
		for _, key := range lockKeys {
			modelID := strings.TrimPrefix(key, "modelLock_")
			unlock := false
			if modelID == "__all" {
				unlock = allHeadroom
			} else if q, ok := res.Quotas[modelID]; ok {
				unlock = quotaHasHeadroom(q)
			} else if poolReset := antigravityQuotaPoolID(catalogModels, modelID); poolReset != "" {
				if has, known := resetHeadroom[poolReset]; known {
					unlock = has
				} else {
					unlock = allHeadroom
				}
			} else {
				unlock = allHeadroom
			}
			if unlock {
				unlockPatch[key] = nil
			}
		}
	} else {
		unlockPatch = provider.ModelLockRemovalPatch(conn.Data.ProviderSpecificData)
	}

	releasedLocks := 0
	if len(unlockPatch) > 0 {
		if err := s.DB.UpdateConnectionProviderData(conn.ID, unlockPatch); err == nil {
			releasedLocks = len(unlockPatch)
			for key := range unlockPatch {
				delete(conn.Data.ProviderSpecificData, key)
			}
		}
	}
	if releasedCooldown || releasedLocks > 0 {
		slog.Info("Released quota locks after fresh quota confirmed headroom",
			slog.String("provider", conn.Provider),
			slog.String("connection", conn.ID),
			slog.Bool("cooldownCleared", releasedCooldown),
			slog.Int("modelLocksCleared", releasedLocks),
		)
	}
}
