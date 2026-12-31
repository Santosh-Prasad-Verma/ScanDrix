package review

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	harnessContracts "github.com/scandrix/backend/internal/agentharness/contracts"
	"github.com/scandrix/backend/internal/analytics/pricing"
	"github.com/scandrix/backend/internal/config"
	"github.com/scandrix/backend/internal/enterprise/license"
	"github.com/scandrix/backend/internal/llm"
	"github.com/scandrix/backend/internal/llm/byok"
	"github.com/scandrix/backend/internal/llm/contextwin"
	"github.com/scandrix/backend/internal/llm/tokens"
	"github.com/scandrix/backend/internal/review/agentcore"
	"github.com/scandrix/backend/internal/review/behavior"
	"github.com/scandrix/backend/internal/review/diff"
	"github.com/scandrix/backend/internal/review/docdiscovery"
	"github.com/scandrix/backend/internal/review/grouping"
	"github.com/scandrix/backend/internal/review/priority"
	"github.com/scandrix/backend/internal/sandbox/contracts"
	"github.com/scandrix/backend/internal/sandbox/verifier"
	"github.com/scandrix/backend/pkg/models"
)

const (
	minDiffBytesForLLM     = 250 * 1024
	defaultDiffBytesForLLM = 1024 * 1024
	maxDiffBytesCapForLLM  = 4 * 1024 * 1024
)

func resolveMaxDiffBytesForLLM(modelName string) int {
	if raw := strings.TrimSpace(os.Getenv("SCANDRIX_MAX_DIFF_BYTES")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n >= 64*1024 {
			return n
		}
	}
	if ctxTokens := contextwin.ResolveContextWindow(0, modelName); ctxTokens > 0 {
		// Reserve ~45% of context for system prompts, rules, tool traces, and output.
		budget := (ctxTokens * 55 / 100) * 3
		if budget < minDiffBytesForLLM {
			return minDiffBytesForLLM
		}
		if budget > maxDiffBytesCapForLLM {
			return maxDiffBytesCapForLLM
		}
		return budget
	}
	return defaultDiffBytesForLLM
}

func formatDiffBudgetLabel(bytes int) string {
	if bytes <= 0 {
		bytes = defaultDiffBytesForLLM
	}
	if bytes >= 1024*1024 {
		mb := float64(bytes) / float64(1024*1024)
		if mb == float64(int(mb)) {
			return fmt.Sprintf("%dMB", int(mb))
		}
		return fmt.Sprintf("%.1fMB", mb)
	}
	return fmt.Sprintf("%dKB", bytes/1024)
}

type aiSynthesisOutcome struct {
	failed             bool
	errorMsg           string
	summary            string
	positives          []string
	diffTruncated      bool
	diffBudgetBytes    int
	findings           []models.CodeFinding
	behavior           *behavior.BehaviorAnalysis
	semanticRan        bool
	modelUsed          string
	coverageChecked    bool
	lowCoverage        bool
	sandboxUnavailable bool
	sandboxVerified    bool
	totalTargets       int
	touchedTargets     int
	pendingFiles       []string
	heuristicVerifier  harnessContracts.Verifier[agentcore.FinderSuggestion]
	verifierModelUsed  string
}

