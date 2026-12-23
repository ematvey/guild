package analytics

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
)

// APIError is a structured HTTP error for analytics endpoints.
type APIError struct {
	Status  int
	Code    string
	Message string
}

func (e *APIError) Error() string     { return e.Message }
func (e *APIError) HTTPStatus() int   { return e.Status }
func (e *APIError) ErrorCode() string { return e.Code }

func errBadRequest(msg string) *APIError { return &APIError{http.StatusBadRequest, "bad_request", msg} }
func errForbidden(msg string) *APIError  { return &APIError{http.StatusForbidden, "forbidden", msg} }
func errNotFound(msg string) *APIError   { return &APIError{http.StatusNotFound, "not_found", msg} }
func errMethodNotAllowed(msg string) *APIError {
	return &APIError{http.StatusMethodNotAllowed, "method_not_allowed", msg}
}
func errGone(code, msg string) *APIError { return &APIError{http.StatusGone, code, msg} }
func errInternal(msg string) *APIError {
	return &APIError{http.StatusInternalServerError, "internal", msg}
}

// UsageScope determines whether usage queries read the whole Org (UserID == "")
// or only one Member's rows.
type UsageScope struct {
	OrgID  string
	UserID string // empty for admin org-wide reads
}

// UsageFilters holds optional filters for usage queries.
type UsageFilters struct {
	TeamID string
	ChatID string
	From   *time.Time
	To     *time.Time
}

// UsageGroupRow is one aggregated row from GET /api/v1/usage.
type UsageGroupRow struct {
	Group           string   `json:"group"`
	GroupID         *string  `json:"group_id,omitempty"`
	InputTokens     int64    `json:"tokens_in"`
	OutputTokens    int64    `json:"tokens_out"`
	ReasoningTokens int64    `json:"reasoning_tokens"`
	CachedTokens    int64    `json:"cached_tokens"`
	UnknownCount    int64    `json:"unknown_count"`
	Requests        int64    `json:"requests"`
	CostUSD         *float64 `json:"cost_usd"`
}

// UsageSeriesRow is one bucketed point from GET /api/v1/usage/series.
type UsageSeriesRow struct {
	Bucket          string   `json:"bucket"`
	Group           string   `json:"group"`
	InputTokens     int64    `json:"tokens_in"`
	OutputTokens    int64    `json:"tokens_out"`
	ReasoningTokens int64    `json:"reasoning_tokens"`
	CachedTokens    int64    `json:"cached_tokens"`
	UnknownCount    int64    `json:"unknown_count"`
	Requests        int64    `json:"requests"`
	CostUSD         *float64 `json:"cost_usd"`
}

// UsageWindowTotals holds aggregated token counts for a single time window.
type UsageWindowTotals struct {
	InputTokens     int64
	OutputTokens    int64
	ReasoningTokens int64
	CachedTokens    int64
	UnknownCount    int64
	Requests        int64
	CostUSD         *float64
}

// UsageSummary is returned by GET /api/v1/usage/summary.
type UsageSummary struct {
	TodayInputTokens     int64    `json:"today_tokens_in"`
	TodayOutputTokens    int64    `json:"today_tokens_out"`
	TodayReasoningTokens int64    `json:"today_reasoning_tokens"`
	TodayCachedTokens    int64    `json:"today_cached_tokens"`
	TodayTokens          int64    `json:"today_tokens"`
	TodayUnknownCount    int64    `json:"today_unknown_count"`
	TodayRequests        int64    `json:"today_requests"`
	TodayCostUSD         *float64 `json:"today_cost_usd"`

	MonthInputTokens     int64    `json:"month_tokens_in"`
	MonthOutputTokens    int64    `json:"month_tokens_out"`
	MonthReasoningTokens int64    `json:"month_reasoning_tokens"`
	MonthCachedTokens    int64    `json:"month_cached_tokens"`
	MonthTokens          int64    `json:"month_tokens"`
	MonthUnknownCount    int64    `json:"month_unknown_count"`
	MonthRequests        int64    `json:"month_requests"`
	MonthCostUSD         *float64 `json:"month_cost_usd"`
}

// UsageEventInput records one completed model execution into PostgreSQL usage_events.
type UsageEventInput struct {
	OrgID           string
	UserID          *string
	TeamID          *string
	ChatID          *string
	RunID           *string
	ExecutionKey    *string
	Model           string
	InputTokens     *int64
	OutputTokens    *int64
	ReasoningTokens *int64
	CachedTokens    *int64
	TokenKnown      bool
	CreatedAt       *time.Time
}

