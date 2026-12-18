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

// AnalyticsWindow defines common time-range & optional repository filtering for Cockpit telemetry.
type AnalyticsWindow struct {
	Start        time.Time
	End          time.Time
	RepositoryID *uuid.UUID
	Repository   string
}

func (r *PostgresAnalyticsRepository) resolveRepositoryID(ctx context.Context, tx pgx.Tx, wsID uuid.UUID, w AnalyticsWindow) (*uuid.UUID, error) {
	if w.RepositoryID != nil && *w.RepositoryID != uuid.Nil {
		return w.RepositoryID, nil
	}
	if strings.TrimSpace(w.Repository) == "" {
		return nil, nil
	}
	var id uuid.UUID
	err := tx.QueryRow(ctx, `
		SELECT id FROM tracked_repositories
		WHERE workspace_id = $1 AND (namespace_path = $2 OR id::text = $2)
		LIMIT 1
	`, wsID, strings.TrimSpace(w.Repository)).Scan(&id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			// Return non-nil uuid.Nil so callers filtering `($2::uuid IS NULL OR repository_id = $2)`
			// match zero rows instead of silently broadening to all workspace repositories.
			noMatch := uuid.Nil
			return &noMatch, nil
		}
		return nil, err
	}
	return &id, nil
}

// GetCockpitValidation returns whether the workspace has any pull request review data.
func (r *PostgresAnalyticsRepository) GetCockpitValidation(ctx context.Context, wsID uuid.UUID) (bool, int, error) {
	if r == nil || r.client == nil {
		return false, 0, fmt.Errorf("analytics repository unavailable")
	}
	var count int
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT (
				(SELECT COUNT(*) FROM pull_request_reviews WHERE workspace_id = $1) +
				(SELECT COUNT(*) FROM platform_pull_requests WHERE workspace_id = $1)
			)::int
		`, wsID).Scan(&count)
	})
	return count > 0, count, err
}

// GetImplementationRateByCategory computes resolved/dismissed/total suggestion breakdown per category.
func (r *PostgresAnalyticsRepository) GetImplementationRateByCategory(ctx context.Context, wsID uuid.UUID, w AnalyticsWindow) ([]map[string]any, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("analytics repository unavailable")
	}
	out := make([]map[string]any, 0)
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		repoID, repoErr := r.resolveRepositoryID(ctx, tx, wsID, w)
		if repoErr != nil {
			return repoErr
		}
		rows, err := tx.Query(ctx, `
			SELECT
				cf.category,
				COUNT(*)::int AS sent,
				COUNT(*) FILTER (WHERE cf.status = 'RESOLVED')::int AS implemented
			FROM code_findings cf
			JOIN pull_request_reviews r ON r.id = cf.review_id
			WHERE cf.workspace_id = $1
			  AND ($2::uuid IS NULL OR r.repository_id = $2)
			  AND cf.created_at >= $3 AND cf.created_at < $4
			GROUP BY cf.category
			ORDER BY sent DESC, cf.category ASC
		`, wsID, repoID, w.Start, w.End)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var cat string
			var sent, impl int
			if err := rows.Scan(&cat, &sent, &impl); err != nil {
				return err
			}
			var rate *float64
			if sent > 0 {
				v := (float64(impl) / float64(sent)) * 100.0
				rate = &v
			}
			out = append(out, map[string]any{
				"category":    cat,
				"sent":        sent,
				"implemented": impl,
				"rate":        rate,
			})
		}
		return rows.Err()
	})
	return out, err
}

// GetImplementationRateBySeverity computes resolution rates grouped by finding severity.
func (r *PostgresAnalyticsRepository) GetImplementationRateBySeverity(ctx context.Context, wsID uuid.UUID, w AnalyticsWindow) ([]map[string]any, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("analytics repository unavailable")
	}
	out := make([]map[string]any, 0)
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		repoID, repoErr := r.resolveRepositoryID(ctx, tx, wsID, w)
		if repoErr != nil {
			return repoErr
		}
		rows, err := tx.Query(ctx, `
			SELECT
				LOWER(cf.severity) AS sev,
				COUNT(*)::int AS sent,
				COUNT(*) FILTER (WHERE cf.status = 'RESOLVED')::int AS implemented
			FROM code_findings cf
			JOIN pull_request_reviews r ON r.id = cf.review_id
			WHERE cf.workspace_id = $1
			  AND ($2::uuid IS NULL OR r.repository_id = $2)
			  AND cf.created_at >= $3 AND cf.created_at < $4
			GROUP BY LOWER(cf.severity)
			ORDER BY sent DESC
		`, wsID, repoID, w.Start, w.End)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var sev string
			var sent, impl int
			if err := rows.Scan(&sev, &sent, &impl); err != nil {
				return err
			}
			var rate *float64
			if sent > 0 {
				v := (float64(impl) / float64(sent)) * 100.0
				rate = &v
			}
			out = append(out, map[string]any{
				"severity":          sev,
				"sent":              sent,
				"implemented":       impl,
				"rate":              rate,
				"nativeSent":        sent,
				"nativeImplemented": impl,
				"nativeRate":        rate,
			})
		}
		return rows.Err()
	})
	return out, err
}

// GetImplementationRateWeekly returns weekly resolution rate series.
func (r *PostgresAnalyticsRepository) GetImplementationRateWeekly(ctx context.Context, wsID uuid.UUID, w AnalyticsWindow) ([]map[string]any, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("analytics repository unavailable")
	}
	out := make([]map[string]any, 0)
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		repoID, repoErr := r.resolveRepositoryID(ctx, tx, wsID, w)
		if repoErr != nil {
			return repoErr
		}
		rows, err := tx.Query(ctx, `
			SELECT
				to_char(date_trunc('week', cf.created_at AT TIME ZONE 'UTC'), 'YYYY-MM-DD') AS week_start,
				COUNT(*)::int AS sent,
				COUNT(*) FILTER (WHERE cf.status = 'RESOLVED')::int AS implemented
			FROM code_findings cf
			JOIN pull_request_reviews r ON r.id = cf.review_id
			WHERE cf.workspace_id = $1
			  AND ($2::uuid IS NULL OR r.repository_id = $2)
			  AND cf.created_at >= $3 AND cf.created_at < $4
			GROUP BY 1
			ORDER BY 1 ASC
		`, wsID, repoID, w.Start, w.End)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var weekStart string
			var sent, impl int
			if err := rows.Scan(&weekStart, &sent, &impl); err != nil {
				return err
			}
			var rate *float64
			if sent > 0 {
				v := (float64(impl) / float64(sent)) * 100.0
				rate = &v
			}
			out = append(out, map[string]any{
				"weekStart":   weekStart,
				"sent":        sent,
				"implemented": impl,
				"rate":        rate,
				"bySeverity":  map[string]any{},
			})
		}
		return rows.Err()
	})
	return out, err
}

// GetIgnoredCriticals lists critical open findings on closed/merged PRs.
func (r *PostgresAnalyticsRepository) GetIgnoredCriticals(ctx context.Context, wsID uuid.UUID, w AnalyticsWindow) (map[string]any, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("analytics repository unavailable")
	}
	items := make([]map[string]any, 0)
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		repoID, repoErr := r.resolveRepositoryID(ctx, tx, wsID, w)
		if repoErr != nil {
			return repoErr
		}
		rows, err := tx.Query(ctx, `
			SELECT
				cf.id::text,
				tr.namespace_path,
				cf.file_path,
				cf.category,
				cf.title,
				r.id::text,
				r.pull_number,
				p.closed_at
			FROM code_findings cf
			JOIN pull_request_reviews r ON r.id = cf.review_id
			JOIN tracked_repositories tr ON tr.id = r.repository_id
			LEFT JOIN platform_pull_requests p ON p.workspace_id = r.workspace_id AND p.number = r.pull_number
			WHERE cf.workspace_id = $1
			  AND ($2::uuid IS NULL OR r.repository_id = $2)
			  AND cf.severity = 'CRITICAL'
			  AND cf.status = 'OPEN'
			  AND cf.created_at >= $3 AND cf.created_at < $4
			ORDER BY cf.created_at DESC
			LIMIT 25
		`, wsID, repoID, w.Start, w.End)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id, repo, filePath, cat, summary, prID string
			var prNum int
			var closedAt *time.Time
			if err := rows.Scan(&id, &repo, &filePath, &cat, &summary, &prID, &prNum, &closedAt); err != nil {
				return err
			}
			var closedAtStr *string
			if closedAt != nil {
				s := closedAt.UTC().Format(time.RFC3339)
				closedAtStr = &s
			}
			items = append(items, map[string]any{
				"suggestionId":  id,
				"repository":    repo,
				"filePath":      filePath,
				"category":      cat,
				"summary":       summary,
				"pullRequestId": prID,
				"prNumber":      prNum,
				"prClosedAt":    closedAtStr,
			})
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"count": len(items),
		"items": items,
	}, nil
}

// GetRepositoriesHealth returns per-repository review volume, resolution rate, and feedback sentiment.
func (r *PostgresAnalyticsRepository) GetRepositoriesHealth(ctx context.Context, wsID uuid.UUID, w AnalyticsWindow) ([]map[string]any, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("analytics repository unavailable")
	}
	out := make([]map[string]any, 0)
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		repoID, repoErr := r.resolveRepositoryID(ctx, tx, wsID, w)
		if repoErr != nil {
			return repoErr
		}
		rows, err := tx.Query(ctx, `
			SELECT
				tr.namespace_path,
				COUNT(DISTINCT r.id)::int AS prs_reviewed,
				COUNT(cf.id)::int AS sent,
				COUNT(cf.id) FILTER (WHERE cf.status = 'RESOLVED')::int AS implemented,
				COUNT(ff.id) FILTER (WHERE LOWER(ff.sentiment) IN ('positive', 'thumbs_up', 'helpful', 'up'))::int AS thumbs_up,
				COUNT(ff.id) FILTER (WHERE LOWER(ff.sentiment) IN ('negative', 'thumbs_down', 'unhelpful', 'down'))::int AS thumbs_down
			FROM tracked_repositories tr
			LEFT JOIN pull_request_reviews r ON r.repository_id = tr.id AND r.workspace_id = $1
				AND r.created_at >= $3 AND r.created_at < $4
			LEFT JOIN code_findings cf ON cf.review_id = r.id
			LEFT JOIN finding_feedback ff ON ff.finding_id = cf.id
			WHERE tr.workspace_id = $1
			  AND ($2::uuid IS NULL OR tr.id = $2)
			GROUP BY tr.namespace_path
			HAVING COUNT(DISTINCT r.id) > 0
			ORDER BY prs_reviewed DESC
			LIMIT 50
		`, wsID, repoID, w.Start, w.End)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var repo string
			var prs, sent, impl, up, down int
			if err := rows.Scan(&repo, &prs, &sent, &impl, &up, &down); err != nil {
				return err
			}
			var rate *float64
			if sent > 0 {
				v := (float64(impl) / float64(sent)) * 100.0
				rate = &v
			}
			out = append(out, map[string]any{
				"repository":             repo,
				"prsReviewed":            prs,
				"suggestionsSent":        sent,
				"suggestionsImplemented": impl,
				"implementationRate":     rate,
				"thumbsUp":               up,
				"thumbsDown":             down,
				"weakestCategory":        nil,
			})
		}
		return rows.Err()
	})
	return out, err
}

// GetDrixyRulesHealth lists custom rules paired with feedback likes/dislikes from drixy_rule_likes.
func (r *PostgresAnalyticsRepository) GetDrixyRulesHealth(ctx context.Context, wsID uuid.UUID, w AnalyticsWindow) ([]map[string]any, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("analytics repository unavailable")
	}
	out := make([]map[string]any, 0)
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id, rules
			FROM drixy_rules
			WHERE organization_id = $1
		`, wsID.String())
		if err != nil {
			return err
		}
		type ruleEntry struct {
			ID       string `json:"uuid"`
			RuleID   string `json:"id"`
			Title    string `json:"title"`
			Severity string `json:"severity"`
			RepoID   string `json:"repositoryId"`
		}
		var parsedRules []ruleEntry
		for rows.Next() {
			var docID string
			var raw []byte
			if err := rows.Scan(&docID, &raw); err == nil {
				var list []ruleEntry
				if json.Unmarshal(raw, &list) == nil {
					parsedRules = append(parsedRules, list...)
				}
			}
		}
		rows.Close()

		for _, rule := range parsedRules {
			rid := rule.ID
			if rid == "" {
				rid = rule.RuleID
			}
			if rid == "" {
				continue
			}
			var up, down int
			_ = tx.QueryRow(ctx, `
				SELECT
					COUNT(*) FILTER (WHERE LOWER(feedback) IN ('like', 'positive', 'up'))::int,
					COUNT(*) FILTER (WHERE LOWER(feedback) IN ('dislike', 'negative', 'down'))::int
				FROM drixy_rule_likes
				WHERE rule_id = $1
			`, rid).Scan(&up, &down)
			state := "low_data"
			if down > up && down >= 2 {
				state = "noisy"
			} else if up > 0 {
				state = "healthy"
			}
			var repoPtr *string
			if rule.RepoID != "" && rule.RepoID != "global" {
				v := rule.RepoID
				repoPtr = &v
			}
			var sevPtr *string
			if rule.Severity != "" {
				v := strings.ToLower(rule.Severity)
				sevPtr = &v
			}
			out = append(out, map[string]any{
				"ruleId":           rid,
				"title":            rule.Title,
				"severity":         sevPtr,
				"repositoryId":     repoPtr,
				"repositoryName":   nil,
				"directoryId":      nil,
				"directoryFolders": nil,
				"state":            state,
				"triggers":         0,
				"implemented":      0,
				"rate":             0,
				"thumbsUp":         up,
				"thumbsDown":       down,
				"lastTriggeredAt":  nil,
			})
		}
		return nil
	})
	return out, err
}

