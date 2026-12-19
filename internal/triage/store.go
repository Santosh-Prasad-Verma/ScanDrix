package triage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/scandrix/backend/internal/database"
)

var (
	// ErrSavedViewLimitExceeded is surfaced when the SQL trigger enforces the 50 saved-view cap per user.
	ErrSavedViewLimitExceeded = errors.New("saved view limit of 50 views per user exceeded")
	// ErrPRNotFound indicates the target triage_prs row does not exist in this workspace.
	ErrPRNotFound = errors.New("triage pull request not found")
	// ErrRuleNotFound indicates the requested automation rule does not exist in this workspace.
	ErrRuleNotFound = errors.New("triage automation rule not found")
)

// PostgresStore persists and queries all Wave 6.1 CodeRabbit Triage tables under strict tenant FORCE RLS.
type PostgresStore struct {
	db *database.Client
}

// NewPostgresStore creates a PostgresStore bound to the runtime database client.
func NewPostgresStore(db *database.Client) *PostgresStore {
	if db == nil || db.Pool == nil {
		return nil
	}
	return &PostgresStore{db: db}
}

const triagePRSelectCols = `
	p.id, p.workspace_id, p.repository_id, p.provider, p.external_pr_id, p.pr_number, p.pr_url,
	p.head_sha, p.base_branch, p.state, p.is_draft, p.is_tracked, p.author_git_id, p.title,
	p.additions, p.deletions, p.mergeable_state, p.commits_behind_base, p.provider_review_decision,
	p.check_rollup_state, p.reviewers_json, p.labels_json, p.modified_paths,
	p.signals_commit_sha, p.change_type, p.max_issue_severity, p.blast_radius, p.security_arch_risk, p.merge_risk,
	p.review_depth::float8, p.downstream_blocked_count, p.linked_issue_priority, p.workflow_bucket,
	p.computed_priority, p.manual_priority, p.manual_priority_reason, p.manual_priority_by,
	p.priority_reason, p.priority_reason_source, p.close_nomination_source, p.close_nomination_detail,
	p.close_comment_posted, p.close_comment_text, p.last_human_activity_at, p.created_at, p.updated_at`

func scanTriagePRWithExtra(row pgx.Row, extra ...any) (TriagePR, error) {
	return scanTriagePRDest(row, nil, extra...)
}

func scanTriagePR(row pgx.Row, ignoredOut *bool) (TriagePR, error) {
	return scanTriagePRDest(row, ignoredOut)
}

func scanTriagePRDest(row pgx.Row, ignoredOut *bool, extra ...any) (TriagePR, error) {
	var pr TriagePR
	var revJSON, lblJSON []byte
	var wf string
	var ignored bool
	dest := []any{
		&pr.ID, &pr.WorkspaceID, &pr.RepositoryID, &pr.Provider, &pr.ExternalPRID, &pr.PRNumber, &pr.PRURL,
		&pr.HeadSHA, &pr.BaseBranch, &pr.State, &pr.IsDraft, &pr.IsTracked, &pr.AuthorGitID, &pr.Title,
		&pr.Additions, &pr.Deletions, &pr.MergeableState, &pr.CommitsBehindBase, &pr.ProviderReviewDecision,
		&pr.CheckRollupState, &revJSON, &lblJSON, &pr.ModifiedPaths,
		&pr.SignalsCommitSHA, &pr.ChangeType, &pr.MaxIssueSeverity, &pr.BlastRadius, &pr.SecurityArchRisk, &pr.MergeRisk,
		&pr.ReviewDepth, &pr.DownstreamBlockedCount, &pr.LinkedIssuePriority, &wf,
		&pr.ComputedPriority, &pr.ManualPriority, &pr.ManualPriorityReason, &pr.ManualPriorityBy,
		&pr.PriorityReason, &pr.PriorityReasonSource, &pr.CloseNominationSource, &pr.CloseNominationDetail,
		&pr.CloseCommentPosted, &pr.CloseCommentText, &pr.LastHumanActivityAt, &pr.CreatedAt, &pr.UpdatedAt,
	}
	if ignoredOut != nil {
		dest = append(dest, &ignored)
	}
	if len(extra) > 0 {
		dest = append(dest, extra...)
	}
	if err := row.Scan(dest...); err != nil {
		return TriagePR{}, err
	}
	pr.WorkflowBucket = WorkflowBucket(wf)
	_ = json.Unmarshal(revJSON, &pr.Reviewers)
	_ = json.Unmarshal(lblJSON, &pr.Labels)
	if pr.Reviewers == nil {
		pr.Reviewers = []string{}
	}
	if pr.Labels == nil {
		pr.Labels = []string{}
	}
	if pr.ModifiedPaths == nil {
		pr.ModifiedPaths = []string{}
	}
	if ignoredOut != nil {
		*ignoredOut = ignored
		pr.UserIgnoredClose = ignored
	}
	WithdrawSignalsIfStale(&pr)
	pr.ComplexityUnits = ComputeComplexityUnits(pr)
	if pr.ManualPriority != nil && *pr.ManualPriority != "" {
		pr.EffectivePriority = *pr.ManualPriority
	} else if pr.ComputedPriority != nil && *pr.ComputedPriority != "" {
		pr.EffectivePriority = *pr.ComputedPriority
	} else {
		pr.EffectivePriority = string(PriorityP3)
	}
	return pr, nil
}

