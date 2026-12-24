package database

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// AnalyticsPREvent models a high-throughput pull request lifecycle event in the partitioned warehouse.
type AnalyticsPREvent struct {
	ID                uuid.UUID  `json:"id"`
	WorkspaceID       uuid.UUID  `json:"workspace_id"`
	RepositoryID      uuid.UUID  `json:"repository_id"`
	PRNumber          int        `json:"pr_number"`
	PRTitle           string     `json:"pr_title"`
	Category          string     `json:"category"` // feature, bug_fix, security, refactor
	AuthorEmail       string     `json:"author_email"`
	LinesAdded        int        `json:"lines_added"`
	LinesDeleted      int        `json:"lines_deleted"`
	FilesChanged      int        `json:"files_changed"`
	TurnaroundSeconds *int       `json:"turnaround_seconds,omitempty"`
	ReviewStatus      string     `json:"review_status"` // APPROVED, CHANGES_REQUESTED, MERGED, CLOSED
	CreatedAt         time.Time  `json:"created_at"`
	MergedAt          *time.Time `json:"merged_at,omitempty"`
}

// DORARollupRow represents a pre-aggregated daily DORA record.
type DORARollupRow struct {
	ID                  uuid.UUID  `json:"id"`
	WorkspaceID         uuid.UUID  `json:"workspace_id"`
	RepositoryID        *uuid.UUID `json:"repository_id,omitempty"`
	RollupDate          time.Time  `json:"rollup_date"`
	DeploymentFrequency *float64   `json:"deployment_frequency"`
	LeadTimeSeconds     *float64   `json:"lead_time_seconds"`
	LeadTimeP90Seconds  *float64   `json:"lead_time_p90_seconds"`
	ChangeFailureRate   *float64   `json:"change_failure_rate"`
	MTTRSeconds         *float64   `json:"mttr_seconds"`
	TotalReviews        int        `json:"total_reviews"`
	TotalFindings       int        `json:"total_findings"`
	CleanReviewsCount   int        `json:"clean_reviews_count"`
	CalculatedAt        time.Time  `json:"calculated_at"`
}

// DORAReport presents the 4 canonical DORA metrics with machine-readable absence reasons.
// Adheres strictly to Master Rule 2.7: nil pointers when unmeasured, accompanied by unavailable flags.
type DORAReport struct {
	WorkspaceID         uuid.UUID `json:"workspace_id"`
	PeriodStart         time.Time `json:"period_start"`
	PeriodEnd           time.Time `json:"period_end"`
	DeploymentFrequency *float64  `json:"deployment_frequency"` // merges per day
	LeadTimeSeconds     *float64  `json:"lead_time_seconds"`    // median turnaround time
	LeadTimeP90Seconds  *float64  `json:"lead_time_p90_seconds"`
	ChangeFailureRate   *float64  `json:"change_failure_rate"` // ratio (0.0 to 1.0)
	MTTRSeconds         *float64  `json:"mttr_seconds"`
	TotalReviews        int       `json:"total_reviews"`
	TotalFindings       int       `json:"total_findings"`
	Unavailable         []string  `json:"unavailable,omitempty"` // reasons: "insufficient_data", "no_data_source"
}

// InsertAnalyticsPREvent writes a PR lifecycle record into the partitioned warehouse table.
func (r *Repository) InsertAnalyticsPREvent(ctx context.Context, ev *AnalyticsPREvent) error {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return fmt.Errorf("database client is not initialized")
	}
	if ev.ID == uuid.Nil {
		ev.ID = uuid.New()
	}
	if ev.CreatedAt.IsZero() {
		ev.CreatedAt = time.Now().UTC()
	}

	query := `
		INSERT INTO analytics_pull_request_events (
			id, workspace_id, repository_id, pr_number, pr_title,
			category, author_email, lines_added, lines_deleted, files_changed,
			turnaround_seconds, review_status, created_at, merged_at
		) VALUES (
			$1, $2, $3, $4, $5,
			$6, $7, $8, $9, $10,
			$11, $12, $13, $14
		)
	`
	return r.client.ExecWithTenant(ctx, ev.WorkspaceID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, query,
			ev.ID, ev.WorkspaceID, ev.RepositoryID, ev.PRNumber, ev.PRTitle,
			ev.Category, ev.AuthorEmail, ev.LinesAdded, ev.LinesDeleted, ev.FilesChanged,
			ev.TurnaroundSeconds, ev.ReviewStatus, ev.CreatedAt, ev.MergedAt,
		)
		return err
	})
}

