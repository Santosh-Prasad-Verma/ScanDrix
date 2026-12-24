package olap

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/netguard"
	"github.com/scandrix/backend/internal/verify"
)

// ClickHouseConfig configures optional high-scale ClickHouse OLAP offload from .env.
type ClickHouseConfig struct {
	URL      string
	User     string
	Password string
	Database string
}

// UnavailableMetric follows AGENTS.md section 2.7 (never fabricate zeros or constants when OLAP source is absent).
type UnavailableMetric struct {
	Metric string `json:"metric"`
	Reason string `json:"reason"`
}

// CockpitOLAPMetrics summarizes 30/90/180-day PR vs IDE vs CLI analytics computed from real data or marked unavailable.
type CockpitOLAPMetrics struct {
	WindowDays         int                 `json:"window_days"`
	Source             string              `json:"source"` // clickhouse | postgres_olap
	SingleParentPRs    *int                `json:"single_parent_prs"`
	ReadyForReviewPRs  *int                `json:"ready_for_review_prs"`
	MergedPRs          *int                `json:"merged_prs"`
	IDEReviewCount     *int                `json:"ide_review_count"`
	CLIReviewCount     *int                `json:"cli_review_count"`
	VerifyBugCount     *int                `json:"verify_bug_count"`
	Unavailable        []UnavailableMetric `json:"unavailable,omitempty"`
}

// ClickHouseClient executes tenant-scoped OLAP queries when CLICKHOUSE_URL is configured.
type ClickHouseClient struct {
	cfg        ClickHouseConfig
	httpClient *http.Client
}

// NewClickHouseClientFromEnv initializes ClickHouse client strictly from environment variables.
func NewClickHouseClientFromEnv() *ClickHouseClient {
	cfg := ClickHouseConfig{
		URL:      strings.TrimRight(strings.TrimSpace(os.Getenv("CLICKHOUSE_URL")), "/"),
		User:     strings.TrimSpace(os.Getenv("CLICKHOUSE_USER")),
		Password: strings.TrimSpace(os.Getenv("CLICKHOUSE_PASSWORD")),
		Database: strings.TrimSpace(os.Getenv("CLICKHOUSE_DATABASE")),
	}
	if cfg.URL == "" {
		return &ClickHouseClient{}
	}
	return &ClickHouseClient{
		cfg: cfg,
		httpClient: netguard.NewClient(15, netguard.Options{
			BlockPrivateNetworks: false, // self-hosted internal VPC ClickHouse may be RFC1918 when explicitly configured in .env
		}),
	}
}

// Configured reports whether CLICKHOUSE_URL is set.
func (c *ClickHouseClient) Configured() bool {
	return c != nil && c.cfg.URL != ""
}