// Store queries PostgreSQL for usage analytics, conversation activity, run history,
// legacy Agents, and read-only historical coordinator records.
type Store struct {
	pool *pgxpool.Pool
	now  func() time.Time
}

// NewStore creates an analytics Store backed solely by PostgreSQL.
func NewStore(pool *pgxpool.Pool) *Store {
	return &Store{
		pool: pool,
		now:  func() time.Time { return time.Now().UTC() },
	}
}

// SetClock overrides the clock used for today/month boundaries (intended for tests).
func (s *Store) SetClock(fn func() time.Time) {
	if fn != nil {
		s.now = fn
	}
}

// RecordUsageEvent inserts one usage_events row idempotently (by execution_key if set).
func (s *Store) RecordUsageEvent(ctx context.Context, in UsageEventInput) error {
	id := crypto.UUIDv7()
	createdAt := s.now()
	if in.CreatedAt != nil {
		createdAt = in.CreatedAt.UTC()
	}
	tag, err := s.pool.Exec(ctx,
		`INSERT INTO usage_events
		   (id, org_id, user_id, team_id, chat_id, run_id, execution_key, model,
		    input_tokens, output_tokens, reasoning_tokens, cached_tokens, token_known, created_at)
		 VALUES ($1, $2::uuid, $3::uuid, $4::uuid, $5::uuid, $6::uuid, $7, $8, $9, $10, $11, $12, $13, $14)
		 ON CONFLICT (execution_key) DO NOTHING`,
		id, in.OrgID, in.UserID, in.TeamID, in.ChatID, in.RunID, in.ExecutionKey, in.Model,
		in.InputTokens, in.OutputTokens, in.ReasoningTokens, in.CachedTokens, in.TokenKnown, createdAt,
	)
	if err == nil && tag.RowsAffected() == 1 && strings.TrimSpace(in.OrgID) != "" && in.UserID != nil && strings.TrimSpace(*in.UserID) != "" {
		if body, merr := json.Marshal(map[string]string{"org_id": in.OrgID}); merr == nil {
			_ = db.Notify(ctx, s.pool, "guild_admin_compliance", string(body))
		}
	}
	return err
}

func buildUsageWhere(scope UsageScope, filters UsageFilters) (string, []any) {
	args := []any{scope.OrgID}
	clauses := []string{"ue.org_id = $1::uuid"}
	if scope.UserID != "" {
		args = append(args, scope.UserID)
		clauses = append(clauses, fmt.Sprintf("ue.user_id = $%d::uuid", len(args)))
	}
	if filters.TeamID != "" {
		args = append(args, filters.TeamID)
		clauses = append(clauses, fmt.Sprintf("ue.team_id = $%d::uuid", len(args)))
	}
	if filters.ChatID != "" {
		args = append(args, filters.ChatID)
		clauses = append(clauses, fmt.Sprintf("ue.chat_id = $%d::uuid", len(args)))
	}
	if filters.From != nil {
		args = append(args, filters.From.UTC())
		clauses = append(clauses, fmt.Sprintf("ue.created_at >= $%d::timestamptz", len(args)))
	}
	if filters.To != nil {
		args = append(args, filters.To.UTC())
		clauses = append(clauses, fmt.Sprintf("ue.created_at <= $%d::timestamptz", len(args)))
	}
	return strings.Join(clauses, " AND "), args
}