// GetNegativeFeedbackByCategory returns thumbs-up vs thumbs-down counts grouped by category.
func (r *PostgresAnalyticsRepository) GetNegativeFeedbackByCategory(ctx context.Context, wsID uuid.UUID, w AnalyticsWindow) ([]map[string]any, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("analytics repository unavailable")
	}
	out := make([]map[string]any, 0)
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		repoID, repoErr := r.resolveRepositoryID(ctx, tx, wsID, w)
		if repoErr != nil {
			return repoErr
		}
		rows, err := tx.Query(ctx, `
			SELECT
				cf.category,
				COUNT(*) FILTER (WHERE LOWER(ff.sentiment) IN ('positive', 'thumbs_up', 'helpful', 'up'))::int AS up,
				COUNT(*) FILTER (WHERE LOWER(ff.sentiment) IN ('negative', 'thumbs_down', 'unhelpful', 'down'))::int AS down
			FROM finding_feedback ff
			JOIN code_findings cf ON cf.id = ff.finding_id
			JOIN pull_request_reviews r ON r.id = cf.review_id
			WHERE ff.workspace_id = $1
			  AND ($2::uuid IS NULL OR r.repository_id = $2)
			  AND ff.created_at >= $3 AND ff.created_at < $4
			GROUP BY cf.category
			ORDER BY down DESC, up DESC
		`, wsID, repoID, w.Start, w.End)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var cat string
			var up, down int
			if err := rows.Scan(&cat, &up, &down); err != nil {
				return err
			}
			out = append(out, map[string]any{
				"category":   cat,
				"thumbsUp":   up,
				"thumbsDown": down,
			})
		}
		return rows.Err()
	})
	return out, err
}

