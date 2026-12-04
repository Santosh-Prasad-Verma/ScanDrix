package review

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/analytics/pricing"
	"github.com/scandrix/backend/internal/config"
	"github.com/scandrix/backend/internal/llm"
	"github.com/scandrix/backend/internal/llm/byok"
	"github.com/scandrix/backend/internal/review/diff"
	"github.com/scandrix/backend/internal/review/grouping"
	"github.com/scandrix/backend/internal/review/priority"
	"github.com/scandrix/backend/internal/sandbox/contracts"
	"github.com/scandrix/backend/internal/sandbox/verifier"
	"github.com/scandrix/backend/pkg/models"
)

const maxDiffBytesForLLM = 250 * 1024

type aiSynthesisOutcome struct {
	failed        bool
	errorMsg      string
	summary       string
	positives     []string
	diffTruncated bool
	findings      []models.CodeFinding
}

func (o *Orchestrator) runAISynthesisStage(
	ctx context.Context,
	task ExecutionTask,
	settings models.RepositoryReviewSettings,
	sovereigntyPolicy *llm.SovereigntyPolicy,
	patches []*diff.FilePatch,
	scoredFiles []priority.ScoredFileChange,
	patchMap map[string]*diff.FilePatch,
) aiSynthesisOutcome {
	var out aiSynthesisOutcome
	if o.llmGateway == nil || len(task.RawDiff) == 0 {
		return out
	}

	if o.streamHub != nil {
		o.streamHub.Broadcast(task.ReviewID, "stage_started", "AI_SYNTHESIS", nil)
	}

	diffForLLM := task.RawDiff
	allFilePaths := make([]string, 0, len(scoredFiles))
	for _, sf := range scoredFiles {
		allFilePaths = append(allFilePaths, sf.FilePath)
	}
	est := grouping.EstimateReview(allFilePaths, len(diffForLLM))
	slog.Info("Pre-flight review token estimation", "files", est.Files, "estimated_tokens", est.TotalTokens, "summary", est.String())

	if len(diffForLLM) > maxDiffBytesForLLM {
		diffForLLM, out.diffTruncated = buildPrioritizedDiffWindow(diffForLLM, scoredFiles, patchMap)
	}

	llmReq := llm.ReviewRequest{
		WorkspaceID:   task.WorkspaceID,
		RepoNamespace: task.RepoNamespace,
		PullTitle:     task.Title,
		DiffContent:   diffForLLM,
		CustomRules:   task.CustomRules,
		Model:         settings.ModelOverride,
		IsTrial:       o.resolveTrialStatus(ctx, task),
		Sovereignty:   sovereigntyPolicy,
	}
	o.populateBYOKCredentials(ctx, task.WorkspaceID, &llmReq)

	var aiResp *llm.ReviewResponse
	var err error
	if config.LoadExperimentalFlags().MultiAgentReview {
		aiResp, err = o.runMultiAgentSpecialistReview(ctx, task, patches, llmReq)
		if err != nil {
			slog.Warn("Multi-agent specialist review fell back to gateway diff synthesis", "review_id", task.ReviewID, "error", err)
			aiResp, err = o.llmGateway.AnalyzeDiff(ctx, llmReq)
		}
	} else {
		aiResp, err = o.llmGateway.AnalyzeDiff(ctx, llmReq)
	}

	if err != nil {
		out.failed = true
		classified := llm.ClassifyLLMError(err, 0)
		out.errorMsg = classified.BuildReviewErrorMessage()
		slog.Error("AI review synthesis failed", "review_id", task.ReviewID, "error", err, "diagnostics", out.errorMsg)
		if o.streamHub != nil {
			o.streamHub.Broadcast(task.ReviewID, "stage_failed", "AI_SYNTHESIS", map[string]string{"error": out.errorMsg})
		}
		return out
	}

	if aiResp != nil {
		out.summary = aiResp.Summary
		out.positives = aiResp.PositiveObservations
		o.recordSynthesisTokenUsage(ctx, task, aiResp)
		out.findings = candidateFindingsToModels(task, aiResp.Findings)
		slog.Info("AI synthesis completed", "ai_findings", len(aiResp.Findings))
	}
	return out
}