// UsageBreakdown returns PostgreSQL token totals grouped by "user", "team", or "model".
// Rows with token_known = false are counted in unknown_count and kept distinct from 0 tokens.
func (s *Store) UsageBreakdown(ctx context.Context, scope UsageScope, groupBy string, filters UsageFilters) ([]UsageGroupRow, error) {
	where, args := buildUsageWhere(scope, filters)

	var selectGroup, joinClause, groupClause string
	switch groupBy {
	case "user":
		selectGroup = `COALESCE(u.email, ue.user_id::text, 'none') AS grp, ue.user_id::text AS grp_id`
		joinClause = `LEFT JOIN users u ON u.id = ue.user_id AND u.org_id = ue.org_id`
		groupClause = `COALESCE(u.email, ue.user_id::text, 'none'), ue.user_id`
	case "team":
		selectGroup = `COALESCE(t.name, ue.team_id::text, 'none') AS grp, ue.team_id::text AS grp_id`
		joinClause = `LEFT JOIN teams t ON t.id = ue.team_id AND t.org_id = ue.org_id`
		groupClause = `COALESCE(t.name, ue.team_id::text, 'none'), ue.team_id`
	case "model":
		selectGroup = `COALESCE(NULLIF(ue.model, ''), 'unknown') AS grp, NULL::text AS grp_id`
		joinClause = ``
		groupClause = `COALESCE(NULLIF(ue.model, ''), 'unknown')`
	default:
		return nil, errBadRequest("unknown group_by " + groupBy)
	}

	query := fmt.Sprintf(`
		SELECT %s,
		       COALESCE(SUM(ue.input_tokens) FILTER (WHERE ue.token_known), 0)::bigint AS input_tokens,
		       COALESCE(SUM(ue.output_tokens) FILTER (WHERE ue.token_known), 0)::bigint AS output_tokens,
		       COALESCE(SUM(ue.reasoning_tokens) FILTER (WHERE ue.token_known), 0)::bigint AS reasoning_tokens,
		       COALESCE(SUM(ue.cached_tokens) FILTER (WHERE ue.token_known), 0)::bigint AS cached_tokens,
		       COUNT(*) FILTER (WHERE NOT ue.token_known)::bigint AS unknown_count,
		       COUNT(*)::bigint AS requests,
		       CASE WHEN COUNT(ue.cost_usd) > 0 THEN SUM(ue.cost_usd)::double precision ELSE NULL END AS cost_usd
		FROM usage_events ue
		%s
		WHERE %s
		GROUP BY %s
		ORDER BY (COALESCE(SUM(ue.input_tokens) FILTER (WHERE ue.token_known), 0) +
		          COALESCE(SUM(ue.output_tokens) FILTER (WHERE ue.token_known), 0)) DESC,
		         requests DESC, grp ASC`,
		selectGroup, joinClause, where, groupClause,
	)

	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]UsageGroupRow, 0)
	for rows.Next() {
		var r UsageGroupRow
		if err := rows.Scan(
			&r.Group, &r.GroupID,
			&r.InputTokens, &r.OutputTokens, &r.ReasoningTokens, &r.CachedTokens,
			&r.UnknownCount, &r.Requests, &r.CostUSD,
		); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// UsageSeries returns time-bucketed PostgreSQL usage aggregates ("day" or "hour"),
// optionally split by "user", "team", or "model" (or "" / "none" for combined totals).
func (s *Store) UsageSeries(ctx context.Context, scope UsageScope, bucket, groupBy string, filters UsageFilters) ([]UsageSeriesRow, error) {
	if bucket != "day" && bucket != "hour" {
		return nil, errBadRequest("unknown bucket " + bucket)
	}
	where, args := buildUsageWhere(scope, filters)

	bucketExpr := fmt.Sprintf("date_trunc('%s', ue.created_at AT TIME ZONE 'UTC')", bucket)
	var selectGroup, joinClause, groupByCols string
	switch groupBy {
	case "", "none":
		selectGroup = `''::text AS grp`
		groupByCols = bucketExpr
	case "user":
		selectGroup = `COALESCE(u.email, ue.user_id::text, 'none') AS grp`
		joinClause = `LEFT JOIN users u ON u.id = ue.user_id AND u.org_id = ue.org_id`
		groupByCols = bucketExpr + `, COALESCE(u.email, ue.user_id::text, 'none')`
	case "team":
		selectGroup = `COALESCE(t.name, ue.team_id::text, 'none') AS grp`
		joinClause = `LEFT JOIN teams t ON t.id = ue.team_id AND t.org_id = ue.org_id`
		groupByCols = bucketExpr + `, COALESCE(t.name, ue.team_id::text, 'none')`
	case "model":
		selectGroup = `COALESCE(NULLIF(ue.model, ''), 'unknown') AS grp`
		groupByCols = bucketExpr + `, COALESCE(NULLIF(ue.model, ''), 'unknown')`
	default:
		return nil, errBadRequest("unknown group_by " + groupBy)
	}

	query := fmt.Sprintf(`
		SELECT %s AS bucket,
		       %s,
		       COALESCE(SUM(ue.input_tokens) FILTER (WHERE ue.token_known), 0)::bigint AS input_tokens,
		       COALESCE(SUM(ue.output_tokens) FILTER (WHERE ue.token_known), 0)::bigint AS output_tokens,
		       COALESCE(SUM(ue.reasoning_tokens) FILTER (WHERE ue.token_known), 0)::bigint AS reasoning_tokens,
		       COALESCE(SUM(ue.cached_tokens) FILTER (WHERE ue.token_known), 0)::bigint AS cached_tokens,
		       COUNT(*) FILTER (WHERE NOT ue.token_known)::bigint AS unknown_count,
		       COUNT(*)::bigint AS requests,
		       CASE WHEN COUNT(ue.cost_usd) > 0 THEN SUM(ue.cost_usd)::double precision ELSE NULL END AS cost_usd
		FROM usage_events ue
		%s
		WHERE %s
		GROUP BY %s
		ORDER BY bucket ASC, grp ASC`,
		bucketExpr, selectGroup, joinClause, where, groupByCols,
	)

	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]UsageSeriesRow, 0)
	for rows.Next() {
		var r UsageSeriesRow
		var bucketTS time.Time
		if err := rows.Scan(
			&bucketTS, &r.Group,
			&r.InputTokens, &r.OutputTokens, &r.ReasoningTokens, &r.CachedTokens,
			&r.UnknownCount, &r.Requests, &r.CostUSD,
		); err != nil {
			return nil, err
		}
		r.Bucket = bucketTS.UTC().Format("2006-01-02T15:04:05+00:00")
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) usageWindowSince(ctx context.Context, scope UsageScope, since time.Time) (UsageWindowTotals, error) {
	where, args := buildUsageWhere(scope, UsageFilters{From: &since})
	var t UsageWindowTotals
	err := s.pool.QueryRow(ctx,
		fmt.Sprintf(`SELECT
		   COALESCE(SUM(ue.input_tokens) FILTER (WHERE ue.token_known), 0)::bigint,
		   COALESCE(SUM(ue.output_tokens) FILTER (WHERE ue.token_known), 0)::bigint,
		   COALESCE(SUM(ue.reasoning_tokens) FILTER (WHERE ue.token_known), 0)::bigint,
		   COALESCE(SUM(ue.cached_tokens) FILTER (WHERE ue.token_known), 0)::bigint,
		   COUNT(*) FILTER (WHERE NOT ue.token_known)::bigint,
		   COUNT(*)::bigint,
		   CASE WHEN COUNT(ue.cost_usd) > 0 THEN SUM(ue.cost_usd)::double precision ELSE NULL END
		 FROM usage_events ue
		 WHERE %s`, where),
		args...,
	).Scan(&t.InputTokens, &t.OutputTokens, &t.ReasoningTokens, &t.CachedTokens, &t.UnknownCount, &t.Requests, &t.CostUSD)
	return t, err
}