// GetNegativeFeedbackWeekly returns weekly thumbs-up vs thumbs-down series.
func (r *PostgresAnalyticsRepository) GetNegativeFeedbackWeekly(ctx context.Context, wsID uuid.UUID, w AnalyticsWindow) ([]map[string]any, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("analytics repository unavailable")
	}
	out := make([]map[string]any, 0)
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		repoID, repoErr := r.resolveRepositoryID(ctx, tx, wsID, w)
		if repoErr != nil {
			return repoErr
		}
		rows, err := tx.Query(ctx, `
			SELECT
				to_char(date_trunc('week', ff.created_at AT TIME ZONE 'UTC'), 'YYYY-MM-DD') AS week_start,
				COUNT(*) FILTER (WHERE LOWER(ff.sentiment) IN ('positive', 'thumbs_up', 'helpful', 'up'))::int AS up,
				COUNT(*) FILTER (WHERE LOWER(ff.sentiment) IN ('negative', 'thumbs_down', 'unhelpful', 'down'))::int AS down
			FROM finding_feedback ff
			JOIN code_findings cf ON cf.id = ff.finding_id
			JOIN pull_request_reviews r ON r.id = cf.review_id
			WHERE ff.workspace_id = $1
			  AND ($2::uuid IS NULL OR r.repository_id = $2)
			  AND ff.created_at >= $3 AND ff.created_at < $4
			GROUP BY 1
			ORDER BY 1 ASC
		`, wsID, repoID, w.Start, w.End)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var weekStart string
			var up, down int
			if err := rows.Scan(&weekStart, &up, &down); err != nil {
				return err
			}
			out = append(out, map[string]any{
				"weekStart":  weekStart,
				"thumbsUp":   up,
				"thumbsDown": down,
			})
		}
		return rows.Err()
	})
	return out, err
}