// QueryCockpitWindow returns real PR/IDE/CLI metrics for 30/90/180-day windows from PostgreSQL or ClickHouse,
// reporting absence honestly (`null` + `unavailable`) when no ClickHouse cluster or rows exist.
func (c *ClickHouseClient) QueryCockpitWindow(ctx context.Context, db *database.Client, wsID uuid.UUID, windowDays int) (CockpitOLAPMetrics, error) {
	if windowDays != 30 && windowDays != 90 && windowDays != 180 {
		windowDays = 30
	}
	out := CockpitOLAPMetrics{WindowDays: windowDays}

	if c != nil && c.Configured() {
		if chMetrics, ok := c.queryClickHouseHTTP(ctx, wsID, windowDays); ok {
			if db != nil && db.Pool != nil {
				var ideCount, cliCount, verifyBugs int
				if err := db.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
					if e := tx.QueryRow(ctx, `SELECT COUNT(*)::int FROM public.ide_reviews WHERE workspace_id = $1 AND created_at >= now() - ($2 * interval '1 day')`, wsID, windowDays).Scan(&ideCount); e != nil {
						return e
					}
					if e := tx.QueryRow(ctx, `SELECT COUNT(*)::int FROM public.cli_review_runs WHERE workspace_id = $1 AND created_at >= now() - ($2 * interval '1 day')`, wsID, windowDays).Scan(&cliCount); e != nil {
						return e
					}
					return tx.QueryRow(ctx, `SELECT COUNT(*)::int FROM public.verify_findings WHERE workspace_id = $1 AND status = 'open' AND created_at >= now() - ($2 * interval '1 day')`, wsID, windowDays).Scan(&verifyBugs)
				}); err == nil {
					chMetrics.Source = "clickhouse+postgres"
					chMetrics.IDEReviewCount = &ideCount
					chMetrics.CLIReviewCount = &cliCount
					chMetrics.VerifyBugCount = &verifyBugs
					return chMetrics, nil
				}
			}
			chMetrics.Unavailable = []UnavailableMetric{
				{Metric: "ide_review_count", Reason: "no_data_source"},
				{Metric: "cli_review_count", Reason: "no_data_source"},
				{Metric: "verify_bug_count", Reason: "no_data_source"},
			}
			return chMetrics, nil
		}
	}

	if db == nil || db.Pool == nil {
		out.Source = "unavailable"
		out.Unavailable = []UnavailableMetric{
			{Metric: "single_parent_prs", Reason: "no_data_source"},
			{Metric: "ready_for_review_prs", Reason: "no_data_source"},
			{Metric: "merged_prs", Reason: "no_data_source"},
			{Metric: "ide_review_count", Reason: "no_data_source"},
			{Metric: "cli_review_count", Reason: "no_data_source"},
			{Metric: "verify_bug_count", Reason: "no_data_source"},
		}
		return out, nil
	}

	out.Source = "postgres_olap"
	var readyCount, mergedCount, ideCount, cliCount, verifyBugs int
	err := db.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		if e := tx.QueryRow(ctx, `
			SELECT
				COUNT(*) FILTER (WHERE workflow_bucket = 'ready_to_merge')::int,
				COUNT(*) FILTER (WHERE state = 'merged')::int
			FROM public.triage_prs
			WHERE workspace_id = $1 AND created_at >= now() - ($2 * interval '1 day')
		`, wsID, windowDays).Scan(&readyCount, &mergedCount); e != nil {
			return e
		}
		if readyCount == 0 && mergedCount == 0 {
			if fbErr := tx.QueryRow(ctx, `
				SELECT
					COUNT(*) FILTER (WHERE NOT merged AND NOT is_draft AND UPPER(COALESCE(status, 'OPEN')) = 'OPEN')::int,
					COUNT(*) FILTER (WHERE merged)::int
				FROM public.platform_pull_requests
				WHERE workspace_id = $1 AND created_at >= now() - ($2 * interval '1 day')
			`, wsID, windowDays).Scan(&readyCount, &mergedCount); fbErr != nil && !errors.Is(fbErr, pgx.ErrNoRows) {
				return fbErr
			}
		}
		if e := tx.QueryRow(ctx, `
			SELECT COUNT(*)::int FROM public.ide_reviews
			WHERE workspace_id = $1 AND created_at >= now() - ($2 * interval '1 day')
		`, wsID, windowDays).Scan(&ideCount); e != nil {
			return e
		}
		if e := tx.QueryRow(ctx, `
			SELECT COUNT(*)::int FROM public.cli_review_runs
			WHERE workspace_id = $1 AND created_at >= now() - ($2 * interval '1 day')
		`, wsID, windowDays).Scan(&cliCount); e != nil {
			return e
		}
		return tx.QueryRow(ctx, `
			SELECT COUNT(*)::int FROM public.verify_findings
			WHERE workspace_id = $1 AND status = 'open' AND created_at >= now() - ($2 * interval '1 day')
		`, wsID, windowDays).Scan(&verifyBugs)
	})
	if err != nil {
		return out, err
	}
	// parent_count is only ingested in ClickHouse PR event streams; never proxy it with an unrelated count (AGENTS.md §2.7).
	out.SingleParentPRs = nil
	out.Unavailable = []UnavailableMetric{
		{Metric: "single_parent_prs", Reason: "no_data_source"},
	}
	out.ReadyForReviewPRs = &readyCount
	out.MergedPRs = &mergedCount
	out.IDEReviewCount = &ideCount
	out.CLIReviewCount = &cliCount
	out.VerifyBugCount = &verifyBugs
	return out, nil
}

