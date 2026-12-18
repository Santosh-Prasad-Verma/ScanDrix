package suite

import (
	"bytes"
	"context"
	"encoding/csv"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/database"
)

// Service executes workspace-scoped PostgreSQL analytics queries over real review,
// pre-merge gate, knowledge base, IDE/CLI, Triage, Secure, ChatOps, and Automation tables.
type Service struct {
	db *database.Client
}

// NewService constructs an analytics suite service backed by a PostgreSQL client.
func NewService(db *database.Client) *Service {
	return &Service{db: db}
}

func ptrFloat(v float64) *float64 {
	return &v
}

func ptrInt(v int) *int {
	return &v
}

func percentPtr(part, total int) *float64 {
	if total <= 0 {
		return nil
	}
	v := float64(part) / float64(total) * 100.0
	return &v
}

func ratioPtr(num, den int) *float64 {
	if den <= 0 {
		return nil
	}
	v := float64(num) / float64(den)
	return &v
}

func round1(v float64) float64 {
	return float64(int(v*10+0.5)) / 10.0
}

func clampFilter(f QueryFilter) QueryFilter {
	now := time.Now().UTC()
	if f.End.IsZero() {
		f.End = now
	}
	if f.Start.IsZero() || !f.Start.Before(f.End) {
		f.Start = f.End.AddDate(0, 0, -30)
	}
	if f.Page < 1 {
		f.Page = 1
	}
	if f.Limit < 1 || f.Limit > 100 {
		f.Limit = 25
	}
	f.Author = strings.TrimSpace(f.Author)
	f.Severity = strings.ToUpper(strings.TrimSpace(f.Severity))
	f.Status = strings.TrimSpace(f.Status)
	f.Mode = strings.TrimSpace(f.Mode)
	f.Search = strings.TrimSpace(f.Search)
	return f
}

