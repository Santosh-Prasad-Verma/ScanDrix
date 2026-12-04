package review

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/integrations/github"
	"github.com/scandrix/backend/internal/platform"
	"github.com/scandrix/backend/internal/provenance/intoto"
	"github.com/scandrix/backend/internal/review/diff"
	"github.com/scandrix/backend/pkg/models"
)

func (o *Orchestrator) isReviewSupersededByNewerCommit(
	ctx context.Context,
	task ExecutionTask,
	allFindings []models.CodeFinding,
	activeGitHubPub SCMPublisher,
	checkRunCompleted *bool,
) bool {
	if o.repo == nil || task.WorkspaceID == uuid.Nil || task.ReviewID == uuid.Nil {
		return false
	}
	isSuperseded, err := o.repo.HasNewerReviewForPR(ctx, task.WorkspaceID, task.ReviewID)
	if err != nil || !isSuperseded {
		return false
	}
	slog.Warn("Review superseded by newer commit push, skipping comment dispatch to avoid PR race condition",
		"review_id", task.ReviewID, "repo", task.RepoNamespace, "pr", task.PullNumber)
	_ = o.repo.UpdateReviewState(ctx, task.WorkspaceID, task.ReviewID, models.ReviewStateCompleted, len(allFindings))
	if task.CheckRunID > 0 && activeGitHubPub != nil && task.RepoNamespace != "" {
		parts := strings.Split(task.RepoNamespace, "/")
		if len(parts) == 2 {
			now := time.Now().UTC()
			_ = activeGitHubPub.UpdateCheckRun(ctx, parts[0], parts[1], task.CheckRunID, github.UpdateCheckRunRequest{
				Status:      "completed",
				Conclusion:  "neutral",
				CompletedAt: &now,
				Output: &github.CheckRunOutput{
					Title:   "ScanDrix Review: Superseded by Newer Commit",
					Summary: "A newer commit was pushed while this review was running; results are published under the latest commit.",
				},
			})
			*checkRunCompleted = true
		}
	}
	return true
}

func (o *Orchestrator) publishReviewOutcomes(
	ctx context.Context,
	task ExecutionTask,
	settings models.RepositoryReviewSettings,
	patches []*diff.FilePatch,
	allFindings []models.CodeFinding,
	synth aiSynthesisOutcome,
	initialCommentID int64,
	checkRunCompleted *bool,
) {
	criticalCount, highCount := countSevereFindings(allFindings)
	hasCriticalOrHigh := criticalCount > 0 || highCount > 0

	adapter := o.platformAdapter
	if adapter == nil && task.SCMAdapter != nil {
		adapter = task.SCMAdapter
	}

	conclusion := platform.ConclusionSuccess
	commitStatusState := platform.StatusSuccess
	summaryText := "ScanDrix automated security review passed with zero critical findings."

	if synth.failed {
		conclusion = platform.ConclusionFailure
		commitStatusState = platform.StatusFailure
		summaryText = fmt.Sprintf("⚠️ **ScanDrix AI Review Incomplete:** Deep semantic review could not be completed.\n\n%s\n\nPlease trigger a re-scan via `@scandrix review`.", synth.errorMsg)
		if len(allFindings) > 0 {
			summaryText += fmt.Sprintf("\n\nScanDrix AST and static rule checks identified %d actionable findings before failure.", len(allFindings))
		}
	} else if hasCriticalOrHigh {
		conclusion = platform.ConclusionFailure
		commitStatusState = platform.StatusFailure
		summaryText = fmt.Sprintf("ScanDrix detected %d actionable findings requiring resolution.", len(allFindings))
	}

	if synth.diffTruncated {
		summaryText += "\n\n> ℹ️ **Notice:** PR diff size exceeded the 250KB context threshold; high blast-radius files and critical call-graph paths were prioritized."
	}

	summaryMarkdown := formatScanDrixSummaryComment(task, len(patches), synth.summary, synth.positives, allFindings, synth.failed, synth.errorMsg, synth.diffTruncated)
	activeGitHubPub, stickyPub := o.resolveGitHubPublisher(ctx, task)

	if settings.DryRunEnabled || task.RepoNamespace == "" || task.PullNumber <= 0 {
		return
	}
	if o.streamHub != nil {
		o.streamHub.Broadcast(task.ReviewID, "stage_started", "PUBLISHING_REVIEW", nil)
	}

	isGitHubTask := task.Provider == "" || task.Provider == models.ProviderGitHub
	parts := strings.Split(task.RepoNamespace, "/")
	if isGitHubTask && activeGitHubPub != nil && len(parts) == 2 {
		o.publishGitHubReviewAndChecks(ctx, parts[0], parts[1], task, patches, allFindings, synth, summaryText, summaryMarkdown, conclusion, initialCommentID, hasCriticalOrHigh, activeGitHubPub, stickyPub, checkRunCompleted)
	} else if adapter != nil {
		publishPlatformAdapterReview(ctx, adapter, task, allFindings, summaryMarkdown, summaryText, conclusion, commitStatusState)
	}
}