// GetNegativeVoteRate computes period-over-period negative vote rate.
func (r *PostgresAnalyticsRepository) GetNegativeVoteRate(ctx context.Context, wsID uuid.UUID, w AnalyticsWindow) (map[string]any, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("analytics repository unavailable")
	}
	dur := w.End.Sub(w.Start)
	prevStart := w.Start.Add(-dur)
	prevEnd := w.Start

	var curUp, curDown, prevUp, prevDown int
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		repoID, repoErr := r.resolveRepositoryID(ctx, tx, wsID, w)
		if repoErr != nil {
			return repoErr
		}
		if err := tx.QueryRow(ctx, `
			SELECT
				COUNT(*) FILTER (WHERE LOWER(ff.sentiment) IN ('positive', 'thumbs_up', 'helpful', 'up'))::int,
				COUNT(*) FILTER (WHERE LOWER(ff.sentiment) IN ('negative', 'thumbs_down', 'unhelpful', 'down'))::int
			FROM finding_feedback ff
			JOIN code_findings cf ON cf.id = ff.finding_id
			JOIN pull_request_reviews r ON r.id = cf.review_id
			WHERE ff.workspace_id = $1 AND ($2::uuid IS NULL OR r.repository_id = $2)
			  AND ff.created_at >= $3 AND ff.created_at < $4
		`, wsID, repoID, w.Start, w.End).Scan(&curUp, &curDown); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `
			SELECT
				COUNT(*) FILTER (WHERE LOWER(ff.sentiment) IN ('positive', 'thumbs_up', 'helpful', 'up'))::int,
				COUNT(*) FILTER (WHERE LOWER(ff.sentiment) IN ('negative', 'thumbs_down', 'unhelpful', 'down'))::int
			FROM finding_feedback ff
			JOIN code_findings cf ON cf.id = ff.finding_id
			JOIN pull_request_reviews r ON r.id = cf.review_id
			WHERE ff.workspace_id = $1 AND ($2::uuid IS NULL OR r.repository_id = $2)
			  AND ff.created_at >= $3 AND ff.created_at < $4
		`, wsID, repoID, prevStart, prevEnd).Scan(&prevUp, &prevDown)
	})
	if err != nil {
		return nil, err
	}

	curRate := calcPercent(curDown, curUp+curDown)
	prevRate := calcPercent(prevDown, prevUp+prevDown)
	pctChange, trend := calcDelta(curRate, prevRate, true)

	return map[string]any{
		"currentPeriod":  map[string]any{"thumbsUp": curUp, "thumbsDown": curDown, "negativeRate": curRate},
		"previousPeriod": map[string]any{"thumbsUp": prevUp, "thumbsDown": prevDown, "negativeRate": prevRate},
		"comparison":     map[string]any{"percentageChange": pctChange, "trend": trend},
	}, nil
}

// GetReviewOperationalMetrics returns review execution outcomes (success/error/skipped) across current & previous windows.
func (r *PostgresAnalyticsRepository) GetReviewOperationalMetrics(ctx context.Context, wsID uuid.UUID, w AnalyticsWindow) (map[string]any, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("analytics repository unavailable")
	}
	dur := w.End.Sub(w.Start)
	prevStart := w.Start.Add(-dur)
	prevEnd := w.Start

	type opPeriod struct {
		PRs, Total, Success, Error, Skipped int
	}
	var cur, prev opPeriod
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		repoID, repoErr := r.resolveRepositoryID(ctx, tx, wsID, w)
		if repoErr != nil {
			return repoErr
		}
		q := `
			SELECT
				COUNT(DISTINCT CASE WHEN created_at >= $3 AND created_at < $4 THEN (repository_id::text || ':' || pull_number::text) END)::int,
				COUNT(*) FILTER (WHERE created_at >= $3 AND created_at < $4)::int,
				COUNT(*) FILTER (WHERE created_at >= $3 AND created_at < $4 AND state = 'COMPLETED')::int,
				COUNT(*) FILTER (WHERE created_at >= $3 AND created_at < $4 AND state = 'FAILED')::int,
				COUNT(*) FILTER (WHERE created_at >= $3 AND created_at < $4 AND state = 'SKIPPED')::int,
				COUNT(DISTINCT CASE WHEN created_at >= $5 AND created_at < $6 THEN (repository_id::text || ':' || pull_number::text) END)::int,
				COUNT(*) FILTER (WHERE created_at >= $5 AND created_at < $6)::int,
				COUNT(*) FILTER (WHERE created_at >= $5 AND created_at < $6 AND state = 'COMPLETED')::int,
				COUNT(*) FILTER (WHERE created_at >= $5 AND created_at < $6 AND state = 'FAILED')::int,
				COUNT(*) FILTER (WHERE created_at >= $5 AND created_at < $6 AND state = 'SKIPPED')::int
			FROM pull_request_reviews
			WHERE workspace_id = $1 AND ($2::uuid IS NULL OR repository_id = $2)
			  AND created_at >= $5 AND created_at < $4
		`
		return tx.QueryRow(ctx, q, wsID, repoID, w.Start, w.End, prevStart, prevEnd).Scan(
			&cur.PRs, &cur.Total, &cur.Success, &cur.Error, &cur.Skipped,
			&prev.PRs, &prev.Total, &prev.Success, &prev.Error, &prev.Skipped,
		)
	})
	if err != nil {
		return nil, err
	}

	buildPeriod := func(p opPeriod) map[string]any {
		return map[string]any{
			"processedPRs":      p.PRs,
			"processedReviews":  p.Total,
			"successfulReviews": p.Success,
			"errorReviews":      p.Error,
			"skippedReviews":    p.Skipped,
			"successRate":       calcPercent(p.Success, p.Total),
			"errorRate":         calcPercent(p.Error, p.Total),
			"skippedRate":       calcPercent(p.Skipped, p.Total),
		}
	}
	curM := buildPeriod(cur)
	prevM := buildPeriod(prev)
	prCh, prTrend := calcDelta(float64(cur.PRs), float64(prev.PRs), false)
	revCh, revTrend := calcDelta(float64(cur.Total), float64(prev.Total), false)
	succCh, succTrend := calcDelta(curM["successRate"].(float64), prevM["successRate"].(float64), false)
	errCh, errTrend := calcDelta(curM["errorRate"].(float64), prevM["errorRate"].(float64), true)
	skipCh, skipTrend := calcDelta(curM["skippedRate"].(float64), prevM["skippedRate"].(float64), true)

	return map[string]any{
		"currentPeriod":  curM,
		"previousPeriod": prevM,
		"comparison": map[string]any{
			"processedPRs":     map[string]any{"percentageChange": prCh, "trend": prTrend},
			"processedReviews": map[string]any{"percentageChange": revCh, "trend": revTrend},
			"successRate":      map[string]any{"percentageChange": succCh, "percentagePointChange": curM["successRate"].(float64) - prevM["successRate"].(float64), "trend": succTrend},
			"errorRate":        map[string]any{"percentageChange": errCh, "percentagePointChange": curM["errorRate"].(float64) - prevM["errorRate"].(float64), "trend": errTrend},
			"skippedRate":      map[string]any{"percentageChange": skipCh, "percentagePointChange": curM["skippedRate"].(float64) - prevM["skippedRate"].(float64), "trend": skipTrend},
		},
	}, nil
}

