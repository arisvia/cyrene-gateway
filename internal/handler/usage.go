package handler

import (
	"encoding/json"
	"net/http"
	"sort"
	"strconv"
	"time"

	"github.com/arisvia/cyrene-gateway/internal/db"
)

// usageStatsTTL bounds how stale the dashboard KPIs may be. Several open
// dashboards each refresh on every SSE event; without this the same multi-table
// aggregation runs dozens of times per second for an identical answer.
const usageStatsTTL = 2 * time.Second

type usageStatsEntry struct {
	payload []byte
	expires time.Time
}

// cachedUsageStats returns the serialized stats for a period, recomputing only
// when the entry is older than usageStatsTTL. It returns nil on a cache miss so
// the caller builds the payload itself.
func (s *Server) cachedUsageStats(period string) []byte {
	s.usageStatsMu.Lock()
	defer s.usageStatsMu.Unlock()
	entry, ok := s.usageStatsCache[period]
	if !ok || time.Now().After(entry.expires) {
		return nil
	}
	return entry.payload
}

func (s *Server) storeUsageStats(period string, payload []byte) {
	s.usageStatsMu.Lock()
	defer s.usageStatsMu.Unlock()
	if s.usageStatsCache == nil {
		s.usageStatsCache = make(map[string]usageStatsEntry)
	}
	s.usageStatsCache[period] = usageStatsEntry{payload: payload, expires: time.Now().Add(usageStatsTTL)}
}

// invalidateUsageStats drops every cached period. Used after a destructive
// maintenance action so the panels stop serving numbers for deleted rows
// instead of waiting out the TTL.
func (s *Server) invalidateUsageStats() {
	s.usageStatsMu.Lock()
	defer s.usageStatsMu.Unlock()
	s.usageStatsCache = nil
}

