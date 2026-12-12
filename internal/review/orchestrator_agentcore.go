// Copyright (c) ScanDrix Authors. All rights reserved.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).

package review

import (
	"context"
	"fmt"
	"strings"

	"github.com/scandrix/backend/internal/agentharness/contracts"
	agentSkills "github.com/scandrix/backend/internal/agents/skills"
	"github.com/scandrix/backend/internal/llm"
	"github.com/scandrix/backend/internal/llm/tokens"
	"github.com/scandrix/backend/internal/review/agentcore"
	"github.com/scandrix/backend/internal/review/diff"
	"github.com/scandrix/backend/internal/review/suggestdiff"
	sandboxContracts "github.com/scandrix/backend/internal/sandbox/contracts"
)

// AgentRunnerFactory constructs a slot- and sovereignty-aware AgentRunner for a review request.
type AgentRunnerFactory func(llmReq llm.ReviewRequest, zeroRetention bool) (contracts.AgentRunner, string, error)

// ResolveDefaultSkillsDir resolves the skills root directory from explicit config, env,
// working directory, ancestor directories, or standard container locations.
func ResolveDefaultSkillsDir() string {
	return agentSkills.ResolveSkillsDir("")
}

// NewSlotAgentRunnerFactory returns a factory that resolves the workspace's active
// BYOK/sovereignty-aware model slot and constructs the matching AgentRunner.
func NewSlotAgentRunnerFactory(gw *llm.Gateway) AgentRunnerFactory {
	return func(llmReq llm.ReviewRequest, zeroRetention bool) (contracts.AgentRunner, string, error) {
		if gw == nil || gw.Engine() == nil {
			return nil, "", fmt.Errorf("llm gateway engine unavailable")
		}
		slot, err := gw.ResolveReviewSlot(llmReq)
		if err != nil || slot == nil {
			return nil, "", fmt.Errorf("failed resolving review model slot: %w", err)
		}
		r, err := gw.Engine().BuildAgentRunnerWithOptions(*slot, zeroRetention)
		if err != nil {
			return nil, "", err
		}
		return r, slot.Model, nil
	}
}

func (o *Orchestrator) resolveAgentRunnerForReview(
	llmReq llm.ReviewRequest,
	zeroRetention bool,
) (contracts.AgentRunner, string, error) {
	if o != nil && o.agentRunner != nil {
		modelName := strings.TrimSpace(llmReq.Model)
		if modelName == "" {
			modelName = "custom-agent-runner"
		}
		return o.agentRunner, modelName, nil
	}
	if o != nil && o.agentRunnerFactory != nil {
		return o.agentRunnerFactory(llmReq, zeroRetention)
	}
	return NewSlotAgentRunnerFactory(func() *llm.Gateway {
		if o == nil {
			return nil
		}
		return o.llmGateway
	}())(llmReq, zeroRetention)
}