// GetReviewOperationalWeekly returns weekly success/error/skipped counts.
func (r *PostgresAnalyticsRepository) GetReviewOperationalWeekly(ctx context.Context, wsID uuid.UUID, w AnalyticsWindow) ([]map[string]any, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("analytics repository unavailable")
	}
	out := make([]map[string]any, 0)
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		repoID, repoErr := r.resolveRepositoryID(ctx, tx, wsID, w)
		if repoErr != nil {
			return repoErr
		}
		rows, err := tx.Query(ctx, `
			SELECT
				to_char(date_trunc('week', created_at AT TIME ZONE 'UTC'), 'YYYY-MM-DD') AS week_start,
				COUNT(*)::int,
				COUNT(*) FILTER (WHERE state = 'COMPLETED')::int,
				COUNT(*) FILTER (WHERE state = 'FAILED')::int,
				COUNT(*) FILTER (WHERE state = 'SKIPPED')::int
			FROM pull_request_reviews
			WHERE workspace_id = $1 AND ($2::uuid IS NULL OR repository_id = $2)
			  AND created_at >= $3 AND created_at < $4
			GROUP BY 1
			ORDER BY 1 ASC
		`, wsID, repoID, w.Start, w.End)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var weekStart string
			var total, succ, fail, skip int
			if err := rows.Scan(&weekStart, &total, &succ, &fail, &skip); err != nil {
				return err
			}
			out = append(out, map[string]any{
				"weekStart":         weekStart,
				"processedReviews":  total,
				"successfulReviews": succ,
				"errorReviews":      fail,
				"skippedReviews":    skip,
				"successRate":       calcPercent(succ, total),
				"errorRate":         calcPercent(fail, total),
				"skippedRate":       calcPercent(skip, total),
			})
		}
		return rows.Err()
	})
	return out, err
}

// GetCodeHealthSuggestionsByCategory returns finding counts by category for Code Health.
func (r *PostgresAnalyticsRepository) GetCodeHealthSuggestionsByCategory(ctx context.Context, wsID uuid.UUID, w AnalyticsWindow) ([]map[string]any, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("analytics repository unavailable")
	}
	out := make([]map[string]any, 0)
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		repoID, repoErr := r.resolveRepositoryID(ctx, tx, wsID, w)
		if repoErr != nil {
			return repoErr
		}
		rows, err := tx.Query(ctx, `
			SELECT cf.category, COUNT(*)::int
			FROM code_findings cf
			JOIN pull_request_reviews r ON r.id = cf.review_id
			WHERE cf.workspace_id = $1 AND ($2::uuid IS NULL OR r.repository_id = $2)
			  AND cf.created_at >= $3 AND cf.created_at < $4
			GROUP BY cf.category ORDER BY 2 DESC
		`, wsID, repoID, w.Start, w.End)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var cat string
			var cnt int
			if err := rows.Scan(&cat, &cnt); err != nil {
				return err
			}
			out = append(out, map[string]any{"category": cat, "count": cnt})
		}
		return rows.Err()
	})
	return out, err
}

// GetCodeHealthSuggestionsByRepository returns finding counts by repository for Code Health.
func (r *PostgresAnalyticsRepository) GetCodeHealthSuggestionsByRepository(ctx context.Context, wsID uuid.UUID, w AnalyticsWindow) ([]map[string]any, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("analytics repository unavailable")
	}
	out := make([]map[string]any, 0)
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		repoID, repoErr := r.resolveRepositoryID(ctx, tx, wsID, w)
		if repoErr != nil {
			return repoErr
		}
		rows, err := tx.Query(ctx, `
			SELECT tr.namespace_path, COUNT(*)::int
			FROM code_findings cf
			JOIN pull_request_reviews r ON r.id = cf.review_id
			JOIN tracked_repositories tr ON tr.id = r.repository_id
			WHERE cf.workspace_id = $1 AND ($2::uuid IS NULL OR r.repository_id = $2)
			  AND cf.created_at >= $3 AND cf.created_at < $4
			GROUP BY tr.namespace_path ORDER BY 2 DESC
		`, wsID, repoID, w.Start, w.End)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var repo string
			var cnt int
			if err := rows.Scan(&repo, &cnt); err != nil {
				return err
			}
			out = append(out, map[string]any{"repository": repo, "count": cnt})
		}
		return rows.Err()
	})
	return out, err
}

