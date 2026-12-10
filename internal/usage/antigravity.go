// antigravity.go reads Google Code Assist quota. retrieveUserQuotaSummary is the
// primary source (grouped pools with upstream bucket ids and window tokens);
// fetchAvailableModels is the fallback with one quota window per model.

package usage

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/arisvia/cyrene-gateway/internal/provider"
)

type AntigravityModelsResponse struct {
	Models map[string]AntigravityModelEntry `json:"models"`
}

// AntigravityModelEntry is one advertised model. Servability comes from upstream flags,
// not the id: isInternal/INTERNAL mark test endpoints, requiresLeadInGeneration marks
// inline-completion anchors (quotaInfo but no chat surface), disabled placeholders carry
// no quotaInfo.
type AntigravityModelEntry struct {
	DisplayName    string `json:"displayName"`
	APIProvider    string `json:"apiProvider"`
	IsInternal     bool   `json:"isInternal"`
	Disabled       bool   `json:"disabled"`
	RequiresLeadIn bool   `json:"requiresLeadInGeneration"`
	QuotaInfo      *struct {
		RemainingFraction *float64 `json:"remainingFraction"`
		ResetTime         string   `json:"resetTime"`
		IsExhausted       bool     `json:"isExhausted"`
	} `json:"quotaInfo"`
}

// AntigravityQuotaSummaryResponse mirrors /v1internal:retrieveUserQuotaSummary.
// Bucket id and window token are the only stable pool identifiers Google returns,
// so they drive both the map key and the label of every panel row.
type AntigravityQuotaSummaryResponse struct {
	Groups []AntigravityQuotaGroup `json:"groups"`
}

type AntigravityQuotaGroup struct {
	DisplayName string                   `json:"displayName"`
	Description string                   `json:"description"`
	Buckets     []AntigravityQuotaBucket `json:"buckets"`
}

type AntigravityQuotaBucket struct {
	BucketID          string   `json:"bucketId"`
	Window            string   `json:"window"`
	RemainingFraction *float64 `json:"remainingFraction"`
	ResetTime         string   `json:"resetTime"`
	DisplayName       string   `json:"displayName"`
	Description       string   `json:"description"`
}

func fetchAntigravity(ctx context.Context, client *http.Client, c QuotaCredentials) QuotaResult {
	token := strings.TrimSpace(c.AccessToken)
	if token == "" {
		token = strings.TrimSpace(c.APIKey)
	}
	if token == "" {
		return QuotaResult{Message: "Antigravity credentials missing"}
	}

	endpoints := []string{provider.AntigravityBaseURL, provider.AntigravityDailyURL}
	if c.BaseURL != "" {
		endpoints = []string{c.BaseURL}
	}
	body := map[string]any{}
	if c.ProjectID != "" {
		body["project"] = c.ProjectID
	}
	bodyBytes, _ := json.Marshal(body)

	// 1. First attempt: retrieveUserQuotaSummary (provides weekly + 5h grouped pools)
	for _, ep := range endpoints {
		summaryURL := ep + "/v1internal:retrieveUserQuotaSummary"
		req, err := http.NewRequestWithContext(ctx, "POST", summaryURL, bytes.NewReader(bodyBytes))
		if err != nil {
			continue
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", provider.AntigravityUserAgent)
		// The quota CDN caches POST responses for ~20s unless this header (which the
		// upstream CLI also sends) opts out; otherwise a refresh shows pre-reset numbers.
		req.Header.Set("X-Goog-Cloud-Code-Hybrid-Quota-No-Cache", "true")

		resp, err := client.Do(req)
		if err != nil {
			continue
		}
		respBytes, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err == nil && resp.StatusCode == http.StatusOK {
			var summary AntigravityQuotaSummaryResponse
			if err := json.Unmarshal(respBytes, &summary); err == nil && len(summary.Groups) > 0 {
				quotas := clusterAntigravitySummary(summary)
				if len(quotas) > 0 {
					return QuotaResult{
						Plan:   "Google Code Assist",
						Quotas: quotas,
					}
				}
			}
		}
	}

	// 2. Second attempt: fetchAvailableModels, one row per advertised model window.
	//    This endpoint carries no pool identity, so no aggregate is synthesized.
	for _, ep := range endpoints {
		url := ep + "/v1internal:fetchAvailableModels"
		req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(bodyBytes))
		if err != nil {
			continue
		}

		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", provider.AntigravityUserAgent)

		resp, err := client.Do(req)
		if err != nil {
			continue
		}
		respBytes, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || resp.StatusCode != http.StatusOK {
			continue
		}

		var parsed AntigravityModelsResponse
		if err := json.Unmarshal(respBytes, &parsed); err != nil {
			continue
		}
		quotas := clusterAntigravityQuotas(parsed)
		if len(quotas) > 0 {
			return QuotaResult{
				Plan:   "Google Code Assist",
				Quotas: quotas,
			}
		}
	}
	return QuotaResult{
		Message: "Antigravity quota endpoint currently returned no active quota buckets",
	}
}

