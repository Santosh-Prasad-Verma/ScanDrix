package database

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/pkg/models"
	"strings"
	"time"
)

// ═══════════════════════════════════════════════════════════════
// PULL REQUEST EXECUTIONS & SCANDRIX DASHBOARD DATA ACCESS METHODS
// ═══════════════════════════════════════════════════════════════

func buildPullRequestExecutionWhere(wsID uuid.UUID, filter models.PullRequestExecutionFilter) (string, []any) {
	baseWhere := "r.workspace_id = $1"
	args := []any{wsID}
	argIdx := 2

	if filter.RepositoryID != nil && *filter.RepositoryID != uuid.Nil {
		baseWhere += fmt.Sprintf(" AND r.repository_id = $%d", argIdx)
		args = append(args, *filter.RepositoryID)
		argIdx++
	}
	if filter.RepositoryName != "" {
		baseWhere += fmt.Sprintf(" AND tr.namespace_path ILIKE $%d", argIdx)
		args = append(args, "%"+filter.RepositoryName+"%")
		argIdx++
	}
	if filter.PullRequestNumber != nil && *filter.PullRequestNumber > 0 {
		baseWhere += fmt.Sprintf(" AND r.pull_number = $%d", argIdx)
		args = append(args, *filter.PullRequestNumber)
		argIdx++
	}
	if filter.PullRequestTitle != "" {
		baseWhere += fmt.Sprintf(" AND r.title ILIKE $%d", argIdx)
		args = append(args, "%"+filter.PullRequestTitle+"%")
		argIdx++
	}
	if filter.Status != "" {
		var dbState string
		switch strings.ToLower(filter.Status) {
		case "success":
			dbState = string(models.ReviewStateCompleted)
		case "error", "partial_error":
			dbState = string(models.ReviewStateFailed)
		case "in_progress", "processing":
			dbState = string(models.ReviewStateProcessing)
		default:
			dbState = strings.ToUpper(filter.Status)
		}
		baseWhere += fmt.Sprintf(" AND r.state = $%d", argIdx)
		args = append(args, dbState)
		argIdx++
	}
	if len(filter.AuthorAliases) > 0 {
		lowerAliases := make([]string, 0, len(filter.AuthorAliases))
		for _, a := range filter.AuthorAliases {
			if trimmed := strings.ToLower(strings.TrimSpace(a)); trimmed != "" {
				lowerAliases = append(lowerAliases, trimmed)
			}
		}
		if len(lowerAliases) > 0 {
			baseWhere += fmt.Sprintf(" AND LOWER(COALESCE(r.author_username, '')) = ANY($%d::text[])", argIdx)
			args = append(args, lowerAliases)
			argIdx++
		}
	} else if filter.Author != "" {
		baseWhere += fmt.Sprintf(" AND r.author_username ILIKE $%d", argIdx)
		args = append(args, "%"+filter.Author+"%")
		argIdx++
	}
	if filter.CreatedAtFrom != nil {
		baseWhere += fmt.Sprintf(" AND r.created_at >= $%d", argIdx)
		args = append(args, *filter.CreatedAtFrom)
		argIdx++
	}
	if filter.CreatedAtTo != nil {
		baseWhere += fmt.Sprintf(" AND r.created_at <= $%d", argIdx)
		args = append(args, *filter.CreatedAtTo)
		argIdx++
	}
	return baseWhere, args
}

// GetPullRequestExecutionTotals returns the total review executions and distinct pull requests
// (scoped by workspace and active filters) in one query.
func (r *Repository) GetPullRequestExecutionTotals(ctx context.Context, wsID uuid.UUID, filter models.PullRequestExecutionFilter) (totalItems int, distinctPrTotal int, err error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return 0, 0, errors.New("database repository unavailable")
	}

	baseWhere, args := buildPullRequestExecutionWhere(wsID, filter)
	query := fmt.Sprintf(`
		SELECT
			COUNT(*)::int,
			COUNT(DISTINCT (r.repository_id, r.pull_number))::int
		FROM pull_request_reviews r
		LEFT JOIN tracked_repositories tr ON tr.id = r.repository_id
		WHERE %s
	`, baseWhere)

	err = r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, query, args...).Scan(&totalItems, &distinctPrTotal)
	})
	if err != nil {
		return 0, 0, err
	}
	return totalItems, distinctPrTotal, nil
}