// handleUsageStats returns aggregated usage statistics.
func (s *Server) handleUsageStats(w http.ResponseWriter, r *http.Request) {
	period := r.URL.Query().Get("period")
	if period == "" {
		period = "7d"
	}

	if cached := s.cachedUsageStats(period); cached != nil {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Cyrene-Cache", "hit")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(cached)
		return
	}

	totalLifetime, _ := s.DB.GetTotalRequestsLifetime()
	last10, _ := s.DB.GetUsageLast10Minutes()

	stats := map[string]any{
		"totalRequestsLifetime": totalLifetime,
		"last10Minutes":         last10,
		"period":                period,
	}

	// One clock and cutoff govern all dimensions. Natural-day periods use UTC;
	// only 24h is a rolling window, whose totals cannot come from daily blobs.
	now := time.Now().UTC()
	today := now.Truncate(24 * time.Hour)
	var start time.Time
	switch period {
	case "today":
		start = today
	case "24h":
		start = now.Add(-24 * time.Hour)
	case "7d":
		start = today.AddDate(0, 0, -6)
	case "30d":
		start = today.AddDate(0, 0, -29)
	case "60d":
		start = today.AddDate(0, 0, -59)
	}
	var cutoffKey string
	if !start.IsZero() {
		cutoffKey = start.Format("2006-01-02")
	}
	history, err := s.DB.GetUsageSummary(start, now)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to get usage history summary"})
		return
	}
	days, err := s.DB.GetUsageDailyRange(cutoffKey)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to get usage data"})
		return
	}

	totalRequests := 0
	totalPrompt := 0
	totalCompletion := 0
	totalCached := 0
	totalFailed := 0
	totalCost := 0.0
	totalSubscriptionCost := 0.0
	totalUnpriced := 0
	byProvider := make(map[string]db.DayCounter)
	byModel := make(map[string]db.DayCounter)

	missingDates := make([]string, 0)
	for date, day := range days {
		if date > today.Format("2006-01-02") {
			continue
		}
		if day.Requests > history.RequestsByDay[date] {
			missingDates = append(missingDates, date)
		}
		totalRequests += day.Requests
		totalPrompt += day.PromptTokens
		totalCompletion += day.CompletionTokens
		totalCached += day.CachedTokens
		totalFailed += day.Failed
		totalCost += day.Cost
		totalSubscriptionCost += day.SubscriptionCost
		totalUnpriced += day.UnpricedRequests

		for k, v := range day.ByProvider {
			p := byProvider[k]
			p.Requests += v.Requests
			p.PromptTokens += v.PromptTokens
			p.CompletionTokens += v.CompletionTokens
			p.CachedTokens += v.CachedTokens
			p.Failed += v.Failed
			p.Cost += v.Cost
			p.SubscriptionCost += v.SubscriptionCost
			p.UnpricedRequests += v.UnpricedRequests
			byProvider[k] = p
		}
		for k, v := range day.ByModel {
			m := byModel[k]
			m.Requests += v.Requests
			m.PromptTokens += v.PromptTokens
			m.CompletionTokens += v.CompletionTokens
			m.CachedTokens += v.CachedTokens
			m.Failed += v.Failed
			m.Cost += v.Cost
			m.SubscriptionCost += v.SubscriptionCost
			m.UnpricedRequests += v.UnpricedRequests
			byModel[k] = m
		}
	}

	stats["totalsSource"] = "daily"
	if period == "24h" {
		totalRequests = history.Requests
		totalPrompt = history.PromptTokens
		totalCompletion = history.CompletionTokens
		totalCached = history.CachedTokens
		totalFailed = history.Failed
		totalCost = history.Cost
		totalSubscriptionCost = history.SubscriptionCost
		totalUnpriced = history.UnpricedRequests
		byProvider = history.ByProvider
		byModel = history.ByModel
		stats["totalsSource"] = "history"
	} else {
		// The basis split has to come from the rows, not the daily blob. A blob
		// written before this feature carries no subscriptionCost/unpricedRequests
		// key at all and decodes to 0, which the panel then reported as "$0.0000
		// spent" on the default 7d period — the exact "unmeasured looks free"
		// failure the split exists to prevent. History is already scanned for
		// every period, so this costs nothing extra.
		//
		// Max, not replace: the blob survives history pruning, so a pruned window
		// keeps the blob's own (possibly accurate) counts, while a legacy blob's
		// zeros lose to the rows. Both are estimates of the same quantity and
		// neither is additive.
		totalSubscriptionCost = max(totalSubscriptionCost, history.SubscriptionCost)
		totalUnpriced = max(totalUnpriced, history.UnpricedRequests)
		for k, v := range history.ByProvider {
			p := byProvider[k]
			p.SubscriptionCost = max(p.SubscriptionCost, v.SubscriptionCost)
			p.UnpricedRequests = max(p.UnpricedRequests, v.UnpricedRequests)
			byProvider[k] = p
		}
		for k, v := range history.ByModel {
			m := byModel[k]
			m.SubscriptionCost = max(m.SubscriptionCost, v.SubscriptionCost)
			m.UnpricedRequests = max(m.UnpricedRequests, v.UnpricedRequests)
			byModel[k] = m
		}
	}
	// For partial-day windows this is a conservative coverage warning, not an
	// invented missing count: pruned records cannot be assigned to keys or hours.
	sort.Strings(missingDates)
	stats["historyIncomplete"] = len(missingDates) > 0
	stats["historyMissingDates"] = missingDates
	stats["keyEndpointSource"] = "history"
	stats["totalRequests"] = totalRequests
	stats["totalPromptTokens"] = totalPrompt
	stats["totalCompletionTokens"] = totalCompletion
	// Cached and failed travel with the totals so the KPI row can show a hit
	// rate without summing the dimension maps client-side.
	stats["totalCachedTokens"] = totalCached
	stats["totalFailed"] = totalFailed
	stats["totalCost"] = totalCost
	// Split by basis so the panel can show what was actually spent separately
	// from what a subscription channel would have cost at list price, and can
	// say how many rows were never priced at all.
	stats["totalSubscriptionCost"] = totalSubscriptionCost
	stats["totalUnpricedRequests"] = totalUnpriced
	stats["byProvider"] = byProvider
	stats["byModel"] = byModel

	// Names ride alongside the ids so the panel can label keys without a second
	// lookup, and without the client ever receiving the secret.
	stats["keyNames"] = history.KeyNames
	stats["byKey"] = history.ByKey
	stats["byEndpoint"] = history.ByEndpoint
	stats["byClient"] = history.ByClient

	payload, err := json.Marshal(stats)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to encode usage stats"})
		return
	}
	s.storeUsageStats(period, payload)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(payload)
}

// handleUsageHistory returns raw usage history records.
func (s *Server) handleUsageHistory(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()

	limit, _ := strconv.Atoi(q.Get("limit"))
	offset, _ := strconv.Atoi(q.Get("offset"))

	filter := db.UsageFilter{
		Provider:  q.Get("provider"),
		Model:     q.Get("model"),
		StartDate: q.Get("startDate"),
		EndDate:   q.Get("endDate"),
		Limit:     limit,
		Offset:    offset,
	}

	entries, err := s.DB.GetUsageHistory(filter)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to get usage history"})
		return
	}

	if entries == nil {
		entries = []db.UsageEntry{}
	}

	writeJSON(w, http.StatusOK, entries)
}