// clusterAntigravityQuotas turns the fallback endpoint's per-model windows into panel
// rows keyed by upstream model id: fetchAvailableModels names no pool, so no aggregate
// is synthesized. Upstream reports only a fraction and reset time, no request count.
func clusterAntigravityQuotas(parsed AntigravityModelsResponse) map[string]Quota {
	if len(parsed.Models) == 0 {
		return nil
	}

	quotas := make(map[string]Quota, len(parsed.Models))
	for id, m := range parsed.Models {
		// Skip upstream-flagged test endpoints and inline-completion anchors;
		// disabled entries carry no quotaInfo and drop out on the nil guard.
		if m.QuotaInfo == nil ||
			provider.AntigravityInternalEngine(m.IsInternal, m.APIProvider, m.RequiresLeadIn) {
			continue
		}

		remFrac := 1.0
		if m.QuotaInfo.RemainingFraction != nil {
			remFrac = *m.QuotaInfo.RemainingFraction
		}
		if m.QuotaInfo.IsExhausted {
			remFrac = 0.0
		}

		displayName := strings.TrimSpace(m.DisplayName)
		if displayName == "" {
			displayName = id
		}
		resetAt, resetSoon := antigravityReset(m.QuotaInfo.ResetTime)

		quotas[id] = Quota{
			DisplayName:         displayName,
			RemainingPercentage: remFrac * 100.0,
			ResetAt:             resetAt,
			ResetSoon:           resetSoon,
		}
	}
	return quotas
}

// clusterAntigravitySummary keys each row by the upstream bucket id and labels it
// with the upstream group name plus window token — never keyword-rewritten names,
// so upstream copy changes stay visible.
func clusterAntigravitySummary(summary AntigravityQuotaSummaryResponse) map[string]Quota {
	quotas := make(map[string]Quota, len(summary.Groups)*2)
	for _, g := range summary.Groups {
		for _, b := range g.Buckets {
			key := strings.ToLower(strings.TrimSpace(b.BucketID))
			if key == "" {
				continue // nothing stable to key or translate on
			}

			remFrac := 1.0
			if b.RemainingFraction != nil {
				remFrac = *b.RemainingFraction
			}
			resetAt, resetSoon := antigravityReset(b.ResetTime)

			quotas[uniqueQuotaKey(quotas, key)] = Quota{
				DisplayName:         antigravityBucketLabel(g, b),
				RemainingPercentage: remFrac * 100.0,
				ResetAt:             resetAt,
				ResetSoon:           resetSoon,
			}
		}
	}
	return quotas
}

// antigravityBucketLabel picks the most human upstream string available: group and
// window, then the bucket's own name, then bucket id plus window, so unknown pools still
// read as upstream text.
func antigravityBucketLabel(g AntigravityQuotaGroup, b AntigravityQuotaBucket) string {
	group := strings.TrimSpace(g.DisplayName)
	window := strings.TrimSpace(b.Window)
	bucket := strings.TrimSpace(b.BucketID)
	name := strings.TrimSpace(b.DisplayName)
	switch {
	case group != "" && window != "":
		return group + " · " + window
	case group != "":
		return group
	case name != "":
		return name
	case window != "":
		return bucket + " · " + window
	}
	return bucket
}

// uniqueQuotaKey keeps a repeated upstream bucket id from overwriting an earlier
// row: Google reuses window ids across plan tiers on some accounts.
func uniqueQuotaKey(quotas map[string]Quota, key string) string {
	if _, taken := quotas[key]; !taken {
		return key
	}
	for suffix := 2; ; suffix++ {
		candidate := key + "-" + strconv.Itoa(suffix)
		if _, taken := quotas[candidate]; !taken {
			return candidate
		}
	}
}

// antigravityReset normalizes an upstream reset stamp: an RFC3339 instant or a localized
// "resets soon" phrase. A past instant is reported as imminent, not as a future deadline.
func antigravityReset(raw string) (resetAt string, resetSoon bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", false
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC().Format(time.RFC3339), !t.After(time.Now())
		}
	}
	if raw == "即将重置" || strings.EqualFold(raw, "reset soon") || strings.EqualFold(raw, "resetting soon") {
		return "", true
	}
	return "", false
}