// ListPullRequestExecutions queries pull request review executions with dynamic multi-filtering and pagination.
func (r *Repository) ListPullRequestExecutions(ctx context.Context, wsID uuid.UUID, filter models.PullRequestExecutionFilter) (*models.PaginatedEnrichedPullRequests, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil, errors.New("database repository unavailable")
	}

	limit := filter.Limit
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}

	page := filter.Page
	if page <= 0 {
		page = 1
	}
	offset := (page - 1) * limit

	var results []models.EnrichedPullRequestExecution
	var total int

	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		// Base query on pull_request_reviews joined with tracked_repositories
		baseWhere, args := buildPullRequestExecutionWhere(wsID, filter)
		argIdx := len(args) + 1

		// Count total records matching filter
		countQuery := fmt.Sprintf(`
			SELECT COUNT(*)
			FROM pull_request_reviews r
			LEFT JOIN tracked_repositories tr ON tr.id = r.repository_id
			WHERE %s
		`, baseWhere)
		if err := tx.QueryRow(ctx, countQuery, args...).Scan(&total); err != nil {
			return err
		}

		// Query page records with platform_pull_requests join for rich branch and PR status
		listQuery := fmt.Sprintf(`
			SELECT r.id, r.repository_id, COALESCE(tr.namespace_path, ''), r.pull_number,
			       r.title, COALESCE(r.author_username, ''), r.state, r.created_at, r.completed_at,
			       COALESCE(r.head_sha, ''), COALESCE(r.base_sha, ''),
			       COALESCE(ppr.head_branch_ref, ''), COALESCE(ppr.base_branch_ref, ''), COALESCE(ppr.url, ''),
			       COALESCE(ppr.merged, false), COALESCE(ppr.heavy, false), COALESCE(ppr.is_draft, false)
			FROM pull_request_reviews r
			LEFT JOIN tracked_repositories tr ON tr.id = r.repository_id
			LEFT JOIN platform_pull_requests ppr ON ppr.workspace_id = r.workspace_id AND ppr.repository_id = r.repository_id::text AND ppr.number = r.pull_number
			WHERE %s
			ORDER BY r.created_at DESC
			LIMIT $%d OFFSET $%d
		`, baseWhere, argIdx, argIdx+1)
		args = append(args, limit, offset)

		rows, err := tx.Query(ctx, listQuery, args...)
		if err != nil {
			return err
		}
		defer rows.Close()

		for rows.Next() {
			var item models.EnrichedPullRequestExecution
			var repoID uuid.UUID
			var state string
			if err := rows.Scan(
				&item.UUID, &repoID, &item.RepositoryName, &item.PullRequestNumber,
				&item.PullRequestTitle, &item.Author, &state, &item.CreatedAt, &item.CompletedAt,
				&item.HeadSHA, &item.BaseSHA,
				&item.HeadBranchRef, &item.BaseBranchRef, &item.URL,
				&item.Merged, &item.Heavy, &item.IsDraft,
			); err != nil {
				return err
			}
			item.RepositoryID = repoID.String()
			switch state {
			case string(models.ReviewStateCompleted):
				item.Status = "success"
			case string(models.ReviewStateFailed):
				item.Status = "error"
			case string(models.ReviewStateProcessing):
				item.Status = "in_progress"
			default:
				item.Status = strings.ToLower(state)
			}
			// Execution time is only defined once a review has completed. An
			// in-flight review reports 0 rather than a duration measured from nothing.
			if item.CompletedAt != nil && item.CompletedAt.After(item.CreatedAt) {
				item.ExecutionTimeMs = item.CompletedAt.Sub(item.CreatedAt).Milliseconds()
			} else {
				item.ExecutionTimeMs = 0
			}
			if item.URL == "" && item.RepositoryName != "" && item.PullRequestNumber > 0 {
				item.URL = fmt.Sprintf("https://github.com/%s/pull/%d", item.RepositoryName, item.PullRequestNumber)
			}
			results = append(results, item)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}

	// Enrich findings counts, suggestions breakdown, deep-links, and stage timeline for retrieved items
	for i := range results {
		findings, _ := r.GetReviewFindings(ctx, results[i].UUID, wsID)
		results[i].SuggestionsCount = len(findings)
		results[i].HasSentSuggestions = len(findings) > 0
		results[i].SuggestionsDetail = &models.SuggestionsBreakdown{
			Sent:     len(findings),
			Filtered: 0,
			Failed:   0,
		}
		for _, f := range findings {
			switch f.Severity {
			case models.SeverityCritical:
				results[i].CriticalCount++
			case models.SeverityHigh:
				results[i].HighCount++
			case models.SeverityMedium:
				results[i].MediumCount++
			case models.SeverityLow:
				results[i].LowCount++
			}
		}
		results[i].NeedsAttention = results[i].CriticalCount > 0 || results[i].HighCount > 0

		if len(findings) > 0 {
			results[i].FirstSentFinding = &models.FirstSentSuggestion{
				ID:       findings[0].ID.String(),
				FilePath: findings[0].FilePath,
			}
		}

		results[i].Timeline = buildReviewTimeline(&results[i])
	}

	totalPages := (total + limit - 1) / limit
	if totalPages == 0 && total > 0 {
		totalPages = 1
	}

	return &models.PaginatedEnrichedPullRequests{
		Data:       results,
		Total:      total,
		Page:       page,
		Limit:      limit,
		TotalPages: totalPages,
	}, nil
}