// GetCodeHealthBugRatio returns bug-fix vs feature/other PR ratio from analytics_pull_request_events & code_findings.
func (r *PostgresAnalyticsRepository) GetCodeHealthBugRatio(ctx context.Context, wsID uuid.UUID, w AnalyticsWindow) (map[string]any, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("analytics repository unavailable")
	}
	dur := w.End.Sub(w.Start)
	prevStart := w.Start.Add(-dur)
	prevEnd := w.Start
	var curBugs, curTotal, prevBugs, prevTotal int
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		repoID, repoErr := r.resolveRepositoryID(ctx, tx, wsID, w)
		if repoErr != nil {
			return repoErr
		}
		q := `
			SELECT
				COUNT(*) FILTER (WHERE LOWER(category) IN ('bug', 'bug_fix', 'bugs', 'potential_issues'))::int,
				COUNT(*)::int
			FROM analytics_pull_request_events
			WHERE workspace_id = $1 AND ($2::uuid IS NULL OR repository_id = $2)
			  AND created_at >= $3 AND created_at < $4
		`
		if err := tx.QueryRow(ctx, q, wsID, repoID, w.Start, w.End).Scan(&curBugs, &curTotal); err != nil {
			return err
		}
		return tx.QueryRow(ctx, q, wsID, repoID, prevStart, prevEnd).Scan(&prevBugs, &prevTotal)
	})
	if err != nil {
		return nil, err
	}
	curRatio := calcPercent(curBugs, curTotal)
	prevRatio := calcPercent(prevBugs, prevTotal)
	ch, trend := calcDelta(curRatio, prevRatio, true)
	return map[string]any{
		"currentPeriod":  map[string]any{"bugPRs": curBugs, "totalPRs": curTotal, "bugRatioPercentage": curRatio},
		"previousPeriod": map[string]any{"bugPRs": prevBugs, "totalPRs": prevTotal, "bugRatioPercentage": prevRatio},
		"comparison":     map[string]any{"percentageChange": ch, "trend": trend},
	}, nil
}

