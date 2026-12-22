package storage

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"

	"cpa-usage-stats/internal/model"
)

const (
	timeLayout = "2006-01-02 15:04:05.000"
	// schemaVersion is the table layout this build writes. Adding a column or
	// an index does NOT require a bump: ensureSchema applies those additively on
	// every open. Bump it only for a change ALTER TABLE cannot express (column
	// type or meaning, dropping a column). A database reporting a higher version
	// than this constant was written by a newer plugin and is refused rather
	// than silently rebuilt.
	schemaVersion = 1
	// Upstream error pages can be large HTML documents; keep enough to debug.
	maxFailureBody = 4 << 10
	// Response headers for failed requests; filtered and capped to avoid database bloat.
	maxFailureHeaders = 2 << 10
	// Extracted error type strings are short identifiers (rate_limit_error).
	maxErrorType = 64
)

// errorTypeKeys are the JSON paths upstream APIs use for a machine-readable
// error identifier, in priority order.
var errorTypeKeys = []string{
	"$.error.type",
	"$.error.code",
	"$.response.error.type",
	"$.response.error.code",
	"$.interaction.error.type",
	"$.interaction.error.code",
	"$.type",
	"$.code",
}

// errorStatusKeys are fallback JSON paths for Google RPC status strings when
// no error.type / error.code string or google.rpc.ErrorInfo reason is present.
var errorStatusKeys = []string{
	"$.error.status",
	"$.response.error.status",
	"$.interaction.error.status",
	"$.status",
}

// extractErrorType pulls a short machine-readable error identifier out of an
// upstream failure body. Upstream error shapes vary (OpenAI/Anthropic nest it
// under "error", Google RPC uses numeric error.code + error.status + details[]
// or wraps the object in a single/multi-element JSON array or response.error,
// Azure keeps it flat), so several paths are probed.
// It returns "" when the body is not a JSON object/array or carries no identifier.
func extractErrorType(body string) string {
	trimmed := strings.TrimSpace(body)
	var parsed map[string]any
	switch {
	case strings.HasPrefix(trimmed, "{"):
		if err := json.Unmarshal([]byte(trimmed), &parsed); err != nil {
			return ""
		}
	case strings.HasPrefix(trimmed, "["):
		var items []any
		if err := json.Unmarshal([]byte(trimmed), &items); err != nil {
			return ""
		}
		for _, item := range items {
			obj, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if hasNonEmptyErrorObject(obj) {
				parsed = obj
				break
			}
			if parsed == nil {
				parsed = obj
			}
		}
		if parsed == nil {
			return ""
		}
	default:
		return ""
	}
	for _, path := range errorTypeKeys {
		value, ok := resolveString(parsed, strings.Split(strings.TrimPrefix(path, "$."), "."))
		if !ok || value == "" {
			continue
		}
		return value[:min(len(value), maxErrorType)]
	}
	if reason := extractGoogleErrorReason(parsed); reason != "" {
		return reason[:min(len(reason), maxErrorType)]
	}
	for _, path := range errorStatusKeys {
		value, ok := resolveString(parsed, strings.Split(strings.TrimPrefix(path, "$."), "."))
		if !ok || value == "" {
			continue
		}
		return value[:min(len(value), maxErrorType)]
	}
	return ""
}

func hasNonEmptyErrorObject(parsed map[string]any) bool {
	for _, errObj := range []map[string]any{
		asMap(parsed["error"]),
		asMap(asMap(parsed["response"])["error"]),
		asMap(asMap(parsed["interaction"])["error"]),
	} {
		if len(errObj) == 0 {
			continue
		}
		for _, key := range []string{"type", "status", "message"} {
			if s, ok := errObj[key].(string); ok && strings.TrimSpace(s) != "" {
				return true
			}
		}
		switch code := errObj["code"].(type) {
		case string:
			if strings.TrimSpace(code) != "" {
				return true
			}
		case float64:
			if code != 0 {
				return true
			}
		}
		if details, ok := errObj["details"].([]any); ok && len(details) > 0 {
			return true
		}
	}
	if details, ok := parsed["details"].([]any); ok && len(details) > 0 {
		return true
	}
	return false
}

func asMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

// extractGoogleErrorReason inspects Google RPC error.details[],
// response.error.details[], and top-level details[] for an ErrorInfo reason
// (such as TOS_VIOLATION, TOS_VIOLATION_CONTACT_SUPPORT, or RATE_LIMIT_EXCEEDED).
func extractGoogleErrorReason(parsed map[string]any) string {
	var detailSlices [][]any
	if errObj := asMap(parsed["error"]); errObj != nil {
		if details, ok := errObj["details"].([]any); ok {
			detailSlices = append(detailSlices, details)
		}
	}
	if respObj := asMap(parsed["response"]); respObj != nil {
		if errObj := asMap(respObj["error"]); errObj != nil {
			if details, ok := errObj["details"].([]any); ok {
				detailSlices = append(detailSlices, details)
			}
		}
	}
	if interactionObj := asMap(parsed["interaction"]); interactionObj != nil {
		if errObj := asMap(interactionObj["error"]); errObj != nil {
			if details, ok := errObj["details"].([]any); ok {
				detailSlices = append(detailSlices, details)
			}
		}
	}
	if details, ok := parsed["details"].([]any); ok {
		detailSlices = append(detailSlices, details)
	}
	fallback := ""
	for _, details := range detailSlices {
		for _, item := range details {
			detail, ok := item.(map[string]any)
			if !ok {
				continue
			}
			reason, _ := detail["reason"].(string)
			reason = strings.TrimSpace(reason)
			if reason == "" {
				continue
			}
			if typ, _ := detail["@type"].(string); strings.HasSuffix(typ, "google.rpc.ErrorInfo") {
				return reason
			}
			if fallback == "" {
				fallback = reason
			}
		}
	}
	return fallback
}

