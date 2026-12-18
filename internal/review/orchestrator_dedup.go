package review

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/llm"
	"github.com/scandrix/backend/internal/review/diff"
	"github.com/scandrix/backend/internal/sandbox/syntax"
	"github.com/scandrix/backend/pkg/models"
)

func (o *Orchestrator) archiveReviewDiffArtifact(ctx context.Context, task ExecutionTask, sovereigntyPolicy *llm.SovereigntyPolicy) {
	if o.artifactClient == nil {
		return
	}
	if sovereigntyPolicy != nil && sovereigntyPolicy.ZeroDiffRetention {
		slog.Info("Zero diff retention enabled: skipping long-term diff artifact archival",
			"workspace_id", task.WorkspaceID, "review_id", task.ReviewID)
		return
	}
	_, err := o.artifactClient.UploadArtifact(
		ctx,
		"review-artifacts",
		uuid.New().String(),
		fmt.Sprintf("pr-%d.diff", task.PullNumber),
		bytes.NewReader([]byte(task.RawDiff)),
	)
	if err != nil {
		slog.Warn("Object storage artifact upload deferred", "error", err)
	}
}

func (o *Orchestrator) enforceZeroRetentionPostReview(ctx context.Context, task ExecutionTask, sovereigntyPolicy *llm.SovereigntyPolicy) {
	if o == nil || o.retentionPurger == nil || task.WorkspaceID == uuid.Nil {
		return
	}
	zeroEnabled := sovereigntyPolicy != nil && sovereigntyPolicy.ZeroDiffRetention
	if !zeroEnabled && o.repo != nil && o.repo.Client() != nil && o.repo.Client().Pool != nil {
		var wsZero bool
		_ = o.repo.Client().ExecWithTenant(ctx, task.WorkspaceID, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT COALESCE(zero_retention_enabled, false) FROM public.workspaces WHERE id = $1`, task.WorkspaceID).Scan(&wsZero)
		})
		zeroEnabled = wsZero
	}
	if !zeroEnabled {
		return
	}
	if _, err := o.retentionPurger.PurgeWorkspaceImmediate(ctx, task.WorkspaceID); err != nil {
		slog.Warn("Zero-retention immediate post-review purge failed",
			"workspace_id", task.WorkspaceID, "review_id", task.ReviewID, "error", err)
	}
}

func (o *Orchestrator) suppressAndValidateFindings(ctx context.Context, task ExecutionTask, findings []models.CodeFinding) []models.CodeFinding {
	if o.repo == nil {
		return findings
	}
	var batchMemories map[string]*database.SecurityMemoryRecord
	if o.feedbackService == nil && len(findings) > 0 {
		fps := make([]string, 0, len(findings))
		for _, f := range findings {
			if f.Fingerprint != "" {
				fps = append(fps, f.Fingerprint)
			}
		}
		if len(fps) > 0 {
			if mems, err := o.repo.GetSecurityMemoriesByFingerprints(ctx, task.WorkspaceID, fps); err == nil {
				batchMemories = mems
			}
		}
	}

	activeFindings := make([]models.CodeFinding, 0, len(findings))
	for _, f := range findings {
		isSuppressed := false
		if o.feedbackService != nil {
			decision := o.feedbackService.CheckSuppression(ctx, task.WorkspaceID, &f)
			if decision.ShouldSuppress {
				slog.Info("Suppressing code review finding based on developer feedback memory",
					"workspace_id", task.WorkspaceID, "fingerprint", f.Fingerprint, "title", f.Title,
					"is_exact", decision.IsExactMatch, "similarity", decision.SimilarityScore, "reason", decision.Reason)
				isSuppressed = true
			}
		} else if batchMemories != nil {
			if mem := batchMemories[f.Fingerprint]; mem != nil {
				slog.Info("Suppressing repeat finding matching false-positive fingerprint memory", "fingerprint", f.Fingerprint, "title", f.Title)
				isSuppressed = true
			}
		}
		if !isSuppressed {
			activeFindings = append(activeFindings, f)
		}
	}

	syntaxValidator := syntax.NewSandboxSyntaxValidator()
	for i := range activeFindings {
		if activeFindings[i].SuggestedDiff != "" {
			res := syntaxValidator.ValidateSuggestion(activeFindings[i].FilePath, activeFindings[i].SuggestedDiff)
			if !res.IsValid {
				slog.Debug("Suggestion syntax verification noted issues", "file", activeFindings[i].FilePath, "error", res.ErrorMessage)
			}
		}
	}
	return activeFindings
}

func (o *Orchestrator) persistFindingsAndFinalizeState(
	ctx context.Context,
	task ExecutionTask,
	patches []*diff.FilePatch,
	allFindings []models.CodeFinding,
	aiSynthesisFailed bool,
	decision ReviewOutcomeDecision,
) error {
	if o.repo == nil {
		return nil
	}
	if err := o.repo.BatchInsertFindings(ctx, task.WorkspaceID, allFindings); err != nil {
		slog.Error("Failed saving review findings", "error", err)
		_ = o.repo.UpdateReviewState(ctx, task.WorkspaceID, task.ReviewID, models.ReviewStateFailed, 0)
		return fmt.Errorf("failed persisting findings: %w", err)
	}

	finalState := models.ReviewStateCompleted
	if aiSynthesisFailed {
		finalState = models.ReviewStateFailed
	}
	if err := o.repo.UpdateReviewState(ctx, task.WorkspaceID, task.ReviewID, finalState, len(allFindings)); err != nil {
		return fmt.Errorf("failed finalizing review: %w", err)
	}

	additions, deletions := 0, 0
	for _, p := range patches {
		additions += p.Additions
		deletions += p.Deletions
	}
	reviewStatus := decision.ReviewStatus
	if reviewStatus == "" {
		reviewStatus = "COMMENTED"
		for _, f := range allFindings {
			if f.Severity == models.SeverityCritical || f.Severity == models.SeverityHigh {
				reviewStatus = "CHANGES_REQUESTED"
				break
			}
		}
		if aiSynthesisFailed {
			reviewStatus = "CHANGES_REQUESTED"
		}
	}

	var turnaroundSec *int
	if existing, revErr := o.repo.GetReview(ctx, task.WorkspaceID, task.ReviewID); revErr == nil && existing != nil && !existing.CreatedAt.IsZero() {
		sec := max(int(time.Since(existing.CreatedAt).Seconds()), 0)
		turnaroundSec = &sec
	}

	_ = o.repo.UpsertPlatformPullRequestAndEvent(ctx, database.PlatformPRTelemetryInput{
		WorkspaceID:       task.WorkspaceID,
		RepositoryID:      task.RepositoryID,
		RepoNamespace:     task.RepoNamespace,
		PRNumber:          task.PullNumber,
		Title:             task.Title,
		Provider:          string(task.Provider),
		Status:            "OPEN",
		URL:               scmPullRequestURL(task.Provider, task.RepoNamespace, task.PullNumber),
		BaseBranchRef:     task.BaseBranch,
		AuthorUsername:    task.Author,
		Additions:         additions,
		Deletions:         deletions,
		ChangedFiles:      len(patches),
		ReviewStatus:      reviewStatus,
		TurnaroundSeconds: turnaroundSec,
	})

	if o.streamHub != nil {
		event, status := "review_completed", "COMPLETED"
		if aiSynthesisFailed {
			event, status = "review_failed", "FAILED"
		}
		o.streamHub.Broadcast(task.ReviewID, event, status, map[string]any{"total_findings": len(allFindings)})
	}
	return nil
}

func (o *Orchestrator) emitAutoTicketsForFindings(ctx context.Context, task ExecutionTask, allFindings []models.CodeFinding) {
	if o.repo == nil || o.autoTicketMgr == nil || len(allFindings) == 0 {
		return
	}
	prURL := scmPullRequestURL(task.Provider, task.RepoNamespace, task.PullNumber)
	ticketCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	_, _ = o.autoTicketMgr.ProcessFindingsForAutoTicket(ticketCtx, task.WorkspaceID, task.RepositoryID, allFindings, prURL)
}