func (o *Orchestrator) runAISynthesisStage(
	ctx context.Context,
	task ExecutionTask,
	settings models.RepositoryReviewSettings,
	sovereigntyPolicy *llm.SovereigntyPolicy,
	patches []*diff.FilePatch,
	scoredFiles []priority.ScoredFileChange,
	patchMap map[string]*diff.FilePatch,
	resolved resolvedReviewGuidance,
	sandboxHandle contracts.SandboxInstance,
) aiSynthesisOutcome {
	var out aiSynthesisOutcome
	if o.llmGateway == nil && o.agentRunner == nil {
		// Deterministic-only mode: the AST behavior pass can still run without an
		// LLM. If it yields nothing either, a real review must not be presented as
		// clean: nothing inspected the change at all.
		if len(patches) > 0 && !isBehaviorSummaryDisabled() {
			out.behavior = o.runBehaviorAnalysisPass(ctx, task, patches, llm.ReviewRequest{
				WorkspaceID:   task.WorkspaceID,
				RepoNamespace: task.RepoNamespace,
				PullTitle:     task.Title,
				Sovereignty:   sovereigntyPolicy,
			}, sandboxHandle, o.behaviorPromptFn != nil)
		}
		if !settings.DryRunEnabled && out.behavior == nil {
			out.failed = true
			out.errorMsg = "AI review engine is not configured; refusing to auto-approve without semantic analysis."
		}
		return out
	}
	if len(task.RawDiff) == 0 {
		if len(patches) > 0 && !isBehaviorSummaryDisabled() {
			out.behavior = o.runBehaviorAnalysisPass(ctx, task, patches, llm.ReviewRequest{
				WorkspaceID:   task.WorkspaceID,
				RepoNamespace: task.RepoNamespace,
				PullTitle:     task.Title,
				Sovereignty:   sovereigntyPolicy,
			}, sandboxHandle, o.behaviorPromptFn != nil)
		}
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

	customRules := task.CustomRules
	if o.docSearchSvc != nil {
		if groundedDocs := o.retrieveGroundedDocsForReview(ctx, task, patches); groundedDocs != "" {
			if strings.TrimSpace(customRules) != "" {
				customRules = customRules + "\n\n" + groundedDocs
			} else {
				customRules = groundedDocs
			}
		}
	}

	isTrial := o.resolveTrialStatus(ctx, task)
	llmReq := llm.ReviewRequest{
		WorkspaceID:   task.WorkspaceID,
		RepoNamespace: task.RepoNamespace,
		PullTitle:     task.Title,
		DiffContent:   diffForLLM,
		CustomRules:   customRules,
		Model:         settings.ModelOverride,
		IsTrial:       isTrial,
		RequireBYOK:   o.shouldRequireBYOKForCloudCommunity(ctx, task.WorkspaceID, isTrial),
		Sovereignty:   sovereigntyPolicy,
	}
	o.populateBYOKCredentials(ctx, task.WorkspaceID, &llmReq)

	budgetBytes := resolveMaxDiffBytesForLLM(llmReq.Model)
	out.diffBudgetBytes = budgetBytes
	if len(diffForLLM) > budgetBytes {
		diffForLLM, out.diffTruncated = buildPrioritizedDiffWindow(diffForLLM, scoredFiles, patchMap, budgetBytes)
		llmReq.DiffContent = diffForLLM
	}

	// Run factual behavior & caller impact pass IN PARALLEL with AI review synthesis
	// (OCR workflow/run.go pattern) so factual behavior tracking never blocks defect review.
	var (
		behaviorWG     sync.WaitGroup
		behaviorResult *behavior.BehaviorAnalysis
	)
	if len(patches) > 0 && !isBehaviorSummaryDisabled() {
		behaviorWG.Add(1)
		reqSnapshot := llmReq
		go func() {
			defer behaviorWG.Done()
			behaviorResult = o.runBehaviorAnalysisPass(ctx, task, patches, reqSnapshot, sandboxHandle, true)
		}()
	}

	var aiResp *llm.ReviewResponse
	var err error
	flags := o.resolveReviewFeatureFlags(ctx, task.WorkspaceID)
	switch {
	case o.agentRunner != nil || flags.AgenticReview:
		var hv harnessContracts.Verifier[agentcore.FinderSuggestion]
		var vm string
		aiResp, hv, vm, err = o.runAgentCoreReview(ctx, task, patches, llmReq, resolved, sandboxHandle)
		if err == nil {
			out.heuristicVerifier = hv
			out.verifierModelUsed = vm
		} else if o.llmGateway != nil {
			slog.Warn("AgentCore PR review fell back to specialist/gateway synthesis", "review_id", task.ReviewID, "error", err)
			if flags.MultiAgentReview {
				aiResp, err = o.runMultiAgentSpecialistReview(ctx, task, patches, llmReq, resolved)
			}
			if err != nil || !flags.MultiAgentReview {
				aiResp, err = o.llmGateway.AnalyzeDiff(ctx, llmReq)
			}
		}
	case flags.MultiAgentReview:
		aiResp, err = o.runMultiAgentSpecialistReview(ctx, task, patches, llmReq, resolved)
		if err != nil && o.llmGateway != nil {
			slog.Warn("Multi-agent specialist review fell back to gateway diff synthesis", "review_id", task.ReviewID, "error", err)
			aiResp, err = o.llmGateway.AnalyzeDiff(ctx, llmReq)
		}
	default:
		aiResp, err = o.llmGateway.AnalyzeDiff(ctx, llmReq)
	}

	behaviorWG.Wait()
	out.behavior = behaviorResult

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
		out.semanticRan = !aiResp.SemanticSkipped
		out.modelUsed = strings.TrimSpace(aiResp.Model)
		if aiResp.Coverage != nil {
			out.coverageChecked = true
			out.lowCoverage = aiResp.Coverage.LowCoverage
			out.totalTargets = aiResp.Coverage.TotalTargets
			out.touchedTargets = aiResp.Coverage.TouchedTargets
			out.pendingFiles = append([]string(nil), aiResp.Coverage.PendingFiles...)
		} else if out.semanticRan {
			out.totalTargets = len(patches)
			out.touchedTargets = len(patches)
		}
		o.recordSynthesisTokenUsage(ctx, task, aiResp)
		out.findings = candidateFindingsToModels(task, aiResp.Findings)
		if o.severityClassifierFn != nil && len(out.findings) > 0 {
			out.findings = ReclassifyFindingsSeverity(ctx, out.findings, o.severityClassifierFn)
		}
		slog.Info("AI synthesis completed", "ai_findings", len(aiResp.Findings), "semantic_ran", out.semanticRan, "low_coverage", out.lowCoverage)
	}
	return out
}

