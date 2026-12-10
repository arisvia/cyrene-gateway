package db

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// UsageEntry represents a row in usageHistory.
type UsageEntry struct {
	Endpoint         string  `json:"endpoint,omitempty"`
	Timestamp        string  `json:"timestamp"`
	Provider         string  `json:"provider"`
	Model            string  `json:"model"`
	ConnectionID     string  `json:"connectionId,omitempty"`
	APIKey           string  `json:"apiKey,omitempty"`
	Status           string  `json:"status"`
	Tokens           string  `json:"tokens,omitempty"`
	Meta             string  `json:"meta,omitempty"`
	ID               int64   `json:"id,omitempty"`
	PromptTokens     int     `json:"promptTokens"`
	CompletionTokens int     `json:"completionTokens"`
	Cost             float64 `json:"cost"`
}

// UsageFilter for querying usage history.
type UsageFilter struct {
	Provider  string
	Model     string
	StartDate string
	EndDate   string
	Limit     int
	Offset    int
}

// DayCounter is a per-dimension aggregation counter.
type DayCounter struct {
	Requests         int     `json:"requests"`
	PromptTokens     int     `json:"promptTokens"`
	CompletionTokens int     `json:"completionTokens"`
	Cost             float64 `json:"cost"`
	// CachedTokens is the prompt-side share the provider served from cache.
	// Already present in meta["cached_tokens"]; surfaced here so cache hit rate
	// can be aggregated without a schema change or a rescan of history.
	CachedTokens int `json:"cachedTokens,omitempty"`
	// Failed counts non-ok outcomes. Kept beside Requests so a success rate is
	// derivable without a second query.
	Failed int `json:"failed,omitempty"`
	// SubscriptionCost is the part of Cost that is a list-price equivalent on a
	// flat-fee channel rather than money spent. Tracked separately because a
	// total that mixes both is neither a spend figure nor a comparison figure.
	SubscriptionCost float64 `json:"subscriptionCost,omitempty"`
	// UnpricedRequests counts rows no rate card covered. They contribute 0 to
	// Cost, so without this the panel cannot tell "cheap" from "unmeasured".
	UnpricedRequests int `json:"unpricedRequests,omitempty"`
}

// DayData is the JSON blob stored in usageDaily.
type DayData struct {
	ByProvider       map[string]DayCounter `json:"byProvider"`
	ByModel          map[string]DayCounter `json:"byModel"`
	Requests         int                   `json:"requests"`
	PromptTokens     int                   `json:"promptTokens"`
	CompletionTokens int                   `json:"completionTokens"`
	CachedTokens     int                   `json:"cachedTokens,omitempty"`
	Failed           int                   `json:"failed,omitempty"`
	Cost             float64               `json:"cost"`
	SubscriptionCost float64               `json:"subscriptionCost,omitempty"`
	UnpricedRequests int                   `json:"unpricedRequests,omitempty"`
}