// ProjectPullRequestEvent upserts PR metadata from SCM webhooks/sync, withdraws stale signals
// synchronously whenever head_sha advances, and persists fresh workflow + priority state.
func (s *PostgresStore) ProjectPullRequestEvent(ctx context.Context, input TriagePR) (*TriagePR, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("triage store not initialized")
	}
	if input.WorkspaceID == uuid.Nil || input.RepositoryID == uuid.Nil {
		return nil, errors.New("workspace_id and repository_id required")
	}
	if strings.TrimSpace(input.ExternalPRID) == "" {
		input.ExternalPRID = fmt.Sprintf("%d", input.PRNumber)
	}
	if strings.TrimSpace(input.BaseBranch) == "" {
		input.BaseBranch = "main"
	}
	if strings.TrimSpace(input.State) == "" {
		input.State = "open"
	}
	now := time.Now().UTC()
	if input.LastHumanActivityAt.IsZero() {
		input.LastHumanActivityAt = now
	}
	revJSON, _ := json.Marshal(nonNilStrings(input.Reviewers))
	lblJSON, _ := json.Marshal(nonNilStrings(input.Labels))

	var result *TriagePR
	err := s.db.ExecWithTenant(ctx, input.WorkspaceID, func(tx pgx.Tx) error {
		// Inspect existing signals_commit_sha so a synchronize head advance clears stale signals synchronously.
		var existingID uuid.UUID
		var existingSignalsSHA *string
		var existingManual, existingManualReason, existingCloseSrc *string
		var existingManualBy *uuid.UUID
		var existingCloseDetail []byte
		var existingClosePosted bool
		var existingCloseText *string
		err := tx.QueryRow(ctx, `
			SELECT id, signals_commit_sha, manual_priority, manual_priority_reason, manual_priority_by,
			       close_nomination_source, close_nomination_detail, close_comment_posted, close_comment_text
			FROM public.triage_prs
			WHERE workspace_id = $1 AND repository_id = $2 AND external_pr_id = $3
		`, input.WorkspaceID, input.RepositoryID, input.ExternalPRID).Scan(
			&existingID, &existingSignalsSHA, &existingManual, &existingManualReason, &existingManualBy,
			&existingCloseSrc, &existingCloseDetail, &existingClosePosted, &existingCloseText,
		)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}

		// Preserve existing manual/close metadata unless overwritten by caller.
		if existingID != uuid.Nil {
			input.ID = existingID
			if input.ManualPriority == nil {
				input.ManualPriority = existingManual
				input.ManualPriorityReason = existingManualReason
				input.ManualPriorityBy = existingManualBy
			}
			if input.CloseNominationSource == nil {
				input.CloseNominationSource = existingCloseSrc
				input.CloseNominationDetail = existingCloseDetail
			}
			input.CloseCommentPosted = existingClosePosted || input.CloseCommentPosted
			if input.CloseCommentText == nil {
				input.CloseCommentText = existingCloseText
			}
			// Preserve signals only when signals_commit_sha matches new head_sha.
			if existingSignalsSHA != nil && strings.TrimSpace(*existingSignalsSHA) == strings.TrimSpace(input.HeadSHA) {
				if input.SignalsCommitSHA == nil {
					input.SignalsCommitSHA = existingSignalsSHA
				}
			} else if input.SignalsCommitSHA == nil || strings.TrimSpace(*input.SignalsCommitSHA) != strings.TrimSpace(input.HeadSHA) {
				// Cancel any active notice_waiting rule executions when head moves on synchronize.
				_, _ = tx.Exec(ctx, `
					UPDATE public.triage_rule_executions
					SET state = 'cancelled', error_message = 'superseded by new head commit', updated_at = now()
					WHERE workspace_id = $1 AND triage_pr_id = $2 AND state = 'notice_waiting'
				`, input.WorkspaceID, existingID)
			}
		} else if input.ID == uuid.Nil {
			input.ID = uuid.New()
		}

		var guidance *PriorityGuidance
		if g, gErr := loadLatestPriorityGuidanceTx(ctx, tx, input.WorkspaceID); gErr == nil {
			guidance = g
		}
		ScoreSinglePR(&input, guidance, false)

		wfStr := string(input.WorkflowBucket)
		row := tx.QueryRow(ctx, `
			INSERT INTO public.triage_prs (
				id, workspace_id, repository_id, provider, external_pr_id, pr_number, pr_url,
				head_sha, base_branch, state, is_draft, is_tracked, author_git_id, title,
				additions, deletions, mergeable_state, commits_behind_base, provider_review_decision,
				check_rollup_state, reviewers_json, labels_json, modified_paths,
				signals_commit_sha, change_type, max_issue_severity, blast_radius, security_arch_risk, merge_risk,
				review_depth, downstream_blocked_count, linked_issue_priority, workflow_bucket,
				computed_priority, priority_reason, priority_reason_source,
				last_human_activity_at, created_at, updated_at
			) VALUES (
				$1, $2, $3, $4, $5, $6, $7,
				$8, $9, $10, $11, $12, $13, $14,
				$15, $16, $17, $18, $19,
				$20, $21, $22, $23,
				$24, $25, $26, $27, $28, $29,
				$30, $31, $32, $33,
				$34, $35, $36,
				$37, now(), now()
			)
			ON CONFLICT (workspace_id, repository_id, external_pr_id) DO UPDATE SET
				pr_number = EXCLUDED.pr_number,
				pr_url = COALESCE(NULLIF(EXCLUDED.pr_url, ''), triage_prs.pr_url),
				head_sha = EXCLUDED.head_sha,
				base_branch = EXCLUDED.base_branch,
				state = EXCLUDED.state,
				is_draft = EXCLUDED.is_draft,
				is_tracked = EXCLUDED.is_tracked,
				author_git_id = EXCLUDED.author_git_id,
				title = EXCLUDED.title,
				additions = EXCLUDED.additions,
				deletions = EXCLUDED.deletions,
				mergeable_state = COALESCE(EXCLUDED.mergeable_state, triage_prs.mergeable_state),
				commits_behind_base = EXCLUDED.commits_behind_base,
				provider_review_decision = COALESCE(EXCLUDED.provider_review_decision, triage_prs.provider_review_decision),
				check_rollup_state = COALESCE(EXCLUDED.check_rollup_state, triage_prs.check_rollup_state),
				reviewers_json = EXCLUDED.reviewers_json,
				labels_json = EXCLUDED.labels_json,
				modified_paths = EXCLUDED.modified_paths,
				signals_commit_sha = CASE
					WHEN triage_prs.head_sha <> EXCLUDED.head_sha AND EXCLUDED.signals_commit_sha IS DISTINCT FROM EXCLUDED.head_sha THEN NULL
					ELSE COALESCE(EXCLUDED.signals_commit_sha, triage_prs.signals_commit_sha)
				END,
				change_type = CASE
					WHEN triage_prs.head_sha <> EXCLUDED.head_sha AND EXCLUDED.signals_commit_sha IS DISTINCT FROM EXCLUDED.head_sha THEN NULL
					ELSE COALESCE(EXCLUDED.change_type, triage_prs.change_type)
				END,
				max_issue_severity = CASE
					WHEN triage_prs.head_sha <> EXCLUDED.head_sha AND EXCLUDED.signals_commit_sha IS DISTINCT FROM EXCLUDED.head_sha THEN NULL
					ELSE COALESCE(EXCLUDED.max_issue_severity, triage_prs.max_issue_severity)
				END,
				blast_radius = CASE
					WHEN triage_prs.head_sha <> EXCLUDED.head_sha AND EXCLUDED.signals_commit_sha IS DISTINCT FROM EXCLUDED.head_sha THEN NULL
					ELSE COALESCE(EXCLUDED.blast_radius, triage_prs.blast_radius)
				END,
				security_arch_risk = CASE
					WHEN triage_prs.head_sha <> EXCLUDED.head_sha AND EXCLUDED.signals_commit_sha IS DISTINCT FROM EXCLUDED.head_sha THEN NULL
					ELSE COALESCE(EXCLUDED.security_arch_risk, triage_prs.security_arch_risk)
				END,
				merge_risk = CASE
					WHEN triage_prs.head_sha <> EXCLUDED.head_sha AND EXCLUDED.signals_commit_sha IS DISTINCT FROM EXCLUDED.head_sha THEN NULL
					ELSE COALESCE(EXCLUDED.merge_risk, triage_prs.merge_risk)
				END,
				workflow_bucket = EXCLUDED.workflow_bucket,
				computed_priority = EXCLUDED.computed_priority,
				priority_reason = EXCLUDED.priority_reason,
				priority_reason_source = EXCLUDED.priority_reason_source,
				last_human_activity_at = GREATEST(triage_prs.last_human_activity_at, EXCLUDED.last_human_activity_at),
				updated_at = now()
			RETURNING ` + strings.ReplaceAll(triagePRSelectCols, "p.", ""),
			input.ID, input.WorkspaceID, input.RepositoryID, input.Provider, input.ExternalPRID, input.PRNumber, input.PRURL,
			input.HeadSHA, input.BaseBranch, input.State, input.IsDraft, input.IsTracked, input.AuthorGitID, input.Title,
			input.Additions, input.Deletions, input.MergeableState, input.CommitsBehindBase, input.ProviderReviewDecision,
			input.CheckRollupState, string(revJSON), string(lblJSON), nonNilStrings(input.ModifiedPaths),
			input.SignalsCommitSHA, input.ChangeType, input.MaxIssueSeverity, input.BlastRadius, input.SecurityArchRisk, input.MergeRisk,
			input.ReviewDepth, input.DownstreamBlockedCount, input.LinkedIssuePriority, wfStr,
			input.ComputedPriority, input.PriorityReason, input.PriorityReasonSource,
			input.LastHumanActivityAt,
		)
		pr, scanErr := scanTriagePR(row, nil)
		if scanErr != nil {
			return scanErr
		}
		result = &pr
		return nil
	})
	return result, err
}

// WithdrawSignalsOnPush synchronously invalidates stale commit-bound signals when an SCM push
// arrives on an open PR head or base branch before asynchronous workers finish processing.
func (s *PostgresStore) WithdrawSignalsOnPush(ctx context.Context, workspaceID, repositoryID uuid.UUID, branch, newHeadSHA string) (int64, error) {
	if s == nil || s.db == nil || workspaceID == uuid.Nil || repositoryID == uuid.Nil {
		return 0, nil
	}
	var affected int64
	err := s.db.ExecWithTenant(ctx, workspaceID, func(tx pgx.Tx) error {
		// 1. If a push advanced the base branch, increment commits_behind_base on open PRs targeting it.
		if branch != "" {
			cleanBranch := strings.TrimPrefix(branch, "refs/heads/")
			_, _ = tx.Exec(ctx, `
				UPDATE public.triage_prs
				SET commits_behind_base = commits_behind_base + 1,
				    updated_at = now()
				WHERE workspace_id = $1 AND repository_id = $2 AND state = 'open' AND base_branch = $3
			`, workspaceID, repositoryID, cleanBranch)
		}
		// 2. Withdraw signals wherever head_sha changed away from signals_commit_sha or matches stale push.
		if strings.TrimSpace(newHeadSHA) != "" {
			tag, err := tx.Exec(ctx, `
				UPDATE public.triage_prs
				SET head_sha = $4,
				    signals_commit_sha = NULL,
				    change_type = NULL,
				    max_issue_severity = NULL,
				    blast_radius = NULL,
				    security_arch_risk = NULL,
				    merge_risk = NULL,
				    workflow_bucket = CASE WHEN is_draft THEN 'draft' ELSE 'not_reviewed' END,
				    updated_at = now()
				WHERE workspace_id = $1 AND repository_id = $2 AND state = 'open'
				  AND ($3 <> '' AND base_branch <> $3)
				  AND head_sha <> $4
				  AND (signals_commit_sha IS NOT NULL OR workflow_bucket <> 'not_reviewed')
			`, workspaceID, repositoryID, strings.TrimPrefix(branch, "refs/heads/"), newHeadSHA)
			if err != nil {
				return err
			}
			affected = tag.RowsAffected()
		}
		return nil
	})
	return affected, err
}

