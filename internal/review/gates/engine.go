package gates

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/pkg/models"
)

// Engine evaluates configurable pre-merge gates, persists audit records, and publishes SCM check runs.
type Engine struct {
	store     GateStore
	publisher CheckPublisher
	now       func() time.Time
}

// NewEngine constructs a Pre-Merge Gate Engine with optional durable store and SCM check publisher.
func NewEngine(store GateStore, publisher CheckPublisher) *Engine {
	return &Engine{
		store:     store,
		publisher: publisher,
		now:       func() time.Time { return time.Now().UTC() },
	}
}

// MergePoliciesSafely merges workspace/protected-branch baseline policy with an optional PR override.
// Any attempt by an unmerged PR config to weaken enforcement mode or relax limits is blocked cleanly.
func MergePoliciesSafely(protected GatePolicyConfig, prOverride *GatePolicyConfig) (GatePolicyConfig, []string) {
	eff := protected
	if eff.Mode == "" {
		eff.Mode = ModeWarn
	}
	if prOverride == nil {
		return eff, nil
	}

	var warnings []string
	// Only protected-branch configs may weaken baseline checks; unmerged PR overrides may strictly tighten.
	if !prOverride.FromProtectedBranch {
		if !prOverride.Enabled && eff.Enabled {
			warnings = append(warnings, "blocked unmerged PR override attempting to disable pre-merge gates")
		}
		if prOverride.Mode != "" && modeStrictness(prOverride.Mode) < modeStrictness(eff.Mode) {
			warnings = append(warnings, fmt.Sprintf("blocked unmerged PR override attempting to downgrade gate mode %q to %q", eff.Mode, prOverride.Mode))
		} else if prOverride.Mode != "" && modeStrictness(prOverride.Mode) > modeStrictness(eff.Mode) {
			eff.Mode = prOverride.Mode
		}

		if prOverride.MaxCritical != nil {
			if eff.MaxCritical == nil || *prOverride.MaxCritical < *eff.MaxCritical {
				val := max(0, *prOverride.MaxCritical)
				eff.MaxCritical = &val
			} else if *prOverride.MaxCritical > *eff.MaxCritical {
				warnings = append(warnings, "blocked unmerged PR override attempting to raise max_critical threshold")
			}
		}
		if prOverride.MaxHigh != nil {
			if eff.MaxHigh == nil || *prOverride.MaxHigh < *eff.MaxHigh {
				val := max(0, *prOverride.MaxHigh)
				eff.MaxHigh = &val
			} else if *prOverride.MaxHigh > *eff.MaxHigh {
				warnings = append(warnings, "blocked unmerged PR override attempting to raise max_high threshold")
			}
		}
		if prOverride.MaxBlastRadiusScore != nil {
			if eff.MaxBlastRadiusScore == nil || *prOverride.MaxBlastRadiusScore < *eff.MaxBlastRadiusScore {
				v := *prOverride.MaxBlastRadiusScore
				eff.MaxBlastRadiusScore = &v
			} else if *prOverride.MaxBlastRadiusScore > *eff.MaxBlastRadiusScore {
				warnings = append(warnings, "blocked unmerged PR override attempting to raise max_blast_radius_score")
			}
		}
		if prOverride.BlockUnresolvedThreads {
			eff.BlockUnresolvedThreads = true
		}
		if prOverride.RequireLinkedTicket {
			eff.RequireLinkedTicket = true
		}
		if prOverride.RequireSandboxTestsPass {
			eff.RequireSandboxTestsPass = true
		}
		return eff, warnings
	}

	// Protected-branch replacement
	return *prOverride, nil
}

