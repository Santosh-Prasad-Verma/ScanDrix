package review

import (
	"context"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/platform"
	"github.com/scandrix/backend/internal/provenance/intoto"
	"github.com/scandrix/backend/internal/review/diff"
	"github.com/scandrix/backend/internal/review/noisefunnel"
	"github.com/scandrix/backend/pkg/models"
)

// autoApproveCleanPRsKillSwitch hard-disables automatic PR approval across all
// configuration and runtime paths until P0-07 adversarial verification ships (P0-00).
const autoApproveCleanPRsKillSwitch = true

// ReviewOutcomeEvidence captures verifiable execution metadata showing what models,
// checks, and diff coverage backed a pull request review verdict.
type ReviewOutcomeEvidence struct {
	ModelUsed          string
	SemanticRan        bool
	CoverageChecked    bool
	LowCoverage        bool
	SandboxUnavailable bool
	SandboxVerified    bool
	TotalTargets       int
	TouchedTargets     int
	PendingFiles       []string
	ChangedFilesCount  int
	FindingsCount      int
	CriticalCount      int
	HighCount          int
	MediumCount        int
	LowCount           int
	InlineCount        int
	DiffTruncated      bool
	AutoApproveEnabled bool
}

// ReviewOutcomeDecision is the single computed review outcome consumed across GitHub PR
// reviews, Check Runs, sticky comments, database status persistence, notifications, and
// in-toto provenance attestations.
type ReviewOutcomeDecision struct {
	GitHubEvent          string
	VerdictLabel         string
	NotificationVerdict  string
	ReviewStatus         string
	AlertKind            string
	CheckConclusion      platform.ReviewConclusion
	CommitStatusState    platform.CommitStatusState
	ProvenanceDecision   intoto.ReviewDecision
	ApproveBlockedReason string
}

// ShouldAutoApproveCleanPRs resolves whether formal GitHub PR approval on zero-finding
// reviews is permitted. During P0-00 containment, clean-PR auto-approval is hard-disabled
// regardless of repository or workspace opt-in flags.
func ShouldAutoApproveCleanPRs(
	_ context.Context,
	_ OrgParamReader,
	_ uuid.UUID,
	_ models.RepositoryReviewSettings,
) bool {
	if autoApproveCleanPRsKillSwitch {
		return false
	}
	return false
}