// SyncReviewSignals attaches commit-bound review metrics to a PR row if its head_sha is still current.
func (s *PostgresStore) SyncReviewSignals(
	ctx context.Context,
	workspaceID, repositoryID uuid.UUID,
	prNumber int,
	commitSHA string,
	changeType, maxSeverity, blastRadius, secArchRisk, mergeRisk string,
	reviewDepth *float64,
	modifiedPaths []string,
) error {
	if s == nil || s.db == nil || workspaceID == uuid.Nil {
		return nil
	}
	return s.db.ExecWithTenant(ctx, workspaceID, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `
			SELECT `+triagePRSelectCols+`
			FROM public.triage_prs p
			WHERE p.workspace_id = $1 AND p.repository_id = $2 AND p.pr_number = $3
		`, workspaceID, repositoryID, prNumber)
		pr, err := scanTriagePR(row, nil)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			return err
		}
		if strings.TrimSpace(pr.HeadSHA) != strings.TrimSpace(commitSHA) {
			return nil // Never attach stale review signals to a newer head commit.
		}
		pr.SignalsCommitSHA = strPtr(commitSHA)
		if changeType != "" {
			pr.ChangeType = strPtr(changeType)
		}
		if maxSeverity != "" {
			pr.MaxIssueSeverity = strPtr(maxSeverity)
		}
		if blastRadius != "" {
			pr.BlastRadius = strPtr(blastRadius)
		}
		if secArchRisk != "" {
			pr.SecurityArchRisk = strPtr(secArchRisk)
		}
		if mergeRisk != "" {
			pr.MergeRisk = strPtr(mergeRisk)
		}
		if reviewDepth != nil {
			pr.ReviewDepth = reviewDepth
		}
		if len(modifiedPaths) > 0 {
			pr.ModifiedPaths = modifiedPaths
		}
		guidance, _ := loadLatestPriorityGuidanceTx(ctx, tx, workspaceID)
		ScoreSinglePR(&pr, guidance, false)

		_, err = tx.Exec(ctx, `
			UPDATE public.triage_prs
			SET signals_commit_sha = $4,
			    change_type = $5,
			    max_issue_severity = $6,
			    blast_radius = $7,
			    security_arch_risk = $8,
			    merge_risk = $9,
			    review_depth = COALESCE($10, review_depth),
			    modified_paths = CASE WHEN cardinality($11::text[]) > 0 THEN $11 ELSE modified_paths END,
			    workflow_bucket = $12,
			    computed_priority = $13,
			    priority_reason = $14,
			    priority_reason_source = $15,
			    updated_at = now()
			WHERE workspace_id = $1 AND repository_id = $2 AND pr_number = $3 AND head_sha = $4
		`, workspaceID, repositoryID, prNumber, commitSHA,
			pr.ChangeType, pr.MaxIssueSeverity, pr.BlastRadius, pr.SecurityArchRisk, pr.MergeRisk,
			pr.ReviewDepth, nonNilStrings(modifiedPaths), string(pr.WorkflowBucket),
			pr.ComputedPriority, pr.PriorityReason, pr.PriorityReasonSource)
		return err
	})
}

// ListPRs queries PRs under strict tenant isolation with per-user close-ignore join and recomputes scoring/focus cleanly.
func (s *PostgresStore) ListPRs(ctx context.Context, workspaceID, userID uuid.UUID, filter ListPRFilter) ([]TriagePR, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("triage store not initialized")
	}
	limit := filter.Limit
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	offset := filter.Offset
	if offset < 0 {
		offset = 0
	}

	var out []TriagePR
	err := s.db.ExecWithTenant(ctx, workspaceID, func(tx pgx.Tx) error {
		clauses := []string{"p.workspace_id = $1"}
		args := []any{workspaceID, userID}
		argIdx := 3

		if filter.RepositoryID != nil && *filter.RepositoryID != uuid.Nil {
			clauses = append(clauses, fmt.Sprintf("p.repository_id = $%d", argIdx))
			args = append(args, *filter.RepositoryID)
			argIdx++
		}
		if filter.State != "" && filter.State != "all" {
			clauses = append(clauses, fmt.Sprintf("p.state = $%d", argIdx))
			args = append(args, filter.State)
			argIdx++
		}
		if filter.Workflow != "" {
			clauses = append(clauses, fmt.Sprintf("p.workflow_bucket = $%d", argIdx))
			args = append(args, filter.Workflow)
			argIdx++
		}
		if filter.Priority != "" {
			clauses = append(clauses, fmt.Sprintf("COALESCE(p.manual_priority, p.computed_priority) = $%d", argIdx))
			args = append(args, filter.Priority)
			argIdx++
		}
		if filter.Author != "" {
			clauses = append(clauses, fmt.Sprintf("LOWER(p.author_git_id) = LOWER($%d)", argIdx))
			args = append(args, filter.Author)
			argIdx++
		}
		if filter.CloseOnly {
			clauses = append(clauses, "p.close_nomination_source IS NOT NULL AND i.triage_pr_id IS NULL")
		}
		if strings.TrimSpace(filter.Search) != "" {
			clauses = append(clauses, fmt.Sprintf("(p.title ILIKE $%d OR p.author_git_id ILIKE $%d OR CAST(p.pr_number AS TEXT) = $%d)", argIdx, argIdx, argIdx+1))
			args = append(args, "%"+strings.TrimSpace(filter.Search)+"%", strings.TrimSpace(filter.Search))
			argIdx += 2
		}

		args = append(args, limit, offset)
		query := fmt.Sprintf(`
			SELECT %s, (i.triage_pr_id IS NOT NULL) AS user_ignored
			FROM public.triage_prs p
			LEFT JOIN public.triage_user_close_ignores i
			  ON i.workspace_id = p.workspace_id AND i.user_id = $2 AND i.triage_pr_id = p.id
			WHERE %s
			ORDER BY p.updated_at DESC
			LIMIT $%d OFFSET $%d
		`, triagePRSelectCols, strings.Join(clauses, " AND "), argIdx, argIdx+1)

		rows, err := tx.Query(ctx, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()

		for rows.Next() {
			var ignored bool
			pr, err := scanTriagePR(rows, &ignored)
			if err != nil {
				return err
			}
			out = append(out, pr)
		}
		return rows.Err()
	})
	return out, err
}

// GetFocusView evaluates Layer 1-4 priority calibration and partitions open PRs into Now/Next/Later lanes.
func (s *PostgresStore) GetFocusView(ctx context.Context, workspaceID, userID uuid.UUID, repoID *uuid.UUID) (FocusViewResponse, error) {
	prs, err := s.ListPRs(ctx, workspaceID, userID, ListPRFilter{
		RepositoryID: repoID,
		State:        "open",
		Limit:        200,
	})
	if err != nil {
		return FocusViewResponse{}, err
	}
	var guidance *PriorityGuidance
	var capacity *float64
	_ = s.db.ExecWithTenant(ctx, workspaceID, func(tx pgx.Tx) error {
		guidance, _ = loadLatestPriorityGuidanceTx(ctx, tx, workspaceID)
		var c float64
		if qErr := tx.QueryRow(ctx, `
			SELECT rolling_30d_complexity::float8
			FROM public.triage_user_capacity
			WHERE workspace_id = $1 AND user_id = $2
		`, workspaceID, userID).Scan(&c); qErr == nil && c > 0 {
			capacity = &c
		}
		return nil
	})
	for i := range prs {
		ScoreSinglePR(&prs[i], guidance, prs[i].UserIgnoredClose)
	}
	return ApplyComparativeLayer4(prs, capacity), nil
}

// RecomputeUserCapacity aggregates merged/closed human PR review effort over the trailing 30 days.
func (s *PostgresStore) RecomputeUserCapacity(ctx context.Context, workspaceID, userID uuid.UUID, actorGitID string) (float64, error) {
	if s == nil || s.db == nil {
		return 0, errors.New("triage store not initialized")
	}
	var total float64
	err := s.db.ExecWithTenant(ctx, workspaceID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT additions, deletions, modified_paths, review_depth::float8
			FROM public.triage_prs
			WHERE workspace_id = $1
			  AND updated_at >= now() - interval '30 days'
			  AND state = 'merged'
			  AND ($2 = '' OR author_git_id = $2 OR reviewers_json ? $2)
		`, workspaceID, actorGitID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var add, del int
			var paths []string
			var depth *float64
			if err := rows.Scan(&add, &del, &paths, &depth); err != nil {
				return err
			}
			total += ComputeComplexityUnits(TriagePR{Additions: add, Deletions: del, ModifiedPaths: paths, ReviewDepth: depth})
		}
		if err := rows.Err(); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO public.triage_user_capacity (workspace_id, user_id, rolling_30d_complexity, computed_at)
			VALUES ($1, $2, $3, now())
			ON CONFLICT (workspace_id, user_id) DO UPDATE SET
				rolling_30d_complexity = EXCLUDED.rolling_30d_complexity,
				computed_at = now()
		`, workspaceID, userID, total)
		return err
	})
	return total, err
}