func (o *Orchestrator) publishGitHubReviewAndChecks(
	ctx context.Context,
	owner, repoName string,
	task ExecutionTask,
	patches []*diff.FilePatch,
	allFindings []models.CodeFinding,
	synth aiSynthesisOutcome,
	summaryText, summaryMarkdown string,
	conclusion platform.ReviewConclusion,
	initialCommentID int64,
	hasCriticalOrHigh bool,
	activeGitHubPub SCMPublisher,
	stickyPub StickyCommentPublisher,
	checkRunCompleted *bool,
) {
	if stickyPub != nil {
		_ = o.upsertStickyComment(ctx, stickyPub, owner, repoName, task.PullNumber, initialCommentID, summaryMarkdown)
	}

	inlineComments := filterInlineCommentsToDiff(patches, allFindings)
	annotations := buildCheckRunAnnotations(allFindings)

	event := "APPROVE"
	if hasCriticalOrHigh || synth.failed {
		event = "REQUEST_CHANGES"
	} else if len(inlineComments) > 0 || len(allFindings) > 0 {
		event = "COMMENT"
	}

	shouldSubmitReview := stickyPub == nil || len(inlineComments) > 0 || event == "REQUEST_CHANGES" || event == "APPROVE" || len(allFindings) > 0
	if shouldSubmitReview {
		reviewSummaryForEmail := strings.TrimSpace(synth.summary)
		if reviewSummaryForEmail == "" {
			reviewSummaryForEmail = summaryText
		}
		reviewErrForEmail := ""
		if synth.failed {
			reviewErrForEmail = summaryText
		}
		reviewBody := SanitizeMarkdownComment(FormatPullRequestReviewBody(
			task, patches, reviewSummaryForEmail, synth.positives, allFindings, len(inlineComments), event, reviewErrForEmail,
		))
		submission := github.PullReviewSubmission{
			CommitID: task.HeadSHA,
			Body:     reviewBody,
			Event:    event,
			Comments: inlineComments,
		}
		if err := activeGitHubPub.SubmitPullRequestReview(ctx, owner, repoName, task.PullNumber, submission); err != nil {
			if len(inlineComments) > 0 {
				slog.Warn("Batched GitHub inline review rejected, retrying verdict submission without inline positions", "error", err)
				submission.Comments = nil
				if retryErr := activeGitHubPub.SubmitPullRequestReview(ctx, owner, repoName, task.PullNumber, submission); retryErr != nil {
					slog.Warn("Failed publishing fallback PR review verdict to GitHub", "error", retryErr)
				}
			} else {
				slog.Warn("Failed publishing review comments to SCM", "error", err)
			}
		} else {
			slog.Info("Successfully published review comments to SCM", "owner", owner, "repo", repoName, "pr", task.PullNumber, "inline_comments", len(inlineComments))
		}
	}

	if task.CheckRunID > 0 {
		now := time.Now().UTC()
		updateReq := github.UpdateCheckRunRequest{
			Status:      "completed",
			Conclusion:  strings.ToLower(string(conclusion)),
			CompletedAt: &now,
			Output: &github.CheckRunOutput{
				Title:       fmt.Sprintf("ScanDrix Review: %s", strings.ToUpper(string(conclusion))),
				Summary:     summaryText,
				Annotations: annotations,
			},
		}
		if err := activeGitHubPub.UpdateCheckRun(ctx, owner, repoName, task.CheckRunID, updateReq); err != nil {
			slog.Warn("Failed updating SCM check run", "error", err)
		} else {
			*checkRunCompleted = true
		}
	}
}

func buildCheckRunAnnotations(allFindings []models.CodeFinding) []github.CheckRunAnnotation {
	var annotations []github.CheckRunAnnotation
	for _, f := range allFindings {
		if len(annotations) >= 50 {
			break
		}
		level := "warning"
		if f.Severity == models.SeverityCritical || f.Severity == models.SeverityHigh {
			level = "failure"
		} else if f.Severity == models.SeverityInfo || f.Severity == models.SeverityLow {
			level = "notice"
		}
		annotations = append(annotations, github.CheckRunAnnotation{
			Path:            f.FilePath,
			StartLine:       f.StartLine,
			EndLine:         f.EndLine,
			AnnotationLevel: level,
			Title:           fmt.Sprintf("[%s] %s", f.Severity, f.Title),
			Message:         f.Description,
		})
	}
	return annotations
}