// ComputeAndStoreDORARollups processes PR events into daily rollups across active workspaces.
func (r *Repository) ComputeAndStoreDORARollups(ctx context.Context, rollupDate time.Time) error {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return fmt.Errorf("database client is not initialized")
	}

	targetDate := rollupDate.UTC().Truncate(24 * time.Hour)
	nextDate := targetDate.Add(24 * time.Hour)

	// Cross-tenant aggregation running as system worker
	return r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		// Calculate daily rollups from real events in analytics_pull_request_events
		query := `
			WITH daily_stats AS (
				SELECT 
					workspace_id,
					repository_id,
					COUNT(*) AS total_prs,
					COUNT(CASE WHEN review_status = 'MERGED' THEN 1 END) AS merged_count,
					PERCENTILE_CONT(0.50) WITHIN GROUP (ORDER BY turnaround_seconds) FILTER (WHERE turnaround_seconds IS NOT NULL) AS p50_turnaround,
					PERCENTILE_CONT(0.90) WITHIN GROUP (ORDER BY turnaround_seconds) FILTER (WHERE turnaround_seconds IS NOT NULL) AS p90_turnaround,
					COUNT(CASE WHEN category IN ('bug_fix', 'hotfix') THEN 1 END)::float8 / NULLIF(COUNT(*), 0)::float8 AS failure_rate,
					AVG(turnaround_seconds) FILTER (WHERE category IN ('bug_fix', 'hotfix')) AS mttr
				FROM analytics_pull_request_events
				WHERE created_at >= $1 AND created_at < $2
				GROUP BY workspace_id, repository_id
			)
			INSERT INTO materialized_dora_daily_rollups (
				id, workspace_id, repository_id, rollup_date,
				deployment_frequency, lead_time_seconds, lead_time_p90_seconds,
				change_failure_rate, mttr_seconds, total_reviews, calculated_at
			)
			SELECT 
				gen_random_uuid(),
				ds.workspace_id,
				ds.repository_id,
				$1::date,
				ds.merged_count::float8,
				ds.p50_turnaround,
				ds.p90_turnaround,
				ds.failure_rate,
				ds.mttr,
				ds.total_prs,
				NOW()
			FROM daily_stats ds
			ON CONFLICT (workspace_id, COALESCE(repository_id, '00000000-0000-0000-0000-000000000000'::uuid), rollup_date)
			DO UPDATE SET
				deployment_frequency = EXCLUDED.deployment_frequency,
				lead_time_seconds = EXCLUDED.lead_time_seconds,
				lead_time_p90_seconds = EXCLUDED.lead_time_p90_seconds,
				change_failure_rate = EXCLUDED.change_failure_rate,
				mttr_seconds = EXCLUDED.mttr_seconds,
				total_reviews = EXCLUDED.total_reviews,
				calculated_at = NOW();
		`
		_, err := tx.Exec(ctx, query, targetDate, nextDate)
		return err
	})
}