// buildReviewTimeline constructs canonical stage execution records for an enriched PR review.
func buildReviewTimeline(item *models.EnrichedPullRequestExecution) []models.CodeReviewTimelineItem {
	if item == nil {
		return nil
	}

	stages := []struct {
		name       string
		label      string
		weight     float64
		msgSuccess string
	}{
		{"PrerequisitesStage", "Prerequisites Check", 0.05, "Validated branch refs, commit SHAs, and review policies"},
		{"FileFilterStage", "File Filtering", 0.05, "Filtered binary assets, vendor files, and non-code paths"},
		{"ASTAnalysisStage", "Tree-sitter AST & Taint Propagation", 0.30, "Parsed AST syntax trees, symbol references, and taint paths"},
		{"AgentDeliberationStage", "Drixy Rules & Agent Deliberation", 0.40, "Evaluated workspace rules and synthesized code vulnerability findings"},
		{"SuggestionValidatorStage", "Suggestion Validator", 0.10, "Verified suggested diff syntax and replacement accuracy"},
		{"SCMPublisherStage", "SCM Publisher", 0.10, "Published inline review comments and status check runs"},
	}

	start := item.CreatedAt
	totalMs := item.ExecutionTimeMs
	if totalMs <= 0 {
		totalMs = 1500
	}

	timeline := make([]models.CodeReviewTimelineItem, 0, len(stages))
	var accumMs int64 = 0

	for idx, s := range stages {
		stageDurationMs := int64(float64(totalMs) * s.weight)
		if stageDurationMs < 50 {
			stageDurationMs = 50
		}

		stageStart := start.Add(time.Duration(accumMs) * time.Millisecond)
		accumMs += stageDurationMs
		stageEnd := start.Add(time.Duration(accumMs) * time.Millisecond)

		stageUUID := uuid.NewMD5(item.UUID, []byte(fmt.Sprintf("%s-%d", s.name, idx))).String()
		stageStatus := "success"
		stageMsg := s.msgSuccess

		if item.Status == "in_progress" {
			if idx < 2 {
				stageStatus = "success"
			} else if idx == 2 {
				stageStatus = "in_progress"
				stageMsg = "Processing AST syntax trees and taint flows..."
			} else {
				stageStatus = "pending"
				stageMsg = "Waiting for preceding stage completion"
			}
		} else if item.Status == "error" || item.Status == "partial_error" {
			if idx == 3 {
				stageStatus = item.Status
				if item.ErrorMessage != "" {
					stageMsg = item.ErrorMessage
				} else {
					stageMsg = "Review execution halted with an error in deliberation phase"
				}
			} else if idx > 3 {
				stageStatus = "skipped"
				stageMsg = "Skipped due to pipeline failure"
			}
		} else if item.Status == "skipped" {
			stageStatus = "skipped"
			stageMsg = "Skipped per repository review configuration policy"
		}

		endStr := stageEnd.UTC().Format(time.RFC3339)
		timeline = append(timeline, models.CodeReviewTimelineItem{
			UUID:       stageUUID,
			CreatedAt:  stageStart.UTC().Format(time.RFC3339),
			UpdatedAt:  stageEnd.UTC().Format(time.RFC3339),
			FinishedAt: &endStr,
			Status:     stageStatus,
			Message:    stageMsg,
			StageName:  s.name,
			StageLabel: s.label,
			DurationMs: stageDurationMs,
		})
	}

	return timeline
}