func isBehaviorSummaryDisabled() bool {
	val := strings.TrimSpace(os.Getenv("SCANDRIX_BEHAVIOR_SUMMARY_ENABLED"))
	return strings.EqualFold(val, "false") || val == "0"
}

func (o *Orchestrator) runBehaviorAnalysisPass(
	ctx context.Context,
	task ExecutionTask,
	patches []*diff.FilePatch,
	llmReq llm.ReviewRequest,
	sandboxHandle contracts.SandboxInstance,
	allowLLM bool,
) *behavior.BehaviorAnalysis {
	if len(patches) == 0 || isBehaviorSummaryDisabled() {
		return nil
	}
	repoFS := NewOrchestratorRepositoryFS(
		sandboxHandle,
		o.resolveFileFetchAdapter(ctx, task),
		task.RepoNamespace,
		task.HeadSHA,
		patches,
	)

	var execFn behavior.PromptBehaviorFunc
	flags := o.resolveReviewFeatureFlags(ctx, task.WorkspaceID)
	if allowLLM && o.behaviorPromptFn != nil {
		execFn = o.behaviorPromptFn
	} else if allowLLM && flags.BehaviorLLM && o.llmGateway != nil {
		gw := o.llmGateway
		reqCopy := llmReq
		execFn = func(callCtx context.Context, systemPrompt, userPrompt string, maxOutputTokens int, out *behavior.LLMStructuredOutput) (int64, int64, error) {
			prompt := userPrompt + fmt.Sprintf(
				"\n\nRespond ONLY with valid JSON (under %d tokens) matching fields: "+
					`{"executiveSummary":"...","runtimeChanges":[{"area":"...","summary":"...","entryPoints":["..."],"citedObservationIds":["obs-000001"]}],"callerImpactNotes":[{"symbol":"...","definedIn":"...","impact":"low|medium|high|breaking","riskAssessment":"..."}],"breakingRisks":["..."],"declaredCompletion":"complete|partial|unknown"}.`,
				maxOutputTokens,
			)
			raw, usage, modelUsed, err := gw.RunSpecialistPrompt(callCtx, reqCopy, systemPrompt, prompt)
			if err != nil {
				return int64(usage.InputTokens), int64(usage.OutputTokens), err
			}
			jsonPayload := extractBehaviorJSONObject(raw)
			if jsonPayload == "" {
				return int64(usage.InputTokens), int64(usage.OutputTokens), fmt.Errorf("behavior LLM response did not contain JSON object")
			}
			if uErr := json.Unmarshal([]byte(jsonPayload), out); uErr != nil {
				return int64(usage.InputTokens), int64(usage.OutputTokens), fmt.Errorf("behavior LLM JSON parse failed: %w", uErr)
			}
			if strings.TrimSpace(out.ExecutiveSummary) == "" && len(out.RuntimeChanges) == 0 {
				return int64(usage.InputTokens), int64(usage.OutputTokens), fmt.Errorf("behavior LLM returned empty behavioral summary")
			}
			o.recordSynthesisTokenUsage(callCtx, task, &llm.ReviewResponse{
				Model: modelUsed,
				Usage: tokens.TokenUsage{
					InputTokens:  usage.InputTokens,
					OutputTokens: usage.OutputTokens,
					TotalTokens:  usage.TotalTokens,
				},
			})
			return int64(usage.InputTokens), int64(usage.OutputTokens), nil
		}
	}

	res, err := behavior.Analyze(ctx, task.RepoNamespace, task.Title, patches, repoFS, behavior.AnalyzerConfig{}, execFn)
	if err != nil {
		slog.Warn("Behavior & impact summary pass failed", "review_id", task.ReviewID, "error", err)
		return nil
	}
	return res
}

