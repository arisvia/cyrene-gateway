package handler

import (
	"net/http"
	"time"

	"github.com/arisvia/cyrene-gateway/internal/usage"
)

// handleConnectionCampaignClaim runs one check-then-claim round of the upstream activity
// API (Qoder daily credits, CodeBuddy/WorkBuddy check-in) by path id; upstreams dedupe
// per reward window, so repeats report "already" instead of double-granting.
func (s *Server) handleConnectionCampaignClaim(w http.ResponseWriter, r *http.Request) {
	conn, err := s.DB.GetConnection(r.PathValue("id"))
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "connection not found"})
		return
	}
	if !usage.CampaignSupported(conn.Provider) {
		writeJSON(w, http.StatusOK, usage.ClaimSummary{
			Supported: false,
			Outcome:   usage.ClaimOutcomeNone,
			Message:   "No campaign API for " + conn.Provider,
		})
		return
	}
	s.tryRefreshToken(conn)

	creds := usage.QuotaCredentials{
		Provider:    conn.Provider,
		APIKey:      conn.Data.APIKey,
		AccessToken: conn.Data.AccessToken,
		BaseURL:     conn.Data.BaseURL,
	}

	writeJSON(w, http.StatusOK, usage.ClaimCampaigns(r.Context(), s.getHTTPClient(20*time.Second), creds))
}