// Evaluate computes all configured gate checks deterministically without persisting or publishing.
func (e *Engine) Evaluate(policy GatePolicyConfig, in GateInput) GateEvaluationSummary {
	now := e.now()
	mode := normalizeMode(policy.Mode)
	summary := GateEvaluationSummary{
		Mode:        mode,
		EvaluatedAt: now,
	}
	if !policy.Enabled {
		summary.OverallStatus = StatusSkipped
		summary.CheckConclusion = "neutral"
		summary.MarkdownSummary = "ScanDrix Pre-Merge Gates: skipped (gates disabled in protected policy)."
		return summary
	}

	critCount, highCount := countFindingsBySeverity(in.Findings)

	// 1. Severity Threshold Gate
	if policy.MaxCritical != nil || policy.MaxHigh != nil {
		var failReasons []string
		if policy.MaxCritical != nil && critCount > *policy.MaxCritical {
			failReasons = append(failReasons, fmt.Sprintf("critical findings %d > max %d", critCount, *policy.MaxCritical))
		}
		if policy.MaxHigh != nil && highCount > *policy.MaxHigh {
			failReasons = append(failReasons, fmt.Sprintf("high findings %d > max %d", highCount, *policy.MaxHigh))
		}
		st := StatusPass
		reason := fmt.Sprintf("critical=%d high=%d within policy bounds", critCount, highCount)
		if len(failReasons) > 0 {
			st = statusForFailure(mode)
			reason = strings.Join(failReasons, "; ")
		}
		summary.Checks = append(summary.Checks, buildCheck(in, now, mode, "severity_threshold", st, reason, map[string]any{
			"critical_count": critCount,
			"high_count":     highCount,
			"max_critical":   policy.MaxCritical,
			"max_high":       policy.MaxHigh,
		}))
	}

	// 2. Unresolved Inline Threads Gate
	if policy.BlockUnresolvedThreads {
		if in.UnresolvedThreadsCount == nil {
			summary.Unavailable = append(summary.Unavailable, "unresolved_threads:no_data_source")
			summary.Checks = append(summary.Checks, buildCheck(in, now, mode, "unresolved_inline_threads", StatusSkipped, "no_data_source", nil))
		} else {
			cnt := *in.UnresolvedThreadsCount
			st := StatusPass
			reason := "0 unresolved ScanDrix inline threads"
			if cnt > 0 {
				st = statusForFailure(mode)
				reason = fmt.Sprintf("%d unresolved ScanDrix inline thread(s) remaining", cnt)
			}
			summary.Checks = append(summary.Checks, buildCheck(in, now, mode, "unresolved_inline_threads", st, reason, map[string]any{
				"unresolved_count": cnt,
			}))
		}
	}

	// 3. Blast Radius Impact Threshold Gate
	if policy.MaxBlastRadiusScore != nil {
		if in.BlastRadiusImpactScore == nil {
			summary.Unavailable = append(summary.Unavailable, "blast_radius:insufficient_data")
			summary.Checks = append(summary.Checks, buildCheck(in, now, mode, "blast_radius_threshold", StatusSkipped, "insufficient_data", nil))
		} else {
			score := *in.BlastRadiusImpactScore
			limit := *policy.MaxBlastRadiusScore
			st := StatusPass
			reason := fmt.Sprintf("blast_radius_score=%.2f <= %.2f", score, limit)
			if score > limit {
				st = statusForFailure(mode)
				reason = fmt.Sprintf("blast_radius_score=%.2f exceeds max %.2f", score, limit)
			}
			summary.Checks = append(summary.Checks, buildCheck(in, now, mode, "blast_radius_threshold", st, reason, map[string]any{
				"impact_score": score,
				"max_score":    limit,
			}))
		}
	}

	// 4. Linked Issue Tracker Ticket Gate
	if policy.RequireLinkedTicket {
		st := StatusPass
		reason := fmt.Sprintf("linked ticket(s): %s", strings.Join(in.LinkedTicketKeys, ", "))
		if len(in.LinkedTicketKeys) == 0 {
			st = statusForFailure(mode)
			reason = "no linked Jira/Linear/Azure/Notion ticket found in PR title, branch, or body"
		}
		summary.Checks = append(summary.Checks, buildCheck(in, now, mode, "require_linked_ticket", st, reason, map[string]any{
			"ticket_count": len(in.LinkedTicketKeys),
		}))
	}

	// 5. Sandboxed Test Verification Gate
	if policy.RequireSandboxTestsPass {
		if !in.SandboxTestsExecuted || in.SandboxTestsPassed == nil {
			summary.Unavailable = append(summary.Unavailable, "sandbox_tests:no_data_source")
			st := statusForFailure(mode)
			reason := "sandbox test suite did not execute; fail-closed gate prevents merge without test verification"
			if mode == ModeDryRun {
				st = StatusWarn
			}
			summary.Checks = append(summary.Checks, buildCheck(in, now, mode, "sandbox_tests_pass", st, reason, map[string]any{
				"executed": false,
			}))
		} else if !*in.SandboxTestsPassed {
			summary.Checks = append(summary.Checks, buildCheck(in, now, mode, "sandbox_tests_pass", statusForFailure(mode), "sandbox test execution failed", map[string]any{
				"executed": true,
				"passed":   false,
			}))
		} else {
			summary.Checks = append(summary.Checks, buildCheck(in, now, mode, "sandbox_tests_pass", StatusPass, "sandbox tests passed (exit code 0)", map[string]any{
				"executed": true,
				"passed":   true,
			}))
		}
	}

	summary.OverallStatus, summary.CheckConclusion, summary.ShouldBlockMerge = summarizeChecks(mode, summary.Checks)
	summary.MarkdownSummary = renderGateMarkdown(summary)
	return summary
}

