// Copyright (c) ScanDrix Authors. All rights reserved.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).

package behavior

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/scandrix/backend/internal/review/agentcore"
	"github.com/scandrix/backend/internal/review/diff"
	revieworchestrator "github.com/scandrix/backend/internal/review/orchestrator"
)

// PromptBehaviorFunc executes the dedicated structured Behavior & Impact analysis prompt.
type PromptBehaviorFunc func(
	ctx context.Context,
	systemPrompt string,
	userPrompt string,
	maxOutputTokens int,
	out *LLMStructuredOutput,
) (inputTokens int64, outputTokens int64, err error)

// AnalyzerConfig controls scope limits and token budget for the Behavior & Impact pass.
type AnalyzerConfig struct {
	MaxTokensBudget int64
	MaxDiffChars    int
	MaxObservations int
}

const (
	defaultMaxDiffChars    = 28000
	defaultMaxObservations = 80
)

// Analyze runs the dedicated Behavior & Impact Summary pass separately from bug/vulnerability hunting.
// It extracts grounded diff scopes and AST call-graph impacts first, verifies any LLM citations against
// recorded observations, and falls back deterministically (marked ast_only) if LLM synthesis is unavailable.
func Analyze(
	ctx context.Context,
	repoNS, prTitle string,
	patches []*diff.FilePatch,
	fs agentcore.RepositoryFS,
	cfg AnalyzerConfig,
	execFn PromptBehaviorFunc,
) (*BehaviorAnalysis, error) {
	start := time.Now()
	if len(patches) == 0 {
		return &BehaviorAnalysis{
			Status:           "ast_only",
			ExecutiveSummary: "No file diffs detected in this pull request.",
			Markdown:         "No runtime behavior changes detected.",
			Duration:         time.Since(start),
		}, nil
	}

	maxDiffChars := cfg.MaxDiffChars
	if maxDiffChars <= 0 {
		maxDiffChars = defaultMaxDiffChars
	}
	maxObs := cfg.MaxObservations
	if maxObs <= 0 {
		maxObs = defaultMaxObservations
	}

	budget := NewRequestBudget(cfg.MaxTokensBudget)
	scope, callerImpacts, observations, contextBundle := prepareScopeAndObservations(
		ctx, patches, fs, maxDiffChars, maxObs,
	)

	analysis := &BehaviorAnalysis{
		Scope:         scope,
		CallerImpacts: callerImpacts,
		Observations:  observations,
	}

	sysPrompt := "You are ScanDrix's Runtime Behavior & Impact Analyst. Do NOT hunt for style nits or duplicate security bug lists. Instead, explain clearly: (1) what runtime behavior, API contracts, schemas, or configurations changed; (2) which upstream entry points or callers could be affected; (3) any breaking or rollout risks. Cite supporting observations using exact [[obs-NNNNNN]] IDs when referencing observed files/symbols."
	var userPrompt strings.Builder
	fmt.Fprintf(&userPrompt, "Repository: %s\nPull Request: %s\n\n%s", repoNS, prTitle, contextBundle)

	promptTokens := EstimateTokens(sysPrompt) + EstimateTokens(userPrompt.String())
	maxOutTokens := 1400

	if execFn == nil {
		analysis.Status = "ast_only"
		analysis.UnavailableReason = "behavior_llm_unconfigured"
		analysis.DeclaredCompletion = "partial"
		finalizeDeterministicBehavior(analysis)
		analysis.Duration = time.Since(start)
		return analysis, nil
	}
	if !budget.CanAfford(promptTokens + int64(maxOutTokens)) {
		analysis.Status = "budget_exhausted"
		analysis.UnavailableReason = "token_budget_exhausted"
		analysis.DeclaredCompletion = "partial"
		analysis.Warnings = append(analysis.Warnings, fmt.Sprintf("Skipped LLM behavior synthesis: estimated %d tokens exceeds remaining budget %d.", promptTokens+int64(maxOutTokens), budget.Remaining()))
		finalizeDeterministicBehavior(analysis)
		analysis.Duration = time.Since(start)
		return analysis, nil
	}

	var llmOut LLMStructuredOutput
	inTok, outTok, err := execFn(ctx, sysPrompt, userPrompt.String(), maxOutTokens, &llmOut)
	if err != nil {
		analysis.Status = "ast_only"
		analysis.UnavailableReason = fmt.Sprintf("behavior_llm_failed: %v", err)
		analysis.DeclaredCompletion = "partial"
		analysis.Warnings = append(analysis.Warnings, fmt.Sprintf("Behavior synthesis fell back to AST summary: %v", err))
		finalizeDeterministicBehavior(analysis)
		analysis.Duration = time.Since(start)
		return analysis, nil
	}

	budget.Consume(inTok, outTok)
	analysis.InputTokens = inTok
	analysis.OutputTokens = outTok
	analysis.TotalTokens = inTok + outTok
	analysis.Status = "completed"
	analysis.ExecutiveSummary = strings.TrimSpace(llmOut.ExecutiveSummary)
	analysis.RuntimeChanges = llmOut.RuntimeChanges
	analysis.BreakingRisks = llmOut.BreakingRisks
	analysis.DeclaredCompletion = normalizeCompletion(llmOut.DeclaredCompletion)
	if len(llmOut.CallerImpactNotes) > 0 {
		analysis.CallerImpacts = mergeCallerImpacts(callerImpacts, llmOut.CallerImpactNotes)
	}

	rendered := renderBehaviorMarkdown(analysis)
	cited, vErr := ValidateCitations(rendered, analysis.DeclaredCompletion, observations)
	if vErr != nil {
		analysis.Warnings = append(analysis.Warnings, vErr.Error())
		// Strip ungrounded citations cleanly rather than discarding verified AST summary.
		validSet := make(map[string]bool, len(observations))
		for _, o := range observations {
			validSet[o.ID] = true
		}
		rendered = observationCitationRe.ReplaceAllStringFunc(rendered, func(tok string) string {
			m := observationCitationRe.FindStringSubmatch(tok)
			if len(m) == 2 && validSet[m[1]] {
				return tok
			}
			return ""
		})
		cited = ExtractCitedObservations(rendered)
	}
	analysis.CitedObservations = cited
	analysis.Markdown = rendered
	analysis.Duration = time.Since(start)
	return analysis, nil
}

