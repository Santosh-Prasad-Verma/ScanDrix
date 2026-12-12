package review

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/integrations/github"
	"github.com/scandrix/backend/internal/llm"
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

	decision, ev := o.resolveTaskOutcomeDecision(ctx, task, settings, patches, allFindings, 0, synth)
	conclusion := decision.CheckConclusion
	commitStatusState := decision.CommitStatusState

	summaryText := "ScanDrix automated security review completed with zero blocking findings."
	switch {
	case synth.failed:
		summaryText = fmt.Sprintf("⚠️ **ScanDrix AI Review Incomplete:** Deep semantic review could not be completed.\n\n%s\n\nPlease trigger a re-scan via `@scandrix review`.", synth.errorMsg)
		if len(allFindings) > 0 {
			summaryText += fmt.Sprintf("\n\nScanDrix AST and static rule checks identified %d actionable findings before failure.", len(allFindings))
		}
	case hasCriticalOrHigh:
		summaryText = fmt.Sprintf("ScanDrix detected %d actionable findings requiring resolution.", len(allFindings))
	case ev.LowCoverage:
		summaryText = fmt.Sprintf("⚠️ **Incomplete Diff Coverage:** Only %d/%d diff target(s) were inspected; formal approval withheld.", ev.TouchedTargets, ev.TotalTargets)
	case len(patches) > 0 && !ev.SemanticRan:
		summaryText = fmt.Sprintf("ℹ️ **Static & AST Review Only:** Semantic AI analysis did not run across %d changed file(s); formal approval withheld.", len(patches))
	case decision.GitHubEvent == "APPROVE":
		summaryText = "ScanDrix automated security review approved with zero blocking findings."
	}

	if synth.diffTruncated {
		summaryText += "\n\n> ℹ️ **Notice:** PR diff size exceeded the 250KB context threshold; high blast-radius files and critical call-graph paths were prioritized."
	}

	summaryMarkdown := formatScanDrixSummaryCommentWithDecision(
		task, patches, synth.summary, synth.positives, allFindings, synth.failed, synth.errorMsg, synth.diffTruncated, synth.behavior, decision, ev,
	)
	if synth.behavior != nil && o != nil && o.repo != nil && task.WorkspaceID != uuid.Nil && task.ReviewID != uuid.Nil {
		if behaviorJSON, mErr := json.Marshal(synth.behavior); mErr == nil {
			if sErr := o.repo.SaveReviewBehaviorAnalysis(ctx, task.WorkspaceID, task.ReviewID, behaviorJSON); sErr != nil {
				slog.Warn("Failed persisting runtime behavior summary", "review_id", task.ReviewID, "error", sErr)
			}
		}
	}
	activeGitHubPub, stickyPub := o.resolveGitHubPublisher(ctx, task)

	if settings.DryRunEnabled || task.RepoNamespace == "" || task.PullNumber <= 0 {
		return
	}
	allFindings = o.resolveFindingsForPublishing(ctx, task, patches, allFindings)
	if o.streamHub != nil {
		o.streamHub.Broadcast(task.ReviewID, "stage_started", "PUBLISHING_REVIEW", nil)
	}

	isGitHubTask := task.Provider == "" || task.Provider == models.ProviderGitHub
	parts := strings.Split(task.RepoNamespace, "/")
	if isGitHubTask && activeGitHubPub != nil && len(parts) == 2 {
		o.publishGitHubReviewAndChecks(ctx, parts[0], parts[1], task, patches, allFindings, synth, decision, ev, summaryText, summaryMarkdown, conclusion, initialCommentID, hasCriticalOrHigh, activeGitHubPub, stickyPub, checkRunCompleted)
	} else if adapter != nil {
		publishPlatformAdapterReview(ctx, adapter, task, allFindings, summaryMarkdown, summaryText, conclusion, commitStatusState)
	}
}

const maxLLMRelocationsPerReview = 5

func (o *Orchestrator) resolveFindingsForPublishing(
	ctx context.Context,
	task ExecutionTask,
	patches []*diff.FilePatch,
	findings []models.CodeFinding,
) []models.CodeFinding {
	if o == nil || len(findings) == 0 || len(patches) == 0 {
		return findings
	}
	var ask diff.RelocatePromptFunc
	if o.llmGateway != nil {
		req := llm.ReviewRequest{
			WorkspaceID:   task.WorkspaceID,
			RepoNamespace: task.RepoNamespace,
			PullTitle:     task.Title,
		}
		o.populateBYOKCredentials(ctx, task.WorkspaceID, &req)
		ask = func(callCtx context.Context, sys, usr string) (string, error) {
			text, _, _, err := o.llmGateway.RunSpecialistPrompt(callCtx, req, sys, usr)
			return text, err
		}
	}
	return resolveAndRelocateFindings(ctx, patches, findings, ask)
}