// GetCodeHealthImplementationRate returns aggregate suggestions sent vs resolved.
func (r *PostgresAnalyticsRepository) GetCodeHealthImplementationRate(ctx context.Context, wsID uuid.UUID) (map[string]any, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("analytics repository unavailable")
	}
	var sent, impl int
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT COUNT(*)::int, COUNT(*) FILTER (WHERE status = 'RESOLVED')::int
			FROM code_findings WHERE workspace_id = $1
		`, wsID).Scan(&sent, &impl)
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"suggestionsSent":        sent,
		"suggestionsImplemented": impl,
		"implementationRate":     calcPercent(impl, sent),
	}, nil
}

// GetProductivityDeployFrequency returns merged PR frequency as merge/deploy cadence from platform_pull_requests.
func (r *PostgresAnalyticsRepository) GetProductivityDeployFrequency(ctx context.Context, wsID uuid.UUID, w AnalyticsWindow) (map[string]any, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("analytics repository unavailable")
	}
	dur := w.End.Sub(w.Start)
	prevStart := w.Start.Add(-dur)
	prevEnd := w.Start
	weeks := dur.Hours() / (24.0 * 7.0)
	if weeks < 1 {
		weeks = 1
	}

	var curCount, prevCount int
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		repoID, repoErr := r.resolveRepositoryID(ctx, tx, wsID, w)
		if repoErr != nil {
			return repoErr
		}
		repoStr := ""
		if repoID != nil {
			repoStr = repoID.String()
		}
		q := `
			SELECT COUNT(*)::int FROM platform_pull_requests
			WHERE workspace_id = $1 AND merged = TRUE
			  AND ($2 = '' OR repository_id = $2)
			  AND COALESCE(closed_at, updated_at) >= $3 AND COALESCE(closed_at, updated_at) < $4
		`
		if err := tx.QueryRow(ctx, q, wsID, repoStr, w.Start, w.End).Scan(&curCount); err != nil {
			return err
		}
		return tx.QueryRow(ctx, q, wsID, repoStr, prevStart, prevEnd).Scan(&prevCount)
	})
	if err != nil {
		return nil, err
	}
	curAvg := float64(curCount) / weeks
	prevAvg := float64(prevCount) / weeks
	ch, trend := calcDelta(curAvg, prevAvg, false)
	return map[string]any{
		"currentPeriod":  map[string]any{"totalDeployments": curCount, "averagePerWeek": curAvg},
		"previousPeriod": map[string]any{"totalDeployments": prevCount, "averagePerWeek": prevAvg},
		"comparison":     map[string]any{"percentageChange": ch, "trend": trend},
	}, nil
}

// GetProductivityLeadTimeHighlight computes P75 PR lead time from opened_at to closed_at.
func (r *PostgresAnalyticsRepository) GetProductivityLeadTimeHighlight(ctx context.Context, wsID uuid.UUID, w AnalyticsWindow) (map[string]any, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("analytics repository unavailable")
	}
	dur := w.End.Sub(w.Start)
	prevStart := w.Start.Add(-dur)
	prevEnd := w.Start
	var curMin, prevMin *float64
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		repoID, repoErr := r.resolveRepositoryID(ctx, tx, wsID, w)
		if repoErr != nil {
			return repoErr
		}
		repoStr := ""
		if repoID != nil {
			repoStr = repoID.String()
		}
		q := `
			SELECT percentile_cont(0.75) WITHIN GROUP (ORDER BY EXTRACT(EPOCH FROM (closed_at - opened_at)) / 60.0)
			FROM platform_pull_requests
			WHERE workspace_id = $1 AND ($2 = '' OR repository_id = $2)
			  AND opened_at IS NOT NULL AND closed_at IS NOT NULL AND closed_at >= opened_at
			  AND closed_at >= $3 AND closed_at < $4
		`
		if err := tx.QueryRow(ctx, q, wsID, repoStr, w.Start, w.End).Scan(&curMin); err != nil {
			return err
		}
		return tx.QueryRow(ctx, q, wsID, repoStr, prevStart, prevEnd).Scan(&prevMin)
	})
	if err != nil {
		return nil, err
	}
	curM := valOrZero(curMin)
	prevM := valOrZero(prevMin)
	ch, trend := calcDelta(curM, prevM, true)
	return map[string]any{
		"currentPeriod":  map[string]any{"leadTimeP75Minutes": curM, "leadTimeP75Hours": curM / 60.0},
		"previousPeriod": map[string]any{"leadTimeP75Minutes": prevM, "leadTimeP75Hours": prevM / 60.0},
		"comparison":     map[string]any{"percentageChange": ch, "trend": trend},
	}, nil
}

// GetProductivityLeadTimeWeekly returns weekly P75 lead time series.
func (r *PostgresAnalyticsRepository) GetProductivityLeadTimeWeekly(ctx context.Context, wsID uuid.UUID, w AnalyticsWindow) ([]map[string]any, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("analytics repository unavailable")
	}
	out := make([]map[string]any, 0)
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		repoID, repoErr := r.resolveRepositoryID(ctx, tx, wsID, w)
		if repoErr != nil {
			return repoErr
		}
		repoStr := ""
		if repoID != nil {
			repoStr = repoID.String()
		}
		rows, err := tx.Query(ctx, `
			SELECT
				to_char(date_trunc('week', closed_at AT TIME ZONE 'UTC'), 'YYYY-MM-DD') AS week_start,
				percentile_cont(0.75) WITHIN GROUP (ORDER BY EXTRACT(EPOCH FROM (closed_at - opened_at)) / 60.0)
			FROM platform_pull_requests
			WHERE workspace_id = $1 AND ($2 = '' OR repository_id = $2)
			  AND opened_at IS NOT NULL AND closed_at IS NOT NULL AND closed_at >= opened_at
			  AND closed_at >= $3 AND closed_at < $4
			GROUP BY 1 ORDER BY 1 ASC
		`, wsID, repoStr, w.Start, w.End)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var weekStart string
			var mins float64
			if err := rows.Scan(&weekStart, &mins); err != nil {
				return err
			}
			out = append(out, map[string]any{
				"weekStart":          weekStart,
				"leadTimeP75Minutes": mins,
				"leadTimeP75Hours":   mins / 60.0,
			})
		}
		return rows.Err()
	})
	return out, err
}

// GetProductivityLeadTimeBreakdown returns weekly cycle/review breakdown.
func (r *PostgresAnalyticsRepository) GetProductivityLeadTimeBreakdown(ctx context.Context, wsID uuid.UUID, w AnalyticsWindow) ([]map[string]any, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("analytics repository unavailable")
	}
	out := make([]map[string]any, 0)
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		repoID, repoErr := r.resolveRepositoryID(ctx, tx, wsID, w)
		if repoErr != nil {
			return repoErr
		}
		rows, err := tx.Query(ctx, `
			SELECT
				to_char(date_trunc('week', r.created_at AT TIME ZONE 'UTC'), 'YYYY-MM-DD') AS week_start,
				COUNT(*)::int,
				COALESCE(AVG(EXTRACT(EPOCH FROM (r.completed_at - r.created_at)) / 60.0) FILTER (WHERE r.completed_at >= r.created_at), 0)::float8
			FROM pull_request_reviews r
			WHERE r.workspace_id = $1 AND ($2::uuid IS NULL OR r.repository_id = $2)
			  AND r.created_at >= $3 AND r.created_at < $4
			GROUP BY 1 ORDER BY 1 ASC
		`, wsID, repoID, w.Start, w.End)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var weekStart string
			var prCount int
			var reviewMin float64
			if err := rows.Scan(&weekStart, &prCount, &reviewMin); err != nil {
				return err
			}
			out = append(out, map[string]any{
				"weekStart":         weekStart,
				"prCount":           prCount,
				"codingTimeMinutes": 0,
				"codingTimeHours":   0,
				"pickupTimeMinutes": 0,
				"pickupTimeHours":   0,
				"reviewTimeMinutes": reviewMin,
				"reviewTimeHours":   reviewMin / 60.0,
				"totalTimeMinutes":  reviewMin,
				"totalTimeHours":    reviewMin / 60.0,
			})
		}
		return rows.Err()
	})
	return out, err
}

// GetProductivityPRSize computes average changed lines per PR across current & previous windows.
func (r *PostgresAnalyticsRepository) GetProductivityPRSize(ctx context.Context, wsID uuid.UUID, w AnalyticsWindow) (map[string]any, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("analytics repository unavailable")
	}
	dur := w.End.Sub(w.Start)
	prevStart := w.Start.Add(-dur)
	prevEnd := w.Start
	var curAvg, prevAvg *float64
	var curTot, prevTot int
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		repoID, repoErr := r.resolveRepositoryID(ctx, tx, wsID, w)
		if repoErr != nil {
			return repoErr
		}
		repoStr := ""
		if repoID != nil {
			repoStr = repoID.String()
		}
		q := `
			SELECT
				AVG(total_changes) FILTER (WHERE COALESCE(opened_at, created_at) >= $3 AND COALESCE(opened_at, created_at) < $4)::float8,
				COUNT(*) FILTER (WHERE COALESCE(opened_at, created_at) >= $3 AND COALESCE(opened_at, created_at) < $4)::int,
				AVG(total_changes) FILTER (WHERE COALESCE(opened_at, created_at) >= $5 AND COALESCE(opened_at, created_at) < $6)::float8,
				COUNT(*) FILTER (WHERE COALESCE(opened_at, created_at) >= $5 AND COALESCE(opened_at, created_at) < $6)::int
			FROM platform_pull_requests
			WHERE workspace_id = $1 AND ($2 = '' OR repository_id = $2)
			  AND COALESCE(opened_at, created_at) >= $5 AND COALESCE(opened_at, created_at) < $4
		`
		return tx.QueryRow(ctx, q, wsID, repoStr, w.Start, w.End, prevStart, prevEnd).Scan(&curAvg, &curTot, &prevAvg, &prevTot)
	})
	if err != nil {
		return nil, err
	}
	cA := valOrZero(curAvg)
	pA := valOrZero(prevAvg)
	ch, trend := calcDelta(cA, pA, true)
	return map[string]any{
		"currentPeriod":  map[string]any{"averagePRSize": cA, "totalPRs": curTot},
		"previousPeriod": map[string]any{"averagePRSize": pA, "totalPRs": prevTot},
		"comparison":     map[string]any{"percentageChange": ch, "trend": trend},
	}, nil
}

// GetProductivityPRsByDeveloper returns weekly PR counts grouped by author.
func (r *PostgresAnalyticsRepository) GetProductivityPRsByDeveloper(ctx context.Context, wsID uuid.UUID, w AnalyticsWindow) ([]map[string]any, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("analytics repository unavailable")
	}
	out := make([]map[string]any, 0)
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		repoID, repoErr := r.resolveRepositoryID(ctx, tx, wsID, w)
		if repoErr != nil {
			return repoErr
		}
		rows, err := tx.Query(ctx, `
			SELECT
				author_username,
				to_char(date_trunc('week', created_at AT TIME ZONE 'UTC'), 'YYYY-MM-DD') AS week_start,
				COUNT(*)::int
			FROM pull_request_reviews
			WHERE workspace_id = $1 AND ($2::uuid IS NULL OR repository_id = $2)
			  AND author_username <> '' AND created_at >= $3 AND created_at < $4
			GROUP BY 1, 2 ORDER BY 2 ASC, 3 DESC
		`, wsID, repoID, w.Start, w.End)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var author, weekStart string
			var cnt int
			if err := rows.Scan(&author, &weekStart, &cnt); err != nil {
				return err
			}
			out = append(out, map[string]any{"author": author, "weekStart": weekStart, "prCount": cnt})
		}
		return rows.Err()
	})
	return out, err
}

// GetProductivityPRsOpenedVsClosed returns weekly opened vs closed PR counts.
func (r *PostgresAnalyticsRepository) GetProductivityPRsOpenedVsClosed(ctx context.Context, wsID uuid.UUID, w AnalyticsWindow) ([]map[string]any, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("analytics repository unavailable")
	}
	out := make([]map[string]any, 0)
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		repoID, repoErr := r.resolveRepositoryID(ctx, tx, wsID, w)
		if repoErr != nil {
			return repoErr
		}
		repoStr := ""
		if repoID != nil {
			repoStr = repoID.String()
		}
		rows, err := tx.Query(ctx, `
			SELECT
				to_char(date_trunc('week', COALESCE(opened_at, created_at) AT TIME ZONE 'UTC'), 'YYYY-MM-DD') AS week_start,
				COUNT(*)::int AS opened,
				COUNT(*) FILTER (WHERE closed_at IS NOT NULL OR merged = TRUE)::int AS closed
			FROM platform_pull_requests
			WHERE workspace_id = $1 AND ($2 = '' OR repository_id = $2)
			  AND COALESCE(opened_at, created_at) >= $3 AND COALESCE(opened_at, created_at) < $4
			GROUP BY 1 ORDER BY 1 ASC
		`, wsID, repoStr, w.Start, w.End)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var weekStart string
			var opened, closed int
			if err := rows.Scan(&weekStart, &opened, &closed); err != nil {
				return err
			}
			ratio := 0.0
			if opened > 0 {
				ratio = float64(closed) / float64(opened)
			}
			out = append(out, map[string]any{
				"weekStart":   weekStart,
				"openedCount": opened,
				"closedCount": closed,
				"ratio":       ratio,
			})
		}
		return rows.Err()
	})
	return out, err
}

// GetProductivityDeveloperActivity returns daily PR activity counts per developer.
func (r *PostgresAnalyticsRepository) GetProductivityDeveloperActivity(ctx context.Context, wsID uuid.UUID, w AnalyticsWindow) ([]map[string]any, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("analytics repository unavailable")
	}
	out := make([]map[string]any, 0)
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		repoID, repoErr := r.resolveRepositoryID(ctx, tx, wsID, w)
		if repoErr != nil {
			return repoErr
		}
		rows, err := tx.Query(ctx, `
			SELECT
				author_username,
				to_char(date_trunc('day', created_at AT TIME ZONE 'UTC'), 'YYYY-MM-DD') AS day,
				COUNT(*)::int
			FROM pull_request_reviews
			WHERE workspace_id = $1 AND ($2::uuid IS NULL OR repository_id = $2)
			  AND author_username <> '' AND created_at >= $3 AND created_at < $4
			GROUP BY 1, 2 ORDER BY 2 ASC, 3 DESC
		`, wsID, repoID, w.Start, w.End)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var dev, day string
			var cnt int
			if err := rows.Scan(&dev, &day, &cnt); err != nil {
				return err
			}
			out = append(out, map[string]any{"developer": dev, "date": day, "prCount": cnt})
		}
		return rows.Err()
	})
	return out, err
}

func calcPercent(part, total int) float64 {
	if total <= 0 {
		return 0
	}
	return (float64(part) / float64(total)) * 100.0
}

func valOrZero(p *float64) float64 {
	if p == nil {
		return 0
	}
	return *p
}

func calcDelta(cur, prev float64, lowerIsBetter bool) (float64, string) {
	if prev == 0 {
		if cur == 0 {
			return 0, "unchanged"
		}
		if lowerIsBetter {
			return 100, "worsened"
		}
		return 100, "improved"
	}
	pct := ((cur - prev) / prev) * 100.0
	if pct == 0 {
		return 0, "unchanged"
	}
	if lowerIsBetter {
		if pct < 0 {
			return pct, "improved"
		}
		return pct, "worsened"
	}
	if pct > 0 {
		return pct, "improved"
	}
	return pct, "worsened"
}
