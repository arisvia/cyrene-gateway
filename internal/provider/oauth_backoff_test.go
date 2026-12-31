package provider

import (
	"testing"
	"time"

	"github.com/arisvia/cyrene-gateway/internal/model"
)

func TestShouldRefresh_ProportionalBackoffPreventsStorm(t *testing.T) {
	conn := &model.ProviderConnection{
		ID:       "oa-short-tail",
		Provider: "openai", // lead = 5 days
		Data: model.ConnectionData{
			RefreshToken: "rt-1",
		},
	}

	// Upstream returns a 3-day token (inside openai's 5-day proactive lead window).
	ApplyRefreshResult(conn, &RefreshResult{
		AccessToken:  "at-new",
		RefreshToken: "rt-2",
		ExpiresIn:    int((72 * time.Hour).Seconds()),
	})

	if ShouldRefresh(conn) {
		t.Fatal("ShouldRefresh must defer via nextRefreshAfter instead of storm-refreshing an unexpired short-tail token")
	}

	// Once actually expired, ShouldRefresh must refresh immediately regardless of nextRefreshAfter.
	conn.Data.ExpiresAt = time.Now().Add(-1 * time.Minute).UTC().Format(time.RFC3339)
	if !ShouldRefresh(conn) {
		t.Fatal("expired token must always refresh immediately")
	}
}