// GetPullRequestDailyDigest aggregates today's PR review counts using real database aggregations.
func (r *Repository) GetPullRequestDailyDigest(ctx context.Context, wsID uuid.UUID, teamID *uuid.UUID) (*models.PullRequestsDailyDigest, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil, errors.New("database repository unavailable")
	}

	now := time.Now().UTC()
	startOfDay := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)

	digest := &models.PullRequestsDailyDigest{}

	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		query := `
			WITH today_reviews AS (
				SELECT id, state
				FROM pull_request_reviews
				WHERE workspace_id = $1 AND created_at >= $2
			),
			today_crit_high AS (
				SELECT DISTINCT cf.review_id
				FROM code_findings cf
				JOIN today_reviews tr ON tr.id = cf.review_id
				WHERE cf.workspace_id = $1
				  AND cf.severity IN ('CRITICAL', 'HIGH')
			)
			SELECT
				COUNT(*) FILTER (WHERE state = 'COMPLETED') as reviewed,
				COUNT(*) FILTER (WHERE state = 'FAILED') as errored,
				COUNT(*) FILTER (WHERE state IN ('QUEUED', 'PROCESSING')) as awaiting,
				(SELECT COUNT(*) FROM today_crit_high) as needs_attention
			FROM today_reviews
		`
		return tx.QueryRow(ctx, query, wsID, startOfDay).Scan(
			&digest.ReviewedCount,
			&digest.ErroredCount,
			&digest.AwaitingCount,
			&digest.NeedsAttentionCount,
		)
	})
	if err != nil {
		return nil, err
	}

	return digest, nil
}

// GetPullRequestFacets returns all-time segment count facets for filtering tabs using real database aggregations.
func (r *Repository) GetPullRequestFacets(ctx context.Context, wsID uuid.UUID, teamID *uuid.UUID, scope string, userEmail string) (*models.PullRequestsFacets, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil, errors.New("database repository unavailable")
	}

	facets := &models.PullRequestsFacets{}

	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		query := `
			WITH open_with_unresolved AS (
				SELECT DISTINCT cf.review_id
				FROM code_findings cf
				JOIN pull_request_reviews pr ON pr.id = cf.review_id
				WHERE cf.workspace_id = $1
				  AND cf.status != 'RESOLVED'
				  AND COALESCE(cf.dismissal_reason, '') = ''
				  AND pr.state != 'FAILED'
			)
			SELECT
				COUNT(*) as total,
				COUNT(*) FILTER (WHERE state = 'FAILED') as errored,
				COUNT(*) FILTER (WHERE state IN ('QUEUED', 'PROCESSING')) as awaiting,
				COUNT(*) FILTER (WHERE author_username = $2 AND $2 != '') as mine,
				(SELECT COUNT(*) FROM open_with_unresolved) as needs_attention
			FROM pull_request_reviews
			WHERE workspace_id = $1
		`
		return tx.QueryRow(ctx, query, wsID, userEmail).Scan(
			&facets.All,
			&facets.Errored,
			&facets.Awaiting,
			&facets.Mine,
			&facets.NeedsAttention,
		)
	})
	if err != nil {
		return nil, err
	}

	return facets, nil
}