func (c *ClickHouseClient) queryClickHouseHTTP(ctx context.Context, wsID uuid.UUID, windowDays int) (CockpitOLAPMetrics, bool) {
	u, err := url.Parse(c.cfg.URL + "/")
	if err != nil {
		return CockpitOLAPMetrics{}, false
	}
	qParams := u.Query()
	if c.cfg.Database != "" {
		qParams.Set("database", c.cfg.Database)
	}
	qParams.Set("param_ws_id", wsID.String())
	qParams.Set("param_days", fmt.Sprintf("%d", windowDays))
	u.RawQuery = qParams.Encode()

	const sqlBody = "SELECT countIf(parent_count=1) AS single_parent, countIf(ready_for_review=1) AS ready_count, countIf(pr_merge=1) AS merged_count FROM scandrix_pr_events WHERE workspace_id = {ws_id:UUID} AND event_time >= now() - toIntervalDay({days:UInt16}) FORMAT JSON"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), strings.NewReader(sqlBody))
	if err != nil {
		return CockpitOLAPMetrics{}, false
	}
	if c.cfg.User != "" {
		req.SetBasicAuth(c.cfg.User, c.cfg.Password)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return CockpitOLAPMetrics{}, false
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return CockpitOLAPMetrics{}, false
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var parsed struct {
		Data []struct {
			SingleParent int `json:"single_parent"`
			ReadyCount   int `json:"ready_count"`
			MergedCount  int `json:"merged_count"`
		} `json:"data"`
	}
	if json.Unmarshal(raw, &parsed) != nil || len(parsed.Data) == 0 {
		return CockpitOLAPMetrics{}, false
	}
	row := parsed.Data[0]
	return CockpitOLAPMetrics{
		WindowDays:        windowDays,
		Source:            "clickhouse",
		SingleParentPRs:   &row.SingleParent,
		ReadyForReviewPRs: &row.ReadyCount,
		MergedPRs:         &row.MergedCount,
	}, true
}

// ScheduledReport mirrors public.scheduled_reports.
type ScheduledReport struct {
	ID               uuid.UUID       `json:"id"`
	WorkspaceID      uuid.UUID       `json:"workspace_id"`
	Title            string          `json:"title"`
	NLPrompt         string          `json:"nl_prompt"`
	CompiledSpec     json.RawMessage `json:"compiled_spec_json"`
	GroupBy          string          `json:"group_by"`
	SubgroupBy       string          `json:"subgroup_by"`
	CronExpr         string          `json:"cron_expr"`
	Timezone         string          `json:"timezone"`
	MonthEndDay      *int            `json:"month_end_day,omitempty"`
	DeliveryChannels json.RawMessage `json:"delivery_channels_json"`
	Enabled          bool            `json:"enabled"`
	NextRunAt        *time.Time      `json:"next_run_at,omitempty"`
	LastRunAt        *time.Time      `json:"last_run_at,omitempty"`
	CreatedBy        uuid.UUID       `json:"created_by"`
	UpdatedAt        time.Time       `json:"updated_at"`
}

// ReportRun mirrors public.report_runs.
type ReportRun struct {
	ID              uuid.UUID  `json:"id"`
	WorkspaceID     uuid.UUID  `json:"workspace_id"`
	ReportID        uuid.UUID  `json:"report_id"`
	Status          string     `json:"status"`
	RowCount        int        `json:"row_count"`
	SummaryMarkdown string     `json:"summary_markdown"`
	SignedExportKey string     `json:"signed_export_key"`
	CreatedAt       time.Time  `json:"created_at"`
	CompletedAt     *time.Time `json:"completed_at,omitempty"`
}