// SetManualPriority applies or clears an explicit user priority override (Layer 1).
func (s *PostgresStore) SetManualPriority(ctx context.Context, workspaceID, prID, actorUserID uuid.UUID, priority *string, reason string) error {
	if s == nil || s.db == nil {
		return errors.New("triage store not initialized")
	}
	if len(reason) > 200 {
		reason = reason[:200]
	}
	var reasonPtr *string
	if strings.TrimSpace(reason) != "" {
		r := strings.TrimSpace(reason)
		reasonPtr = &r
	}
	return s.db.ExecWithTenant(ctx, workspaceID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE public.triage_prs
			SET manual_priority = $3,
			    manual_priority_reason = $4,
			    manual_priority_by = CASE WHEN $3 IS NULL THEN NULL ELSE $5 END,
			    updated_at = now()
			WHERE workspace_id = $1 AND id = $2
		`, workspaceID, prID, priority, reasonPtr, actorUserID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrPRNotFound
		}
		return nil
	})
}

// DetectCloseCandidates scans open workspace PRs for `auto_abandoned`, `auto_drifted`, and `auto_duplicate`.
func (s *PostgresStore) DetectCloseCandidates(ctx context.Context, workspaceID uuid.UUID) (int, error) {
	if s == nil || s.db == nil {
		return 0, errors.New("triage store not initialized")
	}
	now := time.Now().UTC()
	marked := 0
	err := s.db.ExecWithTenant(ctx, workspaceID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT `+triagePRSelectCols+`, p.embedding::text
			FROM public.triage_prs p
			WHERE p.workspace_id = $1 AND p.state = 'open'
			ORDER BY p.updated_at DESC
			LIMIT 200
		`, workspaceID)
		if err != nil {
			return err
		}
		type openPRWithEmbedding struct {
			pr           TriagePR
			embeddingTxt *string
		}
		var openPRs []openPRWithEmbedding
		openIDs := make([]uuid.UUID, 0)
		for rows.Next() {
			var embTxt *string
			pr, err := scanTriagePRWithExtra(rows, &embTxt)
			if err != nil {
				rows.Close()
				return err
			}
			openPRs = append(openPRs, openPRWithEmbedding{pr: pr, embeddingTxt: embTxt})
			openIDs = append(openIDs, pr.ID)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}

		// Set-based single GIN trigram lookup across all open PRs in this batch (eliminates N+1 trigram scans).
		type dupMatch struct {
			prNumber int
			title    string
			sim      float64
		}
		trgmMatches := make(map[uuid.UUID]dupMatch)
		if len(openIDs) > 0 {
			_, _ = tx.Exec(ctx, `SELECT set_config('pg_trgm.similarity_threshold', '0.80', true)`)
			tRows, tErr := tx.Query(ctx, `
				SELECT DISTINCT ON (p.id) p.id, b.pr_number, b.title, similarity(p.title, b.title) AS sim
				FROM public.triage_prs p
				JOIN public.triage_prs b
				  ON b.workspace_id = p.workspace_id
				 AND b.repository_id = p.repository_id
				 AND b.id <> p.id
				 AND b.pr_number > p.pr_number
				 AND b.state IN ('open','merged')
				 AND b.title % p.title
				WHERE p.workspace_id = $1
				  AND p.id = ANY($2)
				ORDER BY p.id, sim DESC, b.pr_number DESC
			`, workspaceID, openIDs)
			if tErr == nil {
				for tRows.Next() {
					var prID uuid.UUID
					var m dupMatch
					if scanErr := tRows.Scan(&prID, &m.prNumber, &m.title, &m.sim); scanErr == nil {
						trgmMatches[prID] = m
					}
				}
				tRows.Close()
			}
		}

		database.EnableHNSWIterativeScanTx(ctx, s.db.Pool, tx)

		for _, item := range openPRs {
			pr := item.pr
			src, detail, ok := EvaluateCloseCandidate(pr, now)
			if !ok {
				if m, matched := trgmMatches[pr.ID]; matched {
					src = "auto_duplicate"
					detail, _ = json.Marshal(map[string]any{
						"detector":            "auto_duplicate",
						"duplicate_pr_number": m.prNumber,
						"duplicate_title":     m.title,
						"similarity":          m.sim,
					})
					ok = true
				} else if item.embeddingTxt != nil && *item.embeddingTxt != "" {
					// Top-level ORDER BY embedding <=> $vec ASC LIMIT 5 allows idx_triage_prs_embedding_hnsw usage.
					var dupPRNumber int
					var dupTitle string
					var distance float64
					qErr := tx.QueryRow(ctx, `
						SELECT b.pr_number, b.title, (b.embedding <=> $5::halfvec(1536)) AS dist
						FROM public.triage_prs b
						WHERE b.workspace_id = $1
						  AND b.repository_id = $2
						  AND b.id <> $3
						  AND b.pr_number > $4
						  AND b.state IN ('open','merged')
						  AND b.embedding IS NOT NULL
						ORDER BY b.embedding <=> $5::halfvec(1536) ASC
						LIMIT 1
					`, workspaceID, pr.RepositoryID, pr.ID, pr.PRNumber, *item.embeddingTxt).Scan(&dupPRNumber, &dupTitle, &distance)
					if qErr == nil && dupPRNumber > 0 && distance <= 0.10 {
						src = "auto_duplicate"
						detail, _ = json.Marshal(map[string]any{
							"detector":            "auto_duplicate",
							"duplicate_pr_number": dupPRNumber,
							"duplicate_title":     dupTitle,
							"similarity":          1.0 - distance,
						})
						ok = true
					}
				}
			}
			if !ok {
				continue
			}
			if pr.CloseNominationSource == nil || *pr.CloseNominationSource != src {
				tag, err := tx.Exec(ctx, `
					UPDATE public.triage_prs
					SET close_nomination_source = $3,
					    close_nomination_detail = $4,
					    updated_at = now()
					WHERE workspace_id = $1 AND id = $2
				`, workspaceID, pr.ID, src, string(detail))
				if err != nil {
					return err
				}
				marked += int(tag.RowsAffected())
			}
		}
		return nil
	})
	return marked, err
}

// IgnoreCloseCandidate records a per-user suppression in triage_user_close_ignores.
func (s *PostgresStore) IgnoreCloseCandidate(ctx context.Context, workspaceID, userID, prID uuid.UUID) error {
	if s == nil || s.db == nil {
		return errors.New("triage store not initialized")
	}
	return s.db.ExecWithTenant(ctx, workspaceID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO public.triage_user_close_ignores (workspace_id, user_id, triage_pr_id, ignored_at)
			VALUES ($1, $2, $3, now())
			ON CONFLICT (workspace_id, user_id, triage_pr_id) DO UPDATE SET ignored_at = now()
		`, workspaceID, userID, prID)
		return err
	})
}

// ReportCloseFalsePositive logs false-positive telemetry on an automated close candidate.
func (s *PostgresStore) ReportCloseFalsePositive(ctx context.Context, workspaceID, prID, reporterID uuid.UUID, reason, notes string) error {
	if s == nil || s.db == nil {
		return errors.New("triage store not initialized")
	}
	return s.db.ExecWithTenant(ctx, workspaceID, func(tx pgx.Tx) error {
		var nomSrc string
		_ = tx.QueryRow(ctx, `
			SELECT COALESCE(close_nomination_source, '')
			FROM public.triage_prs WHERE workspace_id = $1 AND id = $2
		`, workspaceID, prID).Scan(&nomSrc)

		_, err := tx.Exec(ctx, `
			INSERT INTO public.triage_close_fp_reports (workspace_id, triage_pr_id, reporter_user_id, trigger_reason, nomination_source, notes)
			VALUES ($1, $2, $3, $4, $5, $6)
			ON CONFLICT (workspace_id, triage_pr_id, reporter_user_id, trigger_reason) DO UPDATE SET
				notes = EXCLUDED.notes
		`, workspaceID, prID, reporterID, reason, nomSrc, notes)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO public.triage_user_close_ignores (workspace_id, user_id, triage_pr_id, ignored_at)
			VALUES ($1, $2, $3, now())
			ON CONFLICT (workspace_id, user_id, triage_pr_id) DO NOTHING
		`, workspaceID, reporterID, prID)
		return err
	})
}

// RecordTwoStepCloseStep marks Step 1 (comment posted) and optionally Step 2 (state = closed).
func (s *PostgresStore) RecordTwoStepCloseStep(ctx context.Context, workspaceID, prID uuid.UUID, commentText string, markClosed bool) error {
	return s.db.ExecWithTenant(ctx, workspaceID, func(tx pgx.Tx) error {
		if markClosed {
			_, err := tx.Exec(ctx, `
				UPDATE public.triage_prs
				SET state = 'closed',
				    workflow_bucket = 'done',
				    close_comment_posted = true,
				    close_comment_text = COALESCE(NULLIF($3, ''), close_comment_text),
				    updated_at = now()
				WHERE workspace_id = $1 AND id = $2
			`, workspaceID, prID, commentText)
			return err
		}
		_, err := tx.Exec(ctx, `
			UPDATE public.triage_prs
			SET close_comment_posted = true,
			    close_comment_text = $3,
			    updated_at = now()
			WHERE workspace_id = $1 AND id = $2
		`, workspaceID, prID, commentText)
		return err
	})
}