func publishPlatformAdapterReview(
	ctx context.Context,
	adapter platform.SCMAdapter,
	task ExecutionTask,
	allFindings []models.CodeFinding,
	summaryMarkdown, summaryText string,
	conclusion platform.ReviewConclusion,
	commitStatusState platform.CommitStatusState,
) {
	inlineSpecs := make([]platform.InlineCommentSpec, 0, len(allFindings))
	for _, f := range allFindings {
		inlineSpecs = append(inlineSpecs, platform.InlineCommentSpec{
			FilePath:  f.FilePath,
			Line:      f.EndLine,
			StartLine: f.StartLine,
			Body:      formatCommentBody(f),
		})
	}
	if len(inlineSpecs) > 0 {
		if err := adapter.PostInlineComments(ctx, task.RepoNamespace, task.PullNumber, inlineSpecs); err != nil {
			slog.Warn("Failed posting platform inline comments", "error", err)
		}
	}
	if err := adapter.PostReviewSummary(ctx, task.RepoNamespace, task.PullNumber, sanitizeMarkdownComment(summaryMarkdown), conclusion); err != nil {
		slog.Warn("Failed posting platform review summary", "error", err)
	}
	if task.HeadSHA != "" {
		_ = adapter.SetCommitStatus(ctx, task.RepoNamespace, task.HeadSHA, "scandrix/review", commitStatusState, "https://scandrix.dev", summaryText)
	}
}

func (o *Orchestrator) attestReviewProvenance(ctx context.Context, task ExecutionTask, allFindings []models.CodeFinding, aiSynthesisFailed bool) {
	attestor := o.attestor
	var keyID string
	if attestor == nil {
		masterSecret := os.Getenv("SCANDRIX_ENCRYPTION_KEY")
		if masterSecret == "" {
			masterSecret = os.Getenv("KMS_MASTER_KEY")
		}
		privKey, pubKey, kid := intoto.DeriveTenantKeypair(task.WorkspaceID, masterSecret)
		keyID = kid
		attestor = intoto.NewProvenanceAttestor(keyID, privKey, pubKey)
	}

	criticalCount, highCount := countSevereFindings(allFindings)
	decision := intoto.DecisionApproved
	if aiSynthesisFailed || criticalCount > 0 {
		decision = intoto.DecisionBlockedCritical
	} else if highCount > 0 {
		decision = intoto.DecisionChangesRequested
	}

	pred := intoto.ReviewAttestationPredicate{
		WorkspaceID:           task.WorkspaceID,
		RepoNamespace:         task.RepoNamespace,
		CommitSHA:             task.HeadSHA,
		PullRequestNumber:     task.PullNumber,
		Decision:              decision,
		TotalFindings:         len(allFindings),
		CriticalCount:         criticalCount,
		HighCount:             highCount,
		ConsensusScore:        1.0,
		AttestedAt:            time.Now().UTC(),
		ReviewerAgentIdentity: "scandrix-orchestrator-v1",
	}

	if env, err := attestor.AttestAndSign(pred); err != nil {
		slog.Warn("Failed generating in-toto provenance attestation", "review_id", task.ReviewID, "error", err)
	} else {
		slog.Info("Successfully generated in-toto DSSE provenance attestation", "review_id", task.ReviewID, "payload_type", env.PayloadType)
		o.saveAttestation(ctx, task, intoto.PredicateTypeReview, decision, keyID, env, fmt.Sprintf("attestation-intoto-%s.json", task.ReviewID.String()))
	}

	if slsaEnv, err := attestor.AttestAndSignSLSA(pred, task.ReviewID, time.Now().UTC().Add(-1*time.Minute)); err != nil {
		slog.Warn("Failed generating SLSA provenance attestation", "review_id", task.ReviewID, "error", err)
	} else {
		slog.Info("Successfully generated SLSA v1.0 provenance attestation", "review_id", task.ReviewID, "payload_type", slsaEnv.PayloadType)
		o.saveAttestation(ctx, task, intoto.PredicateTypeSLSA, decision, keyID, slsaEnv, fmt.Sprintf("attestation-slsa-%s.json", task.ReviewID.String()))
	}
}