func (o *Orchestrator) runAgentCoreReview(
	ctx context.Context,
	task ExecutionTask,
	patches []*diff.FilePatch,
	llmReq llm.ReviewRequest,
	resolved resolvedReviewGuidance,
	sandboxHandle sandboxContracts.SandboxInstance,
) (*llm.ReviewResponse, error) {
	zeroRetention := llmReq.Sovereignty != nil && llmReq.Sovereignty.ZeroDiffRetention
	agentRunner, modelName, err := o.resolveAgentRunnerForReview(llmReq, zeroRetention)
	if err != nil {
		return nil, err
	}

	changedFiles := convertPatchesToAgentCoreFiles(patches)
	if len(changedFiles) == 0 {
		return nil, fmt.Errorf("no changed files in PR diff")
	}

	repoFS := NewOrchestratorRepositoryFS(
		sandboxHandle,
		o.resolveFileFetchAdapter(ctx, task),
		task.RepoNamespace,
		task.HeadSHA,
		patches,
	)

	var sysPrompt strings.Builder
	sysPrompt.WriteString("Inspect changed PR hunks carefully using gitDiff, readFile, grep, getCallers, and loadSkill before calling submitResult.\n")
	if strings.TrimSpace(resolved.CombinedPromptRules) != "" {
		sysPrompt.WriteString("\nActive Drixy Rules and Security Guidance:\n")
		sysPrompt.WriteString(resolved.CombinedPromptRules)
	}

	var userPrompt strings.Builder
	fmt.Fprintf(&userPrompt, "Repository: %s\nPull Request #%d: %s\n\nChanged files (%d):\n",
		task.RepoNamespace, task.PullNumber, task.Title, len(changedFiles))
	for _, cf := range changedFiles {
		fmt.Fprintf(&userPrompt, "- %s (+%d/-%d)\n", cf.Filename, cf.Additions, cf.Deletions)
	}

	cfg := agentcore.DefaultMultiAgentReviewConfig()
	enableVerifier := o.resolveReviewFeatureFlags(ctx, task.WorkspaceID).AgentcoreVerifier
	orch := agentcore.NewMultiAgentReviewOrchestrator(cfg)

	report, err := orch.ExecuteMultiAgentReviewWithTelemetry(
		ctx,
		agentRunner,
		agentcore.ReviewAgentInput{
			PRNumber:       task.PullNumber,
			RepositoryName: task.RepoNamespace,
			SystemPrompt:   sysPrompt.String(),
			UserPrompt:     userPrompt.String(),
			ChangedFiles:   changedFiles,
			FS:             repoFS,
			EnableVerify:   enableVerifier,
			OutlineFirst:   true,
			SkillsDir:      o.skillsDir,
		},
		contracts.ToolContext{
			RunID:   task.ReviewID.String(),
			Context: ctx,
		},
	)
	if err != nil {
		return nil, err
	}
	suggestions := report.Findings

	candidates := make([]llm.CandidateFindingJSON, 0, len(suggestions))
	for _, s := range suggestions {
		sev := strings.ToUpper(strings.TrimSpace(s.Severity))
		switch sev {
		case "CRITICAL", "HIGH", "MEDIUM", "LOW", "INFO":
		default:
			sev = "MEDIUM"
		}
		cat := strings.TrimSpace(s.Label)
		if cat == "" {
			cat = "security"
		}
		startLine := s.RelevantLinesStart
		if startLine < 0 {
			startLine = 0
		}
		endLine := s.RelevantLinesEnd
		if endLine < startLine {
			endLine = startLine
		}
		title := strings.TrimSpace(s.OneSentenceSummary)
		if title == "" {
			title = strings.TrimSpace(s.SuggestionContent)
			if len(title) > 96 {
				title = title[:93] + "..."
			}
		}
		suggDiff := ""
		if strings.TrimSpace(s.ExistingCode) != "" && strings.TrimSpace(s.ImprovedCode) != "" {
			suggDiff = suggestdiff.RenderUnifiedDiff(s.ExistingCode, s.ImprovedCode, s.RelevantFile)
		}
		candidates = append(candidates, llm.CandidateFindingJSON{
			FilePath:      s.RelevantFile,
			StartLine:     startLine,
			EndLine:       endLine,
			Severity:      sev,
			Category:      cat,
			Title:         title,
			Description:   s.SuggestionContent,
			Remediation:   s.ImprovedCode,
			SuggestedDiff: suggDiff,
			ExistingCode:  s.ExistingCode,
			Confidence:    confidenceToLabel(s.Confidence),
			Blocking:      sev == "CRITICAL" || sev == "HIGH",
		})
	}

	summary := fmt.Sprintf("Agentic multi-pass review inspected %d file(s)", len(changedFiles))
	if len(candidates) == 0 {
		summary += "; no actionable issues reported after inspection."
	} else {
		summary += fmt.Sprintf("; surfaced %d verified finding(s).", len(candidates))
	}

	return &llm.ReviewResponse{
		Summary:       summary,
		ReviewVerdict: verdictFromCandidates(candidates),
		Findings:      candidates,
		Usage: tokens.TokenUsage{
			InputTokens:           report.Usage.InputTokens,
			OutputTokens:          report.Usage.OutputTokens,
			OutputReasoningTokens: report.Usage.ReasoningTokens,
			CacheReadTokens:       report.Usage.CacheReadTokens,
			CacheWriteTokens:      report.Usage.CacheWriteTokens,
			TotalTokens:           report.Usage.Total(),
		},
		Model:           modelName,
		SemanticSkipped: report.ProvidersExecuted == 0,
		Coverage: &llm.ReviewCoverageMeta{
			TotalTargets:   report.CoverageSummary.TotalTargets,
			TouchedTargets: report.CoverageSummary.TouchedTargets,
			PendingFiles:   report.CoverageSummary.PendingFiles,
			LowCoverage:    report.LowCoverage,
		},
	}, nil
}

func convertPatchesToAgentCoreFiles(patches []*diff.FilePatch) []agentcore.ChangedFile {
	out := make([]agentcore.ChangedFile, 0, len(patches))
	for _, p := range patches {
		if p == nil {
			continue
		}
		path := p.NewPath
		if path == "" {
			path = p.OldPath
		}
		hunks := make([]agentcore.DiffHunk, 0, len(p.Hunks))
		for _, h := range p.Hunks {
			hunks = append(hunks, agentcore.DiffHunk{
				OldStart: h.OldStart,
				OldLines: h.OldLines,
				NewStart: h.NewStart,
				NewLines: h.NewLines,
				Header:   h.Header,
			})
		}
		out = append(out, agentcore.ChangedFile{
			Filename:  path,
			Patch:     diff.FormatPatchText(p),
			Hunks:     hunks,
			Additions: p.Additions,
			Deletions: p.Deletions,
		})
	}
	return out
}

func confidenceToLabel(score float64) string {
	switch {
	case score >= 0.8:
		return "HIGH"
	case score >= 0.5:
		return "MEDIUM"
	case score > 0:
		return "LOW"
	default:
		return ""
	}
}

func verdictFromCandidates(candidates []llm.CandidateFindingJSON) string {
	for _, c := range candidates {
		s := strings.ToUpper(strings.TrimSpace(c.Severity))
		if s == "CRITICAL" || s == "HIGH" || c.Blocking {
			return "REQUEST_CHANGES"
		}
	}
	return "COMMENT"
}