// EvaluateAndPublish evaluates gates safely, persists rows into PostgreSQL RLS store, and publishes SCM Check Run.
func (e *Engine) EvaluateAndPublish(ctx context.Context, protectedPolicy GatePolicyConfig, prOverride *GatePolicyConfig, in GateInput) (GateEvaluationSummary, error) {
	effPolicy, warnings := MergePoliciesSafely(protectedPolicy, prOverride)
	summary := e.Evaluate(effPolicy, in)
	summary.SecurityWarnings = warnings

	if e.store != nil && in.WorkspaceID != uuid.Nil {
		if err := e.store.SaveGateEvaluations(ctx, in.WorkspaceID, summary.Checks); err != nil {
			return summary, fmt.Errorf("persist gate evaluations: %w", err)
		}
	}

	if e.publisher != nil && strings.TrimSpace(in.RepoNamespace) != "" && strings.TrimSpace(in.HeadSHA) != "" {
		if err := e.publisher.PublishGateCheck(ctx, in, summary); err != nil {
			return summary, fmt.Errorf("publish gate check run: %w", err)
		}
	}

	return summary, nil
}

func buildCheck(in GateInput, now time.Time, mode GateMode, name string, status GateStatus, reason string, metrics map[string]any) GateCheckResult {
	return GateCheckResult{
		ID:          uuid.New(),
		WorkspaceID: in.WorkspaceID,
		RepoID:      strings.TrimSpace(in.RepositoryID),
		PullNumber:  in.PullNumber,
		HeadSHA:     strings.TrimSpace(in.HeadSHA),
		GateName:    name,
		Mode:        mode,
		Status:      status,
		Reason:      reason,
		Metrics:     metrics,
		EvaluatedAt: now,
	}
}

func summarizeChecks(mode GateMode, checks []GateCheckResult) (GateStatus, string, bool) {
	hasFail := false
	hasWarn := false
	hasPass := false
	for _, c := range checks {
		switch c.Status {
		case StatusFail:
			hasFail = true
		case StatusWarn:
			hasWarn = true
		case StatusPass:
			hasPass = true
		}
	}
	if hasFail {
		if mode == ModeEnforce {
			return StatusFail, "failure", true
		}
		return StatusFail, "neutral", false
	}
	if hasWarn {
		return StatusWarn, "neutral", false
	}
	if hasPass {
		return StatusPass, "success", false
	}
	return StatusSkipped, "neutral", false
}

func statusForFailure(mode GateMode) GateStatus {
	if mode == ModeEnforce {
		return StatusFail
	}
	return StatusWarn
}

func normalizeMode(m GateMode) GateMode {
	switch GateMode(strings.ToLower(strings.TrimSpace(string(m)))) {
	case ModeDryRun:
		return ModeDryRun
	case ModeEnforce:
		return ModeEnforce
	default:
		return ModeWarn
	}
}

func modeStrictness(m GateMode) int {
	switch normalizeMode(m) {
	case ModeDryRun:
		return 1
	case ModeWarn:
		return 2
	case ModeEnforce:
		return 3
	default:
		return 2
	}
}

func countFindingsBySeverity(findings []models.CodeFinding) (critical, high int) {
	for _, f := range findings {
		switch strings.ToUpper(strings.TrimSpace(string(f.Severity))) {
		case "CRITICAL":
			critical++
		case "HIGH":
			high++
		}
	}
	return critical, high
}

func renderGateMarkdown(s GateEvaluationSummary) string {
	var b strings.Builder
	b.WriteString(fmt.Sprintf("### ScanDrix Pre-Merge Gates (`%s` -> `%s`)\n\n", s.Mode, s.CheckConclusion))
	b.WriteString("| Gate | Status | Details |\n|---|---|---|\n")
	for _, c := range s.Checks {
		b.WriteString(fmt.Sprintf("| `%s` | `%s` | %s |\n", c.GateName, c.Status, c.Reason))
	}
	return b.String()
}