func resolveAndRelocateFindings(
	ctx context.Context,
	patches []*diff.FilePatch,
	findings []models.CodeFinding,
	ask diff.RelocatePromptFunc,
) []models.CodeFinding {
	if len(findings) == 0 || len(patches) == 0 {
		return findings
	}
	patchByPath, intervalsByFile := indexPatchesAndIntervals(patches)
	resolved := make([]models.CodeFinding, len(findings))
	copy(resolved, findings)

	llmBudget := maxLLMRelocationsPerReview
	for i := range resolved {
		f := resolved[i]
		if updated, _, ok := resolveFindingToHunk(patches, patchByPath, intervalsByFile, f); ok {
			resolved[i] = updated
			continue
		}
		if ask == nil || llmBudget <= 0 {
			continue
		}
		patch := patchByPath[f.FilePath]
		if patch == nil || len(patch.Hunks) == 0 {
			continue
		}
		llmBudget--
		existingCode := extractExistingCodeFromFinding(f)
		claim := strings.TrimSpace(f.Title + ": " + f.Description)
		if snippet, s, e, ok := diff.RelocateCommentWithModel(ctx, f.FilePath, patch, existingCode, claim, ask); ok {
			resolved[i].ExistingCode = snippet
			resolved[i].StartLine = s
			resolved[i].EndLine = e
		}
	}
	return resolved
}