func buildPrioritizedDiffWindow(rawDiff string, scoredFiles []priority.ScoredFileChange, patchMap map[string]*diff.FilePatch) (string, bool) {
	var b strings.Builder
	truncated := false
	for _, sf := range scoredFiles {
		p, ok := patchMap[sf.FilePath]
		if !ok {
			continue
		}
		var patchBuf strings.Builder
		patchBuf.WriteString(fmt.Sprintf("diff --git a/%s b/%s\n", p.OldPath, p.NewPath))
		for _, h := range p.Hunks {
			patchBuf.WriteString(h.Header + "\n")
			for _, line := range h.Lines {
				prefix := " "
				if line.Type == diff.LineAddition {
					prefix = "+"
				} else if line.Type == diff.LineDeletion {
					prefix = "-"
				}
				patchBuf.WriteString(prefix + line.Content + "\n")
			}
		}
		if b.Len()+patchBuf.Len() > maxDiffBytesForLLM {
			truncated = true
			break
		}
		b.WriteString(patchBuf.String())
	}
	if b.Len() > 0 {
		return b.String() + "\n\n[... Diff truncated by ScanDrix: prioritized high blast-radius files within 250KB threshold ...]\n", truncated
	}
	return rawDiff[:maxDiffBytesForLLM] + "\n\n[... Diff truncated by ScanDrix: exceeded 250KB context threshold ...]\n", true
}

func (o *Orchestrator) resolveTrialStatus(ctx context.Context, task ExecutionTask) bool {
	if task.IsTrial {
		return true
	}
	if o.repo == nil || task.WorkspaceID == uuid.Nil {
		return false
	}
	if onTrial, tErr := o.repo.HasActiveWorkspaceTrial(ctx, task.WorkspaceID); tErr == nil && onTrial {
		return true
	}
	if pd, pErr := o.repo.GetWorkspacePlanDetails(ctx, task.WorkspaceID); pErr == nil && pd != nil &&
		strings.Contains(strings.ToUpper(pd.SubscriptionStatus), "TRIAL") {
		return true
	}
	return false
}

func (o *Orchestrator) populateBYOKCredentials(ctx context.Context, wsID uuid.UUID, llmReq *llm.ReviewRequest) {
	if o.repo == nil {
		return
	}
	if param, err := o.repo.GetOrganizationParameter(ctx, wsID, "byok_config"); err == nil && param != nil {
		if migrated, err := byok.MigrateLegacyToV2(param.ConfigValue); err == nil && migrated != nil && len(migrated.Models) > 0 {
			llmReq.BYOKConfig = migrated
			return
		}
	}
	if tok, _ := o.repo.GetDecryptedIntegrationToken(ctx, wsID, models.SCMProvider("anthropic")); tok != "" {
		llmReq.BYOKAnthropicKey = tok
	}
	if tok, _ := o.repo.GetDecryptedIntegrationToken(ctx, wsID, models.SCMProvider("openai")); tok != "" {
		llmReq.BYOKOpenAIKey = tok
	}
	if tok, _ := o.repo.GetDecryptedIntegrationToken(ctx, wsID, models.SCMProvider("gemini")); tok != "" {
		llmReq.BYOKGeminiKey = tok
	}
	if tok, _ := o.repo.GetDecryptedIntegrationToken(ctx, wsID, models.SCMProvider("deepseek")); tok != "" {
		llmReq.BYOKDeepSeekKey = tok
	}
	if tok, _ := o.repo.GetDecryptedIntegrationToken(ctx, wsID, models.SCMProvider("openrouter")); tok != "" {
		llmReq.BYOKOpenRouterKey = tok
	}
}