func extractBehaviorJSONObject(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if start := strings.IndexByte(trimmed, '{'); start >= 0 {
		if end := strings.LastIndexByte(trimmed, '}'); end > start {
			return trimmed[start : end+1]
		}
	}
	return ""
}

type workspaceReviewFeatureOverrides struct {
	AgenticReview       *bool `json:"agenticReview,omitempty"`
	AgentcoreVerifier   *bool `json:"agentcoreVerifier,omitempty"`
	BehaviorLLM         *bool `json:"behaviorLlm,omitempty"`
	SupplyChainCooldown *bool `json:"supplyChainCooldown,omitempty"`
}

func (o *Orchestrator) resolveReviewFeatureFlags(ctx context.Context, wsID uuid.UUID) config.ExperimentalFlags {
	flags := config.LoadExperimentalFlags()
	if o == nil || o.orgParamReader == nil || wsID == uuid.Nil {
		return flags
	}
	param, err := o.orgParamReader.GetOrganizationParameter(ctx, wsID, "review_feature_flags")
	if err != nil || param == nil || len(param.ConfigValue) == 0 {
		return flags
	}
	var ov workspaceReviewFeatureOverrides
	if json.Unmarshal(param.ConfigValue, &ov) != nil {
		return flags
	}
	if ov.AgenticReview != nil {
		flags.AgenticReview = *ov.AgenticReview
	}
	if ov.AgentcoreVerifier != nil {
		flags.AgentcoreVerifier = *ov.AgentcoreVerifier
	}
	if ov.BehaviorLLM != nil {
		flags.BehaviorLLM = *ov.BehaviorLLM
	}
	return flags
}

func (o *Orchestrator) isSupplyChainCooldownEnabledForWorkspace(ctx context.Context, wsID uuid.UUID) bool {
	if o == nil || o.supplyChainChecker == nil {
		return false
	}
	if o.orgParamReader == nil || wsID == uuid.Nil {
		return true
	}
	param, err := o.orgParamReader.GetOrganizationParameter(ctx, wsID, "review_feature_flags")
	if err != nil || param == nil || len(param.ConfigValue) == 0 {
		return true
	}
	var ov workspaceReviewFeatureOverrides
	if json.Unmarshal(param.ConfigValue, &ov) == nil && ov.SupplyChainCooldown != nil {
		return *ov.SupplyChainCooldown
	}
	return true
}