func (o *Orchestrator) publishGitHubReviewAndChecks(
	ctx context.Context,
	owner, repoName string,
	task ExecutionTask,
	patches []*diff.FilePatch,
	allFindings []models.CodeFinding,
	synth aiSynthesisOutcome,
	decision ReviewOutcomeDecision,
	ev ReviewOutcomeEvidence,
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

	event := decision.GitHubEvent
	if event == "" {
		event = "COMMENT"
	}
	if hasCriticalOrHigh || synth.failed {
		event = "REQUEST_CHANGES"
	} else if len(inlineComments) > 0 || len(allFindings) > 0 {
		event = "COMMENT"
	}

	// Keep shouldSubmitReview active on clean reviews too so GitHub's timeline records an
	// explicit COMMENT or opt-in APPROVE review alongside the Check Run.
	shouldSubmitReview := true
	if shouldSubmitReview {
		var reviewBody string
		if stickyPub != nil && len(inlineComments) == 0 && len(allFindings) == 0 && !synth.failed && !ev.LowCoverage && ev.SemanticRan {
			// Avoid posting a second full summary & walkthrough card on GitHub when the
			// sticky issue comment already holds the complete interactive breakdown.
			reviewBody = SanitizeMarkdownComment(FormatConciseCleanReviewBody(task, decision, ev))
		} else {
			reviewSummaryForEmail := strings.TrimSpace(synth.summary)
			if reviewSummaryForEmail == "" {
				reviewSummaryForEmail = summaryText
			}
			reviewErrForEmail := ""
			if synth.failed {
				reviewErrForEmail = summaryText
			}
			reviewDecision := decision
			reviewDecision.GitHubEvent = event
			reviewBody = SanitizeMarkdownComment(FormatPullRequestReviewBodyWithDecision(
				task, patches, reviewSummaryForEmail, synth.positives, allFindings, len(inlineComments), reviewDecision, ev, reviewErrForEmail, synth.behavior,
			))
		}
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
		startLine, endLine := f.StartLine, f.EndLine
		if _, sStart, sEnd, sOK := extractCommittableSuggestion(f); sOK && sStart > 0 && sEnd >= sStart {
			startLine, endLine = sStart, sEnd
		}
		inlineSpecs = append(inlineSpecs, platform.InlineCommentSpec{
			FilePath:  f.FilePath,
			Line:      endLine,
			StartLine: startLine,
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

func (o *Orchestrator) attestReviewProvenance(ctx context.Context, task ExecutionTask, allFindings []models.CodeFinding, outcomeDecision ReviewOutcomeDecision) {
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
	decision := outcomeDecision.ProvenanceDecision
	if decision == "" {
		decision = intoto.DecisionCommentOnly
		if criticalCount > 0 {
			decision = intoto.DecisionBlockedCritical
		} else if highCount > 0 {
			decision = intoto.DecisionChangesRequested
		}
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
	dangerousHTMLTagCloseRe = regexp.MustCompile(`(?is)<\s*/\s*(script|iframe|object|embed|svg|math|form|input|button|meta|link|style|base|picture|source)\s*>`)
	dangerousHTMLTagOpenRe  = regexp.MustCompile(`(?is)<\s*(/?)\s*(script|iframe|object|embed|svg|math|form|input|button|meta|link|style|base|picture|source)\b`)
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

// SanitizeMarkdownComment neutralizes dangerous HTML tags, event handlers, scripts,
// and untrusted external image beacons in PR comments.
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
	sanitized = sanitizeMarkdownImages(sanitized)
	sanitized = sanitizeHTMLImages(sanitized)
	sanitized = mermaidDirectiveLineRe.ReplaceAllStringFunc(sanitized, func(line string) string {
		return mermaidKeywordRe.ReplaceAllString(line, "noop")
	})
	return sanitized
}

func isAllowedCommentImageURL(raw string) bool {
	cleaned := strings.TrimSpace(raw)
	if strings.HasPrefix(cleaned, "<") && strings.HasSuffix(cleaned, ">") && len(cleaned) >= 2 {
		cleaned = strings.TrimSpace(cleaned[1 : len(cleaned)-1])
	}
	cleaned = strings.Trim(cleaned, `"'`)
	if cleaned == "" || strings.ContainsRune(cleaned, '\\') {
		return false
	}
	for i := 0; i < len(cleaned); i++ {
		if cleaned[i] < 0x20 {
			return false
		}
	}
	u, err := url.Parse(cleaned)
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.User != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return false
	}
	if host == "scandrix.dev" || host == "www.scandrix.dev" || host == "cdn.scandrix.dev" {
		return true
	}
	if host == "img.shields.io" {
		if !strings.HasPrefix(u.Path, "/badge/") || strings.HasPrefix(u.Path, "/badge/dynamic/") {
			return false
		}
		lq := strings.ToLower(u.RawQuery)
		if strings.Contains(lq, "url=") || strings.Contains(lq, "http://") || strings.Contains(lq, "https://") || strings.Contains(lq, "//") {
			return false
		}
		return true
	}
	for _, extra := range strings.Split(os.Getenv("SCANDRIX_ALLOWED_IMAGE_HOSTS"), ",") {
		if h := strings.ToLower(strings.TrimSpace(extra)); h != "" && h == host {
			return true
		}
	}
	return false
}

func formatBlockedImagePlaceholder(alt string) string {
	cleanAlt := strings.NewReplacer("[", "", "]", "", "<", "", ">", "", "\r", " ", "\n", " ", "`", "").Replace(strings.TrimSpace(alt))
	if cleanAlt == "" || strings.Contains(strings.ToLower(cleanAlt), "http") || len(cleanAlt) > 64 {
		return "[external image removed]"
	}
	return "[external image removed: " + cleanAlt + "]"
}

func extractMarkdownImageURL(rawTarget string) string {
	s := strings.TrimSpace(rawTarget)
	if s == "" {
		return ""
	}
	if strings.HasPrefix(s, "<") {
		if end := strings.IndexByte(s[1:], '>'); end >= 0 {
			return s[1 : 1+end]
		}
		return ""
	}
	for i := 0; i < len(s); i++ {
		if s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\r' || s[i] == '"' || s[i] == '\'' {
			return s[:i]
		}
	}
	return s
}

func sanitizeMarkdownImages(input string) string {
	if !strings.Contains(input, "![") {
		return input
	}
	var out strings.Builder
	out.Grow(len(input))
	i := 0
	for i < len(input) {
		idx := strings.Index(input[i:], "![")
		if idx < 0 {
			out.WriteString(input[i:])
			break
		}
		start := i + idx
		out.WriteString(input[i:start])

		// Scan alt text up to matching ']'
		j := start + 2
		altEnd := -1
		for j < len(input) {
			if input[j] == '\\' && j+1 < len(input) {
				j += 2
				continue
			}
			if input[j] == ']' {
				altEnd = j
				break
			}
			if input[j] == '\n' {
				break
			}
			j++
		}
		if altEnd < 0 || altEnd+1 >= len(input) {
			out.WriteString("![")
			i = start + 2
			continue
		}
		alt := input[start+2 : altEnd]

		next := altEnd + 1
		// Skip optional space between ] and [ for reference images
		if input[next] == '(' {
			// Scan balanced parentheses up to closing ')'
			k := next + 1
			depth := 1
			inQuote := byte(0)
			targetEnd := -1
			for k < len(input) {
				ch := input[k]
				if ch == '\\' && k+1 < len(input) {
					k += 2
					continue
				}
				if inQuote != 0 {
					if ch == inQuote {
						inQuote = 0
					}
					k++
					continue
				}
				switch ch {
				case '"', '\'':
					inQuote = ch
				case '(':
					depth++
				case ')':
					depth--
					if depth == 0 {
						targetEnd = k
					}
				case '\n':
					k = len(input) // abort multi-line unclosed image
					continue
				}
				if targetEnd >= 0 {
					break
				}
				k++
			}
			if targetEnd >= 0 {
				rawTarget := input[next+1 : targetEnd]
				imgURL := extractMarkdownImageURL(rawTarget)
				if isAllowedCommentImageURL(imgURL) {
					out.WriteString(input[start : targetEnd+1])
				} else {
					out.WriteString(formatBlockedImagePlaceholder(alt))
				}
				i = targetEnd + 1
				continue
			}
		} else if input[next] == '[' {
			if refClose := strings.IndexByte(input[next+1:], ']'); refClose >= 0 {
				nl := strings.IndexByte(input[next+1:next+1+refClose], '\n')
				if nl < 0 {
					// Reference-style Markdown images can resolve arbitrary footer URLs; neutralize unconditionally.
					out.WriteString(formatBlockedImagePlaceholder(alt))
					i = next + 1 + refClose + 1
					continue
				}
			}
		}

		out.WriteString("![")
		i = start + 2
	}
	return out.String()
}

func sanitizeHTMLImages(input string) string {
	lower := strings.ToLower(input)
	if !strings.Contains(lower, "<img") {
		return input
	}
	var out strings.Builder
	out.Grow(len(input))
	i := 0
	for i < len(input) {
		rel := strings.Index(lower[i:], "<img")
		if rel < 0 {
			out.WriteString(input[i:])
			break
		}
		start := i + rel
		afterTag := start + 4
		if afterTag < len(input) {
			nextCh := input[afterTag]
			if nextCh != ' ' && nextCh != '\t' && nextCh != '\r' && nextCh != '\n' && nextCh != '/' && nextCh != '>' {
				out.WriteString(input[i:afterTag])
				i = afterTag
				continue
			}
		}
		out.WriteString(input[i:start])

		// Scan up to closing '>' outside quotes
		k := afterTag
		quote := byte(0)
		tagEnd := -1
		for k < len(input) {
			ch := input[k]
			if quote != 0 {
				if ch == quote {
					quote = 0
				}
				k++
				continue
			}
			if ch == '"' || ch == '\'' {
				quote = ch
				k++
				continue
			}
			if ch == '>' {
				tagEnd = k
				break
			}
			k++
		}
		if tagEnd < 0 {
			// Unclosed <img tag could span remainder; neutralize tag opener cleanly.
			out.WriteString("[external image removed]")
			i = afterTag
			continue
		}

		tagText := input[start : tagEnd+1]
		if htmlImgHasSafeSrc(tagText) {
			out.WriteString(tagText)
		} else {
			out.WriteString("[external image removed]")
		}
		i = tagEnd + 1
	}
	return out.String()
}

func htmlImgHasSafeSrc(tag string) bool {
	lower := strings.ToLower(tag)
	if strings.Contains(lower, "srcset") {
		return false
	}
	// Find src attribute cleanly outside identifier prefixes (e.g. data-src vs src)
	i := 4
	for i < len(lower) {
		for i < len(lower) && (lower[i] == ' ' || lower[i] == '\t' || lower[i] == '\r' || lower[i] == '\n' || lower[i] == '/') {
			i++
		}
		if i >= len(lower) || lower[i] == '>' {
			break
		}
		nameStart := i
		for i < len(lower) && lower[i] != '=' && lower[i] != ' ' && lower[i] != '\t' && lower[i] != '\r' && lower[i] != '\n' && lower[i] != '>' {
			i++
		}
		attrName := lower[nameStart:i]
		for i < len(lower) && (lower[i] == ' ' || lower[i] == '\t' || lower[i] == '\r' || lower[i] == '\n') {
			i++
		}
		var attrVal string
		if i < len(lower) && lower[i] == '=' {
			i++
			for i < len(lower) && (lower[i] == ' ' || lower[i] == '\t' || lower[i] == '\r' || lower[i] == '\n') {
				i++
			}
			if i < len(tag) && (tag[i] == '"' || tag[i] == '\'') {
				q := tag[i]
				i++
				valStart := i
				for i < len(tag) && tag[i] != q {
					i++
				}
				attrVal = tag[valStart:i]
				if i < len(tag) {
					i++
				}
			} else {
				valStart := i
				for i < len(tag) && tag[i] != ' ' && tag[i] != '\t' && tag[i] != '\r' && tag[i] != '\n' && tag[i] != '>' {
					i++
				}
				attrVal = tag[valStart:i]
			}
		}
		if attrName == "src" {
			return isAllowedCommentImageURL(attrVal)
		}
	}
	return false
}

func sanitizeMarkdownComment(input string) string {
	return SanitizeMarkdownComment(input)
}

func formatCommentBody(f models.CodeFinding) string {
	return SanitizeMarkdownComment(FormatRichInlineComment(f, false))
}