func (o *Orchestrator) recordSynthesisTokenUsage(ctx context.Context, task ExecutionTask, aiResp *llm.ReviewResponse) {
	if o.repo == nil || aiResp.Usage.Total() <= 0 {
		return
	}
	calc := pricing.NewModelCostCalculator(pricing.NewPricingResolver(pricing.NewTokenPricingCatalog()))
	costUSD, _ := calc.TotalCost(ctx, []pricing.CostUsageRow{{
		Model:  aiResp.Model,
		Input:  int64(aiResp.Usage.InputTokens),
		Output: int64(aiResp.Usage.OutputTokens),
	}}, nil)
	revID := task.ReviewID
	if err := o.repo.RecordTokenUsage(ctx, task.WorkspaceID, &revID, int64(aiResp.Usage.InputTokens), int64(aiResp.Usage.OutputTokens), costUSD); err != nil {
		slog.Error("Failed to record review token usage", "review_id", task.ReviewID, "error", err)
	}
}

func verifyFindingsInSandbox(ctx context.Context, sandboxHandle contracts.SandboxInstance, findings []models.CodeFinding) []models.CodeFinding {
	sv := verifier.NewSuggestionVerifier()
	ev := verifier.NewExploitVerifier()
	verifiedFindings := make([]models.CodeFinding, 0, len(findings))

	for _, f := range findings {
		if f.SuggestedDiff == "" || f.FilePath == "" || f.Remediation == "" {
			verifiedFindings = append(verifiedFindings, f)
			continue
		}
		res, err := sv.VerifyAndRepair(ctx, sandboxHandle, f.FilePath, f.Remediation, nil)
		if err != nil || res == nil {
			verifiedFindings = append(verifiedFindings, f)
			continue
		}
		if !res.Verified {
			slog.Warn("Dropping unverified code finding that broke compilation in sandbox",
				"file", f.FilePath, "status", res.Status, "error", res.ErrorMessage)
			continue
		}
		f.Description += "\n\n> 🛡️ **Verified in MicroVM Sandbox:** Compilation and syntax checks passed cleanly without regressions."
		if f.Category == "security" {
			attachExploitVerificationNote(ctx, ev, sandboxHandle, &f)
		}
		verifiedFindings = append(verifiedFindings, f)
	}
	return verifiedFindings
}

func attachExploitVerificationNote(ctx context.Context, ev *verifier.ExploitVerifier, sandboxHandle contracts.SandboxInstance, f *models.CodeFinding) {
	var vulnType verifier.VulnerabilityType
	titleLower := strings.ToLower(f.Title)
	switch {
	case strings.Contains(titleLower, "sql"):
		vulnType = verifier.VulnSQLInjection
	case strings.Contains(titleLower, "command") || strings.Contains(titleLower, "exec"):
		vulnType = verifier.VulnCommandInjection
	case strings.Contains(titleLower, "path") || strings.Contains(titleLower, "traversal"):
		vulnType = verifier.VulnPathTraversal
	case strings.Contains(titleLower, "log") || strings.Contains(titleLower, "secret"):
		vulnType = verifier.VulnInsecureLogging
	case strings.Contains(titleLower, "ssrf"):
		vulnType = verifier.VulnSSRF
	}
	if vulnType == "" {
		return
	}
	evReport, evErr := ev.VerifyExploitAndFix(ctx, sandboxHandle, verifier.ExploitFinding{
		ID:             f.ID.String(),
		Type:           vulnType,
		FilePath:       f.FilePath,
		LineNumber:     f.StartLine,
		VulnerableCode: f.Description,
		SuggestedFix:   f.Remediation,
		Description:    f.Title,
	})
	if evErr == nil && evReport != nil && evReport.PostFixNeutralized {
		f.Description += fmt.Sprintf("\n\n> 🎯 **ScanDrix Dynamic Exploit Verified:** Exploit neutralized in sandbox (Confidence: %.0f%%). %s", evReport.ConfidenceScore*100, evReport.Summary)
	}
}