func buildPrioritizedDiffWindow(rawDiff string, scoredFiles []priority.ScoredFileChange, patchMap map[string]*diff.FilePatch, budgetBytes int) (string, bool) {
	if budgetBytes <= 0 {
		budgetBytes = defaultDiffBytesForLLM
	}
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
		if b.Len()+patchBuf.Len() > budgetBytes {
			truncated = true
			break
		}
		b.WriteString(patchBuf.String())
	}
	label := formatDiffBudgetLabel(budgetBytes)
	if b.Len() > 0 {
		return b.String() + fmt.Sprintf("\n\n[... Diff truncated by ScanDrix: prioritized high blast-radius files within %s threshold ...]\n", label), truncated
	}
	return rawDiff[:budgetBytes] + fmt.Sprintf("\n\n[... Diff truncated by ScanDrix: exceeded %s context threshold ...]\n", label), true
}

func (o *Orchestrator) shouldRequireBYOKForCloudCommunity(ctx context.Context, wsID uuid.UUID, isTrial bool) bool {
	if !license.IsCloudMode() || isTrial || o.repo == nil || wsID == uuid.Nil {
		return false
	}
	pd, err := o.repo.GetWorkspacePlanDetails(ctx, wsID)
	if err != nil || pd == nil {
		return true
	}
	isPaid := !pd.IsExpired &&
		!strings.EqualFold(pd.SubscriptionStatus, "EXPIRED") &&
		license.TierRank(license.LicenseTier(pd.PlanTier)) > 0
	return !isPaid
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
			migrated.WorkspaceID = wsID
			migrated.KMSRouter = o.repo.TenantKMSRouter()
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
		if f.FilePath == "" || (f.SuggestedDiff == "" && f.Remediation == "") {
			verifiedFindings = append(verifiedFindings, f)
			continue
		}
		candidateFix := strings.TrimSpace(f.Remediation)
		if candidateFix == "" {
			candidateFix = extractReplacementFromDiff(f.SuggestedDiff)
		}
		if candidateFix == "" {
			verifiedFindings = append(verifiedFindings, f)
			continue
		}
		var originalSrc string
		if origBytes, rErr := sandboxHandle.ReadFile(f.FilePath); rErr == nil {
			originalSrc = string(origBytes)
		}
		patchedFullSource := verifier.ApplyPatchToSource(originalSrc, f.ExistingCode, candidateFix)

		res, err := sv.VerifyAndRepair(ctx, sandboxHandle, f.FilePath, patchedFullSource, nil)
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
			attachExploitVerificationNote(ctx, ev, sandboxHandle, &f, patchedFullSource)
		}
		verifiedFindings = append(verifiedFindings, f)
	}
	return verifiedFindings
}

func extractReplacementFromDiff(rawDiff string) string {
	var added []string
	for _, line := range strings.Split(rawDiff, "\n") {
		if strings.HasPrefix(line, "+++") || strings.HasPrefix(line, "---") || strings.HasPrefix(line, "@@") || strings.HasPrefix(line, "diff --git ") {
			continue
		}
		if strings.HasPrefix(line, "+") {
			added = append(added, strings.TrimPrefix(line, "+"))
		}
	}
	return strings.TrimSpace(strings.Join(added, "\n"))
}