// GetDORAMetrics compiles genuine measured DORA metrics over a given window.
// Window-exact percentiles (p50/p90 turnaround) and failure/MTTR ratios are computed directly
// from analytics_pull_request_events rather than averaging daily rollups (avoiding Simpson's paradox).
// Note: change_failure_rate and mttr_seconds currently use category IN ('bug_fix', 'hotfix')
// as a proxy until dedicated deployment/incident events are ingested.
// In compliance with Rule 2.7, absent metrics are strictly returned as nil with unavailable reasons.
func (r *Repository) GetDORAMetrics(ctx context.Context, workspaceID uuid.UUID, since time.Time) (*DORAReport, error) {
	report := &DORAReport{
		WorkspaceID: workspaceID,
		PeriodStart: since.UTC(),
		PeriodEnd:   time.Now().UTC(),
		Unavailable: make([]string, 0),
	}

	if r == nil || r.client == nil || r.client.Pool == nil {
		report.Unavailable = append(report.Unavailable, "no_data_source")
		return report, nil
	}

	rollupQuery := `
		SELECT
			COALESCE(SUM(deployment_frequency), 0),
			COALESCE(SUM(total_reviews), 0),
			COALESCE(SUM(total_findings), 0),
			COUNT(*)
		FROM materialized_dora_daily_rollups
		WHERE workspace_id = $1 AND rollup_date >= $2::date
	`
	exactWindowQuery := `
		SELECT
			PERCENTILE_CONT(0.50) WITHIN GROUP (ORDER BY turnaround_seconds) FILTER (WHERE turnaround_seconds IS NOT NULL),
			PERCENTILE_CONT(0.90) WITHIN GROUP (ORDER BY turnaround_seconds) FILTER (WHERE turnaround_seconds IS NOT NULL),
			COUNT(CASE WHEN category IN ('bug_fix', 'hotfix') THEN 1 END)::float8 / NULLIF(COUNT(*), 0)::float8,
			AVG(turnaround_seconds) FILTER (WHERE category IN ('bug_fix', 'hotfix')),
			COUNT(*)
		FROM analytics_pull_request_events
		WHERE workspace_id = $1 AND created_at >= $2
	`

	var (
		deployFreq    float64
		leadTime      *float64
		leadTimeP90   *float64
		failureRate   *float64
		mttr          *float64
		totalReviews  int
		totalFindings int
		rowCount      int
		eventCount    int
	)

	sinceDay := since.UTC().Truncate(24 * time.Hour)
	err := r.client.ExecWithTenant(ctx, workspaceID, func(tx pgx.Tx) error {
		if qErr := tx.QueryRow(ctx, rollupQuery, workspaceID, sinceDay).Scan(
			&deployFreq, &totalReviews, &totalFindings, &rowCount,
		); qErr != nil {
			return qErr
		}
		return tx.QueryRow(ctx, exactWindowQuery, workspaceID, sinceDay).Scan(
			&leadTime, &leadTimeP90, &failureRate, &mttr, &eventCount,
		)
	})
	if err != nil {
		report.Unavailable = append(report.Unavailable, "insufficient_data")
		return report, nil
	}

	if (rowCount == 0 || totalReviews == 0) && eventCount == 0 {
		report.Unavailable = append(report.Unavailable, "insufficient_data")
		return report, nil
	}

	if rowCount > 0 && totalReviews > 0 {
		report.DeploymentFrequency = &deployFreq
	}
	report.LeadTimeSeconds = leadTime
	report.LeadTimeP90Seconds = leadTimeP90
	report.ChangeFailureRate = failureRate
	report.MTTRSeconds = mttr
	report.TotalReviews = totalReviews
	report.TotalFindings = totalFindings

	if report.DeploymentFrequency == nil {
		report.Unavailable = append(report.Unavailable, "deployment_frequency:insufficient_data")
	}
	if report.LeadTimeSeconds == nil {
		report.Unavailable = append(report.Unavailable, "lead_time:insufficient_data")
	}
	if report.ChangeFailureRate == nil {
		report.Unavailable = append(report.Unavailable, "change_failure_rate:insufficient_data")
	}
	if report.MTTRSeconds == nil {
		report.Unavailable = append(report.Unavailable, "mttr:insufficient_data")
	}

	return report, nil
}