// handleUsageChart returns chart data (tokens/cost per day or per hour).
func (s *Server) handleUsageChart(w http.ResponseWriter, r *http.Request) {
	period := r.URL.Query().Get("period")
	if period == "" {
		period = "7d"
	}

	var bucketCount int
	switch period {
	case "today":
		bucketCount = 24
	case "24h":
		bucketCount = 24
	case "7d":
		bucketCount = 7
	case "30d":
		bucketCount = 30
	case "60d":
		bucketCount = 60
	default:
		bucketCount = 7
	}

	if period == "today" || period == "24h" {
		// Hourly buckets from usage history
		now := time.Now().UTC()
		var startTime time.Time
		if period == "today" {
			startTime = time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
		} else {
			startTime = now.Add(-24 * time.Hour)
		}

		entries, err := s.DB.GetUsageHistory(db.UsageFilter{
			StartDate: startTime.Format(time.RFC3339),
			Limit:     10000,
		})
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to get chart data"})
			return
		}

		buckets := make([]map[string]any, bucketCount)
		for i := range buckets {
			buckets[i] = map[string]any{"label": startTime.Add(time.Duration(i) * time.Hour).Format("15:04"), "tokens": 0, "cost": 0.0}
		}

		for _, e := range entries {
			t, err := time.Parse(time.RFC3339, e.Timestamp)
			if err != nil {
				continue
			}
			idx := int(t.Sub(startTime).Hours())
			if idx >= 0 && idx < bucketCount {
				buckets[idx]["tokens"] = buckets[idx]["tokens"].(int) + e.PromptTokens + e.CompletionTokens
				buckets[idx]["cost"] = buckets[idx]["cost"].(float64) + e.Cost
			}
		}

		writeJSON(w, http.StatusOK, buckets)
		return
	}

	// Daily buckets from usageDaily
	now := time.Now().UTC()
	days, err := s.DB.GetUsageDailyRange(now.AddDate(0, 0, -(bucketCount - 1)).Format("2006-01-02"))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to get chart data"})
		return
	}

	buckets := make([]map[string]any, bucketCount)
	for i := range bucketCount {
		d := now.AddDate(0, 0, -(bucketCount - 1 - i))
		dateKey := d.Format("2006-01-02")
		label := d.Format("Jan 02")
		tokens := 0
		cost := 0.0
		if day, ok := days[dateKey]; ok {
			tokens = day.PromptTokens + day.CompletionTokens
			cost = day.Cost
		}
		buckets[i] = map[string]any{"label": label, "tokens": tokens, "cost": cost}
	}

	writeJSON(w, http.StatusOK, buckets)
}

// handleUsageRequestDetails returns paginated request details.
func (s *Server) handleUsageRequestDetails(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()

	page, _ := strconv.Atoi(q.Get("page"))
	pageSize, _ := strconv.Atoi(q.Get("pageSize"))

	filter := db.RequestDetailFilter{
		Provider:     q.Get("provider"),
		Model:        q.Get("model"),
		ConnectionID: q.Get("connectionId"),
		Status:       q.Get("status"),
		StartDate:    q.Get("startDate"),
		EndDate:      q.Get("endDate"),
		Page:         page,
		PageSize:     pageSize,
	}

	result, err := s.DB.GetRequestDetails(filter)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to get request details"})
		return
	}

	writeJSON(w, http.StatusOK, result)
}

// handleUsageRequestDetailByID returns a single request detail.
func (s *Server) handleUsageRequestDetailByID(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	detail, err := s.DB.GetRequestDetailByID(id)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "request detail not found"})
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	w.Write(detail)
}

// handleUsageLogs returns structured request logs with timing (from usageHistory).
func (s *Server) handleUsageLogs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()

	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit <= 0 || limit > 200 {
		limit = 50
	}

	filter := db.UsageFilter{
		Provider: q.Get("provider"),
		Model:    q.Get("model"),
		Limit:    limit,
	}

	entries, err := s.DB.GetUsageHistory(filter)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to get logs"})
		return
	}

	type LogEntry struct {
		Timestamp        string  `json:"timestamp"`
		Provider         string  `json:"provider"`
		Model            string  `json:"model"`
		Status           string  `json:"status"`
		Endpoint         string  `json:"endpoint"`
		PromptTokens     int     `json:"promptTokens"`
		CompletionTokens int     `json:"completionTokens"`
		Cost             float64 `json:"cost"`
	}

	logs := make([]LogEntry, 0, len(entries))
	for _, e := range entries {
		logs = append(logs, LogEntry{
			Timestamp:        e.Timestamp,
			Provider:         e.Provider,
			Model:            e.Model,
			PromptTokens:     e.PromptTokens,
			CompletionTokens: e.CompletionTokens,
			Cost:             e.Cost,
			Status:           e.Status,
			Endpoint:         e.Endpoint,
		})
	}

	writeJSON(w, http.StatusOK, map[string]any{"logs": logs, "count": len(logs)})
}