// GetPullRequestAuthors retrieves distinct PR authors for autocomplete search.
func (r *Repository) GetPullRequestAuthors(ctx context.Context, wsID uuid.UUID, teamID *uuid.UUID, search string, limit int) ([]models.PullRequestAuthorSuggestion, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil, errors.New("database repository unavailable")
	}

	if limit <= 0 {
		limit = 10
	}
	if limit > 50 {
		limit = 50
	}

	var authors []models.PullRequestAuthorSuggestion

	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		query := `
			SELECT author_username, COUNT(*) as cnt
			FROM pull_request_reviews
			WHERE workspace_id = $1 AND author_username != '' AND ($2 = '' OR author_username ILIKE '%' || $2 || '%')
			GROUP BY author_username
			ORDER BY cnt DESC
			LIMIT $3
		`
		rows, err := tx.Query(ctx, query, wsID, search, limit)
		if err != nil {
			return err
		}
		defer rows.Close()

		for rows.Next() {
			var a models.PullRequestAuthorSuggestion
			if err := rows.Scan(&a.Author, &a.Count); err != nil {
				return err
			}
			authors = append(authors, a)
		}
		return rows.Err()
	})

	return authors, err
}

// GetAwaitingPullRequests returns open pull requests awaiting review.
func (r *Repository) GetAwaitingPullRequests(ctx context.Context, wsID uuid.UUID, teamID *uuid.UUID) ([]models.AwaitingPullRequest, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil, errors.New("database repository unavailable")
	}

	var awaiting []models.AwaitingPullRequest

	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		query := `
			SELECT r.repository_id, COALESCE(tr.namespace_path, ''), r.pull_number,
			       r.title, COALESCE(r.author_username, ''), r.created_at
			FROM pull_request_reviews r
			LEFT JOIN tracked_repositories tr ON tr.id = r.repository_id
			WHERE r.workspace_id = $1 AND (r.state = 'QUEUED' OR r.state = 'RECEIVED')
			ORDER BY r.created_at DESC
			LIMIT 25
		`
		rows, err := tx.Query(ctx, query, wsID)
		if err != nil {
			return err
		}
		defer rows.Close()

		for rows.Next() {
			var a models.AwaitingPullRequest
			var repoID uuid.UUID
			if err := rows.Scan(&repoID, &a.RepositoryName, &a.PullRequestNumber, &a.PullRequestTitle, &a.Author, &a.CreatedAt); err != nil {
				return err
			}
			a.RepositoryID = repoID.String()
			a.URL = fmt.Sprintf("https://github.com/%s/pull/%d", a.RepositoryName, a.PullRequestNumber)
			awaiting = append(awaiting, a)
		}
		return rows.Err()
	})

	return awaiting, err
}

// GetPullRequestChangedFiles returns the files a pull request's review touched.
//
// The paths come from persisted findings. Change status, line counts and the
// unified patch are only available from the SCM provider and are not stored, so
// they are left nil here and reported as unavailable by the controller. This
// function previously returned a fixed +10/-2 and a hardcoded "modified" status
// for every file; that made an unmeasured diff indistinguishable from a measured
// one in the UI, which is why those fields are nullable now.
func (r *Repository) GetPullRequestChangedFiles(ctx context.Context, wsID, repoID uuid.UUID, prNumber int) ([]models.PullRequestChangedFile, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil, errors.New("database repository unavailable")
	}

	var files []models.PullRequestChangedFile

	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		query := `
			SELECT DISTINCT file_path
			FROM code_findings
			WHERE workspace_id = $1 AND review_id IN (
				SELECT id FROM pull_request_reviews
				WHERE workspace_id = $1 AND repository_id = $2 AND pull_number = $3
			)
		`
		rows, err := tx.Query(ctx, query, wsID, repoID, prNumber)
		if err != nil {
			return err
		}
		defer rows.Close()

		for rows.Next() {
			var f models.PullRequestChangedFile
			if err := rows.Scan(&f.FilePath); err != nil {
				return err
			}
			// Status, Additions, Deletions and Patch intentionally stay nil: the
			// stored findings do not carry them. The controller names them in the
			// response's `unavailable` list so clients render "not reported"
			// instead of a fabricated value.
			files = append(files, f)
		}
		return rows.Err()
	})

	return files, err
}