// CompileNLPrompt parses natural-language report instructions deterministically into
// groupBy -> subgroupBy aggregation dimensions without inventing unsupported columns.
func CompileNLPrompt(nlPrompt string) (groupBy, subgroupBy string, windowDays int) {
	lower := strings.ToLower(nlPrompt)
	groupBy = "workflow_bucket"
	subgroupBy = "computed_priority"
	windowDays = 30

	switch {
	case strings.Contains(lower, "author"):
		groupBy = "author_git_id"
	case strings.Contains(lower, "repo"):
		groupBy = "repository_id"
	case strings.Contains(lower, "priority"):
		groupBy = "computed_priority"
	}
	switch {
	case strings.Contains(lower, "then priority") || strings.Contains(lower, "and priority"):
		subgroupBy = "computed_priority"
	case strings.Contains(lower, "state") || strings.Contains(lower, "bucket"):
		subgroupBy = "workflow_bucket"
	case strings.Contains(lower, "author") && groupBy != "author_git_id":
		subgroupBy = "author_git_id"
	}
	if strings.Contains(lower, "90") {
		windowDays = 90
	} else if strings.Contains(lower, "180") {
		windowDays = 180
	}
	return groupBy, subgroupBy, windowDays
}

// NextReportRunAfter computes next execution time in the requested IANA timezone, handling
// calendar month-end days (e.g. 29th/30th/31st safely clamped to each target month's last day).
func NextReportRunAfter(cronExpr, tz string, monthEndDay *int, from time.Time) (time.Time, error) {
	if monthEndDay == nil || *monthEndDay < 1 || *monthEndDay > 31 {
		return verify.NextCronRunAfter(cronExpr, tz, from)
	}
	loc := time.UTC
	if loaded, err := time.LoadLocation(tz); err == nil && tz != "" {
		loc = loaded
	}
	localFrom := from.In(loc)
	year, month, _ := localFrom.Date()
	for offset := 0; offset < 12; offset++ {
		targetMonthStart := time.Date(year, month+time.Month(offset), 1, 9, 0, 0, 0, loc)
		daysInMonth := targetMonthStart.AddDate(0, 1, -1).Day()
		day := min(*monthEndDay, daysInMonth)
		candidate := time.Date(targetMonthStart.Year(), targetMonthStart.Month(), day, 9, 0, 0, 0, loc)
		if candidate.After(localFrom) {
			return candidate.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("failed computing monthly schedule")
}

// ReportsStore manages scheduled_reports & report_runs under tenant FORCE RLS.
type ReportsStore struct {
	db *database.Client
}

// NewReportsStore binds report persistence to the PostgreSQL client.
func NewReportsStore(db *database.Client) *ReportsStore {
	if db == nil || db.Pool == nil {
		return nil
	}
	return &ReportsStore{db: db}
}

// UpsertReport compiles NL prompt dimensions, validates schedule, and saves scheduled_reports.
func (s *ReportsStore) UpsertReport(ctx context.Context, rep ScheduledReport) (*ScheduledReport, error) {
	if rep.ID == uuid.Nil {
		rep.ID = uuid.New()
	}
	if rep.CronExpr == "" {
		rep.CronExpr = "0 9 * * 1"
	}
	if rep.Timezone == "" {
		rep.Timezone = "UTC"
	}
	gb, sb, win := CompileNLPrompt(rep.NLPrompt)
	if rep.GroupBy == "" {
		rep.GroupBy = gb
	}
	if rep.SubgroupBy == "" {
		rep.SubgroupBy = sb
	}
	specB, _ := json.Marshal(map[string]any{"group_by": rep.GroupBy, "subgroup_by": rep.SubgroupBy, "window_days": win})
	rep.CompiledSpec = specB
	if len(rep.DeliveryChannels) == 0 {
		rep.DeliveryChannels = json.RawMessage(`[]`)
	}
	nextAt, err := NextReportRunAfter(rep.CronExpr, rep.Timezone, rep.MonthEndDay, time.Now().UTC())
	if err != nil {
		return nil, err
	}
	if rep.Enabled {
		rep.NextRunAt = &nextAt
	}

	var out ScheduledReport
	err = s.db.ExecWithTenant(ctx, rep.WorkspaceID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			INSERT INTO public.scheduled_reports (
				id, workspace_id, title, nl_prompt, compiled_spec_json, group_by, subgroup_by,
				cron_expr, timezone, month_end_day, delivery_channels_json, enabled, next_run_at, created_by
			) VALUES ($1,$2,$3,$4,$5::jsonb,$6,$7,$8,$9,$10,$11::jsonb,$12,$13,$14)
			ON CONFLICT (id) DO UPDATE SET
				title = EXCLUDED.title,
				nl_prompt = EXCLUDED.nl_prompt,
				compiled_spec_json = EXCLUDED.compiled_spec_json,
				group_by = EXCLUDED.group_by,
				subgroup_by = EXCLUDED.subgroup_by,
				cron_expr = EXCLUDED.cron_expr,
				timezone = EXCLUDED.timezone,
				month_end_day = EXCLUDED.month_end_day,
				delivery_channels_json = EXCLUDED.delivery_channels_json,
				enabled = EXCLUDED.enabled,
				next_run_at = EXCLUDED.next_run_at,
				updated_at = now()
			RETURNING id, workspace_id, title, nl_prompt, compiled_spec_json, group_by, subgroup_by,
			          cron_expr, timezone, month_end_day, delivery_channels_json, enabled, next_run_at, last_run_at, created_by, updated_at
		`, rep.ID, rep.WorkspaceID, rep.Title, rep.NLPrompt, string(rep.CompiledSpec), rep.GroupBy, rep.SubgroupBy,
			rep.CronExpr, rep.Timezone, rep.MonthEndDay, string(rep.DeliveryChannels), rep.Enabled, rep.NextRunAt, rep.CreatedBy).
			Scan(&out.ID, &out.WorkspaceID, &out.Title, &out.NLPrompt, &out.CompiledSpec, &out.GroupBy, &out.SubgroupBy,
				&out.CronExpr, &out.Timezone, &out.MonthEndDay, &out.DeliveryChannels, &out.Enabled, &out.NextRunAt, &out.LastRunAt, &out.CreatedBy, &out.UpdatedAt)
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// ListReports lists configured NL scheduled reports.
func (s *ReportsStore) ListReports(ctx context.Context, wsID uuid.UUID) ([]ScheduledReport, error) {
	var out []ScheduledReport
	err := s.db.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id, workspace_id, title, nl_prompt, compiled_spec_json, group_by, subgroup_by,
			       cron_expr, timezone, month_end_day, delivery_channels_json, enabled, next_run_at, last_run_at, created_by, updated_at
			FROM public.scheduled_reports
			WHERE workspace_id = $1
			ORDER BY updated_at DESC
		`, wsID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var r ScheduledReport
			if err := rows.Scan(&r.ID, &r.WorkspaceID, &r.Title, &r.NLPrompt, &r.CompiledSpec, &r.GroupBy, &r.SubgroupBy,
				&r.CronExpr, &r.Timezone, &r.MonthEndDay, &r.DeliveryChannels, &r.Enabled, &r.NextRunAt, &r.LastRunAt, &r.CreatedBy, &r.UpdatedAt); err != nil {
				return err
			}
			out = append(out, r)
		}
		return rows.Err()
	})
	return out, err
}