// resolveString walks a parsed JSON object along path segments.
func resolveString(current any, segments []string) (string, bool) {
	for _, segment := range segments {
		object, ok := current.(map[string]any)
		if !ok {
			return "", false
		}
		current, ok = object[segment]
		if !ok {
			return "", false
		}
	}
	value, ok := current.(string)
	return strings.TrimSpace(value), ok
}

func serializeFailureHeaders(failed bool, headers http.Header) string {
	if !failed || len(headers) == 0 {
		return ""
	}
	filtered := make(map[string][]string)
	for k, vals := range headers {
		lower := strings.ToLower(k)
		if lower == "authorization" || lower == "proxy-authorization" || lower == "cookie" || lower == "set-cookie" {
			continue
		}
		cleanVals := make([]string, 0, len(vals))
		for _, v := range vals {
			if len(v) > 256 {
				v = v[:256] + "..."
			}
			cleanVals = append(cleanVals, v)
		}
		filtered[k] = cleanVals
	}
	if len(filtered) == 0 {
		return ""
	}
	b, err := json.Marshal(filtered)
	if err != nil || len(b) > maxFailureHeaders {
		return ""
	}
	return string(b)
}

// Storage handles SQLite persistent storage.
type Storage struct {
	db     *sql.DB
	dbPath string
	mu     sync.RWMutex
}

// New creates and initializes a SQLite storage instance.
func New(dbPath string) (*Storage, error) {
	// WAL + NORMAL sync for write throughput. _timezone=Local makes the driver
	// parse the zone-less DATETIME text back as server-local time (default is UTC).
	dsn := fmt.Sprintf("%s?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)&_timezone=Local", dbPath)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite db: %w", err)
	}

	// Connection pool tuning for embedded SQLite
	db.SetMaxOpenConns(1) // Single writer safe for WAL
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0)

	s := &Storage{db: db, dbPath: dbPath}
	if err := s.ensureSchema(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("init sqlite schema: %w", err)
	}

	return s, nil
}

// Close closes the underlying database.
func (s *Storage) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db != nil {
		return s.db.Close()
	}
	return nil
}

// tableColumns is the full usage_records layout in creation order, and the
// single source of truth for it. ensureSchema creates the table from this list
// and appends any column a pre-existing table lacks, so adding a field is a
// one-line change here. A column added later must be nullable or carry a
// DEFAULT: SQLite refuses ALTER TABLE ADD COLUMN for NOT NULL without default.
var tableColumns = []struct{ name, ddl string }{
	{"id", "INTEGER PRIMARY KEY AUTOINCREMENT"},
	{"request_id", "TEXT NOT NULL"},
	{"trace_id", "TEXT"},
	{"selection_id", "TEXT"},
	{"session_id", "TEXT"},
	{"parent_session_id", "TEXT"},
	{"provider", "TEXT"},
	{"base_url", "TEXT"},
	{"executor_type", "TEXT"},
	{"model", "TEXT"},
	{"response_model", "TEXT"},
	{"alias", "TEXT"},
	{"api_key", "TEXT"},
	{"is_native_key", "INTEGER NOT NULL DEFAULT 0"},
	{"access_provider", "TEXT"},
	{"auth_id", "TEXT"},
	{"auth_index", "TEXT"},
	{"account_id", "TEXT"},
	{"auth_type", "TEXT"},
	{"source", "TEXT"},
	{"reasoning_effort", "TEXT"},
	{"service_tier", "TEXT"},
	{"effective_service_tier", "TEXT"},
	{"response_service_tier", "TEXT"},
	{"stream", "INTEGER NOT NULL DEFAULT 0"},
	{"generate", "INTEGER NOT NULL DEFAULT 1"},
	{"requested_at", "DATETIME NOT NULL"},
	{"latency_ms", "INTEGER NOT NULL DEFAULT 0"},
	{"ttft_ms", "INTEGER NOT NULL DEFAULT 0"},
	{"failed", "INTEGER NOT NULL DEFAULT 0"},
	{"status_code", "INTEGER NOT NULL DEFAULT 0"},
	{"error_type", "TEXT"},
	{"failure_body", "TEXT"},
	{"response_headers", "TEXT"},
	{"input_tokens", "INTEGER NOT NULL DEFAULT 0"},
	{"output_tokens", "INTEGER NOT NULL DEFAULT 0"},
	{"reasoning_tokens", "INTEGER NOT NULL DEFAULT 0"},
	{"cached_tokens", "INTEGER NOT NULL DEFAULT 0"},
	{"cache_read_tokens", "INTEGER NOT NULL DEFAULT 0"},
	{"cache_creation_tokens", "INTEGER NOT NULL DEFAULT 0"},
	// Cache write TTL split stays NULL when the upstream sends no breakdown.
	{"cache_creation_5m_tokens", "INTEGER"},
	{"cache_creation_1h_tokens", "INTEGER"},
	{"total_tokens", "INTEGER NOT NULL DEFAULT 0"},
	// Modality counters stay NULL when the upstream sends no breakdown.
	{"text_input_tokens", "INTEGER"},
	{"image_input_tokens", "INTEGER"},
	{"audio_input_tokens", "INTEGER"},
	{"video_input_tokens", "INTEGER"},
	{"file_input_tokens", "INTEGER"},
	{"cached_text_tokens", "INTEGER"},
	{"cached_image_tokens", "INTEGER"},
	{"cached_audio_tokens", "INTEGER"},
	{"text_output_tokens", "INTEGER"},
	{"image_output_tokens", "INTEGER"},
	{"audio_output_tokens", "INTEGER"},
	// Upstream-metered usage measurements serialized as JSON array when present.
	{"measurements", "TEXT"},
}