// GetPR loads a single PR by ID inside workspace tenant scope.
func (s *PostgresStore) GetPR(ctx context.Context, workspaceID, userID, prID uuid.UUID) (*TriagePR, error) {
	var out *TriagePR
	err := s.db.ExecWithTenant(ctx, workspaceID, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `
			SELECT `+triagePRSelectCols+`, (i.triage_pr_id IS NOT NULL) AS user_ignored
			FROM public.triage_prs p
			LEFT JOIN public.triage_user_close_ignores i
			  ON i.workspace_id = p.workspace_id AND i.user_id = $2 AND i.triage_pr_id = p.id
			WHERE p.workspace_id = $1 AND p.id = $3
		`, workspaceID, userID, prID)
		var ignored bool
		pr, err := scanTriagePR(row, &ignored)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrPRNotFound
			}
			return err
		}
		out = &pr
		return nil
	})
	return out, err
}

// ListSavedViews returns saved views for the authenticated user.
func (s *PostgresStore) ListSavedViews(ctx context.Context, workspaceID, userID uuid.UUID) ([]SavedView, error) {
	var out []SavedView
	err := s.db.ExecWithTenant(ctx, workspaceID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id, workspace_id, user_id, name, filter_query_json, group_by, sort_spec_json, layout, created_at, updated_at
			FROM public.triage_saved_views
			WHERE workspace_id = $1 AND user_id = $2
			ORDER BY created_at DESC
		`, workspaceID, userID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var v SavedView
			if err := rows.Scan(&v.ID, &v.WorkspaceID, &v.UserID, &v.Name, &v.FilterQuery, &v.GroupBy, &v.SortSpec, &v.Layout, &v.CreatedAt, &v.UpdatedAt); err != nil {
				return err
			}
			out = append(out, v)
		}
		return rows.Err()
	})
	return out, err
}

// CreateSavedView creates a saved List/Board view, mapping the SQL 50-view trigger to ErrSavedViewLimitExceeded.
func (s *PostgresStore) CreateSavedView(ctx context.Context, v SavedView) (*SavedView, error) {
	if len(v.FilterQuery) == 0 {
		v.FilterQuery = json.RawMessage(`{}`)
	}
	if len(v.SortSpec) == 0 {
		v.SortSpec = json.RawMessage(`{}`)
	}
	if v.GroupBy == "" {
		v.GroupBy = "priority"
	}
	if v.Layout == "" {
		v.Layout = "list"
	}
	if v.ID == uuid.Nil {
		v.ID = uuid.New()
	}
	var out SavedView
	err := s.db.ExecWithTenant(ctx, v.WorkspaceID, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `
			INSERT INTO public.triage_saved_views (id, workspace_id, user_id, name, filter_query_json, group_by, sort_spec_json, layout)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
			RETURNING id, workspace_id, user_id, name, filter_query_json, group_by, sort_spec_json, layout, created_at, updated_at
		`, v.ID, v.WorkspaceID, v.UserID, v.Name, string(v.FilterQuery), v.GroupBy, string(v.SortSpec), v.Layout).
			Scan(&out.ID, &out.WorkspaceID, &out.UserID, &out.Name, &out.FilterQuery, &out.GroupBy, &out.SortSpec, &out.Layout, &out.CreatedAt, &out.UpdatedAt)
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "P0001" {
			return ErrSavedViewLimitExceeded
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// DeleteSavedView deletes a user-owned saved view.
func (s *PostgresStore) DeleteSavedView(ctx context.Context, workspaceID, userID, viewID uuid.UUID) error {
	return s.db.ExecWithTenant(ctx, workspaceID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			DELETE FROM public.triage_saved_views
			WHERE workspace_id = $1 AND user_id = $2 AND id = $3
		`, workspaceID, userID, viewID)
		return err
	})
}

func loadLatestPriorityGuidanceTx(ctx context.Context, tx pgx.Tx, workspaceID uuid.UUID) (*PriorityGuidance, error) {
	var g PriorityGuidance
	var rulesRaw []byte
	err := tx.QueryRow(ctx, `
		SELECT id, workspace_id, raw_instructions, compiled_rules_json, version, updated_by, updated_at
		FROM public.triage_priority_guidance
		WHERE workspace_id = $1
		ORDER BY version DESC
		LIMIT 1
	`, workspaceID).Scan(&g.ID, &g.WorkspaceID, &g.RawInstructions, &rulesRaw, &g.Version, &g.UpdatedBy, &g.UpdatedAt)
	if err != nil {
		return nil, err
	}
	_ = json.Unmarshal(rulesRaw, &g.CompiledRules)
	return &g, nil
}

// GetPriorityGuidance returns the latest versioned workspace priority guidance.
func (s *PostgresStore) GetPriorityGuidance(ctx context.Context, workspaceID uuid.UUID) (*PriorityGuidance, error) {
	var g *PriorityGuidance
	err := s.db.ExecWithTenant(ctx, workspaceID, func(tx pgx.Tx) error {
		var qErr error
		g, qErr = loadLatestPriorityGuidanceTx(ctx, tx, workspaceID)
		if errors.Is(qErr, pgx.ErrNoRows) {
			return nil
		}
		return qErr
	})
	return g, err
}