func normalizeCompletion(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "complete", "partial", "unknown":
		return strings.ToLower(strings.TrimSpace(raw))
	default:
		return "complete"
	}
}

func prepareScopeAndObservations(
	ctx context.Context,
	patches []*diff.FilePatch,
	fs agentcore.RepositoryFS,
	maxDiffChars int,
	maxObservations int,
) ([]ScopeChange, []CallerImpact, []ObservationRecord, string) {
	scope := make([]ScopeChange, 0, len(patches))
	observations := make([]ObservationRecord, 0, 16)
	cgFiles := make([]revieworchestrator.ChangedFile, 0, len(patches))

	addObs := func(kind, filePath, symbol string, line int, snippet string) string {
		if len(observations) >= maxObservations {
			return ""
		}
		id := fmt.Sprintf("obs-%06d", len(observations)+1)
		trimmed := strings.TrimSpace(snippet)
		if len(trimmed) > 280 {
			trimmed = trimmed[:277] + "..."
		}
		observations = append(observations, ObservationRecord{
			ID:       id,
			Kind:     kind,
			FilePath: filePath,
			Symbol:   symbol,
			Line:     line,
			Snippet:  trimmed,
		})
		return id
	}

	var diffBundle strings.Builder
	for _, p := range patches {
		if p == nil {
			continue
		}
		path := p.NewPath
		if path == "" {
			path = p.OldPath
		}
		status := "modified"
		switch {
		case p.IsNew || p.OldPath == "/dev/null":
			status = "added"
		case p.IsDeleted || p.NewPath == "/dev/null":
			status = "deleted"
			path = p.OldPath
		case p.OldPath != "" && p.NewPath != "" && p.OldPath != p.NewPath:
			status = "renamed"
		}
		scope = append(scope, ScopeChange{
			OldPath:   p.OldPath,
			NewPath:   path,
			Status:    status,
			Additions: p.Additions,
			Deletions: p.Deletions,
		})

		patchText := diff.FormatPatchText(p)
		fullContent := ""
		if fs != nil && status != "deleted" && len(cgFiles) < 12 {
			if body, err := fs.ReadFile(ctx, path, 1, 250); err == nil && strings.TrimSpace(body) != "" {
				fullContent = body
				addObs("file_read", path, "", 1, fmt.Sprintf("Read context head of %s", path))
			}
		}

		firstLine := 1
		if len(p.Hunks) > 0 {
			firstLine = p.Hunks[0].NewStart
			if firstLine <= 0 {
				firstLine = 1
			}
		}
		addObs("diff_hunk", path, "", firstLine, fmt.Sprintf("%s (+%d/-%d)", status, p.Additions, p.Deletions))

		cgFiles = append(cgFiles, revieworchestrator.ChangedFile{
			Filename:  path,
			Additions: p.Additions,
			Deletions: p.Deletions,
			Patch:     patchText,
			Content:   fullContent,
			IsBinary:  p.IsBinary,
		})

		if diffBundle.Len()+len(patchText)+64 <= maxDiffChars {
			fmt.Fprintf(&diffBundle, "=== %s (%s, +%d/-%d) ===\n%s\n", path, status, p.Additions, p.Deletions, patchText)
		}
	}

	cg := revieworchestrator.NewCallGraphHelper()
	graph := cg.BuildCallGraph(cgFiles)
	keys := make([]string, 0, len(graph))
	for k := range graph {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	callerImpacts := make([]CallerImpact, 0, len(keys))
	for _, k := range keys {
		entry := graph[k]
		if entry == nil {
			continue
		}
		addObs("ast_definition", entry.Definition.File, entry.Definition.Name, entry.Definition.Line, entry.Definition.Signature)

		sampleCallers := make([]string, 0, len(entry.Callers))
		for _, site := range entry.Callers {
			ref := fmt.Sprintf("%s:%d", site.File, site.Line)
			sampleCallers = append(sampleCallers, ref)
			addObs("ast_caller", site.File, entry.Definition.Name, site.Line, site.Snippet)
		}

		// Optionally probe additional repository callers via FS when call graph saw local definitions.
		if fs != nil && len(sampleCallers) == 0 && len(callerImpacts) < 8 {
			if out, err := fs.GetCallers(ctx, entry.Definition.ShortName, entry.Definition.File); err == nil && strings.TrimSpace(out) != "" && !strings.Contains(out, "No matches") {
				lines := strings.Split(strings.TrimSpace(out), "\n")
				for _, l := range lines {
					trimmed := strings.TrimSpace(l)
					if trimmed != "" {
						sampleCallers = append(sampleCallers, trimmed)
						if len(sampleCallers) >= 4 {
							break
						}
					}
				}
				if len(sampleCallers) > 0 {
					addObs("ast_caller", entry.Definition.File, entry.Definition.Name, entry.Definition.Line, strings.Join(sampleCallers, "; "))
				}
			}
		}

		impactLvl := ImpactLow
		if len(sampleCallers) >= 3 {
			impactLvl = ImpactHigh
		} else if len(sampleCallers) >= 1 {
			impactLvl = ImpactMedium
		}
		callerImpacts = append(callerImpacts, CallerImpact{
			Symbol:         entry.Definition.Name,
			DefinedIn:      fmt.Sprintf("%s:%d", entry.Definition.File, entry.Definition.Line),
			CallersCount:   len(sampleCallers),
			SampleCallers:  sampleCallers,
			Impact:         impactLvl,
			RiskAssessment: fmt.Sprintf("%d observed reference(s) to modified symbol %s", len(sampleCallers), entry.Definition.Name),
		})
	}

	var out strings.Builder
	out.WriteString("### Grounded Observations\n")
	for _, obs := range observations {
		fmt.Fprintf(&out, "- [[%s]] (%s) %s:%d %s\n", obs.ID, obs.Kind, obs.FilePath, obs.Line, obs.Snippet)
	}
	if len(callerImpacts) > 0 {
		out.WriteString("\n### AST Call-Graph Surface\n")
		for _, ci := range callerImpacts {
			fmt.Fprintf(&out, "- %s (%s): callers=%d impact=%s\n", ci.Symbol, ci.DefinedIn, ci.CallersCount, ci.Impact)
		}
	}
	out.WriteString("\n### Scoped Diffs\n")
	out.WriteString(diffBundle.String())

	return scope, callerImpacts, observations, out.String()
}

func mergeCallerImpacts(astImpacts, llmImpacts []CallerImpact) []CallerImpact {
	bySym := make(map[string]CallerImpact, len(astImpacts))
	order := make([]string, 0, len(astImpacts))
	for _, item := range astImpacts {
		key := strings.ToLower(strings.TrimSpace(item.Symbol))
		bySym[key] = item
		order = append(order, key)
	}
	for _, llmItem := range llmImpacts {
		key := strings.ToLower(strings.TrimSpace(llmItem.Symbol))
		if key == "" {
			continue
		}
		if existing, ok := bySym[key]; ok {
			if strings.TrimSpace(llmItem.RiskAssessment) != "" {
				existing.RiskAssessment = strings.TrimSpace(llmItem.RiskAssessment)
			}
			if llmItem.Impact != "" {
				existing.Impact = llmItem.Impact
			}
			bySym[key] = existing
		} else {
			bySym[key] = llmItem
			order = append(order, key)
		}
	}
	out := make([]CallerImpact, 0, len(order))
	for _, key := range order {
		out = append(out, bySym[key])
	}
	return out
}

func finalizeDeterministicBehavior(analysis *BehaviorAnalysis) {
	if analysis == nil {
		return
	}
	if analysis.ExecutiveSummary == "" {
		analysis.ExecutiveSummary = fmt.Sprintf(
			"Modified %d file(s) touching %d symbol definition/caller relationship(s).",
			len(analysis.Scope), len(analysis.CallerImpacts),
		)
	}
	if len(analysis.RuntimeChanges) == 0 && len(analysis.Scope) > 0 {
		areas := make(map[string]struct{})
		for _, s := range analysis.Scope {
			area := "core"
			if parts := strings.Split(strings.Trim(s.NewPath, "/"), "/"); len(parts) > 1 {
				area = strings.Join(parts[:minInt(2, len(parts))], "/")
			}
			areas[area] = struct{}{}
		}
		analysis.RuntimeChanges = append(analysis.RuntimeChanges, BehaviorDelta{
			Area:    "scope",
			Summary: fmt.Sprintf("Modified %d file(s) across %d area(s) — no caller or symbol impact detected.", len(analysis.Scope), len(areas)),
		})
	}
	analysis.Markdown = renderBehaviorMarkdown(analysis)
}

func renderBehaviorMarkdown(analysis *BehaviorAnalysis) string {
	if analysis == nil {
		return ""
	}
	var sb strings.Builder
	if analysis.ExecutiveSummary != "" {
		sb.WriteString(analysis.ExecutiveSummary + "\n\n")
	}
	if len(analysis.RuntimeChanges) > 0 {
		sb.WriteString("**Runtime Behavior Changes:**\n")
		for _, rc := range analysis.RuntimeChanges {
			line := fmt.Sprintf("- **%s:** %s", rc.Area, rc.Summary)
			if len(rc.CitedObservationIDs) > 0 {
				var tags []string
				for _, id := range rc.CitedObservationIDs {
					tags = append(tags, "[["+id+"]]")
				}
				line += " (" + strings.Join(tags, ", ") + ")"
			}
			sb.WriteString(line + "\n")
		}
		sb.WriteByte('\n')
	}
	if len(analysis.CallerImpacts) > 0 {
		sb.WriteString("**Caller & Symbol Impact:**\n")
		limit := len(analysis.CallerImpacts)
		if limit > 8 {
			limit = 8
		}
		for _, ci := range analysis.CallerImpacts[:limit] {
			fmt.Fprintf(&sb, "- `%s` (`%s`, impact=`%s`): %s\n", ci.Symbol, ci.DefinedIn, ci.Impact, ci.RiskAssessment)
		}
		sb.WriteByte('\n')
	}
	if len(analysis.BreakingRisks) > 0 {
		sb.WriteString("**Potential Compatibility / Rollout Risks:**\n")
		for _, r := range analysis.BreakingRisks {
			fmt.Fprintf(&sb, "- %s\n", r)
		}
		sb.WriteByte('\n')
	}
	return strings.TrimSpace(sb.String())
}

// FormatPRSection renders a concise, mobile- and email-friendly impact summary
// without dumping file lists or raw caller symbol references into PR threads.
// Full analysis remains in analysis.Markdown for dashboard/API consumers.
func FormatPRSection(analysis *BehaviorAnalysis) string {
	if analysis == nil {
		return ""
	}
	summary := strings.TrimSpace(analysis.ExecutiveSummary)
	if summary == "" && len(analysis.Scope) > 0 {
		summary = fmt.Sprintf(
			"Modified %d file(s) touching %d symbol definition/caller relationship(s).",
			len(analysis.Scope), len(analysis.CallerImpacts),
		)
	}
	if summary == "" && len(analysis.BreakingRisks) == 0 {
		return ""
	}
	var sb strings.Builder
	sb.WriteString("**Runtime Behavior & Caller Impact**\n")
	if summary != "" {
		sb.WriteString(summary + "\n")
	}
	if len(analysis.BreakingRisks) > 0 {
		limit := len(analysis.BreakingRisks)
		if limit > 3 {
			limit = 3
		}
		sb.WriteString("\n")
		for _, r := range analysis.BreakingRisks[:limit] {
			if trimmed := strings.TrimSpace(r); trimmed != "" {
				fmt.Fprintf(&sb, "- **Risk:** %s\n", trimmed)
			}
		}
	}
	return sb.String()
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
