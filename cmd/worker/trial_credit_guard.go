package main

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/enterprise/license"
	"github.com/scandrix/backend/internal/queue/consumer"
	"github.com/scandrix/backend/pkg/models"
)

type workerTrialCreditStore interface {
	GetWorkspacePlanDetails(ctx context.Context, wsID uuid.UUID) (*models.WorkspacePlanDetails, error)
	HasActiveWorkspaceTrial(ctx context.Context, wsID uuid.UUID) (bool, error)
	ConsumeTrialReviewCredit(ctx context.Context, wsID uuid.UUID, usageKey string) (allowed bool, reason string, remaining float64, err error)
	RefundTrialReviewCredit(ctx context.Context, wsID uuid.UUID, usageKey string) error
}

// buildWorkerTrialUsageKey produces an idempotent key so webhook retries for the same
// commit SHA on a pull request never double-charge trial credits.
func buildWorkerTrialUsageKey(task consumer.ReviewTaskPayload) string {
	sha := strings.TrimSpace(task.HeadSHA)
	repo := strings.TrimSpace(task.RepoNamespace)
	if sha != "" && repo != "" && task.PullRequestNumber > 0 {
		return fmt.Sprintf("worker:%s:%d:%s", repo, task.PullRequestNumber, sha)
	}
	return fmt.Sprintf("worker:%s", task.TaskID.String())
}

// enforceAndConsumeWorkerTrialCredit verifies whether the workspace is authorized to run a
// PR review on Cloud vs Self-Hosted deployments and atomically consumes 1 trial review credit
// when running on an unpaid active trial.
func enforceAndConsumeWorkerTrialCredit(
	ctx context.Context,
	store workerTrialCreditStore,
	task consumer.ReviewTaskPayload,
) (*models.WorkspacePlanDetails, string, bool, error) {
	return enforceAndConsumeWorkerTrialCreditForMode(ctx, store, task, license.IsCloudMode())
}

func enforceAndConsumeWorkerTrialCreditForMode(
	ctx context.Context,
	store workerTrialCreditStore,
	task consumer.ReviewTaskPayload,
	cloudMode bool,
) (*models.WorkspacePlanDetails, string, bool, error) {
	if store == nil || task.WorkspaceID == uuid.Nil {
		return nil, "", false, nil
	}

	planDetails, planErr := store.GetWorkspacePlanDetails(ctx, task.WorkspaceID)
	isPaidActive := planErr == nil && planDetails != nil &&
		!planDetails.IsExpired &&
		!strings.EqualFold(planDetails.SubscriptionStatus, "EXPIRED") &&
		license.TierRank(license.LicenseTier(planDetails.PlanTier)) > 0
	if isPaidActive {
		return planDetails, "", false, nil
	}

	onTrial, err := store.HasActiveWorkspaceTrial(ctx, task.WorkspaceID)
	if err != nil {
		return planDetails, "", false, fmt.Errorf("failed verifying active workspace trial status: %w", err)
	}
	if !onTrial {
		if cloudMode {
			return planDetails, "", false, fmt.Errorf("ScanDrix Cloud free trial has ended or is ineligible for this workspace: upgrade to ScanDrix Teams or self-host Community Edition (BYOK)")
		}
		return planDetails, "", false, nil
	}

	usageKey := buildWorkerTrialUsageKey(task)
	allowed, reason, _, err := store.ConsumeTrialReviewCredit(ctx, task.WorkspaceID, usageKey)
	if err != nil {
		return planDetails, "", false, fmt.Errorf("failed consuming trial review credit: %w", err)
	}
	if !allowed {
		return planDetails, "", false, fmt.Errorf("trial review quota exhausted (%s): upgrade to ScanDrix Teams or configure verified BYOK", reason)
	}
	return planDetails, usageKey, true, nil
}

// refundWorkerTrialCreditOnPreLLMFailure refunds a consumed trial review credit when a task
// aborts before the LLM review finishes (for example empty diff or pre-LLM infra failure).
func refundWorkerTrialCreditOnPreLLMFailure(ctx context.Context, store workerTrialCreditStore, wsID uuid.UUID, usageKey string) {
	if store == nil || wsID == uuid.Nil || strings.TrimSpace(usageKey) == "" {
		return
	}
	refundCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := store.RefundTrialReviewCredit(refundCtx, wsID, usageKey); err != nil {
		slog.Warn("Failed refunding trial review credit after pre-LLM failure",
			"workspace_id", wsID.String(),
			"usage_key", usageKey,
			"error", err,
		)
	}
}