// UsageSummary computes today (UTC midnight) and month (1st of UTC month) totals from PostgreSQL.
func (s *Store) UsageSummary(ctx context.Context, scope UsageScope) (*UsageSummary, error) {
	now := s.now().UTC()
	startOfDay := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	startOfMonth := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)

	today, err := s.usageWindowSince(ctx, scope, startOfDay)
	if err != nil {
		return nil, err
	}
	month, err := s.usageWindowSince(ctx, scope, startOfMonth)
	if err != nil {
		return nil, err
	}
	return &UsageSummary{
		TodayInputTokens:     today.InputTokens,
		TodayOutputTokens:    today.OutputTokens,
		TodayReasoningTokens: today.ReasoningTokens,
		TodayCachedTokens:    today.CachedTokens,
		TodayTokens:          today.InputTokens + today.OutputTokens,
		TodayUnknownCount:    today.UnknownCount,
		TodayRequests:        today.Requests,
		TodayCostUSD:         today.CostUSD,
		MonthInputTokens:     month.InputTokens,
		MonthOutputTokens:    month.OutputTokens,
		MonthReasoningTokens: month.ReasoningTokens,
		MonthCachedTokens:    month.CachedTokens,
		MonthTokens:          month.InputTokens + month.OutputTokens,
		MonthUnknownCount:    month.UnknownCount,
		MonthRequests:        month.Requests,
		MonthCostUSD:         month.CostUSD,
	}, nil
}