// ResolveReviewOutcomeDecision computes the non-fail-open review decision and structured
// audit evidence from synthesis state, findings, coverage, and opt-in approval settings.
func ResolveReviewOutcomeDecision(
	patches []*diff.FilePatch,
	allFindings []models.CodeFinding,
	inlineCommentCount int,
	synth aiSynthesisOutcome,
	autoApproveEnabled bool,
) (ReviewOutcomeDecision, ReviewOutcomeEvidence) {
	critical, high, medium, low := 0, 0, 0, 0
	for _, f := range allFindings {
		switch f.Severity {
		case models.SeverityCritical:
			critical++
		case models.SeverityHigh:
			high++
		case models.SeverityMedium:
			medium++
		default:
			low++
		}
	}

	totalTargets := synth.totalTargets
	touchedTargets := synth.touchedTargets
	if totalTargets == 0 {
		totalTargets = len(patches)
	}
	if !synth.coverageChecked && synth.semanticRan && touchedTargets == 0 {
		touchedTargets = len(patches)
	}

	effectiveAutoApprove := !autoApproveCleanPRsKillSwitch && autoApproveEnabled && !synth.sandboxUnavailable && synth.sandboxVerified

	ev := ReviewOutcomeEvidence{
		ModelUsed:          strings.TrimSpace(synth.modelUsed),
		SemanticRan:        synth.semanticRan,
		CoverageChecked:    synth.coverageChecked,
		LowCoverage:        synth.lowCoverage,
		SandboxUnavailable: synth.sandboxUnavailable,
		SandboxVerified:    synth.sandboxVerified,
		TotalTargets:       totalTargets,
		TouchedTargets:     touchedTargets,
		PendingFiles:       append([]string(nil), synth.pendingFiles...),
		ChangedFilesCount:  len(patches),
		FindingsCount:      len(allFindings),
		CriticalCount:      critical,
		HighCount:          high,
		MediumCount:        medium,
		LowCount:           low,
		InlineCount:        inlineCommentCount,
		DiffTruncated:      synth.diffTruncated,
		AutoApproveEnabled: effectiveAutoApprove,
	}

	blockingCritical, blockingHigh := 0, 0
	for _, f := range allFindings {
		if noisefunnel.IsUnverifiedHeuristicFinding(f) {
			continue
		}
		switch f.Severity {
		case models.SeverityCritical:
			blockingCritical++
		case models.SeverityHigh:
			blockingHigh++
		}
	}
	hasBlocking := blockingCritical > 0 || blockingHigh > 0
	nonEmptyDiffNoSemantic := len(patches) > 0 && !synth.semanticRan

	switch {
	case synth.failed && !hasBlocking:
		return ReviewOutcomeDecision{
			GitHubEvent:         "COMMENT",
			VerdictLabel:        "Incomplete",
			NotificationVerdict: "Incomplete",
			ReviewStatus:        "INCOMPLETE",
			AlertKind:           "WARNING",
			CheckConclusion:     platform.ConclusionFailure,
			CommitStatusState:   platform.StatusFailure,
			ProvenanceDecision:  intoto.DecisionBlockedCritical,
		}, ev

	case hasBlocking:
		prov := intoto.DecisionChangesRequested
		if blockingCritical > 0 {
			prov = intoto.DecisionBlockedCritical
		}
		return ReviewOutcomeDecision{
			GitHubEvent:         "REQUEST_CHANGES",
			VerdictLabel:        "Changes Requested",
			NotificationVerdict: "Changes Requested",
			ReviewStatus:        "CHANGES_REQUESTED",
			AlertKind:           "CAUTION",
			CheckConclusion:     platform.ConclusionFailure,
			CommitStatusState:   platform.StatusFailure,
			ProvenanceDecision:  prov,
		}, ev

	case synth.lowCoverage:
		return ReviewOutcomeDecision{
			GitHubEvent:          "COMMENT",
			VerdictLabel:         "Incomplete Coverage",
			NotificationVerdict:  "Incomplete Coverage",
			ReviewStatus:         "INCOMPLETE",
			AlertKind:            "WARNING",
			CheckConclusion:      platform.ConclusionNeutral,
			CommitStatusState:    platform.StatusSuccess,
			ProvenanceDecision:   intoto.DecisionIncomplete,
			ApproveBlockedReason: "Diff inspection coverage did not satisfy the completeness threshold; formal approval withheld.",
		}, ev

	case nonEmptyDiffNoSemantic:
		return ReviewOutcomeDecision{
			GitHubEvent:          "COMMENT",
			VerdictLabel:         "Static Scan Only",
			NotificationVerdict:  "Static Scan Only",
			ReviewStatus:         "INCOMPLETE",
			AlertKind:            "WARNING",
			CheckConclusion:      platform.ConclusionNeutral,
			CommitStatusState:    platform.StatusSuccess,
			ProvenanceDecision:   intoto.DecisionIncomplete,
			ApproveBlockedReason: "No semantic AI analysis executed on the changed diff; formal approval withheld.",
		}, ev

	case len(allFindings) > 0 || inlineCommentCount > 0:
		return ReviewOutcomeDecision{
			GitHubEvent:         "COMMENT",
			VerdictLabel:        "Comments Only",
			NotificationVerdict: "Comments Posted",
			ReviewStatus:        "COMMENTED",
			AlertKind:           "NOTE",
			CheckConclusion:     platform.ConclusionSuccess,
			CommitStatusState:   platform.StatusSuccess,
			ProvenanceDecision:  intoto.DecisionCommentOnly,
		}, ev

	case synth.sandboxUnavailable:
		return ReviewOutcomeDecision{
			GitHubEvent:          "COMMENT",
			VerdictLabel:         "Unverified (Sandbox Unavailable)",
			NotificationVerdict:  "Unverified (Sandbox Unavailable)",
			ReviewStatus:         "INCOMPLETE",
			AlertKind:            "WARNING",
			CheckConclusion:      platform.ConclusionNeutral,
			CommitStatusState:    platform.StatusSuccess,
			ProvenanceDecision:   intoto.DecisionIncomplete,
			ApproveBlockedReason: "Sandbox verification was unavailable (unverified); formal PR approval is blocked.",
		}, ev

	case effectiveAutoApprove:
		return ReviewOutcomeDecision{
			GitHubEvent:         "APPROVE",
			VerdictLabel:        "Approved",
			NotificationVerdict: "Approved",
			ReviewStatus:        "APPROVED",
			AlertKind:           "TIP",
			CheckConclusion:     platform.ConclusionSuccess,
			CommitStatusState:   platform.StatusSuccess,
			ProvenanceDecision:  intoto.DecisionApproved,
		}, ev

	default:
		blockedReason := "Clean PR auto-approval is disabled by policy (comment-only default)."
		if autoApproveCleanPRsKillSwitch {
			blockedReason = "Clean PR auto-approval is hard-disabled by security kill switch (P0-00)."
		}
		return ReviewOutcomeDecision{
			GitHubEvent:          "COMMENT",
			VerdictLabel:         "Comment-Only (Passed)",
			NotificationVerdict:  "Comment-Only (Passed)",
			ReviewStatus:         "COMMENTED",
			AlertKind:            "TIP",
			CheckConclusion:      platform.ConclusionSuccess,
			CommitStatusState:    platform.StatusSuccess,
			ProvenanceDecision:   intoto.DecisionCommentOnly,
			ApproveBlockedReason: blockedReason,
		}, ev
	}
}