// GetFilters returns real tracked repositories and PR authors in the workspace.
func (s *Service) GetFilters(ctx context.Context, wsID uuid.UUID) (*FiltersResponse, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("analytics database unavailable")
	}
	out := &FiltersResponse{
		Repositories: []FilterOption{},
		Authors:      []string{},
	}
	err := s.db.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id::text, namespace_path
			FROM tracked_repositories
			WHERE workspace_id = $1 AND is_active = true
			ORDER BY namespace_path ASC
		`, wsID)
		if err != nil {
			return err
		}
		for rows.Next() {
			var opt FilterOption
			if err := rows.Scan(&opt.ID, &opt.Label); err != nil {
				rows.Close()
				return err
			}
			out.Repositories = append(out.Repositories, opt)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()

		arows, err := tx.Query(ctx, `
			SELECT DISTINCT author_username
			FROM pull_request_reviews
			WHERE workspace_id = $1 AND author_username <> ''
			ORDER BY author_username ASC
			LIMIT 200
		`, wsID)
		if err != nil {
			return err
		}
		defer arows.Close()
		for arows.Next() {
			var a string
			if err := arows.Scan(&a); err != nil {
				return err
			}
			out.Authors = append(out.Authors, a)
		}
		return arows.Err()
	})
	return out, err
}

// GetPRReviewsSummary computes every card shown on the PR reviews -> Summary dashboard.
func (s *Service) GetPRReviewsSummary(ctx context.Context, wsID uuid.UUID, raw QueryFilter) (*PRReviewsSummaryResponse, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("analytics database unavailable")
	}
	f := clampFilter(raw)
	out := &PRReviewsSummaryResponse{
		Start:                    f.Start,
		End:                      f.End,
		CommentsBySeverityWeekly: []WeeklySeverityPoint{},
		SeverityDistribution:     []DistributionBucket{},
		CommentsByCategoryWeekly: []WeeklyCategoryPoint{},
		CategoryDistribution:     []DistributionBucket{},
		CategoryNames:            []string{},
		Unavailable:              []UnavailableMetric{},
	}

	err := s.db.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		var distinctReviewedPRs int
		var findingsAccepted int

		// 1. Core counts & review iterations from pull_request_reviews + code_findings
		if err := tx.QueryRow(ctx, `
			WITH scoped_reviews AS (
				SELECT id, repository_id, pull_number, author_username, state, created_at
				FROM pull_request_reviews
				WHERE workspace_id = $1
				  AND ($2::uuid IS NULL OR repository_id = $2)
				  AND ($3 = '' OR LOWER(author_username) = LOWER($3))
				  AND created_at >= $4 AND created_at < $5
			),
			scoped_findings AS (
				SELECT cf.id, cf.severity, cf.category, cf.status
				FROM code_findings cf
				JOIN scoped_reviews r ON r.id = cf.review_id
				WHERE cf.workspace_id = $1
			)
			SELECT
				(SELECT COUNT(DISTINCT repository_id)::int FROM scoped_reviews),
				(SELECT COUNT(*)::int FROM scoped_reviews WHERE state = 'FAILED'),
				(SELECT COUNT(DISTINCT (repository_id::text || ':' || pull_number::text))::int FROM scoped_reviews),
				(SELECT COUNT(*)::int FROM scoped_findings),
				(SELECT COUNT(*)::int FROM scoped_findings sf
				 WHERE sf.status = 'RESOLVED' OR EXISTS (
					SELECT 1 FROM finding_feedback ff
					WHERE ff.finding_id = sf.id
					  AND LOWER(ff.sentiment) IN ('positive', 'thumbs_up', 'helpful', 'up')
				 )),
				(SELECT COUNT(*)::int FROM scoped_findings
				 WHERE LOWER(category) LIKE '%sec%' OR LOWER(category) IN ('sast', 'vulnerability', 'injection', 'auth', 'crypto')),
				(SELECT COUNT(*)::int FROM scoped_findings
				 WHERE LOWER(category) IN ('style', 'lint', 'linter', 'formatting', 'naming', 'clean_code')),
				(SELECT COUNT(DISTINCT lower_author)::int FROM (
					SELECT LOWER(author_username) AS lower_author FROM scoped_reviews WHERE author_username <> ''
				 ) au WHERE EXISTS (
					SELECT 1 FROM team_members tm
					JOIN teams t ON t.id = tm.team_id AND t.workspace_id = $1
					WHERE LOWER(SPLIT_PART(tm.email, '@', 1)) = au.lower_author OR LOWER(tm.email) = au.lower_author
				 )),
				(SELECT COUNT(DISTINCT lower_author)::int FROM (
					SELECT LOWER(author_username) AS lower_author FROM scoped_reviews WHERE author_username <> ''
				 ) au WHERE NOT EXISTS (
					SELECT 1 FROM team_members tm
					JOIN teams t ON t.id = tm.team_id AND t.workspace_id = $1
					WHERE LOWER(SPLIT_PART(tm.email, '@', 1)) = au.lower_author OR LOWER(tm.email) = au.lower_author
				 ))
		`, wsID, f.RepositoryID, f.Author, f.Start, f.End).Scan(
			&out.ActiveRepositories,
			&out.PipelineFailures,
			&distinctReviewedPRs,
			&out.ScanDrixCommentsPosted,
			&findingsAccepted,
			&out.ToolFindingsSAST,
			&out.ToolFindingsLinter,
			&out.ActiveUsersAssigned,
			&out.ActiveUsersUnassigned,
		); err != nil {
			return err
		}
		out.ToolFindingsOther = max(0, out.ScanDrixCommentsPosted-out.ToolFindingsSAST-out.ToolFindingsLinter)

		// Also compute total review runs for iterations/PR
		var totalReviewRuns int
		if err := tx.QueryRow(ctx, `
			SELECT COUNT(*)::int
			FROM pull_request_reviews
			WHERE workspace_id = $1
			  AND ($2::uuid IS NULL OR repository_id = $2)
			  AND ($3 = '' OR LOWER(author_username) = LOWER($3))
			  AND created_at >= $4 AND created_at < $5
		`, wsID, f.RepositoryID, f.Author, f.Start, f.End).Scan(&totalReviewRuns); err != nil {
			return err
		}
		out.AvgIterationsPerPR = ratioPtr(totalReviewRuns, distinctReviewedPRs)
		if out.ScanDrixCommentsPosted > 0 {
			rate := round1(float64(findingsAccepted) / float64(out.ScanDrixCommentsPosted) * 100.0)
			out.AcceptanceRate = &rate
		} else {
			out.Unavailable = append(out.Unavailable, UnavailableMetric{
				Metric: "acceptanceRate", Reason: ReasonInsufficient,
				Detail: "No ScanDrix review comments posted in this reporting window.",
			})
		}
		if distinctReviewedPRs > 0 {
			avg := round1(float64(out.ScanDrixCommentsPosted) / float64(distinctReviewedPRs))
			out.AvgCommentsPerPRByScanDrix = &avg
		} else {
			out.Unavailable = append(out.Unavailable, UnavailableMetric{
				Metric: "avgCommentsPerPrByScanDrix", Reason: ReasonInsufficient,
				Detail: "No pull requests reviewed in this reporting window.",
			})
		}

		// 2. Merged PRs & Median ready-to-merge time from platform_pull_requests
		var medianMergeMin *float64
		if err := tx.QueryRow(ctx, `
			SELECT
				COUNT(*)::int,
				(
					SELECT PERCENTILE_CONT(0.5) WITHIN GROUP (
						ORDER BY EXTRACT(EPOCH FROM (p2.closed_at - p2.opened_at)) / 60.0
					)
					FROM platform_pull_requests p2
					WHERE p2.workspace_id = $1
					  AND p2.merged = true
					  AND p2.opened_at IS NOT NULL AND p2.closed_at IS NOT NULL AND p2.closed_at >= p2.opened_at
					  AND ($2::uuid IS NULL OR p2.repository_id = $2::text)
					  AND ($3 = '' OR LOWER(COALESCE(p2.user_data->>'login', p2.user_data->>'username', '')) = LOWER($3))
					  AND p2.closed_at >= $4 AND p2.closed_at < $5
				)
			FROM platform_pull_requests p
			WHERE p.workspace_id = $1
			  AND p.merged = true
			  AND ($2::uuid IS NULL OR p.repository_id = $2::text)
			  AND ($3 = '' OR LOWER(COALESCE(p.user_data->>'login', p.user_data->>'username', '')) = LOWER($3))
			  AND COALESCE(p.closed_at, p.updated_at, p.created_at) >= $4
			  AND COALESCE(p.closed_at, p.updated_at, p.created_at) < $5
		`, wsID, f.RepositoryID, f.Author, f.Start, f.End).Scan(&out.MergedPullRequests, &medianMergeMin); err != nil {
			return err
		}
		out.MedianReadyToMergeMinutes = medianMergeMin
		if out.ActiveUsersAssigned > 0 && out.MergedPullRequests > 0 {
			avgU := round1(float64(out.MergedPullRequests) / float64(out.ActiveUsersAssigned))
			out.AvgMergedPerUser = &avgU
		} else if out.MergedPullRequests > 0 {
			out.Unavailable = append(out.Unavailable, UnavailableMetric{
				Metric: "avgMergedPerUser", Reason: ReasonInsufficient,
				Detail: "No assigned team members matched PR authors in this window.",
			})
		}
		if medianMergeMin == nil {
			out.Unavailable = append(out.Unavailable, UnavailableMetric{
				Metric: "medianReadyToMergeMinutes", Reason: ReasonInsufficient,
				Detail: "No merged pull requests with open and close timestamps in this window.",
			})
		}

		// Median time from last commit to merge/completion (from analytics_pull_request_events if available)
		var medianLastCommitMin *float64
		if err := tx.QueryRow(ctx, `
			SELECT PERCENTILE_CONT(0.5) WITHIN GROUP (ORDER BY turnaround_seconds / 60.0)
			FROM analytics_pull_request_events
			WHERE workspace_id = $1
			  AND ($2::uuid IS NULL OR repository_id = $2)
			  AND turnaround_seconds IS NOT NULL AND turnaround_seconds >= 0
			  AND created_at >= $3 AND created_at < $4
		`, wsID, f.RepositoryID, f.Start, f.End).Scan(&medianLastCommitMin); err != nil {
			return err
		}
		out.MedianLastCommitMinutes = medianLastCommitMin
		if medianLastCommitMin == nil {
			out.Unavailable = append(out.Unavailable, UnavailableMetric{
				Metric: "medianLastCommitMinutes", Reason: ReasonInsufficient,
				Detail: "No PR turnaround timing events recorded for this window.",
			})
		}

		// Explicit honest reporting for metrics lacking a defined formula or human telemetry source
		out.Unavailable = append(out.Unavailable, UnavailableMetric{
			Metric: "reviewerTimeSavedMinutes", Reason: ReasonNoFormula,
			Detail: "Reviewer time saved requires a workspace baseline time-per-review definition.",
		})
		out.Unavailable = append(out.Unavailable, UnavailableMetric{
			Metric: "avgCommentsPerPrByHumans", Reason: ReasonNoDataSource,
			Detail: "External human PR review comment threads are not ingested separately.",
		})

		// 3. Chat usage (explain_chat_threads + explain_chat_messages)
		if err := tx.QueryRow(ctx, `
			SELECT
				(SELECT COUNT(*)::int FROM explain_chat_threads
				 WHERE workspace_id = $1
				   AND ($2::uuid IS NULL OR repository_id = $2)
				   AND created_at >= $3 AND created_at < $4),
				(SELECT COUNT(*)::int FROM explain_chat_messages m
				 JOIN explain_chat_threads t ON t.id = m.thread_id
				 WHERE m.workspace_id = $1
				   AND ($2::uuid IS NULL OR t.repository_id = $2)
				   AND m.created_at >= $3 AND m.created_at < $4)
		`, wsID, f.RepositoryID, f.Start, f.End).Scan(&out.ChatSessions, &out.ChatMessages); err != nil {
			return err
		}

		// 4. Weekly severity breakdown + distribution
		srows, err := tx.Query(ctx, `
			SELECT
				to_char(date_trunc('week', cf.created_at AT TIME ZONE 'UTC'), 'YYYY-MM-DD') AS wk,
				COUNT(*) FILTER (WHERE UPPER(cf.severity) = 'CRITICAL')::int,
				COUNT(*) FILTER (WHERE UPPER(cf.severity) = 'HIGH')::int,
				COUNT(*) FILTER (WHERE UPPER(cf.severity) = 'MEDIUM')::int,
				COUNT(*) FILTER (WHERE UPPER(cf.severity) = 'LOW')::int,
				COUNT(*) FILTER (WHERE UPPER(cf.severity) NOT IN ('CRITICAL','HIGH','MEDIUM','LOW'))::int
			FROM code_findings cf
			JOIN pull_request_reviews r ON r.id = cf.review_id
			WHERE cf.workspace_id = $1
			  AND ($2::uuid IS NULL OR r.repository_id = $2)
			  AND ($3 = '' OR LOWER(r.author_username) = LOWER($3))
			  AND cf.created_at >= $4 AND cf.created_at < $5
			GROUP BY 1
			ORDER BY 1 ASC
		`, wsID, f.RepositoryID, f.Author, f.Start, f.End)
		if err != nil {
			return err
		}
		sevTotals := map[string]int{"Critical": 0, "High": 0, "Medium": 0, "Low": 0, "Info": 0}
		for srows.Next() {
			var p WeeklySeverityPoint
			if err := srows.Scan(&p.Week, &p.Critical, &p.High, &p.Medium, &p.Low, &p.Info); err != nil {
				srows.Close()
				return err
			}
			p.Total = p.Critical + p.High + p.Medium + p.Low + p.Info
			out.CommentsBySeverityWeekly = append(out.CommentsBySeverityWeekly, p)
			sevTotals["Critical"] += p.Critical
			sevTotals["High"] += p.High
			sevTotals["Medium"] += p.Medium
			sevTotals["Low"] += p.Low
			sevTotals["Info"] += p.Info
		}
		if err := srows.Err(); err != nil {
			srows.Close()
			return err
		}
		srows.Close()

		grandSev := sevTotals["Critical"] + sevTotals["High"] + sevTotals["Medium"] + sevTotals["Low"] + sevTotals["Info"]
		if grandSev > 0 {
			for _, label := range []string{"Critical", "High", "Medium", "Low", "Info"} {
				cnt := sevTotals[label]
				if cnt > 0 {
					out.SeverityDistribution = append(out.SeverityDistribution, DistributionBucket{
						Name:       label,
						Count:      cnt,
						Percentage: round1(float64(cnt) / float64(grandSev) * 100.0),
					})
				}
			}
		}

		// 5. Weekly category breakdown + distribution
		crows, err := tx.Query(ctx, `
			SELECT
				to_char(date_trunc('week', cf.created_at AT TIME ZONE 'UTC'), 'YYYY-MM-DD') AS wk,
				COALESCE(NULLIF(TRIM(cf.category), ''), 'general') AS cat,
				COUNT(*)::int
			FROM code_findings cf
			JOIN pull_request_reviews r ON r.id = cf.review_id
			WHERE cf.workspace_id = $1
			  AND ($2::uuid IS NULL OR r.repository_id = $2)
			  AND ($3 = '' OR LOWER(r.author_username) = LOWER($3))
			  AND cf.created_at >= $4 AND cf.created_at < $5
			GROUP BY 1, 2
			ORDER BY 1 ASC, 3 DESC
		`, wsID, f.RepositoryID, f.Author, f.Start, f.End)
		if err != nil {
			return err
		}
		weekIdx := map[string]*WeeklyCategoryPoint{}
		weekOrder := []string{}
		catTotals := map[string]int{}
		grandCat := 0
		for crows.Next() {
			var wk, cat string
			var cnt int
			if err := crows.Scan(&wk, &cat, &cnt); err != nil {
				crows.Close()
				return err
			}
			pt, exists := weekIdx[wk]
			if !exists {
				pt = &WeeklyCategoryPoint{Week: wk, Categories: map[string]int{}}
				weekIdx[wk] = pt
				weekOrder = append(weekOrder, wk)
			}
			pt.Categories[cat] += cnt
			pt.Total += cnt
			catTotals[cat] += cnt
			grandCat += cnt
		}
		if err := crows.Err(); err != nil {
			crows.Close()
			return err
		}
		crows.Close()

		for _, wk := range weekOrder {
			out.CommentsByCategoryWeekly = append(out.CommentsByCategoryWeekly, *weekIdx[wk])
		}
		for cat, cnt := range catTotals {
			out.CategoryNames = append(out.CategoryNames, cat)
			pct := 0.0
			if grandCat > 0 {
				pct = round1(float64(cnt) / float64(grandCat) * 100.0)
			}
			out.CategoryDistribution = append(out.CategoryDistribution, DistributionBucket{
				Name:       cat,
				Count:      cnt,
				Percentage: pct,
			})
		}
		sort.Slice(out.CategoryDistribution, func(i, j int) bool {
			return out.CategoryDistribution[i].Count > out.CategoryDistribution[j].Count
		})
		sort.Strings(out.CategoryNames)

		return nil
	})
	return out, err
}

// GetPRQualityMetrics computes comment volume and acceptance rates by severity and category.
func (s *Service) GetPRQualityMetrics(ctx context.Context, wsID uuid.UUID, raw QueryFilter) (*PRQualityMetricsResponse, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("analytics database unavailable")
	}
	f := clampFilter(raw)
	out := &PRQualityMetricsResponse{
		Start:            f.Start,
		End:              f.End,
		BySeverity:       []QualityRateRow{},
		ByCategory:       []QualityRateRow{},
		WeeklyBySeverity: []QualityWeeklyRow{},
		WeeklyByCategory: []QualityWeeklyRow{},
		Unavailable:      []UnavailableMetric{},
	}

	err := s.db.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		queryQuality := func(groupExpr string, dest *[]QualityRateRow) error {
			rows, err := tx.Query(ctx, fmt.Sprintf(`
				SELECT
					%s AS grp,
					COUNT(*)::int AS total,
					COUNT(*) FILTER (WHERE cf.status = 'RESOLVED' OR EXISTS (
						SELECT 1 FROM finding_feedback ff
						WHERE ff.finding_id = cf.id
						  AND LOWER(ff.sentiment) IN ('positive','thumbs_up','helpful','up')
					))::int AS accepted,
					COUNT(*) FILTER (WHERE cf.status = 'DISMISSED' OR EXISTS (
						SELECT 1 FROM finding_feedback ff
						WHERE ff.finding_id = cf.id
						  AND LOWER(ff.sentiment) IN ('negative','thumbs_down','unhelpful','down')
					))::int AS ignored,
					COUNT(*) FILTER (WHERE cf.status = 'OPEN')::int AS open_cnt
				FROM code_findings cf
				JOIN pull_request_reviews r ON r.id = cf.review_id
				WHERE cf.workspace_id = $1
				  AND ($2::uuid IS NULL OR r.repository_id = $2)
				  AND ($3 = '' OR LOWER(r.author_username) = LOWER($3))
				  AND cf.created_at >= $4 AND cf.created_at < $5
				GROUP BY 1
				ORDER BY total DESC, grp ASC
			`, groupExpr), wsID, f.RepositoryID, f.Author, f.Start, f.End)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var row QualityRateRow
				if err := rows.Scan(&row.Key, &row.Total, &row.Accepted, &row.Ignored, &row.Open); err != nil {
					return err
				}
				row.AcceptanceRate = percentPtr(row.Accepted, row.Total)
				if row.AcceptanceRate != nil {
					v := round1(*row.AcceptanceRate)
					row.AcceptanceRate = &v
				}
				*dest = append(*dest, row)
			}
			return rows.Err()
		}

		if err := queryQuality(`UPPER(cf.severity)`, &out.BySeverity); err != nil {
			return err
		}
		if err := queryQuality(`COALESCE(NULLIF(TRIM(cf.category), ''), 'general')`, &out.ByCategory); err != nil {
			return err
		}

		queryWeekly := func(groupExpr string, dest *[]QualityWeeklyRow) error {
			rows, err := tx.Query(ctx, fmt.Sprintf(`
				SELECT
					to_char(date_trunc('week', cf.created_at AT TIME ZONE 'UTC'), 'YYYY-MM-DD') AS wk,
					%s AS grp,
					COUNT(*)::int AS total,
					COUNT(*) FILTER (WHERE cf.status = 'RESOLVED' OR EXISTS (
						SELECT 1 FROM finding_feedback ff
						WHERE ff.finding_id = cf.id
						  AND LOWER(ff.sentiment) IN ('positive','thumbs_up','helpful','up')
					))::int AS accepted
				FROM code_findings cf
				JOIN pull_request_reviews r ON r.id = cf.review_id
				WHERE cf.workspace_id = $1
				  AND ($2::uuid IS NULL OR r.repository_id = $2)
				  AND ($3 = '' OR LOWER(r.author_username) = LOWER($3))
				  AND cf.created_at >= $4 AND cf.created_at < $5
				GROUP BY 1, 2
				ORDER BY 1 ASC, total DESC
			`, groupExpr), wsID, f.RepositoryID, f.Author, f.Start, f.End)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var row QualityWeeklyRow
				if err := rows.Scan(&row.Week, &row.Key, &row.Total, &row.Accepted); err != nil {
					return err
				}
				row.AcceptanceRate = percentPtr(row.Accepted, row.Total)
				if row.AcceptanceRate != nil {
					v := round1(*row.AcceptanceRate)
					row.AcceptanceRate = &v
				}
				*dest = append(*dest, row)
			}
			return rows.Err()
		}

		if err := queryWeekly(`UPPER(cf.severity)`, &out.WeeklyBySeverity); err != nil {
			return err
		}
		if err := queryWeekly(`COALESCE(NULLIF(TRIM(cf.category), ''), 'general')`, &out.WeeklyByCategory); err != nil {
			return err
		}

		if len(out.BySeverity) == 0 {
			out.Unavailable = append(out.Unavailable, UnavailableMetric{
				Metric: "qualityMetrics", Reason: ReasonInsufficient,
				Detail: "No review comments recorded in the selected date window.",
			})
		}
		return nil
	})
	return out, err
}

// GetPRTimeMetrics computes median/P90 timing series for PR review -> Time metrics.
func (s *Service) GetPRTimeMetrics(ctx context.Context, wsID uuid.UUID, raw QueryFilter) (*PRTimeMetricsResponse, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("analytics database unavailable")
	}
	f := clampFilter(raw)
	out := &PRTimeMetricsResponse{
		Start:                  f.Start,
		End:                    f.End,
		TimeToMerge:            TimeMetricSeries{Weekly: []WeeklyTimeBucket{}},
		TimeToLastHumanReview:  TimeMetricSeries{Weekly: []WeeklyTimeBucket{}},
		TimeToLastCommit:       TimeMetricSeries{Weekly: []WeeklyTimeBucket{}},
		TimeToFirstHumanReview: TimeMetricSeries{Weekly: []WeeklyTimeBucket{}},
		Unavailable:            []UnavailableMetric{},
	}

	err := s.db.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		// Time to Merge from platform_pull_requests
		if err := tx.QueryRow(ctx, `
			SELECT
				COUNT(*)::int,
				PERCENTILE_CONT(0.5) WITHIN GROUP (ORDER BY EXTRACT(EPOCH FROM (closed_at - opened_at))/60.0),
				PERCENTILE_CONT(0.9) WITHIN GROUP (ORDER BY EXTRACT(EPOCH FROM (closed_at - opened_at))/60.0)
			FROM platform_pull_requests p
			WHERE p.workspace_id = $1
			  AND p.merged = true
			  AND p.opened_at IS NOT NULL AND p.closed_at IS NOT NULL AND p.closed_at >= p.opened_at
			  AND ($2::uuid IS NULL OR p.repository_id = $2::text)
			  AND ($3 = '' OR LOWER(COALESCE(p.user_data->>'login', p.user_data->>'username', '')) = LOWER($3))
			  AND p.closed_at >= $4 AND p.closed_at < $5
		`, wsID, f.RepositoryID, f.Author, f.Start, f.End).Scan(
			&out.TimeToMerge.SampleCount,
			&out.TimeToMerge.MedianMinutes,
			&out.TimeToMerge.P90Minutes,
		); err != nil {
			return err
		}

		mrows, err := tx.Query(ctx, `
			SELECT
				to_char(date_trunc('week', closed_at AT TIME ZONE 'UTC'), 'YYYY-MM-DD') AS wk,
				COUNT(*)::int,
				PERCENTILE_CONT(0.5) WITHIN GROUP (ORDER BY EXTRACT(EPOCH FROM (closed_at - opened_at))/60.0),
				PERCENTILE_CONT(0.9) WITHIN GROUP (ORDER BY EXTRACT(EPOCH FROM (closed_at - opened_at))/60.0)
			FROM platform_pull_requests p
			WHERE p.workspace_id = $1
			  AND p.merged = true
			  AND p.opened_at IS NOT NULL AND p.closed_at IS NOT NULL AND p.closed_at >= p.opened_at
			  AND ($2::uuid IS NULL OR p.repository_id = $2::text)
			  AND ($3 = '' OR LOWER(COALESCE(p.user_data->>'login', p.user_data->>'username', '')) = LOWER($3))
			  AND p.closed_at >= $4 AND p.closed_at < $5
			GROUP BY 1 ORDER BY 1 ASC
		`, wsID, f.RepositoryID, f.Author, f.Start, f.End)
		if err != nil {
			return err
		}
		for mrows.Next() {
			var b WeeklyTimeBucket
			if err := mrows.Scan(&b.Week, &b.SampleCount, &b.MedianMinutes, &b.P90Minutes); err != nil {
				mrows.Close()
				return err
			}
			out.TimeToMerge.Weekly = append(out.TimeToMerge.Weekly, b)
		}
		if err := mrows.Err(); err != nil {
			mrows.Close()
			return err
		}
		mrows.Close()

		// Time to Last Commit / Review turnaround from analytics_pull_request_events
		if err := tx.QueryRow(ctx, `
			SELECT
				COUNT(*)::int,
				PERCENTILE_CONT(0.5) WITHIN GROUP (ORDER BY turnaround_seconds / 60.0),
				PERCENTILE_CONT(0.9) WITHIN GROUP (ORDER BY turnaround_seconds / 60.0)
			FROM analytics_pull_request_events
			WHERE workspace_id = $1
			  AND ($2::uuid IS NULL OR repository_id = $2)
			  AND turnaround_seconds IS NOT NULL AND turnaround_seconds >= 0
			  AND created_at >= $3 AND created_at < $4
		`, wsID, f.RepositoryID, f.Start, f.End).Scan(
			&out.TimeToLastCommit.SampleCount,
			&out.TimeToLastCommit.MedianMinutes,
			&out.TimeToLastCommit.P90Minutes,
		); err != nil {
			return err
		}

		crows, err := tx.Query(ctx, `
			SELECT
				to_char(date_trunc('week', created_at AT TIME ZONE 'UTC'), 'YYYY-MM-DD') AS wk,
				COUNT(*)::int,
				PERCENTILE_CONT(0.5) WITHIN GROUP (ORDER BY turnaround_seconds / 60.0),
				PERCENTILE_CONT(0.9) WITHIN GROUP (ORDER BY turnaround_seconds / 60.0)
			FROM analytics_pull_request_events
			WHERE workspace_id = $1
			  AND ($2::uuid IS NULL OR repository_id = $2)
			  AND turnaround_seconds IS NOT NULL AND turnaround_seconds >= 0
			  AND created_at >= $3 AND created_at < $4
			GROUP BY 1 ORDER BY 1 ASC
		`, wsID, f.RepositoryID, f.Start, f.End)
		if err != nil {
			return err
		}
		for crows.Next() {
			var b WeeklyTimeBucket
			if err := crows.Scan(&b.Week, &b.SampleCount, &b.MedianMinutes, &b.P90Minutes); err != nil {
				crows.Close()
				return err
			}
			out.TimeToLastCommit.Weekly = append(out.TimeToLastCommit.Weekly, b)
		}
		if err := crows.Err(); err != nil {
			crows.Close()
			return err
		}
		crows.Close()

		// First & Last Human Review from triage_prs / explain_draft_reviews when recorded
		out.Unavailable = append(out.Unavailable,
			UnavailableMetric{
				Metric: "timeToLastHumanReview", Reason: ReasonNoDataSource,
				Detail: "External human reviewer timestamps are not collected separately from PR merge events.",
			},
			UnavailableMetric{
				Metric: "timeToFirstHumanReview", Reason: ReasonNoDataSource,
				Detail: "First human review event timestamps require webhook review-submitted telemetry.",
			},
		)
		if out.TimeToMerge.SampleCount == 0 {
			out.Unavailable = append(out.Unavailable, UnavailableMetric{
				Metric: "timeToMerge", Reason: ReasonInsufficient,
				Detail: "No merged pull requests with open/close timestamps in this window.",
			})
		}
		if out.TimeToLastCommit.SampleCount == 0 {
			out.Unavailable = append(out.Unavailable, UnavailableMetric{
				Metric: "timeToLastCommit", Reason: ReasonInsufficient,
				Detail: "No PR turnaround events recorded in this window.",
			})
		}
		return nil
	})
	return out, err
}

// GetPRKnowledgeBase computes path instruction coverage, learnings activity, MCP coverage, and tool findings.
func (s *Service) GetPRKnowledgeBase(ctx context.Context, wsID uuid.UUID, raw QueryFilter) (*PRKnowledgeBaseResponse, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("analytics database unavailable")
	}
	f := clampFilter(raw)
	out := &PRKnowledgeBaseResponse{
		Start:                   f.Start,
		End:                     f.End,
		WeeklyLearningsCreated:  []WeeklyCountPoint{},
		WeeklyLearningsApplied:  []WeeklyCountPoint{},
		PRCoverageByMCPServer:   []MCPCoverageItem{},
		MCPToolUsage:            []NamedCountItem{},
		ToolFindingsByToolName:  []NamedCountItem{},
		ToolFindingsBySeverity:  []NamedCountItem{},
		Unavailable:             []UnavailableMetric{},
	}

	err := s.db.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		var totalReviews int
		if err := tx.QueryRow(ctx, `
			SELECT
				(SELECT COUNT(*)::int FROM pull_request_reviews
				 WHERE workspace_id = $1 AND ($2::uuid IS NULL OR repository_id = $2)
				   AND created_at >= $3 AND created_at < $4),
				(SELECT COUNT(*)::int FROM review_run_config_snapshots
				 WHERE workspace_id = $1 AND ($2::uuid IS NULL OR repository_id = $2)
				   AND subdir_rules_count > 0 AND created_at >= $3 AND created_at < $4),
				(SELECT COUNT(*)::int FROM conversation_learnings WHERE workspace_id = $1),
				(SELECT COUNT(*)::int FROM conversation_learnings
				 WHERE workspace_id = $1 AND created_at >= $3 AND created_at < $4),
				(SELECT COUNT(*)::int FROM conversation_learnings
				 WHERE workspace_id = $1 AND promoted_at IS NOT NULL AND promoted_at >= $3 AND promoted_at < $4),
				(SELECT COUNT(*)::int FROM knowledge_repositories WHERE workspace_id = $1),
				(SELECT COALESCE(SUM(files_indexed), 0)::int FROM knowledge_repositories WHERE workspace_id = $1)
		`, wsID, f.RepositoryID, f.Start, f.End).Scan(
			&totalReviews,
			&out.PathInstructionsTimesApplied,
			&out.LearningsTotal,
			&out.LearningsNew,
			&out.LearningsTimesApplied,
			&out.KnowledgeReposConnected,
			&out.KnowledgeChunksIndexed,
		); err != nil {
			return err
		}

		out.PathInstructionsPRCoveragePct = percentPtr(out.PathInstructionsTimesApplied, totalReviews)
		if out.PathInstructionsPRCoveragePct != nil {
			v := round1(*out.PathInstructionsPRCoveragePct)
			out.PathInstructionsPRCoveragePct = &v
		}
		out.LearningsPRCoveragePct = percentPtr(out.LearningsTimesApplied, totalReviews)
		if out.LearningsPRCoveragePct != nil {
			v := round1(*out.LearningsPRCoveragePct)
			out.LearningsPRCoveragePct = &v
		}

		lrows, err := tx.Query(ctx, `
			SELECT to_char(date_trunc('week', created_at AT TIME ZONE 'UTC'), 'YYYY-MM-DD'), COUNT(*)::int
			FROM conversation_learnings
			WHERE workspace_id = $1 AND created_at >= $2 AND created_at < $3
			GROUP BY 1 ORDER BY 1 ASC
		`, wsID, f.Start, f.End)
		if err != nil {
			return err
		}
		for lrows.Next() {
			var p WeeklyCountPoint
			if err := lrows.Scan(&p.Week, &p.Count); err != nil {
				lrows.Close()
				return err
			}
			out.WeeklyLearningsCreated = append(out.WeeklyLearningsCreated, p)
		}
		if err := lrows.Err(); err != nil {
			lrows.Close()
			return err
		}
		lrows.Close()

		arows, err := tx.Query(ctx, `
			SELECT to_char(date_trunc('week', promoted_at AT TIME ZONE 'UTC'), 'YYYY-MM-DD'), COUNT(*)::int
			FROM conversation_learnings
			WHERE workspace_id = $1 AND promoted_at IS NOT NULL AND promoted_at >= $2 AND promoted_at < $3
			GROUP BY 1 ORDER BY 1 ASC
		`, wsID, f.Start, f.End)
		if err != nil {
			return err
		}
		for arows.Next() {
			var p WeeklyCountPoint
			if err := arows.Scan(&p.Week, &p.Count); err != nil {
				arows.Close()
				return err
			}
			out.WeeklyLearningsApplied = append(out.WeeklyLearningsApplied, p)
		}
		if err := arows.Err(); err != nil {
			arows.Close()
			return err
		}
		arows.Close()

		// Tool findings by normalized tool/category + severity
		trows, err := tx.Query(ctx, `
			SELECT COALESCE(NULLIF(TRIM(cf.category), ''), 'scandrix-review') AS tool, COUNT(*)::int
			FROM code_findings cf
			JOIN pull_request_reviews r ON r.id = cf.review_id
			WHERE cf.workspace_id = $1
			  AND ($2::uuid IS NULL OR r.repository_id = $2)
			  AND cf.created_at >= $3 AND cf.created_at < $4
			GROUP BY 1 ORDER BY 2 DESC LIMIT 12
		`, wsID, f.RepositoryID, f.Start, f.End)
		if err != nil {
			return err
		}
		for trows.Next() {
			var item NamedCountItem
			if err := trows.Scan(&item.Name, &item.Count); err != nil {
				trows.Close()
				return err
			}
			out.ToolFindingsByToolName = append(out.ToolFindingsByToolName, item)
		}
		if err := trows.Err(); err != nil {
			trows.Close()
			return err
		}
		trows.Close()

		srows, err := tx.Query(ctx, `
			SELECT UPPER(cf.severity), COUNT(*)::int
			FROM code_findings cf
			JOIN pull_request_reviews r ON r.id = cf.review_id
			WHERE cf.workspace_id = $1
			  AND ($2::uuid IS NULL OR r.repository_id = $2)
			  AND cf.created_at >= $3 AND cf.created_at < $4
			GROUP BY 1 ORDER BY 2 DESC
		`, wsID, f.RepositoryID, f.Start, f.End)
		if err != nil {
			return err
		}
		for srows.Next() {
			var item NamedCountItem
			if err := srows.Scan(&item.Name, &item.Count); err != nil {
				srows.Close()
				return err
			}
			out.ToolFindingsBySeverity = append(out.ToolFindingsBySeverity, item)
		}
		if err := srows.Err(); err != nil {
			srows.Close()
			return err
		}
		srows.Close()

		out.Unavailable = append(out.Unavailable, UnavailableMetric{
			Metric: "mcpToolUsage", Reason: ReasonNoDataSource,
			Detail: "Per-invocation MCP tool execution logs are not yet persisted for dashboard rollups.",
		})
		return nil
	})
	return out, err
}

// GetPROrgTrends computes weekly org activity trends and leaderboards.
func (s *Service) GetPROrgTrends(ctx context.Context, wsID uuid.UUID, raw QueryFilter) (*PROrgTrendsResponse, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("analytics database unavailable")
	}
	f := clampFilter(raw)
	out := &PROrgTrendsResponse{
		Start:                        f.Start,
		End:                          f.End,
		WeeklyPullRequests:           []WeeklyPRVolumePoint{},
		WeeklyAvgCommentsPerPR:       []WeeklyAvgCommentsPoint{},
		WeeklyActiveUsers:            []WeeklyCountPoint{},
		WeeklyAvgPRsPerUser:          []WeeklyAvgFloatPoint{},
		WeeklyChatSessions:           []WeeklyCountPoint{},
		WeeklyPipelineFailures:       []WeeklyCountPoint{},
		MostActivePullRequestAuthors: []ActiveContributorRow{},
		MostActivePullRequestReviews: []ActiveContributorRow{},
		Unavailable:                  []UnavailableMetric{},
	}

	err := s.db.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		// Weekly PR created/merged, active users, failures, comments/PR
		wrows, err := tx.Query(ctx, `
			WITH pr_wks AS (
				SELECT
					to_char(date_trunc('week', r.created_at AT TIME ZONE 'UTC'), 'YYYY-MM-DD') AS wk,
					COUNT(DISTINCT (r.repository_id::text || ':' || r.pull_number::text))::int AS reviewed_prs,
					COUNT(DISTINCT CASE WHEN r.author_username <> '' THEN LOWER(r.author_username) END)::int AS active_users,
					COUNT(*) FILTER (WHERE r.state = 'FAILED')::int AS failures,
					(SELECT COUNT(*)::int FROM code_findings cf WHERE cf.review_id = ANY(array_agg(r.id))) AS comments_cnt
				FROM pull_request_reviews r
				WHERE r.workspace_id = $1
				  AND ($2::uuid IS NULL OR r.repository_id = $2)
				  AND ($3 = '' OR LOWER(r.author_username) = LOWER($3))
				  AND r.created_at >= $4 AND r.created_at < $5
				GROUP BY 1
			),
			merged_wks AS (
				SELECT
					to_char(date_trunc('week', COALESCE(closed_at, updated_at, created_at) AT TIME ZONE 'UTC'), 'YYYY-MM-DD') AS wk,
					COUNT(*)::int AS merged_cnt
				FROM platform_pull_requests
				WHERE workspace_id = $1 AND merged = true
				  AND ($2::uuid IS NULL OR repository_id = $2::text)
				  AND COALESCE(closed_at, updated_at, created_at) >= $4
				  AND COALESCE(closed_at, updated_at, created_at) < $5
				GROUP BY 1
			)
			SELECT
				COALESCE(p.wk, m.wk) AS wk,
				COALESCE(p.reviewed_prs, 0),
				COALESCE(m.merged_cnt, 0),
				COALESCE(p.active_users, 0),
				COALESCE(p.failures, 0),
				COALESCE(p.comments_cnt, 0)
			FROM pr_wks p
			FULL OUTER JOIN merged_wks m ON m.wk = p.wk
			ORDER BY 1 ASC
		`, wsID, f.RepositoryID, f.Author, f.Start, f.End)
		if err != nil {
			return err
		}
		for wrows.Next() {
			var wk string
			var created, merged, activeUsers, failures, comments int
			if err := wrows.Scan(&wk, &created, &merged, &activeUsers, &failures, &comments); err != nil {
				wrows.Close()
				return err
			}
			out.WeeklyPullRequests = append(out.WeeklyPullRequests, WeeklyPRVolumePoint{
				Week: wk, Created: created, Merged: merged,
			})
			out.WeeklyActiveUsers = append(out.WeeklyActiveUsers, WeeklyCountPoint{
				Week: wk, Count: activeUsers,
			})
			out.WeeklyPipelineFailures = append(out.WeeklyPipelineFailures, WeeklyCountPoint{
				Week: wk, Count: failures,
			})
			var avgComments *float64
			if created > 0 {
				v := round1(float64(comments) / float64(created))
				avgComments = &v
			}
			out.WeeklyAvgCommentsPerPR = append(out.WeeklyAvgCommentsPerPR, WeeklyAvgCommentsPoint{
				Week: wk, AvgScanDrixComments: avgComments, AvgHumanComments: nil,
			})
			var avgPRs *float64
			if activeUsers > 0 {
				v := round1(float64(merged) / float64(activeUsers))
				avgPRs = &v
			}
			out.WeeklyAvgPRsPerUser = append(out.WeeklyAvgPRsPerUser, WeeklyAvgFloatPoint{
				Week: wk, Value: avgPRs,
			})
		}
		if err := wrows.Err(); err != nil {
			wrows.Close()
			return err
		}
		wrows.Close()

		// Weekly chat sessions
		crows, err := tx.Query(ctx, `
			SELECT to_char(date_trunc('week', created_at AT TIME ZONE 'UTC'), 'YYYY-MM-DD'), COUNT(*)::int
			FROM explain_chat_threads
			WHERE workspace_id = $1 AND ($2::uuid IS NULL OR repository_id = $2)
			  AND created_at >= $3 AND created_at < $4
			GROUP BY 1 ORDER BY 1 ASC
		`, wsID, f.RepositoryID, f.Start, f.End)
		if err != nil {
			return err
		}
		for crows.Next() {
			var p WeeklyCountPoint
			if err := crows.Scan(&p.Week, &p.Count); err != nil {
				crows.Close()
				return err
			}
			out.WeeklyChatSessions = append(out.WeeklyChatSessions, p)
		}
		if err := crows.Err(); err != nil {
			crows.Close()
			return err
		}
		crows.Close()

		// Most active PR authors
		arows, err := tx.Query(ctx, `
			SELECT author_username, COUNT(DISTINCT (repository_id::text || ':' || pull_number::text))::int AS prs, SUM(findings_count)::int
			FROM pull_request_reviews
			WHERE workspace_id = $1 AND author_username <> ''
			  AND ($2::uuid IS NULL OR repository_id = $2)
			  AND created_at >= $3 AND created_at < $4
			GROUP BY author_username
			ORDER BY prs DESC, author_username ASC
			LIMIT 15
		`, wsID, f.RepositoryID, f.Start, f.End)
		if err != nil {
			return err
		}
		for arows.Next() {
			var row ActiveContributorRow
			if err := arows.Scan(&row.Username, &row.PrimaryCount, &row.SecondaryCount); err != nil {
				arows.Close()
				return err
			}
			out.MostActivePullRequestAuthors = append(out.MostActivePullRequestAuthors, row)
		}
		if err := arows.Err(); err != nil {
			arows.Close()
			return err
		}
		arows.Close()

		// Most active PR reviewers (from explain_draft_reviews + users)
		rrows, err := tx.Query(ctx, `
			SELECT COALESCE(NULLIF(u.email, ''), d.user_id::text), COUNT(*)::int,
			       COALESCE(SUM(jsonb_array_length(d.comments_json)), 0)::int
			FROM explain_draft_reviews d
			LEFT JOIN users u ON u.uuid = d.user_id
			WHERE d.workspace_id = $1
			  AND ($2::uuid IS NULL OR d.repository_id = $2)
			  AND d.updated_at >= $3 AND d.updated_at < $4
			GROUP BY 1
			ORDER BY 2 DESC
			LIMIT 15
		`, wsID, f.RepositoryID, f.Start, f.End)
		if err != nil {
			return err
		}
		for rrows.Next() {
			var row ActiveContributorRow
			if err := rrows.Scan(&row.Username, &row.PrimaryCount, &row.SecondaryCount); err != nil {
				rrows.Close()
				return err
			}
			out.MostActivePullRequestReviews = append(out.MostActivePullRequestReviews, row)
		}
		return rrows.Err()
	})
	return out, err
}

// GetPreMergeChecks returns gate evaluation analytics, per-gate summaries, overrides, and paged evaluation logs.
func (s *Service) GetPreMergeChecks(ctx context.Context, wsID uuid.UUID, raw QueryFilter) (*PreMergeChecksResponse, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("analytics database unavailable")
	}
	f := clampFilter(raw)
	out := &PreMergeChecksResponse{
		Start:       f.Start,
		End:         f.End,
		Weekly:      []WeeklyPreMergePoint{},
		ByGate:      []GateSummaryRow{},
		Evaluations: []PreMergeEvaluationRow{},
		Page:        f.Page,
		Limit:       f.Limit,
		Unavailable: []UnavailableMetric{},
	}

	err := s.db.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `
			SELECT
				COUNT(*)::int,
				COUNT(*) FILTER (WHERE status = 'pass')::int,
				COUNT(*) FILTER (WHERE status = 'warn')::int,
				COUNT(*) FILTER (WHERE status = 'fail')::int,
				COUNT(*) FILTER (WHERE status = 'skipped')::int
			FROM review_gate_evaluations
			WHERE workspace_id = $1
			  AND ($2::uuid IS NULL OR repository_id = $2::text)
			  AND ($3 = '' OR LOWER(status) = LOWER($3))
			  AND ($4 = '' OR LOWER(mode) = LOWER($4))
			  AND evaluated_at >= $5 AND evaluated_at < $6
		`, wsID, f.RepositoryID, f.Status, f.Mode, f.Start, f.End).Scan(
			&out.TotalChecks, &out.PassCount, &out.WarnCount, &out.FailCount, &out.SkippedCount,
		); err != nil {
			return err
		}
		out.TotalRows = out.TotalChecks
		out.PassRate = percentPtr(out.PassCount, out.TotalChecks)
		if out.PassRate != nil {
			v := round1(*out.PassRate)
			out.PassRate = &v
		}

		if err := tx.QueryRow(ctx, `
			SELECT COUNT(*)::int FROM pr_check_overrides
			WHERE workspace_id = $1 AND created_at >= $2 AND created_at < $3
		`, wsID, f.Start, f.End).Scan(&out.OverrideCount); err != nil {
			return err
		}

		wrows, err := tx.Query(ctx, `
			SELECT
				to_char(date_trunc('week', evaluated_at AT TIME ZONE 'UTC'), 'YYYY-MM-DD') AS wk,
				COUNT(*) FILTER (WHERE status = 'pass')::int,
				COUNT(*) FILTER (WHERE status = 'warn')::int,
				COUNT(*) FILTER (WHERE status = 'fail')::int,
				COUNT(*) FILTER (WHERE status = 'skipped')::int
			FROM review_gate_evaluations
			WHERE workspace_id = $1
			  AND ($2::uuid IS NULL OR repository_id = $2::text)
			  AND evaluated_at >= $3 AND evaluated_at < $4
			GROUP BY 1 ORDER BY 1 ASC
		`, wsID, f.RepositoryID, f.Start, f.End)
		if err != nil {
			return err
		}
		for wrows.Next() {
			var p WeeklyPreMergePoint
			if err := wrows.Scan(&p.Week, &p.Pass, &p.Warn, &p.Fail, &p.Skipped); err != nil {
				wrows.Close()
				return err
			}
			out.Weekly = append(out.Weekly, p)
		}
		if err := wrows.Err(); err != nil {
			wrows.Close()
			return err
		}
		wrows.Close()

		grows, err := tx.Query(ctx, `
			SELECT
				gate_name, mode,
				COUNT(*) FILTER (WHERE status = 'pass')::int,
				COUNT(*) FILTER (WHERE status = 'warn')::int,
				COUNT(*) FILTER (WHERE status = 'fail')::int,
				COUNT(*) FILTER (WHERE status = 'skipped')::int,
				COUNT(*)::int
			FROM review_gate_evaluations
			WHERE workspace_id = $1
			  AND ($2::uuid IS NULL OR repository_id = $2::text)
			  AND evaluated_at >= $3 AND evaluated_at < $4
			GROUP BY gate_name, mode
			ORDER BY 7 DESC, gate_name ASC
		`, wsID, f.RepositoryID, f.Start, f.End)
		if err != nil {
			return err
		}
		for grows.Next() {
			var g GateSummaryRow
			if err := grows.Scan(&g.GateName, &g.Mode, &g.Pass, &g.Warn, &g.Fail, &g.Skipped, &g.Total); err != nil {
				grows.Close()
				return err
			}
			out.ByGate = append(out.ByGate, g)
		}
		if err := grows.Err(); err != nil {
			grows.Close()
			return err
		}
		grows.Close()

		erows, err := tx.Query(ctx, `
			SELECT
				e.id::text,
				e.repository_id,
				COALESCE(tr.namespace_path, e.repository_id),
				e.pull_number,
				e.head_sha,
				e.gate_name,
				e.mode,
				e.status,
				e.reason,
				COALESCE(o.override_status, ''),
				COALESCE(o.actor, ''),
				e.evaluated_at
			FROM review_gate_evaluations e
			LEFT JOIN tracked_repositories tr ON tr.workspace_id = e.workspace_id AND tr.id::text = e.repository_id
			LEFT JOIN pr_check_overrides o ON o.workspace_id = e.workspace_id
			  AND o.pull_number = e.pull_number
			  AND o.check_name = e.gate_name
			WHERE e.workspace_id = $1
			  AND ($2::uuid IS NULL OR e.repository_id = $2::text)
			  AND ($3 = '' OR LOWER(e.status) = LOWER($3))
			  AND ($4 = '' OR LOWER(e.mode) = LOWER($4))
			  AND ($5 = '' OR e.gate_name ILIKE '%' || $5 || '%' OR e.reason ILIKE '%' || $5 || '%' OR COALESCE(tr.namespace_path, '') ILIKE '%' || $5 || '%')
			  AND e.evaluated_at >= $6 AND e.evaluated_at < $7
			ORDER BY e.evaluated_at DESC
			LIMIT $8 OFFSET $9
		`, wsID, f.RepositoryID, f.Status, f.Mode, f.Search, f.Start, f.End, f.Limit, (f.Page-1)*f.Limit)
		if err != nil {
			return err
		}
		for erows.Next() {
			var row PreMergeEvaluationRow
			if err := erows.Scan(
				&row.ID, &row.RepositoryID, &row.RepositoryName, &row.PullNumber,
				&row.HeadSHA, &row.GateName, &row.Mode, &row.Status, &row.Reason,
				&row.OverrideStatus, &row.OverrideActor, &row.EvaluatedAt,
			); err != nil {
				erows.Close()
				return err
			}
			out.Evaluations = append(out.Evaluations, row)
		}
		return erows.Err()
	})
	return out, err
}

// GetReviewDetails returns granular per-PR review execution records with severity & gate rollups.
func (s *Service) GetReviewDetails(ctx context.Context, wsID uuid.UUID, raw QueryFilter) (*ReviewDetailsResponse, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("analytics database unavailable")
	}
	f := clampFilter(raw)
	out := &ReviewDetailsResponse{
		Start:       f.Start,
		End:         f.End,
		Reviews:     []ReviewDetailRow{},
		Page:        f.Page,
		Limit:       f.Limit,
		Unavailable: []UnavailableMetric{},
	}

	err := s.db.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `
			SELECT
				COUNT(*)::int,
				COUNT(*) FILTER (WHERE r.state = 'COMPLETED')::int,
				COUNT(*) FILTER (WHERE r.state = 'FAILED')::int,
				COALESCE(SUM(r.findings_count), 0)::int,
				AVG(EXTRACT(EPOCH FROM (r.completed_at - r.created_at))) FILTER (WHERE r.completed_at IS NOT NULL AND r.completed_at >= r.created_at)
			FROM pull_request_reviews r
			LEFT JOIN tracked_repositories tr ON tr.id = r.repository_id AND tr.workspace_id = r.workspace_id
			WHERE r.workspace_id = $1
			  AND ($2::uuid IS NULL OR r.repository_id = $2)
			  AND ($3 = '' OR LOWER(r.author_username) = LOWER($3))
			  AND ($4 = '' OR UPPER(r.state) = UPPER($4))
			  AND ($5 = '' OR r.title ILIKE '%' || $5 || '%' OR COALESCE(tr.namespace_path, '') ILIKE '%' || $5 || '%' OR r.pull_number::text = $5)
			  AND r.created_at >= $6 AND r.created_at < $7
		`, wsID, f.RepositoryID, f.Author, f.Status, f.Search, f.Start, f.End).Scan(
			&out.TotalReviews, &out.CompletedReviews, &out.FailedReviews, &out.TotalFindings, &out.MeanDurationSecs,
		); err != nil {
			return err
		}
		out.TotalRows = out.TotalReviews

		rows, err := tx.Query(ctx, `
			SELECT
				r.id::text,
				r.repository_id::text,
				COALESCE(tr.namespace_path, r.repository_id::text),
				r.pull_number,
				r.title,
				r.author_username,
				r.state,
				r.head_sha,
				r.base_sha,
				r.findings_count,
				(SELECT COUNT(*)::int FROM code_findings cf WHERE cf.review_id = r.id AND UPPER(cf.severity) = 'CRITICAL'),
				(SELECT COUNT(*)::int FROM code_findings cf WHERE cf.review_id = r.id AND UPPER(cf.severity) = 'HIGH'),
				(SELECT COUNT(*)::int FROM code_findings cf WHERE cf.review_id = r.id AND UPPER(cf.severity) = 'MEDIUM'),
				(SELECT COUNT(*)::int FROM code_findings cf WHERE cf.review_id = r.id AND UPPER(cf.severity) = 'LOW'),
				(SELECT COUNT(*)::int FROM code_findings cf WHERE cf.review_id = r.id AND cf.status = 'RESOLVED'),
				(SELECT COUNT(*)::int FROM review_gate_evaluations g WHERE g.workspace_id = r.workspace_id AND g.repository_id = r.repository_id::text AND g.pull_number = r.pull_number AND g.status = 'fail'),
				CASE WHEN r.completed_at IS NOT NULL AND r.completed_at >= r.created_at THEN EXTRACT(EPOCH FROM (r.completed_at - r.created_at)) ELSE NULL END,
				r.created_at,
				r.completed_at
			FROM pull_request_reviews r
			LEFT JOIN tracked_repositories tr ON tr.id = r.repository_id AND tr.workspace_id = r.workspace_id
			WHERE r.workspace_id = $1
			  AND ($2::uuid IS NULL OR r.repository_id = $2)
			  AND ($3 = '' OR LOWER(r.author_username) = LOWER($3))
			  AND ($4 = '' OR UPPER(r.state) = UPPER($4))
			  AND ($5 = '' OR r.title ILIKE '%' || $5 || '%' OR COALESCE(tr.namespace_path, '') ILIKE '%' || $5 || '%' OR r.pull_number::text = $5)
			  AND r.created_at >= $6 AND r.created_at < $7
			ORDER BY r.created_at DESC
			LIMIT $8 OFFSET $9
		`, wsID, f.RepositoryID, f.Author, f.Status, f.Search, f.Start, f.End, f.Limit, (f.Page-1)*f.Limit)
		if err != nil {
			return err
		}
		for rows.Next() {
			var row ReviewDetailRow
			if err := rows.Scan(
				&row.ID, &row.RepositoryID, &row.RepositoryName, &row.PullNumber, &row.Title,
				&row.AuthorUsername, &row.State, &row.HeadSHA, &row.BaseSHA, &row.FindingsCount,
				&row.CriticalCount, &row.HighCount, &row.MediumCount, &row.LowCount, &row.ResolvedCount,
				&row.GateFailures, &row.DurationSeconds, &row.CreatedAt, &row.CompletedAt,
			); err != nil {
				rows.Close()
				return err
			}
			out.Reviews = append(out.Reviews, row)
		}
		return rows.Err()
	})
	return out, err
}

// GetIDECLIAnalytics returns aggregated IDE extension + CLI local review telemetry.
func (s *Service) GetIDECLIAnalytics(ctx context.Context, wsID uuid.UUID, raw QueryFilter) (*IDECLIAnalyticsResponse, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("analytics database unavailable")
	}
	f := clampFilter(raw)
	out := &IDECLIAnalyticsResponse{
		Start:       f.Start,
		End:         f.End,
		WeeklyRuns:  []WeeklyCountPoint{},
		BySeverity:  []NamedCountItem{},
		RecentRuns:  []IDECLIRunRow{},
		Unavailable: []UnavailableMetric{},
	}

	err := s.db.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		var filesCLI, filesIDE, issuesCLI, issuesIDE int
		if err := tx.QueryRow(ctx, `
			SELECT
				(SELECT COUNT(*)::int FROM cli_review_runs WHERE workspace_id = $1 AND created_at >= $2 AND created_at < $3),
				(SELECT COUNT(*)::int FROM ide_reviews WHERE workspace_id = $1 AND created_at >= $2 AND created_at < $3),
				(SELECT COALESCE(SUM(files_analyzed), 0)::int FROM cli_review_runs WHERE workspace_id = $1 AND created_at >= $2 AND created_at < $3),
				(SELECT COALESCE(SUM(files_count), 0)::int FROM ide_reviews WHERE workspace_id = $1 AND created_at >= $2 AND created_at < $3),
				(SELECT COALESCE(SUM(issues_count), 0)::int FROM cli_review_runs WHERE workspace_id = $1 AND created_at >= $2 AND created_at < $3),
				(SELECT COALESCE(SUM(findings_count), 0)::int FROM ide_reviews WHERE workspace_id = $1 AND created_at >= $2 AND created_at < $3),
				(SELECT COUNT(*)::int FROM ide_findings WHERE workspace_id = $1 AND status = 'DISMISSED' AND created_at >= $2 AND created_at < $3),
				(SELECT AVG(duration_ms)::float8 FROM cli_review_runs WHERE workspace_id = $1 AND duration_ms > 0 AND created_at >= $2 AND created_at < $3)
		`, wsID, f.Start, f.End).Scan(
			&out.TotalCLIRuns, &out.TotalIDERuns, &filesCLI, &filesIDE,
			&issuesCLI, &issuesIDE, &out.DismissedFindings, &out.MeanDurationMs,
		); err != nil {
			return err
		}
		out.FilesAnalyzed = filesCLI + filesIDE
		out.TotalFindings = issuesCLI + issuesIDE

		wrows, err := tx.Query(ctx, `
			SELECT wk, SUM(cnt)::int FROM (
				SELECT to_char(date_trunc('week', created_at AT TIME ZONE 'UTC'), 'YYYY-MM-DD') AS wk, COUNT(*)::int AS cnt
				FROM cli_review_runs WHERE workspace_id = $1 AND created_at >= $2 AND created_at < $3 GROUP BY 1
				UNION ALL
				SELECT to_char(date_trunc('week', created_at AT TIME ZONE 'UTC'), 'YYYY-MM-DD') AS wk, COUNT(*)::int AS cnt
				FROM ide_reviews WHERE workspace_id = $1 AND created_at >= $2 AND created_at < $3 GROUP BY 1
			) u GROUP BY wk ORDER BY wk ASC
		`, wsID, f.Start, f.End)
		if err != nil {
			return err
		}
		for wrows.Next() {
			var p WeeklyCountPoint
			if err := wrows.Scan(&p.Week, &p.Count); err != nil {
				wrows.Close()
				return err
			}
			out.WeeklyRuns = append(out.WeeklyRuns, p)
		}
		if err := wrows.Err(); err != nil {
			wrows.Close()
			return err
		}
		wrows.Close()

		srows, err := tx.Query(ctx, `
			SELECT UPPER(severity), COUNT(*)::int
			FROM ide_findings
			WHERE workspace_id = $1 AND created_at >= $2 AND created_at < $3
			GROUP BY 1 ORDER BY 2 DESC
		`, wsID, f.Start, f.End)
		if err != nil {
			return err
		}
		for srows.Next() {
			var item NamedCountItem
			if err := srows.Scan(&item.Name, &item.Count); err != nil {
				srows.Close()
				return err
			}
			out.BySeverity = append(out.BySeverity, item)
		}
		if err := srows.Err(); err != nil {
			srows.Close()
			return err
		}
		srows.Close()

		rrows, err := tx.Query(ctx, `
			SELECT id, source, branch, user_email, status, files_count, findings_count, duration_ms, created_at
			FROM (
				SELECT id::text, 'cli' AS source, branch, user_email, status, files_analyzed AS files_count, issues_count AS findings_count, duration_ms, created_at
				FROM cli_review_runs WHERE workspace_id = $1 AND created_at >= $2 AND created_at < $3
				UNION ALL
				SELECT id::text, 'ide' AS source, branch, user_email, state AS status, files_count, findings_count, 0::bigint AS duration_ms, created_at
				FROM ide_reviews WHERE workspace_id = $1 AND created_at >= $2 AND created_at < $3
			) combined
			ORDER BY created_at DESC
			LIMIT 25
		`, wsID, f.Start, f.End)
		if err != nil {
			return err
		}
		for rrows.Next() {
			var r IDECLIRunRow
			if err := rrows.Scan(&r.ID, &r.Source, &r.Branch, &r.UserEmail, &r.Status, &r.FilesCount, &r.FindingsCount, &r.DurationMs, &r.CreatedAt); err != nil {
				rrows.Close()
				return err
			}
			out.RecentRuns = append(out.RecentRuns, r)
		}
		return rrows.Err()
	})
	return out, err
}

// GetDomainAnalytics returns honest SQL rollups for Secure, Triage, ChatOps, Automations, or Coding Agent.
func (s *Service) GetDomainAnalytics(ctx context.Context, wsID uuid.UUID, domain string, raw QueryFilter) (*DomainAnalyticsResponse, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("analytics database unavailable")
	}
	f := clampFilter(raw)
	out := &DomainAnalyticsResponse{
		Domain:        domain,
		Start:         f.Start,
		End:           f.End,
		Metrics:       []DomainMetricCard{},
		PrimarySeries: []WeeklyCountPoint{},
		Breakdown:     []NamedCountItem{},
		Items:         []map[string]any{},
		Unavailable:   []UnavailableMetric{},
	}

	err := s.db.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		switch domain {
		case "secure":
			out.PrimaryLabel = "Weekly Deep & Architecture Security Scans"
			out.BreakdownLabel = "Scans by Status"
			var totalScans, completedScans, archReviews, highRiskPRs int
			if err := tx.QueryRow(ctx, `
				SELECT
					(SELECT COUNT(*)::int FROM security_scans WHERE workspace_id = $1 AND created_at >= $2 AND created_at < $3),
					(SELECT COUNT(*)::int FROM security_scans WHERE workspace_id = $1 AND status = 'completed' AND created_at >= $2 AND created_at < $3),
					(SELECT COUNT(*)::int FROM pr_security_arch_reviews WHERE workspace_id = $1 AND created_at >= $2 AND created_at < $3),
					(SELECT COUNT(*)::int FROM pr_security_arch_reviews WHERE workspace_id = $1 AND max_security_risk IN ('high','critical') AND created_at >= $2 AND created_at < $3)
			`, wsID, f.Start, f.End).Scan(&totalScans, &completedScans, &archReviews, &highRiskPRs); err != nil {
				return err
			}
			out.Metrics = []DomainMetricCard{
				{Key: "totalScans", Label: "Deep Security Scans", IntVal: ptrInt(totalScans)},
				{Key: "completedScans", Label: "Completed Scans", IntVal: ptrInt(completedScans)},
				{Key: "archReviews", Label: "PR Security Reviews", IntVal: ptrInt(archReviews)},
				{Key: "highRiskPRs", Label: "High/Critical Risk PRs", IntVal: ptrInt(highRiskPRs)},
			}
			return scanWeeklyAndBreakdown(ctx, tx,
				`SELECT to_char(date_trunc('week', created_at AT TIME ZONE 'UTC'), 'YYYY-MM-DD'), COUNT(*)::int FROM security_scans WHERE workspace_id = $1 AND created_at >= $2 AND created_at < $3 GROUP BY 1 ORDER BY 1`,
				`SELECT status, COUNT(*)::int FROM security_scans WHERE workspace_id = $1 AND created_at >= $2 AND created_at < $3 GROUP BY 1 ORDER BY 2 DESC`,
				wsID, f.Start, f.End, &out.PrimarySeries, &out.Breakdown)

		case "triage":
			out.PrimaryLabel = "Weekly Triage Queue Volume"
			out.BreakdownLabel = "PRs by Computed Priority"
			var openTriage, p0p1, closeCand, ruleRuns int
			if err := tx.QueryRow(ctx, `
				SELECT
					(SELECT COUNT(*)::int FROM triage_prs WHERE workspace_id = $1 AND state = 'open'),
					(SELECT COUNT(*)::int FROM triage_prs WHERE workspace_id = $1 AND state = 'open' AND computed_priority IN ('P0','P1')),
					(SELECT COUNT(*)::int FROM triage_prs WHERE workspace_id = $1 AND state = 'open' AND computed_priority = 'close_candidate'),
					(SELECT COUNT(*)::int FROM triage_rule_executions WHERE workspace_id = $1 AND created_at >= $2 AND created_at < $3)
			`, wsID, f.Start, f.End).Scan(&openTriage, &p0p1, &closeCand, &ruleRuns); err != nil {
				return err
			}
			out.Metrics = []DomainMetricCard{
				{Key: "openTriage", Label: "Open Triaged PRs", IntVal: ptrInt(openTriage)},
				{Key: "p0p1", Label: "Urgent (P0/P1) PRs", IntVal: ptrInt(p0p1)},
				{Key: "closeCandidates", Label: "Close Candidates", IntVal: ptrInt(closeCand)},
				{Key: "ruleRuns", Label: "Triage Rule Runs", IntVal: ptrInt(ruleRuns)},
			}
			return scanWeeklyAndBreakdown(ctx, tx,
				`SELECT to_char(date_trunc('week', created_at AT TIME ZONE 'UTC'), 'YYYY-MM-DD'), COUNT(*)::int FROM triage_prs WHERE workspace_id = $1 AND created_at >= $2 AND created_at < $3 GROUP BY 1 ORDER BY 1`,
				`SELECT COALESCE(computed_priority, 'unassigned'), COUNT(*)::int FROM triage_prs WHERE workspace_id = $1 AND created_at >= $2 AND created_at < $3 GROUP BY 1 ORDER BY 2 DESC`,
				wsID, f.Start, f.End, &out.PrimarySeries, &out.Breakdown)

		case "chatops":
			out.PrimaryLabel = "Weekly ChatOps Commands Executed"
			out.BreakdownLabel = "Commands by Provider"
			var cmds, completed, channels, skills int
			if err := tx.QueryRow(ctx, `
				SELECT
					(SELECT COUNT(*)::int FROM chat_command_audit WHERE workspace_id = $1 AND created_at >= $2 AND created_at < $3),
					(SELECT COUNT(*)::int FROM chat_command_audit WHERE workspace_id = $1 AND status = 'completed' AND created_at >= $2 AND created_at < $3),
					(SELECT COUNT(*)::int FROM chat_channel_approvals WHERE workspace_id = $1 AND allow_public_channel = true),
					(SELECT COUNT(*)::int FROM chat_skill_artifacts WHERE workspace_id = $1)
			`, wsID, f.Start, f.End).Scan(&cmds, &completed, &channels, &skills); err != nil {
				return err
			}
			out.Metrics = []DomainMetricCard{
				{Key: "commands", Label: "Commands Triggered", IntVal: ptrInt(cmds)},
				{Key: "completed", Label: "Completed Commands", IntVal: ptrInt(completed)},
				{Key: "approvedChannels", Label: "Approved Public Channels", IntVal: ptrInt(channels)},
				{Key: "skills", Label: "Synced SKILL.md Artifacts", IntVal: ptrInt(skills)},
			}
			return scanWeeklyAndBreakdown(ctx, tx,
				`SELECT to_char(date_trunc('week', created_at AT TIME ZONE 'UTC'), 'YYYY-MM-DD'), COUNT(*)::int FROM chat_command_audit WHERE workspace_id = $1 AND created_at >= $2 AND created_at < $3 GROUP BY 1 ORDER BY 1`,
				`SELECT provider, COUNT(*)::int FROM chat_command_audit WHERE workspace_id = $1 AND created_at >= $2 AND created_at < $3 GROUP BY 1 ORDER BY 2 DESC`,
				wsID, f.Start, f.End, &out.PrimarySeries, &out.Breakdown)

		case "automations":
			out.PrimaryLabel = "Weekly Workflow Automation Executions"
			out.BreakdownLabel = "Executions by Event Type"
			var enabledRules, totalRuns, matchedRuns int
			if err := tx.QueryRow(ctx, `
				SELECT
					(SELECT COUNT(*)::int FROM workflow_automations WHERE workspace_id = $1 AND enabled = true),
					(SELECT COUNT(*)::int FROM automation_execution_logs WHERE workspace_id = $1 AND created_at >= $2 AND created_at < $3),
					(SELECT COUNT(*)::int FROM automation_execution_logs WHERE workspace_id = $1 AND matched = true AND created_at >= $2 AND created_at < $3)
			`, wsID, f.Start, f.End).Scan(&enabledRules, &totalRuns, &matchedRuns); err != nil {
				return err
			}
			out.Metrics = []DomainMetricCard{
				{Key: "enabledRules", Label: "Active Automations", IntVal: ptrInt(enabledRules)},
				{Key: "executions", Label: "Automation Runs", IntVal: ptrInt(totalRuns)},
				{Key: "matched", Label: "Matched Executions", IntVal: ptrInt(matchedRuns)},
				{Key: "matchRate", Label: "Match Rate", PctVal: percentPtr(matchedRuns, totalRuns), Unit: "%"},
			}
			return scanWeeklyAndBreakdown(ctx, tx,
				`SELECT to_char(date_trunc('week', created_at AT TIME ZONE 'UTC'), 'YYYY-MM-DD'), COUNT(*)::int FROM automation_execution_logs WHERE workspace_id = $1 AND created_at >= $2 AND created_at < $3 GROUP BY 1 ORDER BY 1`,
				`SELECT event_type, COUNT(*)::int FROM automation_execution_logs WHERE workspace_id = $1 AND created_at >= $2 AND created_at < $3 GROUP BY 1 ORDER BY 2 DESC`,
				wsID, f.Start, f.End, &out.PrimarySeries, &out.Breakdown)

		case "coding-agent":
			out.PrimaryLabel = "Weekly Coding Plans Created"
			out.BreakdownLabel = "Handoffs by Kind"
			var plans, versions, handoffs int
			if err := tx.QueryRow(ctx, `
				SELECT
					(SELECT COUNT(*)::int FROM coding_plans WHERE workspace_id = $1 AND created_at >= $2 AND created_at < $3),
					(SELECT COUNT(*)::int FROM coding_plan_versions WHERE workspace_id = $1 AND created_at >= $2 AND created_at < $3),
					(SELECT COUNT(*)::int FROM coding_plan_handoffs WHERE workspace_id = $1 AND created_at >= $2 AND created_at < $3)
			`, wsID, f.Start, f.End).Scan(&plans, &versions, &handoffs); err != nil {
				return err
			}
			out.Metrics = []DomainMetricCard{
				{Key: "plans", Label: "Coding Plans Created", IntVal: ptrInt(plans)},
				{Key: "versions", Label: "Plan Revisions", IntVal: ptrInt(versions)},
				{Key: "handoffs", Label: "Agent / Prompt Handoffs", IntVal: ptrInt(handoffs)},
			}
			out.Unavailable = append(out.Unavailable, UnavailableMetric{
				Metric: "autonomousPrsOpened", Reason: ReasonNoDataSource,
				Detail: "Cloud autonomous coding agent execution is disabled on this workspace.",
			})
			return scanWeeklyAndBreakdown(ctx, tx,
				`SELECT to_char(date_trunc('week', created_at AT TIME ZONE 'UTC'), 'YYYY-MM-DD'), COUNT(*)::int FROM coding_plans WHERE workspace_id = $1 AND created_at >= $2 AND created_at < $3 GROUP BY 1 ORDER BY 1`,
				`SELECT handoff_kind, COUNT(*)::int FROM coding_plan_handoffs WHERE workspace_id = $1 AND created_at >= $2 AND created_at < $3 GROUP BY 1 ORDER BY 2 DESC`,
				wsID, f.Start, f.End, &out.PrimarySeries, &out.Breakdown)

		default:
			return fmt.Errorf("unsupported analytics domain %q", domain)
		}
	})
	return out, err
}

func scanWeeklyAndBreakdown(
	ctx context.Context,
	tx pgx.Tx,
	weeklySQL string,
	breakdownSQL string,
	wsID uuid.UUID,
	start, end time.Time,
	weeklyDest *[]WeeklyCountPoint,
	breakdownDest *[]NamedCountItem,
) error {
	wrows, err := tx.Query(ctx, weeklySQL, wsID, start, end)
	if err != nil {
		return err
	}
	for wrows.Next() {
		var p WeeklyCountPoint
		if err := wrows.Scan(&p.Week, &p.Count); err != nil {
			wrows.Close()
			return err
		}
		*weeklyDest = append(*weeklyDest, p)
	}
	if err := wrows.Err(); err != nil {
		wrows.Close()
		return err
	}
	wrows.Close()

	brows, err := tx.Query(ctx, breakdownSQL, wsID, start, end)
	if err != nil {
		return err
	}
	defer brows.Close()
	for brows.Next() {
		var b NamedCountItem
		if err := brows.Scan(&b.Name, &b.Count); err != nil {
			return err
		}
		*breakdownDest = append(*breakdownDest, b)
	}
	return brows.Err()
}

// ExportPRReviewsCSV builds a real CSV export of PR review runs & findings for the filtered window.
func (s *Service) ExportPRReviewsCSV(ctx context.Context, wsID uuid.UUID, raw QueryFilter) ([]byte, error) {
	f := raw
	f.Limit = 500
	f.Page = 1
	details, err := s.GetReviewDetails(ctx, wsID, f)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	w := csv.NewWriter(&buf)
	_ = w.Write([]string{
		"review_id", "repository", "pull_number", "title", "author",
		"state", "findings_count", "critical", "high", "medium", "low",
		"resolved", "gate_failures", "duration_seconds", "created_at",
	})
	for _, r := range details.Reviews {
		dur := ""
		if r.DurationSeconds != nil {
			dur = fmt.Sprintf("%.1f", *r.DurationSeconds)
		}
		_ = w.Write([]string{
			r.ID, r.RepositoryName, fmt.Sprintf("%d", r.PullNumber), r.Title, r.AuthorUsername,
			r.State, fmt.Sprintf("%d", r.FindingsCount), fmt.Sprintf("%d", r.CriticalCount),
			fmt.Sprintf("%d", r.HighCount), fmt.Sprintf("%d", r.MediumCount), fmt.Sprintf("%d", r.LowCount),
			fmt.Sprintf("%d", r.ResolvedCount), fmt.Sprintf("%d", r.GateFailures),
			dur, r.CreatedAt.UTC().Format(time.RFC3339),
		})
	}
	w.Flush()
	return buf.Bytes(), w.Error()
}
