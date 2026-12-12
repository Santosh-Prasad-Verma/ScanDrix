package review

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/platform"
	"github.com/scandrix/backend/internal/provenance/intoto"
	"github.com/scandrix/backend/internal/review/diff"
	"github.com/scandrix/backend/pkg/models"
)

// ReviewOutcomeEvidence captures verifiable execution metadata showing what models,
// checks, and diff coverage backed a pull request review verdict.
type ReviewOutcomeEvidence struct {
	ModelUsed          string
	SemanticRan        bool
	CoverageChecked    bool
	LowCoverage        bool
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
// reviews is explicitly opted in for a repository or its parent workspace.
// Defaults strictly to false so clean AI reviews submit COMMENT without satisfying
// branch-protection reviewer approvals unintentionally.
func ShouldAutoApproveCleanPRs(
	ctx context.Context,
	orgReader OrgParamReader,
	wsID uuid.UUID,
	settings models.RepositoryReviewSettings,
) bool {
	if settings.CodeReviewConfig != nil {
		for _, key := range []string{
			"pullRequestApprovalActive",
			"autoApprove",
			"autoApproveCleanPrs",
			"auto_approve_clean_prs",
		} {
			if raw, ok := settings.CodeReviewConfig[key]; ok {
				if val, isBool := raw.(bool); isBool {
					return val
				}
			}
		}
	}

	if orgReader != nil && wsID != uuid.Nil {
		param, err := orgReader.GetOrganizationParameter(ctx, wsID, "review_parameters")
		if err == nil && param != nil && len(param.ConfigValue) > 0 {
			var parsed struct {
				AutoApproveCleanPRs *bool `json:"auto_approve_clean_prs"`
				CamelAutoApprove    *bool `json:"autoApproveCleanPrs"`
				PullReqApproval     *bool `json:"pullRequestApprovalActive"`
			}
			if json.Unmarshal(param.ConfigValue, &parsed) == nil {
				if parsed.AutoApproveCleanPRs != nil {
					return *parsed.AutoApproveCleanPRs
				}
				if parsed.CamelAutoApprove != nil {
					return *parsed.CamelAutoApprove
				}
				if parsed.PullReqApproval != nil {
					return *parsed.PullReqApproval
				}
			}
		}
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

	ev := ReviewOutcomeEvidence{
		ModelUsed:          strings.TrimSpace(synth.modelUsed),
		SemanticRan:        synth.semanticRan,
		CoverageChecked:    synth.coverageChecked,
		LowCoverage:        synth.lowCoverage,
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
		AutoApproveEnabled: autoApproveEnabled,
	}

	hasBlocking := critical > 0 || high > 0
	nonEmptyDiffNoSemantic := len(patches) > 0 && !synth.semanticRan

	switch {
	case synth.failed:
		return ReviewOutcomeDecision{
			GitHubEvent:         "REQUEST_CHANGES",
			VerdictLabel:        "Action Required",
			NotificationVerdict: "Action Required",
			ReviewStatus:        "CHANGES_REQUESTED",
			AlertKind:           "WARNING",
			CheckConclusion:     platform.ConclusionFailure,
			CommitStatusState:   platform.StatusFailure,
			ProvenanceDecision:  intoto.DecisionBlockedCritical,
		}, ev

	case hasBlocking:
		prov := intoto.DecisionChangesRequested
		if critical > 0 {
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

	case autoApproveEnabled:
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
		return ReviewOutcomeDecision{
			GitHubEvent:          "COMMENT",
			VerdictLabel:         "Comment-Only (Passed)",
			NotificationVerdict:  "Comment-Only (Passed)",
			ReviewStatus:         "COMMENTED",
			AlertKind:            "TIP",
			CheckConclusion:      platform.ConclusionSuccess,
			CommitStatusState:    platform.StatusSuccess,
			ProvenanceDecision:   intoto.DecisionCommentOnly,
			ApproveBlockedReason: "Clean PR auto-approval is disabled by policy (comment-only default).",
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

// FormatReviewEvidenceSection renders an auditable collapsible summary of the model,
// coverage checks, findings breakdown, and GitHub review event behind a verdict.
func FormatReviewEvidenceSection(decision ReviewOutcomeDecision, ev ReviewOutcomeEvidence) string {
	var sb strings.Builder
	sb.WriteString("<details>\n<summary>📋 Review Evidence & Verdict Audit</summary>\n\n")
	sb.WriteString("| Field | Recorded Value |\n")
	sb.WriteString("| :--- | :--- |\n")
	sb.WriteString(fmt.Sprintf("| Verdict Label | `%s` |\n", SanitizeMarkdownComment(decision.VerdictLabel)))
	sb.WriteString(fmt.Sprintf("| GitHub Review Event | `%s` |\n", decision.GitHubEvent))

	semanticLabel := "Executed"
	if !ev.SemanticRan {
		semanticLabel = "Not Executed (Deterministic / AST only)"
	}
	sb.WriteString(fmt.Sprintf("| Semantic AI Review | `%s` |\n", semanticLabel))

	if ev.ModelUsed != "" {
		sb.WriteString(fmt.Sprintf("| Model Used | `%s` |\n", SanitizeMarkdownComment(ev.ModelUsed)))
	} else {
		sb.WriteString("| Model Used | `none / deterministic` |\n")
	}

	coverageLabel := fmt.Sprintf("%d/%d file(s) covered", ev.TouchedTargets, ev.TotalTargets)
	if ev.LowCoverage {
		coverageLabel += " (Incomplete)"
	}
	sb.WriteString(fmt.Sprintf("| Diff Coverage | `%s` |\n", coverageLabel))
	sb.WriteString(fmt.Sprintf("| Findings Surfaced | `%d` (`CRITICAL`: %d, `HIGH`: %d, `MEDIUM`: %d, `LOW/INFO`: %d) |\n",
		ev.FindingsCount, ev.CriticalCount, ev.HighCount, ev.MediumCount, ev.LowCount))
	sb.WriteString(fmt.Sprintf("| Clean-PR Auto-Approve | `%t` |\n", ev.AutoApproveEnabled))
	if decision.ApproveBlockedReason != "" {
		sb.WriteString(fmt.Sprintf("| Approval Note | %s |\n", SanitizeMarkdownComment(decision.ApproveBlockedReason)))
	}
	if len(ev.PendingFiles) > 0 {
		limit := len(ev.PendingFiles)
		if limit > 8 {
			limit = 8
		}
		sb.WriteString(fmt.Sprintf("\n**Uncovered Diff Files (%d):** `%s`\n", len(ev.PendingFiles), strings.Join(ev.PendingFiles[:limit], "`, `")))
	}
	sb.WriteString("\n</details>\n")
	return sb.String()
}