// SavePriorityGuidance compiles natural-language guidance into deterministic clauses and persists a new version.
func (s *PostgresStore) SavePriorityGuidance(ctx context.Context, workspaceID, userID uuid.UUID, raw string) (*PriorityGuidance, error) {
	compiled := CompilePriorityGuidance(raw)
	compRaw, _ := json.Marshal(compiled)
	var out PriorityGuidance
	err := s.db.ExecWithTenant(ctx, workspaceID, func(tx pgx.Tx) error {
		var maxVer int
		_ = tx.QueryRow(ctx, `SELECT COALESCE(MAX(version), 0) FROM public.triage_priority_guidance WHERE workspace_id = $1`, workspaceID).Scan(&maxVer)
		var rulesBytes []byte
		err := tx.QueryRow(ctx, `
			INSERT INTO public.triage_priority_guidance (id, workspace_id, raw_instructions, compiled_rules_json, version, updated_by, updated_at)
			VALUES ($1, $2, $3, $4, $5, $6, now())
			RETURNING id, workspace_id, raw_instructions, compiled_rules_json, version, updated_by, updated_at
		`, uuid.New(), workspaceID, raw, string(compRaw), maxVer+1, userID).
			Scan(&out.ID, &out.WorkspaceID, &out.RawInstructions, &rulesBytes, &out.Version, &out.UpdatedBy, &out.UpdatedAt)
		if err != nil {
			return err
		}
		_ = json.Unmarshal(rulesBytes, &out.CompiledRules)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// ListRules lists workspace DNF automation rules.
func (s *PostgresStore) ListRules(ctx context.Context, workspaceID uuid.UUID) ([]TriageRule, error) {
	var out []TriageRule
	err := s.db.ExecWithTenant(ctx, workspaceID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id, workspace_id, title, status, repo_scope_mode, repo_filters_json,
			       trigger_groups_json, git_action_type, git_action_config_json, slack_action_config_json,
			       boundary_activated_at, created_by, approved_by_admin, created_at, updated_at
			FROM public.triage_automation_rules
			WHERE workspace_id = $1
			ORDER BY updated_at DESC
		`, workspaceID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			r, err := scanRuleRow(rows)
			if err != nil {
				return err
			}
			out = append(out, r)
		}
		return rows.Err()
	})
	return out, err
}

func scanRuleRow(row pgx.Row) (TriageRule, error) {
	var r TriageRule
	var repoFiltersB, triggersB, gitCfgB, slackCfgB []byte
	err := row.Scan(
		&r.ID, &r.WorkspaceID, &r.Title, &r.Status, &r.RepoScopeMode, &repoFiltersB,
		&triggersB, &r.GitActionType, &gitCfgB, &slackCfgB,
		&r.BoundaryActivatedAt, &r.CreatedBy, &r.ApprovedByAdmin, &r.CreatedAt, &r.UpdatedAt,
	)
	if err != nil {
		return TriageRule{}, err
	}
	_ = json.Unmarshal(repoFiltersB, &r.RepoFilters)
	_ = json.Unmarshal(triggersB, &r.TriggerGroups)
	_ = json.Unmarshal(gitCfgB, &r.GitActionConfig)
	if len(slackCfgB) > 0 && string(slackCfgB) != "null" {
		var sc SlackActionConfig
		if json.Unmarshal(slackCfgB, &sc) == nil {
			r.SlackActionConfig = &sc
		}
	}
	return r, nil
}

// UpsertRule creates or updates a DNF triage rule while enforcing dual-authority approval guards.
func (s *PostgresStore) UpsertRule(ctx context.Context, rule TriageRule) (*TriageRule, error) {
	if rule.ID == uuid.Nil {
		rule.ID = uuid.New()
	}
	if rule.RepoScopeMode == "" {
		rule.RepoScopeMode = "all"
	}
	if rule.Status == "" {
		rule.Status = "draft_paused"
	}
	if err := ValidateRuleDualAuthority(&rule); err != nil {
		return nil, err
	}
	if rule.Status == "active" && rule.BoundaryActivatedAt == nil {
		now := time.Now().UTC()
		rule.BoundaryActivatedAt = &now
	}
	repoFiltersB, _ := json.Marshal(nonNilUUIDs(rule.RepoFilters))
	triggersB, _ := json.Marshal(rule.TriggerGroups)
	gitCfgB, _ := json.Marshal(rule.GitActionConfig)
	var slackCfgB []byte
	if rule.SlackActionConfig != nil {
		slackCfgB, _ = json.Marshal(rule.SlackActionConfig)
	}

	var saved TriageRule
	err := s.db.ExecWithTenant(ctx, rule.WorkspaceID, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `
			INSERT INTO public.triage_automation_rules (
				id, workspace_id, title, status, repo_scope_mode, repo_filters_json,
				trigger_groups_json, git_action_type, git_action_config_json, slack_action_config_json,
				boundary_activated_at, created_by, approved_by_admin, created_at, updated_at
			) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,now(),now())
			ON CONFLICT (id) DO UPDATE SET
				title = EXCLUDED.title,
				status = EXCLUDED.status,
				repo_scope_mode = EXCLUDED.repo_scope_mode,
				repo_filters_json = EXCLUDED.repo_filters_json,
				trigger_groups_json = EXCLUDED.trigger_groups_json,
				git_action_type = EXCLUDED.git_action_type,
				git_action_config_json = EXCLUDED.git_action_config_json,
				slack_action_config_json = EXCLUDED.slack_action_config_json,
				boundary_activated_at = COALESCE(triage_automation_rules.boundary_activated_at, EXCLUDED.boundary_activated_at),
				approved_by_admin = COALESCE(EXCLUDED.approved_by_admin, triage_automation_rules.approved_by_admin),
				updated_at = now()
			RETURNING id, workspace_id, title, status, repo_scope_mode, repo_filters_json,
			          trigger_groups_json, git_action_type, git_action_config_json, slack_action_config_json,
			          boundary_activated_at, created_by, approved_by_admin, created_at, updated_at
		`, rule.ID, rule.WorkspaceID, rule.Title, rule.Status, rule.RepoScopeMode, string(repoFiltersB),
			string(triggersB), rule.GitActionType, string(gitCfgB), nullableJSONStr(slackCfgB),
			rule.BoundaryActivatedAt, rule.CreatedBy, rule.ApprovedByAdmin)
		var err error
		saved, err = scanRuleRow(row)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &saved, nil
}

// ApproveRule records distinct dual-authority admin approval and optionally activates the rule.
func (s *PostgresStore) ApproveRule(ctx context.Context, workspaceID, ruleID, adminUserID uuid.UUID, activate bool) (*TriageRule, error) {
	var updated TriageRule
	err := s.db.ExecWithTenant(ctx, workspaceID, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `
			SELECT id, workspace_id, title, status, repo_scope_mode, repo_filters_json,
			       trigger_groups_json, git_action_type, git_action_config_json, slack_action_config_json,
			       boundary_activated_at, created_by, approved_by_admin, created_at, updated_at
			FROM public.triage_automation_rules
			WHERE workspace_id = $1 AND id = $2
		`, workspaceID, ruleID)
		rule, err := scanRuleRow(row)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrRuleNotFound
			}
			return err
		}
		rule.ApprovedByAdmin = &adminUserID
		if activate {
			rule.Status = "active"
		}
		if err := ValidateRuleDualAuthority(&rule); err != nil {
			return err
		}
		if rule.Status == "active" && rule.BoundaryActivatedAt == nil {
			now := time.Now().UTC()
			rule.BoundaryActivatedAt = &now
		}
		row = tx.QueryRow(ctx, `
			UPDATE public.triage_automation_rules
			SET approved_by_admin = $3,
			    status = $4,
			    boundary_activated_at = COALESCE(boundary_activated_at, $5),
			    updated_at = now()
			WHERE workspace_id = $1 AND id = $2
			RETURNING id, workspace_id, title, status, repo_scope_mode, repo_filters_json,
			          trigger_groups_json, git_action_type, git_action_config_json, slack_action_config_json,
			          boundary_activated_at, created_by, approved_by_admin, created_at, updated_at
		`, workspaceID, ruleID, adminUserID, rule.Status, rule.BoundaryActivatedAt)
		updated, err = scanRuleRow(row)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &updated, nil
}

// PreviewRule evaluates an unsaved or saved DNF rule against up to 50 recent workspace PRs without side effects.
func (s *PostgresStore) PreviewRule(ctx context.Context, workspaceID, userID uuid.UUID, rule TriageRule) ([]RulePreviewMatch, error) {
	prs, err := s.ListPRs(ctx, workspaceID, userID, ListPRFilter{State: "open", Limit: 50})
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	matches := make([]RulePreviewMatch, 0)
	// Ignore boundary timestamp during dry-run preview so authors see matching PRs immediately.
	rule.BoundaryActivatedAt = nil
	for _, pr := range prs {
		if EvaluateRuleDNF(rule, pr, now) {
			actionDesc := "slack_notification"
			if rule.GitActionType != nil && *rule.GitActionType != "" {
				actionDesc = *rule.GitActionType
				if rule.GitActionConfig.NoticePeriodHours > 0 {
					actionDesc += fmt.Sprintf(" (after %dh notice)", rule.GitActionConfig.NoticePeriodHours)
				}
			}
			matches = append(matches, RulePreviewMatch{
				PRID:       pr.ID,
				PRNumber:   pr.PRNumber,
				Title:      pr.Title,
				Author:     pr.AuthorGitID,
				Workflow:   string(pr.WorkflowBucket),
				WouldRun:   actionDesc,
				ShadowOnly: rule.GitActionConfig.ShadowMode || rule.Status != "active",
			})
		}
	}
	return matches, nil
}

// ListRuleExecutions lists recent rule executions (including notice_waiting countdowns).
func (s *PostgresStore) ListRuleExecutions(ctx context.Context, workspaceID uuid.UUID, limit int) ([]RuleExecution, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var out []RuleExecution
	err := s.db.ExecWithTenant(ctx, workspaceID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id, workspace_id, rule_id, triage_pr_id, state, notice_comment_id,
			       scheduled_execute_at, rule_version_hash, recipient_key, error_message, created_at, updated_at
			FROM public.triage_rule_executions
			WHERE workspace_id = $1
			ORDER BY created_at DESC
			LIMIT $2
		`, workspaceID, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var e RuleExecution
			if err := rows.Scan(&e.ID, &e.WorkspaceID, &e.RuleID, &e.TriagePRID, &e.State, &e.NoticeCommentID,
				&e.ScheduledExecuteAt, &e.RuleVersionHash, &e.RecipientKey, &e.ErrorMessage, &e.CreatedAt, &e.UpdatedAt); err != nil {
				return err
			}
			out = append(out, e)
		}
		return rows.Err()
	})
	return out, err
}