func attachExploitVerificationNote(ctx context.Context, ev *verifier.ExploitVerifier, sandboxHandle contracts.SandboxInstance, f *models.CodeFinding, patchedFullSource string) {
	var vulnType verifier.VulnerabilityType
	combinedLower := strings.ToLower(f.Title + " " + f.Description)
	switch {
	case strings.Contains(combinedLower, "sql"):
		vulnType = verifier.VulnSQLInjection
	case strings.Contains(combinedLower, "command") || strings.Contains(combinedLower, "exec") || strings.Contains(combinedLower, "cmdi") || strings.Contains(combinedLower, "shell"):
		vulnType = verifier.VulnCommandInjection
	case strings.Contains(combinedLower, "path") || strings.Contains(combinedLower, "traversal"):
		vulnType = verifier.VulnPathTraversal
	case strings.Contains(combinedLower, "log") || strings.Contains(combinedLower, "secret"):
		vulnType = verifier.VulnInsecureLogging
	case strings.Contains(combinedLower, "ssrf"):
		vulnType = verifier.VulnSSRF
	}
	if vulnType == "" {
		return
	}

	exploitInput := verifier.ExploitFinding{
		ID:             f.ID.String(),
		Type:           vulnType,
		FilePath:       f.FilePath,
		LineNumber:     f.StartLine,
		VulnerableCode: f.ExistingCode,
		SuggestedFix:   patchedFullSource,
		Description:    f.Title,
	}
	if exploitInput.VulnerableCode == "" {
		exploitInput.VulnerableCode = f.Description
	}
	if rp, rc, rcmd, ok := verifier.SynthesizeReproTest(ctx, sandboxHandle, exploitInput); ok {
		exploitInput.ReproTestPath = rp
		exploitInput.ReproTestCode = rc
		exploitInput.ReproCommand = rcmd
	}

	evReport, evErr := ev.VerifyExploitAndFix(ctx, sandboxHandle, exploitInput)
	if evErr == nil && evReport != nil && evReport.PostFixNeutralized {
		if evReport.ProofMethod == "dynamic_repro" && evReport.PreFixVulnerable {
			if f.Evidence == nil {
				f.Evidence = &models.FindingEvidence{}
			}
			f.Evidence.VerifierVerdict = "verified"
			if evReport.ConfidenceScore != nil {
				f.Description += fmt.Sprintf("\n\n> 🎯 **ScanDrix Proof-of-Bug & Proof-of-Fix Verified:** Reproducer failed pre-fix and passed post-fix in sandbox (Confidence: %.0f%%). %s", *evReport.ConfidenceScore*100, evReport.Summary)
			} else {
				f.Description += fmt.Sprintf("\n\n> 🎯 **ScanDrix Proof-of-Bug & Proof-of-Fix Verified:** Reproducer failed pre-fix and passed post-fix in sandbox. %s", evReport.Summary)
			}
		} else {
			f.Description += fmt.Sprintf("\n\n> 🔎 **ScanDrix Sandbox Pattern & Compile Check Passed:** Static pattern neutralized & build passed (no dynamic reproducer provided; confidence not scored). %s", evReport.Summary)
		}
	}
}

func (o *Orchestrator) retrieveGroundedDocsForReview(ctx context.Context, task ExecutionTask, patches []*diff.FilePatch) string {
	if o == nil || o.docSearchSvc == nil {
		return ""
	}
	parser := docdiscovery.NewManifestParser()
	planner := docdiscovery.NewDocQueryPlanner()
	var modifiedPackages []docdiscovery.PackageDependency
	for _, patch := range patches {
		targetPath := patch.NewPath
		if targetPath == "" {
			targetPath = patch.OldPath
		}
		if parser.IsSupportedManifest(targetPath) {
			if deps, err := parser.AnalyzeManifestDiff(patch); err == nil && len(deps) > 0 {
				modifiedPackages = append(modifiedPackages, deps...)
			}
		}
	}

	tasks := planner.PlanDocumentationQueries(patches, modifiedPackages)
	if len(tasks) == 0 {
		queryTitle := strings.TrimSpace(task.Title)
		if queryTitle == "" {
			queryTitle = strings.TrimSpace(task.RepoNamespace)
		}
		if queryTitle != "" {
			tasks = append(tasks, docdiscovery.DocQueryTask{
				PackageName: queryTitle,
				Query:       "security runbook ADR guidelines " + queryTitle,
				Priority:    1,
			})
		}
	}
	if len(tasks) == 0 {
		return ""
	}

	docCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	visibility := "private"
	if task.IsPrivateRepo != nil && !*task.IsPrivateRepo {
		visibility = "public"
	}
	if task.WorkspaceID != uuid.Nil {
		docCtx = docdiscovery.WithDocScope(docCtx, task.WorkspaceID.String(), visibility)
	}
	pack, err := o.docSearchSvc.ExecuteDocumentationPlan(docCtx, tasks, modifiedPackages)
	if err != nil || pack == nil || len(pack.Snippets) == 0 {
		return ""
	}
	return strings.TrimSpace(pack.FormatPromptSlice())
}
