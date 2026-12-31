package main

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	apiservices "github.com/scandrix/backend/internal/api/services"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/triage"
	"github.com/scandrix/backend/pkg/models"
)

// triageMaintenanceCron runs Wave 6.1 CodeRabbit Triage periodic jobs:
// 1) Scan open PRs across active workspaces for Close Candidates (`auto_duplicate`, `auto_abandoned`, `auto_drifted`).
// 2) Execute due Notice-Period DNF automation actions (`notice_waiting` -> execute/fail) using live SCM adapters.
// 3) Deliver deduplicated Slack Daily Digests for due `daily_digest` subscriptions.
type triageMaintenanceCron struct {
	repo        *database.Repository
	store       *triage.PostgresStore
	scmResolver *apiservices.SCMContextResolver
	slackSvc    *triage.SlackService
	interval    time.Duration
}

func newTriageMaintenanceCron(
	repo *database.Repository,
	scmResolver *apiservices.SCMContextResolver,
	appBaseURL string,
	interval time.Duration,
) *triageMaintenanceCron {
	if interval <= 0 {
		interval = 5 * time.Minute
	}
	var dbc *database.Client
	if repo != nil {
		dbc = repo.Client()
	}
	return &triageMaintenanceCron{
		repo:        repo,
		store:       triage.NewPostgresStore(dbc),
		scmResolver: scmResolver,
		slackSvc:    triage.NewSlackService(appBaseURL),
		interval:    interval,
	}
}

func (c *triageMaintenanceCron) Name() string {
	return "Wave6TriageMaintenanceCron"
}

func (c *triageMaintenanceCron) Interval() time.Duration {
	return c.interval
}

func (c *triageMaintenanceCron) Run(ctx context.Context) error {
	if c.repo == nil || c.store == nil {
		return nil
	}

	// 1. Scan active workspaces for close candidates.
	workspaces, err := c.repo.ListWorkspaces(ctx)
	if err == nil {
		for _, ws := range workspaces {
			if _, scanErr := c.store.DetectCloseCandidates(ctx, ws.ID); scanErr != nil {
				slog.Debug("Triage close-candidate scan warning", "workspace_id", ws.ID, "error", scanErr)
			}
		}
	}

	// 2. Claim and execute due notice-period rule executions.
	dueExecs, err := c.store.ClaimDueNoticeExecutions(ctx, 25)
	if err != nil {
		slog.Warn("Failed claiming due triage notice executions", "error", err)
	}
	for _, exec := range dueExecs {
		c.executeQueuedRuleAction(ctx, exec)
	}

	// 3. Deliver due Slack Daily Digests (deduped via last_digest_fingerprint).
	dueDigests, err := c.store.ListDueDailyDigests(ctx)
	if err != nil {
		slog.Warn("Failed listing due triage Slack digests", "error", err)
		return nil
	}
	for _, sub := range dueDigests {
		c.deliverDailyDigest(ctx, sub)
	}
	return nil
}