// tableIndexes are applied on every open. requested_at leads every range query;
// the composites cover the common "recent failures" and "group by model within
// a range" access patterns.
var tableIndexes = []string{
	`CREATE INDEX IF NOT EXISTS idx_usage_requested_at ON usage_records(requested_at DESC)`,
	`CREATE INDEX IF NOT EXISTS idx_usage_model ON usage_records(model, requested_at)`,
	`CREATE INDEX IF NOT EXISTS idx_usage_provider ON usage_records(provider, requested_at)`,
	`CREATE INDEX IF NOT EXISTS idx_usage_api_key ON usage_records(api_key, requested_at)`,
	`CREATE INDEX IF NOT EXISTS idx_usage_session ON usage_records(session_id)`,
	`CREATE INDEX IF NOT EXISTS idx_usage_auth ON usage_records(auth_id, auth_index)`,
	`CREATE INDEX IF NOT EXISTS idx_usage_account_id ON usage_records(account_id)`,
	`CREATE INDEX IF NOT EXISTS idx_usage_failed ON usage_records(failed, status_code) WHERE failed = 1`,
}

// ensureSchema brings the database up to the layout this build expects. It is
// idempotent and additive: a fresh database is created from tableColumns, and a
// pre-existing one has only the columns and indexes it is missing added, so
// accumulated statistics survive plugin upgrades.
func (s *Storage) ensureSchema() error {
	var version int
	if err := s.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return fmt.Errorf("read user_version: %w", err)
	}
	// A newer database was written by a newer plugin. Its extra columns and
	// any layout change we cannot express additively mean we must not touch it.
	if version > schemaVersion {
		return fmt.Errorf("database schema v%d is newer than this plugin supports (v%d): upgrade the plugin", version, schemaVersion)
	}

	defs := make([]string, len(tableColumns))
	for i, c := range tableColumns {
		defs[i] = c.name + " " + c.ddl
	}
	if _, err := s.db.Exec("CREATE TABLE IF NOT EXISTS usage_records (" + strings.Join(defs, ", ") + ")"); err != nil {
		return fmt.Errorf("create table: %w", err)
	}

	existing, err := s.existingColumns()
	if err != nil {
		return err
	}
	for _, c := range tableColumns {
		if existing[c.name] {
			continue
		}
		if _, err := s.db.Exec("ALTER TABLE usage_records ADD COLUMN " + c.name + " " + c.ddl); err != nil {
			return fmt.Errorf("add column %s: %w", c.name, err)
		}
	}
	for _, idx := range tableIndexes {
		if _, err := s.db.Exec(idx); err != nil {
			return fmt.Errorf("create index: %w", err)
		}
	}

	if version != schemaVersion {
		if _, err := s.db.Exec("PRAGMA user_version = " + fmt.Sprint(schemaVersion)); err != nil {
			return fmt.Errorf("set user_version: %w", err)
		}
	}
	return nil
}

// existingColumns lists the columns currently present on usage_records.
func (s *Storage) existingColumns() (map[string]bool, error) {
	rows, err := s.db.Query("SELECT name FROM pragma_table_info('usage_records')")
	if err != nil {
		return nil, fmt.Errorf("read table info: %w", err)
	}
	defer rows.Close()

	columns := make(map[string]bool, len(tableColumns))
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, fmt.Errorf("scan table info: %w", err)
		}
		columns[name] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate table info: %w", err)
	}
	return columns, nil
}