// PlatformPRTelemetryInput carries real PR metadata and lifecycle telemetry to persist
// into platform_pull_requests and analytics_pull_request_events for Cockpit metrics.
type PlatformPRTelemetryInput struct {
	WorkspaceID       uuid.UUID
	RepositoryID      uuid.UUID
	RepoNamespace     string
	PRNumber          int
	Title             string
	Provider          string
	Status            string // OPEN, CLOSED, MERGED
	Merged            bool
	IsDraft           bool
	URL               string
	BaseBranchRef     string
	HeadBranchRef     string
	AuthorUsername    string
	Additions         int
	Deletions         int
	ChangedFiles      int
	Category          string // bug_fix, security, feature, refactor
	ReviewStatus      string // PENDING, APPROVED, CHANGES_REQUESTED, MERGED, CLOSED
	TurnaroundSeconds *int
	OpenedAt          *time.Time
	ClosedAt          *time.Time
	MergedAt          *time.Time
}

// UpsertPlatformPullRequestAndEvent persists real PR metadata and DORA telemetry into
// platform_pull_requests and analytics_pull_request_events within a single tenant tx.
func (r *Repository) UpsertPlatformPullRequestAndEvent(ctx context.Context, in PlatformPRTelemetryInput) error {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil
	}
	if in.WorkspaceID == uuid.Nil || in.RepositoryID == uuid.Nil || in.PRNumber <= 0 {
		return nil
	}

	now := time.Now().UTC()
	provider := strings.ToUpper(strings.TrimSpace(in.Provider))
	switch provider {
	case "", "GITHUB":
		provider = "GITHUB"
	case "GITLAB":
		provider = "GITLAB"
	case "BITBUCKET":
		provider = "BITBUCKET"
	case "AZURE", "AZURE_REPOS":
		provider = "AZURE_REPOS"
	}

	status := strings.ToUpper(strings.TrimSpace(in.Status))
	if in.Merged {
		status = "MERGED"
	}
	if status != "OPEN" && status != "CLOSED" && status != "MERGED" {
		status = "OPEN"
	}

	title := strings.TrimSpace(in.Title)
	if title == "" {
		title = fmt.Sprintf("PR #%d", in.PRNumber)
	}
	if len(title) > 512 {
		title = title[:512]
	}

	prURL := strings.TrimSpace(in.URL)
	if prURL == "" && strings.Contains(in.RepoNamespace, "/") {
		switch provider {
		case "GITLAB":
			prURL = fmt.Sprintf("https://gitlab.com/%s/-/merge_requests/%d", in.RepoNamespace, in.PRNumber)
		case "BITBUCKET":
			prURL = fmt.Sprintf("https://bitbucket.org/%s/pull-requests/%d", in.RepoNamespace, in.PRNumber)
		default:
			prURL = fmt.Sprintf("https://github.com/%s/pull/%d", in.RepoNamespace, in.PRNumber)
		}
	}

	author := strings.TrimSpace(in.AuthorUsername)
	userJSON, _ := json.Marshal(map[string]string{
		"login":    author,
		"username": author,
		"name":     author,
	})
	orgName := ""
	repoName := in.RepoNamespace
	if parts := strings.SplitN(in.RepoNamespace, "/", 2); len(parts) == 2 {
		orgName = parts[0]
		repoName = parts[1]
	}
	repoJSON, _ := json.Marshal(map[string]string{
		"id":               in.RepositoryID.String(),
		"full_name":        in.RepoNamespace,
		"name":             repoName,
		"organizationName": orgName,
	})

	openedAt := now
	if in.OpenedAt != nil && !in.OpenedAt.IsZero() {
		openedAt = in.OpenedAt.UTC()
	}
	var closedAt *time.Time
	if in.ClosedAt != nil && !in.ClosedAt.IsZero() {
		t := in.ClosedAt.UTC()
		closedAt = &t
	} else if in.MergedAt != nil && !in.MergedAt.IsZero() {
		t := in.MergedAt.UTC()
		closedAt = &t
	} else if status == "CLOSED" || status == "MERGED" {
		closedAt = &now
	}

	totalChanges := in.Additions + in.Deletions
	if totalChanges == 0 && (in.Additions > 0 || in.Deletions > 0) {
		totalChanges = in.Additions + in.Deletions
	}

	category := inferAnalyticsPRCategory(in.Category, title)
	reviewStatus := strings.ToUpper(strings.TrimSpace(in.ReviewStatus))
	if reviewStatus == "" {
		if in.Merged {
			reviewStatus = "MERGED"
		} else if status == "CLOSED" {
			reviewStatus = "CLOSED"
		} else {
			reviewStatus = "PENDING"
		}
	}

	return r.client.ExecWithTenant(ctx, in.WorkspaceID, func(tx pgx.Tx) error {
		upsertPR := `
			INSERT INTO platform_pull_requests (
				id, workspace_id, repository_id, number, title, status, merged,
				is_draft, provider, url, base_branch_ref, head_branch_ref,
				user_data, repository_data, total_added, total_deleted, total_changes,
				opened_at, closed_at, created_at, updated_at
			) VALUES (
				$1, $2, $3, $4, $5, $6, $7,
				$8, $9, $10, $11, $12,
				$13::jsonb, $14::jsonb, $15, $16, $17,
				$18, $19, $20, $20
			)
			ON CONFLICT (workspace_id, repository_id, number) DO UPDATE SET
				title = CASE WHEN EXCLUDED.title <> '' THEN EXCLUDED.title ELSE platform_pull_requests.title END,
				status = CASE WHEN EXCLUDED.status IN ('CLOSED', 'MERGED') OR platform_pull_requests.status = 'OPEN' THEN EXCLUDED.status ELSE platform_pull_requests.status END,
				merged = platform_pull_requests.merged OR EXCLUDED.merged,
				is_draft = EXCLUDED.is_draft,
				url = CASE WHEN EXCLUDED.url <> '' THEN EXCLUDED.url ELSE platform_pull_requests.url END,
				base_branch_ref = CASE WHEN EXCLUDED.base_branch_ref <> '' THEN EXCLUDED.base_branch_ref ELSE platform_pull_requests.base_branch_ref END,
				head_branch_ref = CASE WHEN EXCLUDED.head_branch_ref <> '' THEN EXCLUDED.head_branch_ref ELSE platform_pull_requests.head_branch_ref END,
				user_data = CASE WHEN EXCLUDED.user_data::text <> '{}' THEN EXCLUDED.user_data ELSE platform_pull_requests.user_data END,
				repository_data = CASE WHEN EXCLUDED.repository_data::text <> '{}' THEN EXCLUDED.repository_data ELSE platform_pull_requests.repository_data END,
				total_added = CASE WHEN EXCLUDED.total_added > 0 THEN EXCLUDED.total_added ELSE platform_pull_requests.total_added END,
				total_deleted = CASE WHEN EXCLUDED.total_deleted > 0 THEN EXCLUDED.total_deleted ELSE platform_pull_requests.total_deleted END,
				total_changes = CASE WHEN EXCLUDED.total_changes > 0 THEN EXCLUDED.total_changes ELSE platform_pull_requests.total_changes END,
				opened_at = COALESCE(platform_pull_requests.opened_at, EXCLUDED.opened_at),
				closed_at = COALESCE(EXCLUDED.closed_at, platform_pull_requests.closed_at),
				updated_at = EXCLUDED.updated_at
		`
		if _, err := tx.Exec(ctx, upsertPR,
			uuid.New(), in.WorkspaceID, in.RepositoryID.String(), in.PRNumber, title, status, in.Merged,
			in.IsDraft, provider, prURL, in.BaseBranchRef, in.HeadBranchRef,
			string(userJSON), string(repoJSON), in.Additions, in.Deletions, totalChanges,
			openedAt, closedAt, now,
		); err != nil {
			return fmt.Errorf("upsert platform_pull_requests: %w", err)
		}

		// Keep one analytics_pull_request_events row per PR and update lifecycle fields as events progress.
		var existingID uuid.UUID
		var existingCreatedAt time.Time
		findErr := tx.QueryRow(ctx, `
			SELECT id, created_at
			FROM analytics_pull_request_events
			WHERE workspace_id = $1 AND repository_id = $2 AND pr_number = $3
			ORDER BY created_at DESC
			LIMIT 1
		`, in.WorkspaceID, in.RepositoryID, in.PRNumber).Scan(&existingID, &existingCreatedAt)

		if findErr == nil {
			_, updErr := tx.Exec(ctx, `
				UPDATE analytics_pull_request_events
				SET pr_title = CASE WHEN $4 <> '' THEN $4 ELSE pr_title END,
				    category = CASE WHEN $5 <> '' THEN $5 ELSE category END,
				    author_email = CASE WHEN $6 <> '' THEN $6 ELSE author_email END,
				    lines_added = CASE WHEN $7 > 0 THEN $7 ELSE lines_added END,
				    lines_deleted = CASE WHEN $8 > 0 THEN $8 ELSE lines_deleted END,
				    files_changed = CASE WHEN $9 > 0 THEN $9 ELSE files_changed END,
				    turnaround_seconds = COALESCE($10, turnaround_seconds),
				    review_status = CASE WHEN $11 <> '' THEN $11 ELSE review_status END,
				    merged_at = COALESCE($12, merged_at)
				WHERE id = $1 AND created_at = $2 AND workspace_id = $3
			`, existingID, existingCreatedAt, in.WorkspaceID,
				title, category, author, in.Additions, in.Deletions, in.ChangedFiles,
				in.TurnaroundSeconds, reviewStatus, in.MergedAt,
			)
			if updErr != nil {
				return fmt.Errorf("update analytics_pull_request_events: %w", updErr)
			}
			return nil
		}
		if !errors.Is(findErr, pgx.ErrNoRows) {
			return fmt.Errorf("lookup analytics_pull_request_events: %w", findErr)
		}

		_, insErr := tx.Exec(ctx, `
			INSERT INTO analytics_pull_request_events (
				id, workspace_id, repository_id, pr_number, pr_title,
				category, author_email, lines_added, lines_deleted, files_changed,
				turnaround_seconds, review_status, created_at, merged_at
			) VALUES (
				$1, $2, $3, $4, $5,
				$6, $7, $8, $9, $10,
				$11, $12, $13, $14
			)
		`, uuid.New(), in.WorkspaceID, in.RepositoryID, in.PRNumber, title,
			category, author, in.Additions, in.Deletions, in.ChangedFiles,
			in.TurnaroundSeconds, reviewStatus, openedAt, in.MergedAt,
		)
		if insErr != nil {
			return fmt.Errorf("insert analytics_pull_request_events: %w", insErr)
		}
		return nil
	})
}

func inferAnalyticsPRCategory(explicit, title string) string {
	trimmed := strings.ToLower(strings.TrimSpace(explicit))
	if trimmed != "" {
		return trimmed
	}
	lowerTitle := strings.ToLower(title)
	switch {
	case strings.Contains(lowerTitle, "fix") || strings.Contains(lowerTitle, "bug") || strings.Contains(lowerTitle, "hotfix"):
		return "bug_fix"
	case strings.Contains(lowerTitle, "sec") || strings.Contains(lowerTitle, "cve") || strings.Contains(lowerTitle, "auth"):
		return "security"
	case strings.Contains(lowerTitle, "refactor") || strings.Contains(lowerTitle, "cleanup"):
		return "refactor"
	default:
		return "feature"
	}
}