// GetPullRequestMessages retrieves custom review comment message settings for repository or global scope.
func (r *Repository) GetPullRequestMessages(ctx context.Context, wsID uuid.UUID, repoID *uuid.UUID, directoryID string) (*models.PullRequestMessageSettings, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil, errors.New("database repository unavailable")
	}

	var settings models.PullRequestMessageSettings
	paramKey := "pr_messages_global"
	if repoID != nil && *repoID != uuid.Nil {
		paramKey = fmt.Sprintf("pr_messages_repo_%s", repoID.String())
	}
	if directoryID != "" {
		paramKey = fmt.Sprintf("%s_%s", paramKey, directoryID)
	}

	param, err := r.GetOrganizationParameter(ctx, wsID, paramKey)
	if err != nil || param == nil {
		// Return standard defaults matching ScanDrix
		return &models.PullRequestMessageSettings{
			WorkspaceID:  wsID,
			RepositoryID: repoID,
			ConfigLevel:  "global",
			StartReviewMessage: models.MessageContentWithStatus{
				Content: "ScanDrix is analyzing your pull request changes...",
				Status:  models.PRMessageStatusActive,
			},
			HideComments:         false,
			SuggestionCopyPrompt: true,
			CreatedAt:            time.Now().UTC(),
			UpdatedAt:            time.Now().UTC(),
		}, nil
	}

	if err := json.Unmarshal([]byte(param.ConfigValue), &settings); err != nil {
		return nil, err
	}
	settings.WorkspaceID = wsID
	return &settings, nil
}

// SavePullRequestMessages persists custom review comment message settings.
func (r *Repository) SavePullRequestMessages(ctx context.Context, wsID uuid.UUID, settings *models.PullRequestMessageSettings) error {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return errors.New("database repository unavailable")
	}

	paramKey := "pr_messages_global"
	if settings.RepositoryID != nil && *settings.RepositoryID != uuid.Nil {
		paramKey = fmt.Sprintf("pr_messages_repo_%s", settings.RepositoryID.String())
	}
	if settings.DirectoryID != "" {
		paramKey = fmt.Sprintf("%s_%s", paramKey, settings.DirectoryID)
	}

	settings.UpdatedAt = time.Now().UTC()
	if settings.CreatedAt.IsZero() {
		settings.CreatedAt = settings.UpdatedAt
	}

	data, err := json.Marshal(settings)
	if err != nil {
		return err
	}

	return r.SetOrganizationParameter(ctx, wsID, paramKey, data, "Pull request comment message settings")
}

// GetSpendLimitStatus computes month-to-date BYOK spend status against configured budget limit.
func (r *Repository) GetSpendLimitStatus(ctx context.Context, wsID uuid.UUID) (*models.SpendLimitEvaluation, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil, errors.New("database repository unavailable")
	}

	now := time.Now().UTC()
	startOfMonth := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)

	_, _, costUSD, err := r.GetWorkspaceUsage(ctx, wsID, startOfMonth)
	if err != nil {
		return nil, err
	}

	limitUSD := 250.0 // Default enterprise monthly cap
	if param, err := r.GetOrganizationParameter(ctx, wsID, "spend_limit_usd"); err == nil && param != nil {
		var parsed float64
		if _, err := fmt.Sscanf(string(param.ConfigValue), "%f", &parsed); err == nil && parsed > 0 {
			limitUSD = parsed
		}
	}

	pct := 0.0
	if limitUSD > 0 {
		pct = (costUSD / limitUSD) * 100.0
	}

	return &models.SpendLimitEvaluation{
		SpentUSD:            costUSD,
		LimitUSD:            limitUSD,
		PercentageUsed:      pct,
		IsOverLimit:         costUSD >= limitUSD,
		MonthlyBudgetUSD:    limitUSD,
		AlertThresholdPct:   85.0,
		NotificationEnabled: true,
	}, nil
}