// ExecuteNLReportQuery executes a grouped SQL aggregation over triage_prs (`groupBy -> subgroupBy`),
// formats Markdown + CSV export signed cleanly by HMAC-SHA256, and optionally records report_runs.
func (s *ReportsStore) ExecuteNLReportQuery(ctx context.Context, wsID uuid.UUID, reportID *uuid.UUID, groupBy, subgroupBy string, signingSecret string) (run ReportRun, csvSigned string, err error) {
	return s.ExecuteNLReportQueryWithWindow(ctx, wsID, reportID, groupBy, subgroupBy, 0, signingSecret)
}

// ExecuteNLReportQueryWithWindow runs ExecuteNLReportQuery filtered by windowDays when > 0.
func (s *ReportsStore) ExecuteNLReportQueryWithWindow(ctx context.Context, wsID uuid.UUID, reportID *uuid.UUID, groupBy, subgroupBy string, windowDays int, signingSecret string) (run ReportRun, csvSigned string, err error) {
	colFor := func(dim string) string {
		switch dim {
		case "author_git_id":
			return "author_git_id"
		case "repository_id":
			return "repository_id::text"
		case "computed_priority":
			return "COALESCE(manual_priority, computed_priority, 'none')"
		default:
			return "workflow_bucket"
		}
	}
	gCol := colFor(groupBy)
	sCol := colFor(subgroupBy)

	type aggRow struct {
		G string
		S string
		N int
	}
	var rowsData []aggRow
	err = s.db.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		whereClause := "WHERE workspace_id = $1"
		args := []any{wsID}
		if windowDays > 0 {
			whereClause += " AND created_at >= now() - ($2 * interval '1 day')"
			args = append(args, windowDays)
		}
		q := fmt.Sprintf(`
			SELECT %s AS grp, %s AS subgrp, COUNT(*)::int
			FROM public.triage_prs
			%s
			GROUP BY 1, 2
			ORDER BY 3 DESC
			LIMIT 200
		`, gCol, sCol, whereClause)
		rows, err := tx.Query(ctx, q, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var ar aggRow
			if err := rows.Scan(&ar.G, &ar.S, &ar.N); err != nil {
				return err
			}
			rowsData = append(rowsData, ar)
		}
		if err := rows.Err(); err != nil {
			return err
		}

		// When triage_prs has not been populated yet, aggregate directly from real
		// workspace platform_pull_requests so ad-hoc CSV reports still reflect real PR activity.
		if len(rowsData) == 0 {
			pColFor := func(dim string) string {
				switch dim {
				case "author_git_id":
					return "COALESCE(NULLIF(user_data->>'login', ''), NULLIF(user_data->>'username', ''), NULLIF(user_data->>'name', ''), 'unknown')"
				case "repository_id":
					return "COALESCE(NULLIF(repository_data->>'fullName', ''), repository_id)"
				case "computed_priority":
					return "LOWER(COALESCE(NULLIF(status, ''), CASE WHEN merged THEN 'merged' ELSE 'open' END))"
				default:
					return "CASE WHEN merged THEN 'merged' WHEN is_draft THEN 'draft' ELSE LOWER(COALESCE(NULLIF(status, ''), 'open')) END"
				}
			}
			pq := fmt.Sprintf(`
				SELECT %s AS grp, %s AS subgrp, COUNT(*)::int
				FROM public.platform_pull_requests
				%s
				GROUP BY 1, 2
				ORDER BY 3 DESC
				LIMIT 200
			`, pColFor(groupBy), pColFor(subgroupBy), whereClause)
			pRows, pErr := tx.Query(ctx, pq, args...)
			if pErr != nil {
				return pErr
			}
			defer pRows.Close()
			for pRows.Next() {
				var ar aggRow
				if scanErr := pRows.Scan(&ar.G, &ar.S, &ar.N); scanErr != nil {
					return scanErr
				}
				rowsData = append(rowsData, ar)
			}
			if rErr := pRows.Err(); rErr != nil {
				return rErr
			}
		}
		return nil
	})
	if err != nil {
		return ReportRun{}, "", err
	}

	var csvBuf strings.Builder
	w := csv.NewWriter(&csvBuf)
	_ = w.Write([]string{groupBy, subgroupBy, "count"})
	var md strings.Builder
	md.WriteString(fmt.Sprintf("| %s | %s | Count |\n|---|---|---|\n", groupBy, subgroupBy))
	for _, r := range rowsData {
		_ = w.Write([]string{r.G, r.S, fmt.Sprintf("%d", r.N)})
		md.WriteString(fmt.Sprintf("| `%s` | `%s` | %d |\n", r.G, r.S, r.N))
	}
	w.Flush()
	csvText := csvBuf.String()

	sig := ""
	if strings.TrimSpace(signingSecret) != "" {
		mac := hmac.New(sha256.New, []byte(signingSecret))
		mac.Write([]byte(csvText))
		sig = hex.EncodeToString(mac.Sum(nil))
	}

	run = ReportRun{
		ID:              uuid.New(),
		WorkspaceID:     wsID,
		Status:          "completed",
		RowCount:        len(rowsData),
		SummaryMarkdown: md.String(),
		SignedExportKey: sig,
		CreatedAt:       time.Now().UTC(),
	}
	if reportID != nil && *reportID != uuid.Nil {
		run.ReportID = *reportID
		now := time.Now().UTC()
		run.CompletedAt = &now
		_ = s.db.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `
				INSERT INTO public.report_runs (
					id, workspace_id, report_id, status, row_count, summary_markdown, signed_export_key, completed_at
				) VALUES ($1,$2,$3,'completed',$4,$5,$6,$7)
			`, run.ID, wsID, *reportID, run.RowCount, run.SummaryMarkdown, run.SignedExportKey, now)
			return err
		})
	}
	return run, csvText, nil
}