// SaveUsageEntry records a new event on every call, regardless of e.ID or equal content.
// History, daily aggregation and the lifetime counter are committed atomically.
func (d *DB) SaveUsageEntry(e *UsageEntry) error {
	if e.Timestamp == "" {
		e.Timestamp = time.Now().UTC().Format(time.RFC3339)
	}
	if e.Status == "" {
		e.Status = "ok"
	}
	if e.Tokens == "" {
		tokens := map[string]int{
			"prompt_tokens":     e.PromptTokens,
			"completion_tokens": e.CompletionTokens,
			"total_tokens":      e.PromptTokens + e.CompletionTokens,
		}
		b, _ := json.Marshal(tokens)
		e.Tokens = string(b)
	}
	if e.Meta == "" {
		e.Meta = "{}"
	}

	tx, err := d.conn.Begin()
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback()

	// Insert usage history
	_, err = tx.Exec(
		`INSERT INTO usageHistory (timestamp, provider, model, connectionId, apiKey, endpoint, promptTokens, completionTokens, cost, status, tokens, meta)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		e.Timestamp, e.Provider, e.Model, e.ConnectionID, e.APIKey, e.Endpoint,
		e.PromptTokens, e.CompletionTokens, e.Cost, e.Status, e.Tokens, e.Meta,
	)
	if err != nil {
		return fmt.Errorf("insert usage: %w", err)
	}

	// Update daily aggregation
	dateKey := dateKeyFromTimestamp(e.Timestamp)
	var dayDataStr string
	err = tx.QueryRow(`SELECT data FROM usageDaily WHERE dateKey = ?`, dateKey).Scan(&dayDataStr)

	var day DayData
	if err != nil && err != sql.ErrNoRows {
		return fmt.Errorf("query daily: %w", err)
	}
	if err == nil {
		if jsonErr := json.Unmarshal([]byte(dayDataStr), &day); jsonErr != nil {
			day = DayData{}
		}
	}

	addUsageToDay(&day, *e)

	dayBytes, _ := json.Marshal(day)
	_, err = tx.Exec(
		`INSERT INTO usageDaily (dateKey, data) VALUES (?, ?)
		 ON CONFLICT(dateKey) DO UPDATE SET data = excluded.data`,
		dateKey, string(dayBytes),
	)
	if err != nil {
		return fmt.Errorf("upsert daily: %w", err)
	}

	// Increment lifetime counter
	_, err = tx.Exec(
		`INSERT INTO _meta (key, value) VALUES ('totalRequestsLifetime', '1')
		 ON CONFLICT(key) DO UPDATE SET value = CAST(CAST(value AS INTEGER) + 1 AS TEXT)`,
	)
	if err != nil {
		return fmt.Errorf("increment lifetime: %w", err)
	}

	return tx.Commit()
}

func addUsageToDayWithCache(day *DayData, e UsageEntry, cachedTokens int) {
	if day.ByProvider == nil {
		day.ByProvider = make(map[string]DayCounter)
	}
	if day.ByModel == nil {
		day.ByModel = make(map[string]DayCounter)
	}
	day.Requests++
	day.PromptTokens += e.PromptTokens
	day.CompletionTokens += e.CompletionTokens
	day.CachedTokens += cachedTokens
	if e.Status != "" && e.Status != "ok" {
		day.Failed++
	}
	day.Cost += e.Cost
	sub, unpriced := priceBasisFromMeta(e.Meta, e.Cost)
	day.SubscriptionCost += sub
	if unpriced {
		day.UnpricedRequests++
	}
	if e.Provider != "" {
		day.ByProvider[e.Provider] = addUsageToCounterWithCache(day.ByProvider[e.Provider], e, cachedTokens)
	}
	modelKey := e.Model
	if e.Provider != "" {
		modelKey += "|" + e.Provider
	}
	day.ByModel[modelKey] = addUsageToCounterWithCache(day.ByModel[modelKey], e, cachedTokens)
}

func addUsageToDay(day *DayData, e UsageEntry) {
	addUsageToDayWithCache(day, e, cachedTokensFromMeta(e.Meta))
}

func addUsageToCounterWithCache(c DayCounter, e UsageEntry, cachedTokens int) DayCounter {
	c.Requests++
	c.PromptTokens += e.PromptTokens
	c.CompletionTokens += e.CompletionTokens
	c.Cost += e.Cost
	c.CachedTokens += cachedTokens
	if e.Status != "" && e.Status != "ok" {
		c.Failed++
	}
	sub, unpriced := priceBasisFromMeta(e.Meta, e.Cost)
	c.SubscriptionCost += sub
	if unpriced {
		c.UnpricedRequests++
	}
	return c
}

func addUsageToCounter(c DayCounter, e UsageEntry) DayCounter {
	return addUsageToCounterWithCache(c, e, cachedTokensFromMeta(e.Meta))
}

// cachedTokensFromMeta reads the prompt-cache hit count the handler recorded at
// request time. Rows written before cache tracking, or by providers that report
// no cache, simply contribute zero.
func cachedTokensFromMeta(meta string) int {
	if meta == "" {
		return 0
	}
	var m struct {
		CachedTokens int `json:"cached_tokens"`
	}
	if err := json.Unmarshal([]byte(meta), &m); err != nil {
		return 0
	}
	return m.CachedTokens
}

// priceBasisFromMeta reads the pricing basis the handler recorded and splits a
// row's cost accordingly: how much of it is a subscription-channel equivalent,
// and whether the row was priced at all.
//
// Rows written before pricing existed carry no basis and are reported as
// unpriced, which is what they are — their cost column is a zero value, not a
// measurement.
func priceBasisFromMeta(meta string, cost float64) (subscriptionCost float64, unpriced bool) {
	if meta == "" {
		return 0, true
	}
	var m struct {
		PriceBasis string `json:"price_basis"`
	}
	if err := json.Unmarshal([]byte(meta), &m); err != nil {
		return 0, true
	}
	switch m.PriceBasis {
	case "metered":
		return 0, false
	case "subscription_equivalent":
		return cost, false
	default:
		return 0, true
	}
}

const usageHistoryColumns = `id, timestamp, provider, model, connectionId, apiKey, endpoint, promptTokens, completionTokens, cost, status, tokens, meta`

// GetUsageHistory returns usage records with optional filters.
func (d *DB) GetUsageHistory(f UsageFilter) ([]UsageEntry, error) {
	var query strings.Builder
	query.WriteString(`SELECT ` + usageHistoryColumns + ` FROM usageHistory`)
	var conds []string
	var args []any

	if f.Provider != "" {
		conds = append(conds, "provider = ?")
		args = append(args, f.Provider)
	}
	if f.Model != "" {
		conds = append(conds, "model = ?")
		args = append(args, f.Model)
	}
	if f.StartDate != "" {
		conds = append(conds, "timestamp >= ?")
		args = append(args, f.StartDate)
	}
	if f.EndDate != "" {
		conds = append(conds, "timestamp <= ?")
		args = append(args, f.EndDate)
	}

	if len(conds) > 0 {
		for i, c := range conds {
			if i == 0 {
				query.WriteString(" WHERE " + c)
			} else {
				query.WriteString(" AND " + c)
			}
		}
	}

	query.WriteString(" ORDER BY id DESC")

	limit := f.Limit
	if limit <= 0 {
		limit = 100
	}
	query.WriteString(fmt.Sprintf(" LIMIT %d", limit))
	if f.Offset > 0 {
		query.WriteString(fmt.Sprintf(" OFFSET %d", f.Offset))
	}

	rows, err := d.conn.Query(query.String(), args...)
	if err != nil {
		return nil, err
	}
	return scanUsageHistory(rows)
}

func scanUsageHistory(rows *sql.Rows) ([]UsageEntry, error) {
	defer rows.Close()
	var entries []UsageEntry
	for rows.Next() {
		var e UsageEntry
		var provider, model, connID, apiKey, endpoint, tokens, meta sql.NullString
		if err := rows.Scan(&e.ID, &e.Timestamp, &provider, &model, &connID, &apiKey, &endpoint,
			&e.PromptTokens, &e.CompletionTokens, &e.Cost, &e.Status, &tokens, &meta); err != nil {
			return nil, err
		}
		e.Provider = provider.String
		e.Model = model.String
		e.ConnectionID = connID.String
		e.APIKey = apiKey.String
		e.Endpoint = endpoint.String
		e.Tokens = tokens.String
		e.Meta = meta.String
		entries = append(entries, e)
	}
	return entries, rows.Err()
}

// GetUsageDaily returns the aggregated day data for a date key (YYYY-MM-DD).
func (d *DB) GetUsageDaily(dateKey string) (*DayData, error) {
	var data string
	err := d.conn.QueryRow(`SELECT data FROM usageDaily WHERE dateKey = ?`, dateKey).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	var day DayData
	if err := json.Unmarshal([]byte(data), &day); err != nil {
		return nil, err
	}
	return &day, nil
}

// GetUsageDailyRange returns all daily records from cutoffKey onwards.
func (d *DB) GetUsageDailyRange(cutoffKey string) (map[string]DayData, error) {
	query := `SELECT dateKey, data FROM usageDaily`
	var args []any
	if cutoffKey != "" {
		query += ` WHERE dateKey >= ?`
		args = append(args, cutoffKey)
	}

	rows, err := d.conn.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	result := make(map[string]DayData)
	for rows.Next() {
		var dateKey, data string
		if err := rows.Scan(&dateKey, &data); err != nil {
			return nil, err
		}
		var day DayData
		if err := json.Unmarshal([]byte(data), &day); err != nil {
			continue
		}
		result[dateKey] = day
	}
	return result, rows.Err()
}

// GetUsageLast10Minutes returns per-minute buckets for the last 10 minutes.
func (d *DB) GetUsageLast10Minutes() ([]map[string]any, error) {
	now := time.Now().UTC()
	currentMinute := now.Truncate(time.Minute)
	tenMinAgo := currentMinute.Add(-9 * time.Minute)

	rows, err := d.conn.Query(
		`SELECT timestamp, promptTokens, completionTokens, cost FROM usageHistory WHERE timestamp >= ? AND timestamp <= ?`,
		tenMinAgo.Format(time.RFC3339), now.Format(time.RFC3339),
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	// Build 10 buckets
	buckets := make([]map[string]any, 10)
	bucketMap := make(map[int64]int) // minute epoch → bucket index
	for i := range 10 {
		ts := currentMinute.Add(time.Duration(i-9) * time.Minute)
		epoch := ts.Unix() / 60
		bucketMap[epoch] = i
		buckets[i] = map[string]any{
			"requests":         0,
			"promptTokens":     0,
			"completionTokens": 0,
			"cost":             0.0,
		}
	}

	for rows.Next() {
		var ts string
		var prompt, completion int
		var cost float64
		if err := rows.Scan(&ts, &prompt, &completion, &cost); err != nil {
			continue
		}
		t, err := time.Parse(time.RFC3339, ts)
		if err != nil {
			continue
		}
		minuteEpoch := t.Unix() / 60
		if idx, ok := bucketMap[minuteEpoch]; ok {
			buckets[idx]["requests"] = buckets[idx]["requests"].(int) + 1
			buckets[idx]["promptTokens"] = buckets[idx]["promptTokens"].(int) + prompt
			buckets[idx]["completionTokens"] = buckets[idx]["completionTokens"].(int) + completion
			buckets[idx]["cost"] = buckets[idx]["cost"].(float64) + cost
		}
	}
	return buckets, nil
}

// GetTotalRequestsLifetime returns the lifetime request counter.
func (d *DB) GetTotalRequestsLifetime() (int64, error) {
	var val string
	err := d.conn.QueryRow(`SELECT value FROM _meta WHERE key = 'totalRequestsLifetime'`).Scan(&val)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	var n int64
	fmt.Sscanf(val, "%d", &n)
	return n, nil
}

// GetConnectionUsageCount returns the number of requests for a connection within a period.
// Period can be "daily", "weekly", or "monthly".
func (d *DB) GetConnectionUsageCount(connectionID string, period string) int {
	now := time.Now().UTC()
	var cutoff time.Time
	switch period {
	case "weekly":
		cutoff = now.AddDate(0, 0, -7)
	case "monthly":
		cutoff = now.AddDate(0, -1, 0)
	default: // daily
		cutoff = time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	}

	var count int
	err := d.conn.QueryRow(
		`SELECT COUNT(*) FROM usageHistory WHERE connectionId = ? AND timestamp >= ?`,
		connectionID, cutoff.Format(time.RFC3339),
	).Scan(&count)
	if err != nil {
		return 0
	}
	return count
}

// GetConnectionUsageTokens returns total tokens used by a connection within a period.
func (d *DB) GetConnectionUsageTokens(connectionID string, period string) (prompt, completion int) {
	now := time.Now().UTC()
	var cutoff time.Time
	switch period {
	case "weekly":
		cutoff = now.AddDate(0, 0, -7)
	case "monthly":
		cutoff = now.AddDate(0, -1, 0)
	default: // daily
		cutoff = time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	}

	err := d.conn.QueryRow(
		`SELECT COALESCE(SUM(promptTokens),0), COALESCE(SUM(completionTokens),0) FROM usageHistory WHERE connectionId = ? AND timestamp >= ?`,
		connectionID, cutoff.Format(time.RFC3339),
	).Scan(&prompt, &completion)
	if err != nil {
		return 0, 0
	}
	return prompt, completion
}

// GetUsageSummary aggregates retained history without a pagination limit. Day counts
// cover the entire first UTC day so callers can detect missing/pruned history.
// They do not imply that the missing events fall inside a partial-day window.
type UsageSummary struct {
	DayData
	ByKey         map[string]DayCounter
	ByEndpoint    map[string]DayCounter
	ByClient      map[string]DayCounter
	RequestsByDay map[string]int
	// ClientVersions counts requests per observed version, nested under the
	// client name so the breakdown can stay one row per tool.
	ClientVersions map[string]map[string]int
	// KeyNames maps the dispatching key id to the name recorded at request
	// time. Rows list keys by name instead of by secret fragment.
	KeyNames map[string]string
}

type parsedUsageMeta struct {
	KeyID         string `json:"key_id"`
	KeyName       string `json:"key_name"`
	Client        string `json:"client"`
	ClientVersion string `json:"client_version"`
	CachedTokens  int    `json:"cached_tokens"`
}

func (d *DB) GetUsageSummary(start, end time.Time) (*UsageSummary, error) {
	query := `SELECT timestamp, COALESCE(provider,''), COALESCE(model,''),
		COALESCE(apiKey,''), COALESCE(endpoint,''), promptTokens, completionTokens, cost, COALESCE(status,''), COALESCE(meta,'') FROM usageHistory WHERE 1=1`
	var args []any
	var dayStart time.Time
	if !start.IsZero() {
		dayStart = start.UTC().Truncate(24 * time.Hour)
		// Widen string bounds by 24h so RFC3339 offsets (-12:00..+14:00) stay covered
		// while letting SQLite use idx_usage_history_ts; Go filters exact boundaries below.
		query += ` AND timestamp >= ?`
		args = append(args, dayStart.Add(-24*time.Hour).Format(time.RFC3339))
	}
	if !end.IsZero() {
		query += ` AND timestamp <= ?`
		args = append(args, end.UTC().Add(24*time.Hour).Format(time.RFC3339Nano))
	}
	rows, err := d.conn.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := &UsageSummary{
		DayData: DayData{ByProvider: make(map[string]DayCounter), ByModel: make(map[string]DayCounter)},
		ByKey:   make(map[string]DayCounter), ByEndpoint: make(map[string]DayCounter), ByClient: make(map[string]DayCounter), RequestsByDay: make(map[string]int),
		ClientVersions: make(map[string]map[string]int), KeyNames: make(map[string]string),
	}
	for rows.Next() {
		var e UsageEntry
		if err := rows.Scan(&e.Timestamp, &e.Provider, &e.Model, &e.APIKey, &e.Endpoint, &e.PromptTokens, &e.CompletionTokens, &e.Cost, &e.Status, &e.Meta); err != nil {
			return nil, err
		}
		ts, err := time.Parse(time.RFC3339, e.Timestamp)
		if err != nil {
			return nil, fmt.Errorf("invalid usage timestamp %q: %w", e.Timestamp, err)
		}
		if (!dayStart.IsZero() && ts.Before(dayStart)) || (!end.IsZero() && ts.After(end)) {
			continue
		}
		result.RequestsByDay[ts.UTC().Format("2006-01-02")]++
		if !start.IsZero() && ts.Before(start) {
			continue
		}
		var meta parsedUsageMeta
		if e.Meta != "" {
			_ = json.Unmarshal([]byte(e.Meta), &meta)
		}
		addUsageToDayWithCache(&result.DayData, e, meta.CachedTokens)
		// Group on the key id when we have one; legacy rows predate the field and
		// keep grouping by their stored secret so history does not split.
		key, endpoint := e.APIKey, e.Endpoint
		if meta.KeyID != "" {
			key = meta.KeyID
			if meta.KeyName != "" {
				result.KeyNames[meta.KeyID] = meta.KeyName
			}
		}
		if key == "" {
			key = "default"
		}
		if endpoint == "" {
			endpoint = "other"
		}
		result.ByKey[key] = addUsageToCounterWithCache(result.ByKey[key], e, meta.CachedTokens)
		result.ByEndpoint[endpoint] = addUsageToCounterWithCache(result.ByEndpoint[endpoint], e, meta.CachedTokens)
		client := meta.Client
		if client == "" {
			client = "unknown"
		}
		result.ByClient[client] = addUsageToCounterWithCache(result.ByClient[client], e, meta.CachedTokens)
		// Versions are tracked per client but never split the grouping: a dozen
		// CLI patch releases must not become a dozen rows in the breakdown.
		if meta.ClientVersion != "" {
			if result.ClientVersions[client] == nil {
				result.ClientVersions[client] = make(map[string]int)
			}
			result.ClientVersions[client][meta.ClientVersion]++
		}
	}
	return result, rows.Err()
}

func dateKeyFromTimestamp(ts string) string {
	t, err := time.Parse(time.RFC3339, ts)
	if err != nil {
		return time.Now().UTC().Format("2006-01-02")
	}
	return t.UTC().Format("2006-01-02")
}

// KeyTokensSince sums prompt+completion tokens attributed to a key since start.
// Rows group on meta.key_id when present (the stable id) and fall back to the
// stored secret for legacy rows, mirroring GetUsageSummary's key grouping. The
// timestamp bound is widened 24h for RFC3339 offsets then filtered exactly in
// Go, the same pattern GetUsageSummary uses.
func (d *DB) KeyTokensSince(keyID, keySecret string, start time.Time) (int, error) {
	if keyID == "" && keySecret == "" {
		return 0, nil
	}
	dayStart := start.UTC().Truncate(24 * time.Hour)
	rows, err := d.conn.Query(
		`SELECT timestamp, promptTokens, completionTokens, COALESCE(apiKey,''), COALESCE(meta,'')
		 FROM usageHistory WHERE timestamp >= ?`,
		dayStart.Add(-24*time.Hour).Format(time.RFC3339),
	)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	total := 0
	for rows.Next() {
		var ts string
		var prompt, completion int
		var apiKey, metaRaw string
		if err := rows.Scan(&ts, &prompt, &completion, &apiKey, &metaRaw); err != nil {
			return 0, err
		}
		parsed, err := time.Parse(time.RFC3339, ts)
		if err != nil || parsed.Before(start) {
			continue
		}
		groupKey := apiKey
		if metaRaw != "" {
			var meta parsedUsageMeta
			if json.Unmarshal([]byte(metaRaw), &meta) == nil && meta.KeyID != "" {
				groupKey = meta.KeyID
			}
		}
		if (keyID != "" && groupKey == keyID) || (keySecret != "" && groupKey == keySecret) {
			total += prompt + completion
		}
	}
	return total, rows.Err()
}