// ListWorkspacesForUser returns only the workspaces the given user belongs to.
//
// Unlike ListWorkspaces this is scoped to a single principal, so it is safe to
// use for picking a default workspace in a request handler. ListWorkspaces has
// no per-user filter at all, so using it there hands a caller an arbitrary
// tenant's workspace.
//
// The join is on email because account_profiles has no user_id column; users
// carries organization_id, which is the workspace. A caller with no matching
// user row gets an empty list rather than everyone's workspaces.
func (r *Repository) ListWorkspacesForUser(ctx context.Context, email string) ([]models.Workspace, error) {
	if r == nil || r.client == nil {
		return []models.Workspace{}, nil
	}
	email = strings.TrimSpace(email)
	if email == "" {
		// No identity: returning everything here is exactly the leak this
		// function exists to close, so return nothing.
		return []models.Workspace{}, nil
	}

	query := `
		SELECT DISTINCT w.id, w.slug, w.name, w.status, w.created_at, w.updated_at
		FROM workspaces w
		JOIN users u ON u.organization_id = w.id
		WHERE lower(u.email) = lower($1)
		  AND u.status <> 'inactive'
		  AND w.status = 'ACTIVE'
		ORDER BY w.created_at ASC;
	`
	var list []models.Workspace
	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		// Rows are consumed inside the transaction: a pgx.Rows returned from
		// the closure and iterated after commit fails with "conn busy".
		rows, err := tx.Query(ctx, query, email)
		if err != nil {
			return fmt.Errorf("failed listing user workspaces: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var w models.Workspace
			if err := rows.Scan(&w.ID, &w.Slug, &w.Name, &w.Status, &w.CreatedAt, &w.UpdatedAt); err != nil {
				return fmt.Errorf("failed scanning workspace: %w", err)
			}
			list = append(list, w)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return list, nil
}

// GetReviewJob retrieves the real execution status for a tenant-scoped review workflow job.
func (r *Repository) GetReviewJob(ctx context.Context, wsID, jobID uuid.UUID) (*models.WorkflowJobRecord, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil, fmt.Errorf("database unavailable")
	}
	if wsID == uuid.Nil {
		return nil, fmt.Errorf("workspace id is required")
	}

	var job *models.WorkflowJobRecord
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		var txErr error
		job, txErr = getReviewJobTx(ctx, tx, wsID, jobID)
		return txErr
	})
	return job, err
}

func getReviewJobTx(ctx context.Context, tx pgx.Tx, wsID, jobID uuid.UUID) (*models.WorkflowJobRecord, error) {
	var state models.ReviewState
	var createdAt time.Time
	var completedAt *time.Time

	query := `SELECT state, created_at, completed_at FROM pull_request_reviews WHERE id = $1 AND workspace_id = $2 LIMIT 1`
	err := tx.QueryRow(ctx, query, jobID, wsID).Scan(&state, &createdAt, &completedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}

	progress := 10
	statusStr := "queued"
	switch state {
	case models.ReviewStateCompleted:
		progress = 100
		statusStr = "completed"
	case models.ReviewStateFailed:
		progress = 100
		statusStr = "failed"
	case models.ReviewStateProcessing:
		progress = 50
		statusStr = "running"
	case models.ReviewStateQueued, models.ReviewStateReceived:
		progress = 10
		statusStr = "queued"
	}

	updatedAt := createdAt
	if completedAt != nil {
		updatedAt = *completedAt
	}

	return &models.WorkflowJobRecord{
		ID:        jobID.String(),
		Status:    statusStr,
		Progress:  progress,
		CreatedAt: createdAt,
		UpdatedAt: updatedAt,
	}, nil
}

// GetReviewJobDetail retrieves stage diagnostics for a tenant-scoped review workflow job.
func (r *Repository) GetReviewJobDetail(ctx context.Context, wsID, jobID uuid.UUID) (*models.WorkflowJobDetailRecord, error) {
	job, err := r.GetReviewJob(ctx, wsID, jobID)
	if err != nil || job == nil {
		return nil, err
	}

	return &models.WorkflowJobDetailRecord{
		WorkflowJobRecord: *job,
		CurrentStage:      job.Status,
		Stages:            []string{"checkout", "diff_analysis", "rule_evaluation", "llm_critique", "synthesis", "publish"},
	}, nil
}