// ListReportRuns lists persisted execution runs for a scheduled report (or latest workspace runs if reportID is nil).
func (s *ReportsStore) ListReportRuns(ctx context.Context, wsID uuid.UUID, reportID *uuid.UUID, limit int) ([]ReportRun, error) {
	if limit <= 0 || limit > 100 {
		limit = 25
	}
	var out []ReportRun
	err := s.db.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		q := `
			SELECT id, workspace_id, report_id, status, row_count, summary_markdown, signed_export_key, created_at, completed_at
			FROM public.report_runs
			WHERE workspace_id = $1
		`
		args := []any{wsID}
		if reportID != nil && *reportID != uuid.Nil {
			q += " AND report_id = $2 ORDER BY created_at DESC LIMIT $3"
			args = append(args, *reportID, limit)
		} else {
			q += " ORDER BY created_at DESC LIMIT $2"
			args = append(args, limit)
		}
		rows, err := tx.Query(ctx, q, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var r ReportRun
			if err := rows.Scan(&r.ID, &r.WorkspaceID, &r.ReportID, &r.Status, &r.RowCount, &r.SummaryMarkdown, &r.SignedExportKey, &r.CreatedAt, &r.CompletedAt); err != nil {
				return err
			}
			out = append(out, r)
		}
		return rows.Err()
	})
	return out, err
}