// QueueRuleExecution inserts a notice_waiting or queued rule execution with rule-version fingerprint.
func (s *PostgresStore) QueueRuleExecution(ctx context.Context, exec RuleExecution) (*RuleExecution, error) {
	if exec.ID == uuid.Nil {
		exec.ID = uuid.New()
	}
	var saved RuleExecution
	err := s.db.ExecWithTenant(ctx, exec.WorkspaceID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			INSERT INTO public.triage_rule_executions (
				id, workspace_id, rule_id, triage_pr_id, state, notice_comment_id,
				scheduled_execute_at, rule_version_hash, recipient_key, error_message
			) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
			RETURNING id, workspace_id, rule_id, triage_pr_id, state, notice_comment_id,
			          scheduled_execute_at, rule_version_hash, recipient_key, error_message, created_at, updated_at
		`, exec.ID, exec.WorkspaceID, exec.RuleID, exec.TriagePRID, exec.State, exec.NoticeCommentID,
			exec.ScheduledExecuteAt, exec.RuleVersionHash, exec.RecipientKey, exec.ErrorMessage).
			Scan(&saved.ID, &saved.WorkspaceID, &saved.RuleID, &saved.TriagePRID, &saved.State, &saved.NoticeCommentID,
				&saved.ScheduledExecuteAt, &saved.RuleVersionHash, &saved.RecipientKey, &saved.ErrorMessage, &saved.CreatedAt, &saved.UpdatedAt)
	})
	if err != nil {
		return nil, err
	}
	return &saved, nil
}

// ClaimDueNoticeExecutions fetches notice_waiting rows ready for execution under worker system RLS bypass.
func (s *PostgresStore) ClaimDueNoticeExecutions(ctx context.Context, limit int) ([]RuleExecution, error) {
	if s == nil || s.db == nil {
		return nil, nil
	}
	if limit <= 0 {
		limit = 25
	}
	var out []RuleExecution
	err := s.db.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			UPDATE public.triage_rule_executions
			SET state = 'queued', updated_at = now()
			WHERE id IN (
				SELECT id FROM public.triage_rule_executions
				WHERE state = 'notice_waiting' AND scheduled_execute_at <= now()
				ORDER BY scheduled_execute_at ASC
				LIMIT $1
				FOR UPDATE SKIP LOCKED
			)
			RETURNING id, workspace_id, rule_id, triage_pr_id, state, notice_comment_id,
			          scheduled_execute_at, rule_version_hash, recipient_key, error_message, created_at, updated_at
		`, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var e RuleExecution
			if err := rows.Scan(&e.ID, &e.WorkspaceID, &e.RuleID, &e.TriagePRID, &e.State, &e.NoticeCommentID,
				&e.ScheduledExecuteAt, &e.RuleVersionHash, &e.RecipientKey, &e.ErrorMessage, &e.CreatedAt, &e.UpdatedAt); err != nil {
				return err
			}
			out = append(out, e)
		}
		return rows.Err()
	})
	return out, err
}

// MarkRuleExecutionOutcome updates execution state after SCM/Slack dispatch.
func (s *PostgresStore) MarkRuleExecutionOutcome(ctx context.Context, workspaceID, execID uuid.UUID, state, errMsg string) error {
	return s.db.ExecWithTenant(ctx, workspaceID, func(tx pgx.Tx) error {
		var errPtr *string
		if strings.TrimSpace(errMsg) != "" {
			errPtr = &errMsg
		}
		_, err := tx.Exec(ctx, `
			UPDATE public.triage_rule_executions
			SET state = $3, error_message = $4, updated_at = now()
			WHERE workspace_id = $1 AND id = $2
		`, workspaceID, execID, state, errPtr)
		return err
	})
}

// UpsertSlackSubscription creates or updates a daily digest or PR follow subscription.
func (s *PostgresStore) UpsertSlackSubscription(ctx context.Context, sub SlackSubscription) (*SlackSubscription, error) {
	if sub.ID == uuid.Nil {
		sub.ID = uuid.New()
	}
	var out SlackSubscription
	err := s.db.ExecWithTenant(ctx, sub.WorkspaceID, func(tx pgx.Tx) error {
		if sub.Kind == "daily_digest" {
			return tx.QueryRow(ctx, `
				INSERT INTO public.triage_slack_subscriptions (
					id, workspace_id, user_id, kind, frequency, timezone, repo_ids, role_filter, enabled_events
				) VALUES ($1,$2,$3,'daily_digest',$4,$5,$6::uuid[],$7,$8)
				ON CONFLICT (workspace_id, user_id) WHERE kind = 'daily_digest' DO UPDATE SET
					frequency = EXCLUDED.frequency,
					timezone = EXCLUDED.timezone,
					repo_ids = EXCLUDED.repo_ids,
					role_filter = EXCLUDED.role_filter,
					enabled_events = EXCLUDED.enabled_events,
					updated_at = now()
				RETURNING id, workspace_id, user_id, kind, triage_pr_id, frequency, timezone, repo_ids, role_filter, target_channel_id, enabled_events, last_digest_fingerprint, last_delivered_at, created_at, updated_at
			`, sub.ID, sub.WorkspaceID, sub.UserID, sub.Frequency, sub.Timezone, uuidSliceToStrings(sub.RepoIDs), sub.RoleFilter, nonNilStrings(sub.EnabledEvents)).
				Scan(&out.ID, &out.WorkspaceID, &out.UserID, &out.Kind, &out.TriagePRID, &out.Frequency, &out.Timezone, &out.RepoIDs, &out.RoleFilter, &out.TargetChannelID, &out.EnabledEvents, &out.LastDigestFingerprint, &out.LastDeliveredAt, &out.CreatedAt, &out.UpdatedAt)
		}
		if sub.Kind == "pr_home_follow" && sub.TriagePRID != nil {
			return tx.QueryRow(ctx, `
				INSERT INTO public.triage_slack_subscriptions (
					id, workspace_id, user_id, kind, triage_pr_id, enabled_events
				) VALUES ($1,$2,$3,'pr_home_follow',$4,$5)
				ON CONFLICT (workspace_id, user_id, triage_pr_id) WHERE kind = 'pr_home_follow' DO UPDATE SET
					enabled_events = EXCLUDED.enabled_events,
					updated_at = now()
				RETURNING id, workspace_id, user_id, kind, triage_pr_id, frequency, timezone, repo_ids, role_filter, target_channel_id, enabled_events, last_digest_fingerprint, last_delivered_at, created_at, updated_at
			`, sub.ID, sub.WorkspaceID, sub.UserID, sub.TriagePRID, nonNilStrings(sub.EnabledEvents)).
				Scan(&out.ID, &out.WorkspaceID, &out.UserID, &out.Kind, &out.TriagePRID, &out.Frequency, &out.Timezone, &out.RepoIDs, &out.RoleFilter, &out.TargetChannelID, &out.EnabledEvents, &out.LastDigestFingerprint, &out.LastDeliveredAt, &out.CreatedAt, &out.UpdatedAt)
		}
		return tx.QueryRow(ctx, `
			INSERT INTO public.triage_slack_subscriptions (
				id, workspace_id, user_id, kind, triage_pr_id, target_channel_id, enabled_events
			) VALUES ($1,$2,$3,$4,$5,$6,$7)
			RETURNING id, workspace_id, user_id, kind, triage_pr_id, frequency, timezone, repo_ids, role_filter, target_channel_id, enabled_events, last_digest_fingerprint, last_delivered_at, created_at, updated_at
		`, sub.ID, sub.WorkspaceID, sub.UserID, sub.Kind, sub.TriagePRID, sub.TargetChannelID, nonNilStrings(sub.EnabledEvents)).
			Scan(&out.ID, &out.WorkspaceID, &out.UserID, &out.Kind, &out.TriagePRID, &out.Frequency, &out.Timezone, &out.RepoIDs, &out.RoleFilter, &out.TargetChannelID, &out.EnabledEvents, &out.LastDigestFingerprint, &out.LastDeliveredAt, &out.CreatedAt, &out.UpdatedAt)
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// ListSlackSubscriptions returns all subscriptions for a user or workspace.
func (s *PostgresStore) ListSlackSubscriptions(ctx context.Context, workspaceID, userID uuid.UUID) ([]SlackSubscription, error) {
	var out []SlackSubscription
	err := s.db.ExecWithTenant(ctx, workspaceID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id, workspace_id, user_id, kind, triage_pr_id, frequency, timezone, repo_ids, role_filter,
			       target_channel_id, enabled_events, last_digest_fingerprint, last_delivered_at, created_at, updated_at
			FROM public.triage_slack_subscriptions
			WHERE workspace_id = $1 AND ($2 = '00000000-0000-0000-0000-000000000000'::uuid OR user_id = $2)
			ORDER BY updated_at DESC
		`, workspaceID, userID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var sub SlackSubscription
			if err := rows.Scan(&sub.ID, &sub.WorkspaceID, &sub.UserID, &sub.Kind, &sub.TriagePRID, &sub.Frequency, &sub.Timezone, &sub.RepoIDs, &sub.RoleFilter,
				&sub.TargetChannelID, &sub.EnabledEvents, &sub.LastDigestFingerprint, &sub.LastDeliveredAt, &sub.CreatedAt, &sub.UpdatedAt); err != nil {
				return err
			}
			out = append(out, sub)
		}
		return rows.Err()
	})
	return out, err
}

// DeleteSlackSubscription unfollows/removes a user's Slack subscription.
func (s *PostgresStore) DeleteSlackSubscription(ctx context.Context, workspaceID, userID, subID uuid.UUID) error {
	return s.db.ExecWithTenant(ctx, workspaceID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			DELETE FROM public.triage_slack_subscriptions
			WHERE workspace_id = $1 AND user_id = $2 AND id = $3
		`, workspaceID, userID, subID)
		return err
	})
}

// LinkSlackIdentity links or disambiguates a ScanDrix user to their Slack user profile.
func (s *PostgresStore) LinkSlackIdentity(ctx context.Context, link UserSlackLink) (*UserSlackLink, error) {
	if link.ID == uuid.Nil {
		link.ID = uuid.New()
	}
	if len(link.CandidateProfiles) == 0 {
		link.CandidateProfiles = json.RawMessage(`[]`)
	}
	if link.Status == "" {
		link.Status = "linked"
	}
	var out UserSlackLink
	err := s.db.ExecWithTenant(ctx, link.WorkspaceID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			INSERT INTO public.user_slack_links (
				id, workspace_id, user_id, slack_team_id, slack_user_id, slack_email, slack_display_name, status, candidate_profiles_json, verified_at, updated_at
			) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9, CASE WHEN $8='linked' THEN now() ELSE NULL END, now())
			ON CONFLICT (workspace_id, user_id) DO UPDATE SET
				slack_team_id = EXCLUDED.slack_team_id,
				slack_user_id = EXCLUDED.slack_user_id,
				slack_email = EXCLUDED.slack_email,
				slack_display_name = EXCLUDED.slack_display_name,
				status = EXCLUDED.status,
				candidate_profiles_json = EXCLUDED.candidate_profiles_json,
				verified_at = CASE WHEN EXCLUDED.status='linked' THEN now() ELSE user_slack_links.verified_at END,
				updated_at = now()
			RETURNING id, workspace_id, user_id, slack_team_id, slack_user_id, slack_email, slack_display_name, status, candidate_profiles_json, verified_at, updated_at
		`, link.ID, link.WorkspaceID, link.UserID, link.SlackTeamID, link.SlackUserID, link.SlackEmail, link.SlackDisplayName, link.Status, string(link.CandidateProfiles)).
			Scan(&out.ID, &out.WorkspaceID, &out.UserID, &out.SlackTeamID, &out.SlackUserID, &out.SlackEmail, &out.SlackDisplayName, &out.Status, &out.CandidateProfiles, &out.VerifiedAt, &out.UpdatedAt)
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// ResolveSlackUserByExternalID finds the ScanDrix user_id matching a workspace + Slack team/user ID.
func (s *PostgresStore) ResolveSlackUserByExternalID(ctx context.Context, workspaceID uuid.UUID, teamID, slackUserID string) (*UserSlackLink, error) {
	var out UserSlackLink
	err := s.db.ExecWithTenant(ctx, workspaceID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT id, workspace_id, user_id, slack_team_id, slack_user_id, slack_email, slack_display_name, status, candidate_profiles_json, verified_at, updated_at
			FROM public.user_slack_links
			WHERE workspace_id = $1 AND slack_team_id = $2 AND slack_user_id = $3 AND status = 'linked'
		`, workspaceID, teamID, slackUserID).
			Scan(&out.ID, &out.WorkspaceID, &out.UserID, &out.SlackTeamID, &out.SlackUserID, &out.SlackEmail, &out.SlackDisplayName, &out.Status, &out.CandidateProfiles, &out.VerifiedAt, &out.UpdatedAt)
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// MarkDigestDelivered updates last_digest_fingerprint and last_delivered_at after a Slack digest post.
func (s *PostgresStore) MarkDigestDelivered(ctx context.Context, workspaceID, subID uuid.UUID, fingerprint string) error {
	return s.db.ExecWithTenant(ctx, workspaceID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			UPDATE public.triage_slack_subscriptions
			SET last_digest_fingerprint = $3, last_delivered_at = now(), updated_at = now()
			WHERE workspace_id = $1 AND id = $2
		`, workspaceID, subID, fingerprint)
		return err
	})
}

// ListDueDailyDigests queries all active daily_digest subscriptions across workspaces for the cron scheduler.
func (s *PostgresStore) ListDueDailyDigests(ctx context.Context) ([]SlackSubscription, error) {
	if s == nil || s.db == nil {
		return nil, nil
	}
	var out []SlackSubscription
	err := s.db.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id, workspace_id, user_id, kind, triage_pr_id, frequency, timezone, repo_ids, role_filter,
			       target_channel_id, enabled_events, last_digest_fingerprint, last_delivered_at, created_at, updated_at
			FROM public.triage_slack_subscriptions
			WHERE kind = 'daily_digest'
			  AND frequency IN ('once_daily', 'twice_daily')
			  AND (
			    last_delivered_at IS NULL
			    OR (frequency = 'once_daily' AND last_delivered_at <= now() - interval '23 hours')
			    OR (frequency = 'twice_daily' AND last_delivered_at <= now() - interval '11 hours')
			  )
			ORDER BY COALESCE(last_delivered_at, '1970-01-01'::timestamptz) ASC
			LIMIT 100
		`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var sub SlackSubscription
			if err := rows.Scan(&sub.ID, &sub.WorkspaceID, &sub.UserID, &sub.Kind, &sub.TriagePRID, &sub.Frequency, &sub.Timezone, &sub.RepoIDs, &sub.RoleFilter,
				&sub.TargetChannelID, &sub.EnabledEvents, &sub.LastDigestFingerprint, &sub.LastDeliveredAt, &sub.CreatedAt, &sub.UpdatedAt); err != nil {
				return err
			}
			out = append(out, sub)
		}
		return rows.Err()
	})
	return out, err
}