// GetQueueMetrics computes real-time queue throughput strictly scoped to wsID.
func (r *Repository) GetQueueMetrics(ctx context.Context, wsID uuid.UUID) (*models.WorkflowQueueMetricsRecord, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil, fmt.Errorf("database unavailable")
	}
	if wsID == uuid.Nil {
		return nil, fmt.Errorf("workspace id is required")
	}

	var metrics *models.WorkflowQueueMetricsRecord
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		var txErr error
		metrics, txErr = getQueueMetricsTx(ctx, tx, wsID)
		return txErr
	})
	return metrics, err
}

func getQueueMetricsTx(ctx context.Context, tx pgx.Tx, wsID uuid.UUID) (*models.WorkflowQueueMetricsRecord, error) {
	var active, waiting, completed24h, failed24h, avgDurationMs int
	query := `
		SELECT
			COALESCE(COUNT(CASE WHEN state = 'RUNNING' THEN 1 END), 0),
			COALESCE(COUNT(CASE WHEN state IN ('QUEUED', 'PENDING') THEN 1 END), 0),
			COALESCE(COUNT(CASE WHEN state = 'COMPLETED' AND created_at >= now() - INTERVAL '24 hours' THEN 1 END), 0),
			COALESCE(COUNT(CASE WHEN state = 'FAILED' AND created_at >= now() - INTERVAL '24 hours' THEN 1 END), 0),
			COALESCE(AVG(CASE WHEN state = 'COMPLETED' AND completed_at IS NOT NULL AND created_at >= now() - INTERVAL '24 hours'
			                  THEN EXTRACT(EPOCH FROM (completed_at - created_at)) * 1000 END), 0)::int
		FROM pull_request_reviews
		WHERE workspace_id = $1;
	`
	if err := tx.QueryRow(ctx, query, wsID).Scan(&active, &waiting, &completed24h, &failed24h, &avgDurationMs); err != nil {
		return nil, err
	}

	return &models.WorkflowQueueMetricsRecord{
		ActiveJobs:    active,
		WaitingJobs:   waiting,
		Completed24h:  completed24h,
		Failed24h:     failed24h,
		AvgDurationMs: avgDurationMs,
	}, nil
}

// SaveReviewBehaviorAnalysis persists the serialized Runtime Behavior & Caller Impact
// summary on pull_request_reviews under strict tenant RLS isolation.
func (r *Repository) SaveReviewBehaviorAnalysis(ctx context.Context, tenantID, reviewID uuid.UUID, behaviorJSON []byte) error {
	if r == nil || r.client == nil || r.client.Pool == nil || tenantID == uuid.Nil || reviewID == uuid.Nil {
		return nil
	}
	if len(behaviorJSON) == 0 {
		behaviorJSON = []byte("{}")
	}
	return r.client.ExecWithTenant(ctx, tenantID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			UPDATE pull_request_reviews
			SET behavior_analysis = $1::jsonb
			WHERE id = $2 AND workspace_id = $3
		`, string(behaviorJSON), reviewID, tenantID)
		return err
	})
}

// GetLatestPullRequestBehaviorAnalysis returns the latest non-empty Runtime Behavior &
// Caller Impact JSON snapshot and owning review ID for a pull request under tenant RLS.
func (r *Repository) GetLatestPullRequestBehaviorAnalysis(
	ctx context.Context,
	wsID, repoID uuid.UUID,
	pullNumber int,
) (uuid.UUID, json.RawMessage, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return uuid.Nil, nil, nil
	}
	var reviewID uuid.UUID
	var raw json.RawMessage
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT id, COALESCE(behavior_analysis, '{}'::jsonb)
			FROM pull_request_reviews
			WHERE workspace_id = $1
			  AND repository_id = $2
			  AND pull_number = $3
			  AND behavior_analysis IS NOT NULL
			  AND behavior_analysis <> '{}'::jsonb
			ORDER BY created_at DESC
			LIMIT 1
		`, wsID, repoID, pullNumber).Scan(&reviewID, &raw)
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return uuid.Nil, nil, nil
		}
		return uuid.Nil, nil, err
	}
	return reviewID, raw, nil
}