func (o *Orchestrator) resolveTaskOutcomeDecision(
	ctx context.Context,
	task ExecutionTask,
	settings models.RepositoryReviewSettings,
	patches []*diff.FilePatch,
	allFindings []models.CodeFinding,
	inlineCommentCount int,
	synth aiSynthesisOutcome,
) (ReviewOutcomeDecision, ReviewOutcomeEvidence) {
	var orgReader OrgParamReader
	if o != nil {
		orgReader = o.orgParamReader
	}
	autoApprove := ShouldAutoApproveCleanPRs(ctx, orgReader, task.WorkspaceID, settings)
	return ResolveReviewOutcomeDecision(patches, allFindings, inlineCommentCount, synth, autoApprove)
}

// FormatReviewEvidenceSection renders a compact, mobile- and email-friendly
// audit summary of the model, coverage checks, findings breakdown, and review event.
func FormatReviewEvidenceSection(decision ReviewOutcomeDecision, ev ReviewOutcomeEvidence) string {
	var sb strings.Builder
	sb.WriteString("<details>\n<summary>📋 Review Evidence & Verdict Audit</summary>\n\n")
	sb.WriteString(fmt.Sprintf("- **Verdict:** `%s` (`%s`)\n", SanitizeMarkdownComment(decision.VerdictLabel), decision.GitHubEvent))

	semanticLabel := "Executed"
	if !ev.SemanticRan {
		semanticLabel = "Not executed (deterministic/AST only)"
	}
	sb.WriteString(fmt.Sprintf("- **Semantic AI:** %s\n", semanticLabel))

	if ev.ModelUsed != "" {
		sb.WriteString(fmt.Sprintf("- **Model:** `%s`\n", SanitizeMarkdownComment(ev.ModelUsed)))
	} else {
		sb.WriteString("- **Model:** `none / deterministic`\n")
	}

	coverageLabel := fmt.Sprintf("%d/%d file(s)", ev.TouchedTargets, ev.TotalTargets)
	if ev.LowCoverage {
		coverageLabel += " (incomplete)"
	}
	sb.WriteString(fmt.Sprintf("- **Diff coverage:** %s\n", coverageLabel))
	sb.WriteString(fmt.Sprintf("- **Findings:** %d (`Critical`: %d, `High`: %d, `Medium`: %d, `Low/Info`: %d)\n",
		ev.FindingsCount, ev.CriticalCount, ev.HighCount, ev.MediumCount, ev.LowCount))
	sandboxStatus := "Not executed"
	switch {
	case ev.SandboxVerified:
		sandboxStatus = "Verified"
	case ev.SandboxUnavailable:
		sandboxStatus = "Unverified (sandbox unavailable)"
	}
	sb.WriteString(fmt.Sprintf("- **Sandbox:** %s · **Auto-approve:** `%t`\n", sandboxStatus, ev.AutoApproveEnabled))
	if decision.ApproveBlockedReason != "" {
		sb.WriteString(fmt.Sprintf("- **Approval note:** %s\n", SanitizeMarkdownComment(decision.ApproveBlockedReason)))
	}
	if len(ev.PendingFiles) > 0 {
		sb.WriteString(fmt.Sprintf("- **Uncovered files:** %d file(s)\n", len(ev.PendingFiles)))
	}
	sb.WriteString("\n</details>\n")
	return sb.String()
}