func nonNilStrings(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func nonNilUUIDs(s []uuid.UUID) []uuid.UUID {
	if s == nil {
		return []uuid.UUID{}
	}
	return s
}

func strPtr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func nullableJSONStr(b []byte) *string {
	if len(b) == 0 {
		return nil
	}
	s := string(b)
	return &s
}

func uuidSliceToStrings(ids []uuid.UUID) []string {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if id != uuid.Nil {
			out = append(out, id.String())
		}
	}
	return out
}

// SyncFromPlatformPRs projects tracked workspace platform_pull_requests into triage_prs
// so Triage Focus View and Saved Views work immediately on existing repositories.
func (s *PostgresStore) SyncFromPlatformPRs(ctx context.Context, workspaceID uuid.UUID) (int, error) {
	if s == nil || s.db == nil || workspaceID == uuid.Nil {
		return 0, nil
	}
	type rawPlatformPR struct {
		RepoUUID   uuid.UUID
		Provider   string
		Number     int
		Title      string
		Status     string
		Merged     bool
		IsDraft    bool
		URL        string
		BaseBranch string
		Author     string
	}
	var pending []rawPlatformPR
	err := s.db.ExecWithTenant(ctx, workspaceID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT tr.id,
			       LOWER(COALESCE(NULLIF(p.provider, ''), tr.provider::text, 'github')),
			       p.number,
			       p.title,
			       UPPER(COALESCE(NULLIF(p.status, ''), 'OPEN')),
			       p.merged,
			       p.is_draft,
			       COALESCE(p.url, ''),
			       COALESCE(NULLIF(p.base_branch_ref, ''), 'main'),
			       COALESCE(NULLIF(p.user_data->>'login', ''), NULLIF(p.user_data->>'username', ''), NULLIF(p.user_data->>'name', ''), 'unknown')
			FROM public.platform_pull_requests p
			JOIN public.tracked_repositories tr
			  ON tr.workspace_id = p.workspace_id
			 AND (tr.id::text = p.repository_id OR tr.external_id = p.repository_id OR tr.namespace_path = p.repository_id)
			WHERE p.workspace_id = $1
			  AND NOT EXISTS (
				SELECT 1 FROM public.triage_prs tp
				WHERE tp.workspace_id = p.workspace_id
				  AND tp.repository_id = tr.id
				  AND tp.pr_number = p.number
			  )
			ORDER BY p.updated_at DESC
			LIMIT 200
		`, workspaceID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var r rawPlatformPR
			if scanErr := rows.Scan(&r.RepoUUID, &r.Provider, &r.Number, &r.Title, &r.Status, &r.Merged, &r.IsDraft, &r.URL, &r.BaseBranch, &r.Author); scanErr != nil {
				return scanErr
			}
			pending = append(pending, r)
		}
		return rows.Err()
	})
	if err != nil {
		return 0, err
	}

	synced := 0
	for _, r := range pending {
		state := "open"
		if r.Merged || r.Status == "MERGED" {
			state = "merged"
		} else if r.Status == "CLOSED" {
			state = "closed"
		}
		prov := "github"
		switch r.Provider {
		case "github", "gitlab", "bitbucket", "azure", "azure_devops", "azure_repos", "forgejo":
			prov = r.Provider
		}
		_, uErr := s.ProjectPullRequestEvent(ctx, TriagePR{
			WorkspaceID:  workspaceID,
			RepositoryID: r.RepoUUID,
			Provider:     prov,
			ExternalPRID: fmt.Sprintf("%s#%d", r.RepoUUID.String(), r.Number),
			PRNumber:     r.Number,
			PRURL:        r.URL,
			HeadSHA:      "synced-head",
			BaseBranch:   r.BaseBranch,
			State:        state,
			IsDraft:      r.IsDraft,
			IsTracked:    true,
			AuthorGitID:  r.Author,
			Title:        r.Title,
		})
		if uErr == nil {
			synced++
		}
	}
	return synced, nil
}