// ProviderUsageAggregate represents per-provider usage with quota overlay.
type ProviderUsageAggregate struct {
	Provider         string  `json:"provider"`
	Requests         int     `json:"requests"`
	PromptTokens     int     `json:"promptTokens"`
	CompletionTokens int     `json:"completionTokens"`
	Cost             float64 `json:"cost"`
	Connections      int     `json:"connections"`
	ActiveConns      int     `json:"activeConnections"`
	QuotaLimit       int     `json:"quotaLimit,omitempty"`
	QuotaUsed        int     `json:"quotaUsed,omitempty"`
	OverQuota        bool    `json:"overQuota,omitempty"`
}

// handleUsageProviders returns per-provider aggregate usage with quota overlay.
func (s *Server) handleUsageProviders(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("Expires", "0")
	period := r.URL.Query().Get("period")
	if period == "" {
		period = "7d"
	}

	var cutoffKey string
	switch period {
	case "24h", "today":
		cutoffKey = time.Now().UTC().Format("2006-01-02")
	case "7d":
		cutoffKey = time.Now().UTC().AddDate(0, 0, -6).Format("2006-01-02")
	case "30d":
		cutoffKey = time.Now().UTC().AddDate(0, 0, -29).Format("2006-01-02")
	case "60d":
		cutoffKey = time.Now().UTC().AddDate(0, 0, -59).Format("2006-01-02")
	default:
		cutoffKey = time.Now().UTC().AddDate(0, 0, -6).Format("2006-01-02")
	}

	days, err := s.DB.GetUsageDailyRange(cutoffKey)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to get provider usage"})
		return
	}

	// Aggregate by provider
	byProvider := make(map[string]*ProviderUsageAggregate)
	for _, day := range days {
		for name, counter := range day.ByProvider {
			agg := byProvider[name]
			if agg == nil {
				agg = &ProviderUsageAggregate{Provider: name}
				byProvider[name] = agg
			}
			agg.Requests += counter.Requests
			agg.PromptTokens += counter.PromptTokens
			agg.CompletionTokens += counter.CompletionTokens
			agg.Cost += counter.Cost
		}
	}

	// Overlay connection info and quota
	conns, _ := s.DB.ListConnections()
	connByProvider := make(map[string]int)
	activeByProvider := make(map[string]int)
	quotaByProvider := make(map[string]int)
	quotaUsedByProvider := make(map[string]int)

	for _, c := range conns {
		connByProvider[c.Provider]++
		if c.IsActive {
			activeByProvider[c.Provider]++
		}
		if c.Data.QuotaLimit > 0 {
			quotaByProvider[c.Provider] += c.Data.QuotaLimit
			quotaPeriod := c.Data.QuotaPeriod
			if quotaPeriod == "" {
				quotaPeriod = "daily"
			}
			quotaUsedByProvider[c.Provider] += s.DB.GetConnectionUsageCount(c.ID, quotaPeriod)
		}
	}

	for name, agg := range byProvider {
		agg.Connections = connByProvider[name]
		agg.ActiveConns = activeByProvider[name]
		if ql, ok := quotaByProvider[name]; ok && ql > 0 {
			agg.QuotaLimit = ql
			agg.QuotaUsed = quotaUsedByProvider[name]
			agg.OverQuota = agg.QuotaUsed >= ql
		}
	}

	// Also include providers with connections but no usage in period
	for provName, count := range connByProvider {
		if _, exists := byProvider[provName]; !exists {
			byProvider[provName] = &ProviderUsageAggregate{
				Provider:    provName,
				Connections: count,
				ActiveConns: activeByProvider[provName],
			}
		}
	}

	result := make([]ProviderUsageAggregate, 0, len(byProvider))
	for _, agg := range byProvider {
		result = append(result, *agg)
	}

	writeJSON(w, http.StatusOK, map[string]any{"providers": result, "period": period})
}