func (c *triageMaintenanceCron) executeQueuedRuleAction(ctx context.Context, exec triage.RuleExecution) {
	rules, err := c.store.ListRules(ctx, exec.WorkspaceID)
	if err != nil {
		_ = c.store.MarkRuleExecutionOutcome(ctx, exec.WorkspaceID, exec.ID, "failed", "failed loading rules")
		return
	}
	var targetRule *triage.TriageRule
	for i := range rules {
		if rules[i].ID == exec.RuleID {
			targetRule = &rules[i]
			break
		}
	}
	if targetRule == nil || targetRule.Status != "active" {
		_ = c.store.MarkRuleExecutionOutcome(ctx, exec.WorkspaceID, exec.ID, "cancelled", "rule paused or removed")
		return
	}
	if triage.ComputeRuleVersionHash(*targetRule) != exec.RuleVersionHash {
		_ = c.store.MarkRuleExecutionOutcome(ctx, exec.WorkspaceID, exec.ID, "cancelled", "rule edited after notice comment")
		return
	}
	if targetRule.GitActionType == nil || *targetRule.GitActionType == "" || targetRule.GitActionConfig.ShadowMode {
		_ = c.store.MarkRuleExecutionOutcome(ctx, exec.WorkspaceID, exec.ID, "executed", "")
		return
	}

	pr, err := c.store.GetPR(ctx, exec.WorkspaceID, uuid.Nil, exec.TriagePRID)
	if err != nil || pr.State != "open" {
		_ = c.store.MarkRuleExecutionOutcome(ctx, exec.WorkspaceID, exec.ID, "cancelled", "pull request no longer open")
		return
	}
	if c.scmResolver == nil {
		_ = c.store.MarkRuleExecutionOutcome(ctx, exec.WorkspaceID, exec.ID, "failed", "SCM resolver unavailable")
		return
	}
	scmCtx, err := c.scmResolver.Resolve(ctx, exec.WorkspaceID, pr.RepositoryID)
	if err != nil || scmCtx == nil || scmCtx.Adapter == nil {
		_ = c.store.MarkRuleExecutionOutcome(ctx, exec.WorkspaceID, exec.ID, "failed", "SCM adapter resolution failed")
		return
	}

	switch *targetRule.GitActionType {
	case "close":
		comment := strings.TrimSpace(targetRule.GitActionConfig.CloseComment)
		if comment == "" {
			comment = fmt.Sprintf("Closing PR #%d after scheduled notice window for rule %q.", pr.PRNumber, targetRule.Title)
		}
		_, _ = scmCtx.Adapter.CreateIssueComment(ctx, scmCtx.OrgData, &scmCtx.Descriptor, pr.PRNumber, comment)
		if err := scmCtx.Adapter.ClosePullRequest(ctx, scmCtx.OrgData, &scmCtx.Descriptor, pr.PRNumber, ""); err != nil {
			_ = c.store.MarkRuleExecutionOutcome(ctx, exec.WorkspaceID, exec.ID, "failed", err.Error())
			return
		}
		_ = c.store.RecordTwoStepCloseStep(ctx, exec.WorkspaceID, pr.ID, comment, true)
		_ = c.store.MarkRuleExecutionOutcome(ctx, exec.WorkspaceID, exec.ID, "executed", "")
	case "add_label":
		if err := scmCtx.Adapter.AddLabels(ctx, scmCtx.OrgData, &scmCtx.Descriptor, pr.PRNumber, targetRule.GitActionConfig.Labels, ""); err != nil {
			_ = c.store.MarkRuleExecutionOutcome(ctx, exec.WorkspaceID, exec.ID, "failed", err.Error())
			return
		}
		_ = c.store.MarkRuleExecutionOutcome(ctx, exec.WorkspaceID, exec.ID, "executed", "")
	case "merge":
		if err := scmCtx.Adapter.MergePullRequest(ctx, scmCtx.OrgData, &scmCtx.Descriptor, pr.PRNumber, "squash"); err != nil {
			_ = c.store.MarkRuleExecutionOutcome(ctx, exec.WorkspaceID, exec.ID, "failed", err.Error())
			return
		}
		_ = c.store.MarkRuleExecutionOutcome(ctx, exec.WorkspaceID, exec.ID, "executed", "")
	default:
		_ = c.store.MarkRuleExecutionOutcome(ctx, exec.WorkspaceID, exec.ID, "executed", "")
	}
}

func (c *triageMaintenanceCron) deliverDailyDigest(ctx context.Context, sub triage.SlackSubscription) {
	botToken := ""
	if tok, err := c.repo.GetDecryptedIntegrationToken(ctx, sub.WorkspaceID, models.SCMProvider("slack")); err == nil {
		botToken = strings.TrimSpace(tok)
	}
	if botToken == "" {
		slog.Warn("Skipping Slack daily digest: workspace Slack bot token unavailable", "workspace_id", sub.WorkspaceID)
		return
	}
	target := ""
	if sub.TargetChannelID != nil {
		target = strings.TrimSpace(*sub.TargetChannelID)
	}
	if botToken == "" || target == "" {
		return
	}
	focus, err := c.store.GetFocusView(ctx, sub.WorkspaceID, sub.UserID, nil)
	if err != nil {
		return
	}
	blocks, fp := c.slackSvc.BuildDailyDigestBlocks("ScanDrix Triage", focus, "")
	if sub.LastDigestFingerprint != nil && *sub.LastDigestFingerprint == fp {
		_ = c.store.MarkDigestDelivered(ctx, sub.WorkspaceID, sub.ID, fp)
		return
	}
	if err := c.slackSvc.PostChannelMessage(ctx, botToken, target, "Your ScanDrix daily PR Triage digest", blocks); err != nil {
		slog.Debug("Failed delivering triage Slack digest", "sub_id", sub.ID, "error", err)
		return
	}
	_ = c.store.MarkDigestDelivered(ctx, sub.WorkspaceID, sub.ID, fp)
}