// DeleteReport removes a scheduled report cleanly inside tenant scope.
func (s *ReportsStore) DeleteReport(ctx context.Context, wsID, reportID uuid.UUID) error {
	return s.db.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `DELETE FROM public.scheduled_reports WHERE workspace_id = $1 AND id = $2`, wsID, reportID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return pgx.ErrNoRows
		}
		return nil
	})
}

// SetReportEnabled toggles scheduled report execution and recomputes next_run_at when re-enabled.
func (s *ReportsStore) SetReportEnabled(ctx context.Context, wsID, reportID uuid.UUID, enabled bool) (*ScheduledReport, error) {
	var out ScheduledReport
	err := s.db.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `
			SELECT id, workspace_id, title, nl_prompt, compiled_spec_json, group_by, subgroup_by,
			       cron_expr, timezone, month_end_day, delivery_channels_json, enabled, next_run_at, last_run_at, created_by, updated_at
			FROM public.scheduled_reports
			WHERE workspace_id = $1 AND id = $2
		`, wsID, reportID).Scan(&out.ID, &out.WorkspaceID, &out.Title, &out.NLPrompt, &out.CompiledSpec, &out.GroupBy, &out.SubgroupBy,
			&out.CronExpr, &out.Timezone, &out.MonthEndDay, &out.DeliveryChannels, &out.Enabled, &out.NextRunAt, &out.LastRunAt, &out.CreatedBy, &out.UpdatedAt)
		if err != nil {
			return err
		}
		var nextPtr *time.Time
		if enabled {
			nAt, nErr := NextReportRunAfter(out.CronExpr, out.Timezone, out.MonthEndDay, time.Now().UTC())
			if nErr != nil {
				return nErr
			}
			nextPtr = &nAt
		}
		return tx.QueryRow(ctx, `
			UPDATE public.scheduled_reports
			SET enabled = $3, next_run_at = $4, updated_at = now()
			WHERE workspace_id = $1 AND id = $2
			RETURNING enabled, next_run_at, updated_at
		`, wsID, reportID, enabled, nextPtr).Scan(&out.Enabled, &out.NextRunAt, &out.UpdatedAt)
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}
