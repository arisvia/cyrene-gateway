package handler

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/arisvia/cyrene-gateway/internal/media"
	"github.com/arisvia/cyrene-gateway/internal/model"
	"github.com/arisvia/cyrene-gateway/internal/provider"
	"log/slog"
)

// mediaCreds resolves credentials per attempt because media accounts rotate exactly like
// chat accounts.
func mediaCreds(conn *model.ProviderConnection) media.Credentials {
	projectID := conn.Data.Str("projectId")
	return media.Credentials{
		APIKey:      conn.Data.APIKey,
		AccessToken: conn.Data.AccessToken,
		ProjectID:   projectID,
	}
}

// attemptMediaRequest runs one media attempt with chat-pipeline classification:
// transport/account-scoped failures (429/quota/5xx) retryable, request-scoped 4xx and
// successes terminal; error state persists so cooldowns apply to media too.
func (s *Server) attemptMediaRequest(
	r *http.Request,
	conn *model.ProviderConnection,
	providerID, modelName, endpoint string,
	do func(ctx context.Context, conn *model.ProviderConnection) (*http.Response, error),
) (resp *http.Response, retryable bool, status int, errBody []byte) {
	start := time.Now()
	// Media egress uses the chat proxy pool (strict included) only when pools/strict
	// intent exist; otherwise the standalone SSRF-safe client applies (mockable in
	// tests).
	ctx := r.Context()
	if s.Proxies != nil && (s.Proxies.HasProxies() || s.Proxies.IsStrict()) {
		ctx = media.WithHTTPClient(ctx, s.getHTTPClient(2*time.Minute))
	}
	upResp, err := do(ctx, conn)
	latencyMs := int(time.Since(start).Milliseconds())
	if latencyMs < 0 {
		latencyMs = 0
	}
	if err != nil {
		if r.Context().Err() != nil {
			// Client hangup: never cool an account for a cancellation no account caused.
			return nil, false, 0, nil
		}
		slog.Error("Media upstream request failed", "provider", providerID, "model", modelName, "error", err)
		provider.ApplyErrorState(conn, http.StatusBadGateway, err.Error())
		s.DB.UpdateConnectionHealth(conn.ID, conn.Data)
		s.recordMediaUsage(r, providerID, modelName, conn.ID, endpoint, http.StatusBadGateway, latencyMs)
		return nil, true, http.StatusBadGateway, []byte(fmt.Sprintf("upstream request failed: %v", err))
	}

	if upResp.StatusCode < 200 || upResp.StatusCode >= 300 {
		errBody, _ := io.ReadAll(upResp.Body)
		upResp.Body.Close()
		slog.Warn("Media upstream error response", "status", upResp.StatusCode, "provider", providerID, "model", modelName)
		s.applyUpstreamErrorState(conn, modelName, upResp.StatusCode, upResp.Header, string(errBody))
		// Park only the engine's quota pool: image/search exhaustion must not melt down
		// the same account's Claude pool, or vice versa.
		s.parkAntigravityQuota(conn, modelName, modelName, upResp.StatusCode, string(errBody))
		s.DB.UpdateConnectionHealth(conn.ID, conn.Data)
		s.recordMediaUsage(r, providerID, modelName, conn.ID, endpoint, upResp.StatusCode, latencyMs)
		if provider.CheckFallbackError(upResp.StatusCode, string(errBody), conn.Data.BackoffLevel).ShouldFallback {
			return nil, true, upResp.StatusCode, errBody
		}
		return nil, false, upResp.StatusCode, errBody
	}

	provider.ResetAccountState(conn)
	s.DB.UpdateConnectionHealth(conn.ID, conn.Data)
	s.recordMediaUsage(r, providerID, modelName, conn.ID, endpoint, upResp.StatusCode, latencyMs)
	return upResp, false, 0, nil
}

// walkMediaAccounts retries account-scoped failures across the active pool (chat/messages
// contract); returns the response or (nil, status, errBody) when all accounts failed.
func (s *Server) walkMediaAccounts(
	r *http.Request,
	providerID, modelName, endpoint string,
	conns []model.ProviderConnection,
	first *model.ProviderConnection,
	do func(ctx context.Context, conn *model.ProviderConnection) (*http.Response, error),
) (*http.Response, string, int, []byte) {
	tried := map[string]bool{}
	var lastStatus int
	var lastBody []byte
	var lastConnID string
	for cur := first; cur != nil; {
		tried[cur.ID] = true
		resp, retryable, status, errBody := s.attemptMediaRequest(r, cur, providerID, modelName, endpoint, do)
		if !retryable {
			return resp, cur.ID, status, errBody
		}
		lastStatus, lastBody, lastConnID = status, errBody, cur.ID
		slog.Warn("Media account unavailable, failing over to the next one",
			"provider", providerID, "model", modelName, "connection", cur.ID, "status", status)
		s.publishRequestEvent(r, RequestEvent{Type: "fallback", Provider: providerID, Model: modelName, Status: "fallback", Endpoint: endpoint})
		cur = nil
		for {
			next := s.selectAvailableConnection(conns, modelName, tried, "")
			if next == nil {
				break
			}
			tried[next.ID] = true
			s.tryRefreshToken(next)
			cur = next
			break
		}
	}
	return nil, lastConnID, lastStatus, lastBody
}

// resolveMediaPool lists active connections and picks the first eligible account so
// handlers can walk the pool on failure.
func (s *Server) resolveMediaPool(providerID, modelName string) ([]model.ProviderConnection, *model.ProviderConnection) {
	conns, err := s.DB.ListConnectionsByProvider(providerID)
	if err != nil || len(conns) == 0 {
		return nil, nil
	}
	first := s.selectAvailableConnection(conns, modelName, nil, "")
	if first == nil {
		return conns, nil
	}
	s.tryRefreshToken(first)
	return conns, first
}

// writeMediaPoolUnavailable: empty pool is persistent → 404 model_not_found; fully
// cooling pool is transient → 503 + Retry-After.
func (s *Server) writeMediaPoolUnavailable(w http.ResponseWriter, conns []model.ProviderConnection, providerID string) {
	if len(conns) == 0 {
		writeModelNotFoundError(w, fmt.Sprintf("no active credentials for provider: %s", providerID))
		return
	}
	writePoolUnavailable503(w, fmt.Sprintf("all accounts rate-limited for provider: %s", providerID), conns)
}

// writeMediaTerminal renders a terminal upstream error or pool exhaustion.
func writeMediaTerminal(w http.ResponseWriter, status int, errBody []byte, providerID string) {
	if status == 0 {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error": fmt.Sprintf("no eligible accounts for provider: %s", providerID),
		})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	w.Write(wrapErrorWithHint(status, errBody, providerID))
}