func (o *Orchestrator) saveAttestation(ctx context.Context, task ExecutionTask, predType string, decision intoto.ReviewDecision, keyID string, env *intoto.DSSEEnvelope, artifactName string) {
	if o.repo != nil {
		_ = o.repo.InsertReviewAttestation(ctx, intoto.AttestationRecord{
			WorkspaceID:   task.WorkspaceID,
			ReviewID:      task.ReviewID,
			PredicateType: predType,
			Decision:      decision,
			KeyID:         keyID,
			Envelope:      *env,
			CreatedAt:     time.Now().UTC(),
		})
	}
	if o.artifactClient != nil {
		if envJSON, err := json.Marshal(env); err == nil {
			_, _ = o.artifactClient.UploadArtifact(ctx, "attestations", uuid.New().String(), artifactName, bytes.NewReader(envJSON))
		}
	}
}

func countSevereFindings(allFindings []models.CodeFinding) (criticalCount, highCount int) {
	for _, f := range allFindings {
		if f.Severity == models.SeverityCritical {
			criticalCount++
		} else if f.Severity == models.SeverityHigh {
			highCount++
		}
	}
	return criticalCount, highCount
}

var (
	dangerousHTMLTagCloseRe = regexp.MustCompile(`(?is)<\s*/\s*(script|iframe|object|embed|svg|math|form|input|button|meta|link|style|base)\s*>`)
	dangerousHTMLTagOpenRe  = regexp.MustCompile(`(?is)<\s*(/?)\s*(script|iframe|object|embed|svg|math|form|input|button|meta|link|style|base)\b`)
	dangerousEventErrRe     = regexp.MustCompile(`(?is)\bonerror\s*=`)
	dangerousEventLoadRe    = regexp.MustCompile(`(?is)\bonload\s*=`)
	dangerousEventClickRe   = regexp.MustCompile(`(?is)\bonclick\s*=`)
	dangerousEventHoverRe   = regexp.MustCompile(`(?is)\bonmouseover\s*=`)
	dangerousEventToggleRe  = regexp.MustCompile(`(?is)\bontoggle\s*=`)
	dangerousEventAttrRe    = regexp.MustCompile(`(?is)\bon[a-z]+\s*=`)
	dangerousURISchemeRe    = regexp.MustCompile(`(?is)(?:j[\s\x00-\x1f]*a[\s\x00-\x1f]*v[\s\x00-\x1f]*a[\s\x00-\x1f]*s[\s\x00-\x1f]*c[\s\x00-\x1f]*r[\s\x00-\x1f]*i[\s\x00-\x1f]*p[\s\x00-\x1f]*t|v[\s\x00-\x1f]*b[\s\x00-\x1f]*s[\s\x00-\x1f]*c[\s\x00-\x1f]*r[\s\x00-\x1f]*i[\s\x00-\x1f]*p[\s\x00-\x1f]*t|data\s*:\s*text/html)\s*:`)
	mermaidDirectiveLineRe  = regexp.MustCompile(`(?im)^([ \t]*)(?:click|call)\b[^\n]*`)
	mermaidKeywordRe        = regexp.MustCompile(`(?i)\b(?:click|call)\b`)
)

// SanitizeMarkdownComment neutralizes dangerous HTML tags, event handlers, and scripts in PR comments.
func SanitizeMarkdownComment(input string) string {
	sanitized := dangerousHTMLTagCloseRe.ReplaceAllString(input, "&lt;/$1&gt;")
	sanitized = dangerousHTMLTagOpenRe.ReplaceAllString(sanitized, "&lt;$1$2")
	sanitized = dangerousEventErrRe.ReplaceAllString(sanitized, "data-blocked-err=")
	sanitized = dangerousEventLoadRe.ReplaceAllString(sanitized, "data-blocked-load=")
	sanitized = dangerousEventClickRe.ReplaceAllString(sanitized, "data-blocked-click=")
	sanitized = dangerousEventHoverRe.ReplaceAllString(sanitized, "data-blocked-hover=")
	sanitized = dangerousEventToggleRe.ReplaceAllString(sanitized, "data-blocked-toggle=")
	sanitized = dangerousEventAttrRe.ReplaceAllString(sanitized, "data-blocked-attr=")
	sanitized = dangerousURISchemeRe.ReplaceAllString(sanitized, "about:blank#blocked:")
	sanitized = mermaidDirectiveLineRe.ReplaceAllStringFunc(sanitized, func(line string) string {
		return mermaidKeywordRe.ReplaceAllString(line, "noop")
	})
	return sanitized
}

func sanitizeMarkdownComment(input string) string {
	return SanitizeMarkdownComment(input)
}

func formatCommentBody(f models.CodeFinding) string {
	return SanitizeMarkdownComment(FormatRichInlineComment(f, true))
}