// InsertBatch inserts multiple usage records in a single transaction.
func (s *Storage) InsertBatch(records []model.UsageRecord) error {
	if len(records) == 0 {
		return nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.Prepare(`
		INSERT INTO usage_records (
			request_id, trace_id, selection_id, session_id, parent_session_id, provider, base_url,
			executor_type, model, response_model, alias, api_key, is_native_key, access_provider,
			auth_id, auth_index, account_id, auth_type, source,
			reasoning_effort, service_tier, effective_service_tier, response_service_tier,
			stream, generate, requested_at, latency_ms, ttft_ms,
			failed, status_code, error_type, failure_body, response_headers,
			input_tokens, output_tokens, reasoning_tokens,
			cached_tokens, cache_read_tokens, cache_creation_tokens,
			cache_creation_5m_tokens, cache_creation_1h_tokens, total_tokens,
			text_input_tokens, image_input_tokens, audio_input_tokens, video_input_tokens, file_input_tokens,
			cached_text_tokens, cached_image_tokens, cached_audio_tokens,
			text_output_tokens, image_output_tokens, audio_output_tokens, measurements
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`)
	if err != nil {
		return fmt.Errorf("prepare insert: %w", err)
	}
	defer stmt.Close()

	for _, r := range records {
		reqAt := r.RequestedAt
		if reqAt.IsZero() {
			reqAt = time.Now()
		}
		failureBody := r.Failure.Body
		if len(failureBody) > maxFailureBody {
			failureBody = strings.ToValidUTF8(failureBody[:maxFailureBody], "")
		}
		// The error identifier is extracted at write time so failure grouping
		// stays a plain indexed GROUP BY instead of a JSON scan per query.
		errorType := ""
		if r.Failed {
			errorType = extractErrorType(failureBody)
		}

		_, err := stmt.Exec(
			r.RequestID,
			r.TraceID,
			r.SelectionID,
			r.SessionID,
			r.ParentSessionID,
			r.Provider,
			r.BaseURL,
			r.ExecutorType,
			r.Model,
			r.ResponseModel,
			r.Alias,
			r.APIKey,
			r.IsNativeKey,
			r.AccessProvider,
			r.AuthID,
			r.AuthIndex,
			r.AccountID,
			r.AuthType,
			r.Source,
			r.ReasoningEffort,
			r.ServiceTier,
			r.EffectiveServiceTier,
			r.ResponseServiceTier,
			r.Stream,
			r.Generate,
			// Stored as server-local wall time so day/hour buckets match the
			// time ranges computed in handler.
			reqAt.Local().Format(timeLayout),
			r.Latency.Milliseconds(),
			r.TTFT.Milliseconds(),
			r.Failed,
			r.Failure.StatusCode,
			errorType,
			failureBody,
			serializeFailureHeaders(r.Failed, r.ResponseHeaders),
			r.Detail.InputTokens,
			r.Detail.OutputTokens,
			r.Detail.ReasoningTokens,
			r.Detail.CachedTokens,
			r.Detail.CacheReadTokens,
			r.Detail.CacheCreationTokens,
			r.Detail.CacheCreation5mTokens,
			r.Detail.CacheCreation1hTokens,
			r.Detail.TotalTokens,
			r.Detail.TextInputTokens,
			r.Detail.ImageInputTokens,
			r.Detail.AudioInputTokens,
			r.Detail.VideoInputTokens,
			r.Detail.FileInputTokens,
			r.Detail.CachedTextTokens,
			r.Detail.CachedImageTokens,
			r.Detail.CachedAudioTokens,
			r.Detail.TextOutputTokens,
			r.Detail.ImageOutputTokens,
			r.Detail.AudioOutputTokens,
			serializeMeasurements(r.Detail.Measurements),
		)
		if err != nil {
			return fmt.Errorf("exec insert: %w", err)
		}
	}

	return tx.Commit()
}

func buildWhere(filter model.UsageFilter) (string, []interface{}) {
	var clauses []string
	var args []interface{}

	if filter.StartTime != nil {
		clauses = append(clauses, "requested_at >= ?")
		args = append(args, filter.StartTime.Format(timeLayout))
	}
	if filter.EndTime != nil {
		clauses = append(clauses, "requested_at < ?")
		args = append(args, filter.EndTime.Format(timeLayout))
	}
	if filter.Model != "" {
		clauses = append(clauses, "model = ?")
		args = append(args, filter.Model)
	}
	if filter.Provider != "" {
		clauses = append(clauses, "provider = ?")
		args = append(args, filter.Provider)
	}
	if filter.APIKey != "" {
		clauses = append(clauses, "api_key = ?")
		args = append(args, filter.APIKey)
	}
	if filter.AuthID != "" {
		clauses = append(clauses, "auth_id = ?")
		args = append(args, filter.AuthID)
	}
	if filter.AccountID != "" {
		clauses = append(clauses, "account_id = ?")
		args = append(args, filter.AccountID)
	}
	if filter.Session != "" {
		clauses = append(clauses, "session_id = ?")
		args = append(args, filter.Session)
	}
	if filter.Failed != nil {
		if *filter.Failed {
			clauses = append(clauses, "failed = 1")
		} else {
			clauses = append(clauses, "failed = 0")
		}
	}
	if filter.Keyword != "" {
		kw := "%" + filter.Keyword + "%"
		clauses = append(clauses, "(request_id LIKE ? OR trace_id LIKE ? OR selection_id LIKE ? OR session_id LIKE ? OR account_id LIKE ? OR model LIKE ? OR alias LIKE ? OR api_key LIKE ? OR failure_body LIKE ?)")
		args = append(args, kw, kw, kw, kw, kw, kw, kw, kw, kw)
	}

	where := ""
	if len(clauses) > 0 {
		where = "WHERE " + strings.Join(clauses, " AND ")
	}
	return where, args
}

// GetSummary returns aggregated statistics for the filter. The trend is
// bucketed by hour when hourly is true, by day otherwise.
func (s *Storage) GetSummary(filter model.UsageFilter, hourly bool) (*model.SummaryResponse, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	where, args := buildWhere(filter)

	resp := &model.SummaryResponse{Bucket: "day"}
	// Latency percentiles come from the same single pass: CUME_DIST gives each
	// row its cumulative share, so the first row reaching the target share is
	// the nearest-rank percentile (PERCENT_RANK would return the row below it).
	err := s.db.QueryRow(fmt.Sprintf(`
		SELECT
			COUNT(*),
			COALESCE(SUM(failed), 0),
			COALESCE(SUM(total_tokens), 0),
			COALESCE(SUM(input_tokens), 0),
			COALESCE(SUM(output_tokens), 0),
			COALESCE(SUM(reasoning_tokens), 0),
			COALESCE(SUM(cached_tokens), 0),
			COALESCE(SUM(cache_read_tokens), 0),
			COALESCE(SUM(cache_creation_tokens), 0),
			COALESCE(AVG(latency_ms), 0),
			COALESCE(AVG(CASE WHEN stream = 1 AND ttft_ms > 0 THEN ttft_ms END), 0),
			COALESCE(MIN(CASE WHEN pct >= 0.5 THEN latency_ms END), 0),
			COALESCE(MIN(CASE WHEN pct >= 0.95 THEN latency_ms END), 0),
			COALESCE(MIN(CASE WHEN pct >= 0.99 THEN latency_ms END), 0),
			COALESCE(SUM(CASE WHEN stream = 1 THEN 1 ELSE 0 END), 0),
			COALESCE(AVG(CASE WHEN stream = 1 AND latency_ms > ttft_ms AND output_tokens > 0
				THEN output_tokens * 1000.0 / (latency_ms - ttft_ms) END), 0)
		FROM (
			SELECT *, CUME_DIST() OVER (ORDER BY latency_ms) AS pct FROM usage_records %s
		)
	`, where), args...).Scan(
		&resp.TotalRequests,
		&resp.FailedRequests,
		&resp.TotalTokens,
		&resp.InputTokens,
		&resp.OutputTokens,
		&resp.ReasoningTokens,
		&resp.CachedTokens,
		&resp.CacheReadTokens,
		&resp.CacheCreationTokens,
		&resp.AvgLatencyMs,
		&resp.AvgTTFTMs,
		&resp.P50LatencyMs,
		&resp.P95LatencyMs,
		&resp.P99LatencyMs,
		&resp.StreamRequests,
		&resp.AvgOutputTps,
	)
	if err != nil {
		return nil, fmt.Errorf("query total summary: %w", err)
	}
	resp.SuccessRequests = resp.TotalRequests - resp.FailedRequests
	if resp.TotalRequests > 0 {
		resp.SuccessRate = float64(resp.SuccessRequests) / float64(resp.TotalRequests) * 100
	} else {
		resp.SuccessRate = 100
	}
	if prompt := resp.InputTokens + resp.CacheReadTokens; prompt > 0 {
		resp.CacheHitRate = float64(resp.CacheReadTokens) / float64(prompt) * 100
	}

	// Every dimension shares the same shape, so they are declared once and
	// filled in a loop instead of repeating the plumbing per group.
	groups := []struct {
		groupBy   string
		secondary string
		target    *[]model.GroupStat
	}{
		{"model, provider", "model", &resp.Models},
		{"provider", "", &resp.Providers},
		{"api_key", "", &resp.APIKeys},
		{"auth_id, auth_index, auth_type", "auth", &resp.Auths},
		{"session_id", "", &resp.Sessions},
	}
	for _, group := range groups {
		stats, err := s.groupStats(group.groupBy, group.secondary, where, args)
		if err != nil {
			return nil, err
		}
		*group.target = stats
	}

	if resp.Failures, err = s.failureStats(where, args); err != nil {
		return nil, err
	}

	// "2006-01-02 15" for hours, "2006-01-02" for days.
	bucketLen := 10
	if hourly {
		resp.Bucket = "hour"
		bucketLen = 13
	}
	rows, err := s.db.Query(fmt.Sprintf(`
		SELECT
			bucket,
			COUNT(*),
			COALESCE(SUM(failed), 0),
			COALESCE(SUM(total_tokens), 0),
			COALESCE(SUM(input_tokens), 0),
			COALESCE(SUM(output_tokens), 0),
			COALESCE(AVG(latency_ms), 0),
			COALESCE(MIN(CASE WHEN pct >= 0.95 THEN latency_ms END), 0)
		FROM (
			SELECT *, SUBSTR(requested_at, 1, %[1]d) AS bucket,
				CUME_DIST() OVER (PARTITION BY SUBSTR(requested_at, 1, %[1]d) ORDER BY latency_ms) AS pct
			FROM usage_records %[2]s
		)
		GROUP BY bucket
		ORDER BY bucket
	`, bucketLen, where), args...)
	if err != nil {
		return nil, fmt.Errorf("query trend: %w", err)
	}
	defer rows.Close()

	resp.Trend = []model.TrendPoint{}
	for rows.Next() {
		var p model.TrendPoint
		if err := rows.Scan(
			&p.Bucket,
			&p.Requests,
			&p.Failed,
			&p.Tokens,
			&p.InputTokens,
			&p.OutputTokens,
			&p.AvgLatencyMs,
			&p.P95LatencyMs,
		); err != nil {
			return nil, fmt.Errorf("scan trend: %w", err)
		}
		p.Bucket = asRFC3339(p.Bucket, hourly)
		resp.Trend = append(resp.Trend, p)
	}
	return resp, rows.Err()
}

// asRFC3339 makes chart buckets unambiguous. SQLite stores zone-less wall
// time, so interpret it in the same location used when the row was written.
func asRFC3339(bucket string, hourly bool) string {
	layout := "2006-01-02"
	if hourly {
		layout = "2006-01-02 15"
	}
	parsed, err := time.ParseInLocation(layout, bucket, time.Local)
	if err != nil {
		return bucket
	}
	return parsed.Format(time.RFC3339)
}

// groupStats aggregates usage by one dimension. groupBy and secondary are
// fixed column lists from GetSummary, never user input. secondary selects the
// extra columns carried into GroupStat.Secondary:
//   - "model": the provider the model was served by
//   - "auth": the upstream credential identity
func (s *Storage) groupStats(groupBy, secondary, where string, args []interface{}) ([]model.GroupStat, error) {
	// auth rows carry three identity columns; everything else groups on the
	// raw column list (model, provider groups on two).
	selectCols := groupBy
	if secondary == "auth" {
		selectCols = "auth_id, auth_index, auth_type"
	}

	rows, err := s.db.Query(fmt.Sprintf(`
		SELECT
			%[1]s,
			COUNT(*) AS requests,
			COALESCE(SUM(failed), 0),
			COALESCE(SUM(total_tokens), 0) AS tokens,
			COALESCE(SUM(input_tokens), 0),
			COALESCE(SUM(output_tokens), 0),
			COALESCE(SUM(reasoning_tokens), 0),
			COALESCE(SUM(cached_tokens), 0),
			COALESCE(SUM(cache_read_tokens), 0),
			COALESCE(SUM(cache_creation_tokens), 0),
			COALESCE(AVG(latency_ms), 0),
			COALESCE(MIN(CASE WHEN pct >= 0.95 THEN latency_ms END), 0),
			COALESCE(AVG(CASE WHEN stream = 1 AND ttft_ms > 0 THEN ttft_ms END), 0),
			COALESCE(SUM(CASE WHEN stream = 1 THEN 1 ELSE 0 END), 0)
		FROM (
			SELECT *, CUME_DIST() OVER (PARTITION BY %[1]s ORDER BY latency_ms) AS pct
			FROM usage_records %[2]s
		)
		GROUP BY %[1]s
		ORDER BY tokens DESC, requests DESC
	`, selectCols, where), args...)
	if err != nil {
		return nil, fmt.Errorf("query %s stats: %w", groupBy, err)
	}
	defer rows.Close()

	stats := []model.GroupStat{}
	for rows.Next() {
		var g model.GroupStat
		var name, second, third string
		dest := []any{&name}
		if secondary != "" {
			dest = append(dest, &second)
		}
		if secondary == "auth" {
			dest = append(dest, &third)
		}
		dest = append(dest,
			&g.Requests,
			&g.Failed,
			&g.TotalTokens,
			&g.InputTokens,
			&g.OutputTokens,
			&g.ReasoningTokens,
			&g.CachedTokens,
			&g.CacheReadTokens,
			&g.CacheCreationTokens,
			&g.AvgLatencyMs,
			&g.P95LatencyMs,
			&g.AvgTtftMs,
			&g.StreamRequests,
		)
		if err := rows.Scan(dest...); err != nil {
			return nil, fmt.Errorf("scan %s stats: %w", groupBy, err)
		}
		g.Name = name
		g.Secondary = second
		if secondary == "auth" {
			// auth_id is the group key; show its type alongside for readability.
			if third != "" {
				g.Name = fmt.Sprintf("%s · %s", name, third)
			}
		}
		stats = append(stats, g)
	}
	return stats, rows.Err()
}

// failureStats groups failed requests by upstream status and error type, and
// attaches one truncated sample body per group for quick triage.
func (s *Storage) failureStats(where string, args []interface{}) ([]model.FailureStat, error) {
	// The failure-only clause is ANDed onto the caller's filter.
	clause := "failed = 1"
	if where != "" {
		clause = strings.TrimPrefix(where, "WHERE ") + " AND failed = 1"
	}

	rows, err := s.db.Query(fmt.Sprintf(`
		SELECT
			status_code,
			COALESCE(error_type, ''),
			COUNT(*),
			COALESCE(MAX(CASE WHEN failure_body != '' THEN SUBSTR(failure_body, 1, 300) END), '')
		FROM usage_records
		WHERE %s
		GROUP BY status_code, error_type
		ORDER BY COUNT(*) DESC, status_code
		LIMIT 20
	`, clause), args...)
	if err != nil {
		return nil, fmt.Errorf("query failure stats: %w", err)
	}
	defer rows.Close()

	stats := []model.FailureStat{}
	for rows.Next() {
		var f model.FailureStat
		if err := rows.Scan(&f.StatusCode, &f.ErrorType, &f.Requests, &f.Sample); err != nil {
			return nil, fmt.Errorf("scan failure stats: %w", err)
		}
		stats = append(stats, f)
	}
	return stats, rows.Err()
}

// GetRecords returns paginated usage records.
func (s *Storage) GetRecords(filter model.UsageFilter) (*model.RecordListResponse, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	where, args := buildWhere(filter)

	var total int64
	if err := s.db.QueryRow("SELECT COUNT(*) FROM usage_records "+where, args...).Scan(&total); err != nil {
		return nil, fmt.Errorf("count records: %w", err)
	}

	page := max(filter.Page, 1)
	pageSize := filter.PageSize
	if pageSize <= 0 {
		pageSize = 20
	}
	pageSize = min(pageSize, 100)

	rows, err := s.db.Query(fmt.Sprintf(`
		SELECT
			id, request_id, COALESCE(trace_id, ''), COALESCE(selection_id, ''), COALESCE(session_id, ''), COALESCE(parent_session_id, ''),
			COALESCE(provider, ''), COALESCE(base_url, ''), COALESCE(executor_type, ''),
			COALESCE(model, ''), COALESCE(response_model, ''), COALESCE(alias, ''), COALESCE(api_key, ''),
			COALESCE(is_native_key, 0), COALESCE(access_provider, ''),
			COALESCE(auth_id, ''), COALESCE(auth_index, ''), COALESCE(account_id, ''), COALESCE(auth_type, ''), COALESCE(source, ''),
			COALESCE(reasoning_effort, ''), COALESCE(service_tier, ''), COALESCE(effective_service_tier, ''), COALESCE(response_service_tier, ''),
			stream, generate, requested_at, latency_ms, ttft_ms,
			failed, status_code, COALESCE(error_type, ''), COALESCE(failure_body, ''), COALESCE(response_headers, ''),
			input_tokens, output_tokens, reasoning_tokens,
			cached_tokens, cache_read_tokens, cache_creation_tokens,
			cache_creation_5m_tokens, cache_creation_1h_tokens, total_tokens,
			text_input_tokens, image_input_tokens, audio_input_tokens, video_input_tokens, file_input_tokens,
			cached_text_tokens, cached_image_tokens, cached_audio_tokens,
			text_output_tokens, image_output_tokens, audio_output_tokens, COALESCE(measurements, '')
		FROM usage_records
		%s
		ORDER BY id DESC
		LIMIT ? OFFSET ?
	`, where), append(args, pageSize, (page-1)*pageSize)...)
	if err != nil {
		return nil, fmt.Errorf("query records: %w", err)
	}
	defer rows.Close()

	items := make([]model.StoredRecord, 0, pageSize)
	for rows.Next() {
		var rawHeaders string
		var rawMeasurements string
		var r model.StoredRecord
		if err := rows.Scan(
			&r.ID,
			&r.RequestID,
			&r.TraceID,
			&r.SelectionID,
			&r.SessionID,
			&r.ParentSessionID,
			&r.Provider,
			&r.BaseURL,
			&r.ExecutorType,
			&r.Model,
			&r.ResponseModel,
			&r.Alias,
			&r.APIKey,
			&r.IsNativeKey,
			&r.AccessProvider,
			&r.AuthID,
			&r.AuthIndex,
			&r.AccountID,
			&r.AuthType,
			&r.Source,
			&r.ReasoningEffort,
			&r.ServiceTier,
			&r.EffectiveServiceTier,
			&r.ResponseServiceTier,
			&r.Stream,
			&r.Generate,
			&r.RequestedAt,
			&r.LatencyMs,
			&r.TTFTMs,
			&r.Failed,
			&r.StatusCode,
			&r.ErrorType,
			&r.FailureBody,
			&rawHeaders,
			&r.InputTokens,
			&r.OutputTokens,
			&r.ReasoningTokens,
			&r.CachedTokens,
			&r.CacheReadTokens,
			&r.CacheCreationTokens,
			&r.CacheCreation5mTokens,
			&r.CacheCreation1hTokens,
			&r.TotalTokens,
			&r.TextInputTokens,
			&r.ImageInputTokens,
			&r.AudioInputTokens,
			&r.VideoInputTokens,
			&r.FileInputTokens,
			&r.CachedTextTokens,
			&r.CachedImageTokens,
			&r.CachedAudioTokens,
			&r.TextOutputTokens,
			&r.ImageOutputTokens,
			&r.AudioOutputTokens,
			&rawMeasurements,
		); err != nil {
			return nil, fmt.Errorf("scan record: %w", err)
		}
		if rawHeaders != "" {
			_ = json.Unmarshal([]byte(rawHeaders), &r.ResponseHeaders)
		}
		if rawMeasurements != "" {
			_ = json.Unmarshal([]byte(rawMeasurements), &r.Measurements)
		}
		items = append(items, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate records: %w", err)
	}

	return &model.RecordListResponse{
		Total:    total,
		Page:     page,
		PageSize: pageSize,
		Items:    items,
	}, nil
}

// GetOptions returns distinct non-empty filter values for dashboard dropdowns.
func (s *Storage) GetOptions() (*model.OptionsResponse, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	distinct := func(column string) ([]string, error) {
		rows, err := s.db.Query(fmt.Sprintf(
			"SELECT DISTINCT %s FROM usage_records WHERE %s != '' ORDER BY %s", column, column, column))
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		values := []string{}
		for rows.Next() {
			var v string
			if err := rows.Scan(&v); err != nil {
				return nil, err
			}
			values = append(values, v)
		}
		return values, rows.Err()
	}

	var err error
	resp := &model.OptionsResponse{}
	if resp.Models, err = distinct("model"); err != nil {
		return nil, fmt.Errorf("query model options: %w", err)
	}
	if resp.Providers, err = distinct("provider"); err != nil {
		return nil, fmt.Errorf("query provider options: %w", err)
	}
	if resp.APIKeys, err = distinct("api_key"); err != nil {
		return nil, fmt.Errorf("query api_key options: %w", err)
	}
	if resp.Auths, err = distinct("auth_id"); err != nil {
		return nil, fmt.Errorf("query auth options: %w", err)
	}
	if resp.AccountIDs, err = distinct("account_id"); err != nil {
		return nil, fmt.Errorf("query account_id options: %w", err)
	}
	return resp, nil
}

// Stats reports file sizes, record counts and reclaimable space. File sizes
// include the WAL and shared-memory sidecars; free pages are what VACUUM can
// return to the filesystem.
func (s *Storage) Stats(retentionDays int) (*model.StorageStats, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var pageCount, freePages, pageSize int64
	if err := s.db.QueryRow("PRAGMA page_count").Scan(&pageCount); err != nil {
		return nil, fmt.Errorf("read page_count: %w", err)
	}
	if err := s.db.QueryRow("PRAGMA freelist_count").Scan(&freePages); err != nil {
		return nil, fmt.Errorf("read freelist_count: %w", err)
	}
	if err := s.db.QueryRow("PRAGMA page_size").Scan(&pageSize); err != nil {
		return nil, fmt.Errorf("read page_size: %w", err)
	}

	var recordCount int64
	var oldest, newest sql.NullString
	if err := s.db.QueryRow(
		"SELECT COUNT(*), MIN(requested_at), MAX(requested_at) FROM usage_records",
	).Scan(&recordCount, &oldest, &newest); err != nil {
		return nil, fmt.Errorf("query storage totals: %w", err)
	}

	dbSize := fileSize(s.dbPath)
	walSize := fileSize(s.dbPath + "-wal")
	shmSize := fileSize(s.dbPath + "-shm")

	return &model.StorageStats{
		DBPath:           s.dbPath,
		DBSizeBytes:      dbSize,
		WALSizeBytes:     walSize,
		SHMSizeBytes:     shmSize,
		TotalSizeBytes:   dbSize + walSize + shmSize,
		RecordCount:      recordCount,
		OldestRecordAt:   storedTimeAsRFC3339(oldest.String),
		NewestRecordAt:   storedTimeAsRFC3339(newest.String),
		ReclaimableBytes: freePages * pageSize,
		RetentionDays:    retentionDays,
	}, nil
}

func storedTimeAsRFC3339(value string) string {
	if value == "" {
		return ""
	}
	parsed, err := time.ParseInLocation(timeLayout, value, time.Local)
	if err != nil {
		return value
	}
	return parsed.Format(time.RFC3339)
}

// Vacuum rebuilds the database file and truncates the WAL, releasing pages
// left behind by deleted records. It blocks writes for the duration.
func (s *Storage) Vacuum() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, err := s.db.Exec("PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		return fmt.Errorf("checkpoint before vacuum: %w", err)
	}
	if _, err := s.db.Exec("VACUUM"); err != nil {
		return fmt.Errorf("vacuum: %w", err)
	}
	if _, err := s.db.Exec("PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		return fmt.Errorf("checkpoint after vacuum: %w", err)
	}
	return nil
}

func fileSize(path string) int64 {
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return info.Size()
}

// CleanRetention removes records older than retentionDays.
func (s *Storage) CleanRetention(retentionDays int) (int64, error) {
	if retentionDays <= 0 {
		return 0, nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	cutoff := time.Now().AddDate(0, 0, -retentionDays).Format(timeLayout)
	res, err := s.db.Exec("DELETE FROM usage_records WHERE requested_at < ?", cutoff)
	if err != nil {
		return 0, fmt.Errorf("clean retention: %w", err)
	}
	return res.RowsAffected()
}

func serializeMeasurements(items *[]model.UsageMeasurement) sql.NullString {
	if items == nil || len(*items) == 0 {
		return sql.NullString{}
	}
	clean := make([]model.UsageMeasurement, 0, len(*items))
	for _, item := range *items {
		name := strings.TrimSpace(item.Name)
		if name == "" || item.Value == nil {
			continue
		}
		v := *item.Value
		if math.IsNaN(v) || math.IsInf(v, 0) {
			continue
		}
		clean = append(clean, model.UsageMeasurement{
			Name:  name,
			Value: &v,
			Unit:  strings.TrimSpace(item.Unit),
		})
	}
	if len(clean) == 0 {
		return sql.NullString{}
	}
	raw, err := json.Marshal(clean)
	if err != nil {
		return sql.NullString{}
	}
	return sql.NullString{String: string(raw), Valid: true}
}
