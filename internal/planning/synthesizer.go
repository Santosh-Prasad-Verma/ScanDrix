package planning

import (
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

// SynthesisInput provides grounded codebase, KB, issue, and attachment context to build a 6-section plan.
type SynthesisInput struct {
	WorkspaceID     uuid.UUID
	PlanID          uuid.UUID
	VersionNum      int
	Title           string
	Prompt          string
	RepoNamespace   string
	BaseCommitSHA   string
	Attachments     []AttachmentSpec
	RepoFiles       []string
	RepoSymbols     []string
	KBSources       []string
	RelatedIssues   []string
	FeedbackNotes   []string // accumulated collaborative refinement messages for Redo / tweaks
	TriggerReason   string   // initial | chat_refinement | redo_replan
	CreatedByUserID *uuid.UUID
}

// SynthesizeCodingPlanVersion constructs a strictly schema-populated 6-section Coding Plan
// (Summary, Research, Design Choices, Phases, Tasks, Agent Prompt) scrubbed by Plan Output Sanitizer.
func SynthesizeCodingPlanVersion(in SynthesisInput) *CodingPlanVersion {
	if in.VersionNum <= 0 {
		in.VersionNum = 1
	}
	if in.TriggerReason == "" {
		in.TriggerReason = "initial"
	}

	// Ground research strictly in provided real repository files, symbols, KB docs, and related issues.
	refFiles := dedupeNonEmpty(in.RepoFiles, 12)
	refSymbols := dedupeNonEmpty(in.RepoSymbols, 15)
	kb := dedupeNonEmpty(in.KBSources, 8)
	relIssues := dedupeNonEmpty(in.RelatedIssues, 8)

	var patterns []string
	if len(refFiles) > 0 {
		patterns = append(patterns, fmt.Sprintf("Extend existing modules under %s rather than duplicating handlers.", refFiles[0]))
	}
	if len(refSymbols) > 0 {
		patterns = append(patterns, fmt.Sprintf("Reuse existing symbol contracts (%s) and preserve backward compatibility.", strings.Join(refSymbols[:minInt(len(refSymbols), 4)], ", ")))
	}
	if len(in.Attachments) > 0 {
		patterns = append(patterns, fmt.Sprintf("Incorporates %d validated attachment(s) (sandboxed/magic-byte checked).", len(in.Attachments)))
	}

	research := PlanResearch{
		ReferencedFiles: refFiles,
		ExistingSymbols: refSymbols,
		Patterns:        nonNilSlice(patterns),
		Dependencies:    []string{},
		RelatedIssues:   relIssues,
		KBSources:       kb,
	}

	designChoices := []DesignChoice{
		{
			Decision:     "Anchor implementation to existing repository contracts and tenant RLS boundaries",
			Rationale:    "Minimizes regression risk and enforces workspace isolation consistently.",
			Alternatives: []string{"Standalone parallel service (rejected: higher duplication and drift risk)"},
			TradeOffs:    "Requires adhering to existing store interfaces and migration ordering.",
		},
		{
			Decision:     "Split delivery into verifiable vertical phases with explicit acceptance checks",
			Rationale:    "Allows external or cloud coding agents to execute and test each milestone independently.",
			Alternatives: []string{"Single monolithic PR (rejected: harder to review and verify)"},
		},
	}
	if len(in.FeedbackNotes) > 0 {
		designChoices = append(designChoices, DesignChoice{
			Decision:     "Incorporate collaborative refinement constraints",
			Rationale:    fmt.Sprintf("Synthesized from %d review feedback note(s): %s", len(in.FeedbackNotes), truncateText(strings.Join(in.FeedbackNotes, "; "), 280)),
			Alternatives: []string{"Keep initial v1 draft unchanged"},
		})
	}

	targetFilesPhase1 := sliceOrFallback(refFiles, 0, 3, []string{"schema / domain models"})
	targetFilesPhase2 := sliceOrFallback(refFiles, 3, 6, targetFilesPhase1)

	phase1Tasks := []PlanTask{
		{
			TaskID:      "task-1-1",
			PhaseID:     "phase-1",
			Title:       "Define schema contracts, domain models, and validation boundaries",
			FilePaths:   targetFilesPhase1,
			Details:     buildTaskDetails(in.Prompt, in.Attachments, in.FeedbackNotes, "Phase 1: core data model & invariants"),
			VerifySteps: "Run unit tests covering boundary validation and serialization.",
		},
	}
	phase2Tasks := []PlanTask{
		{
			TaskID:      "task-2-1",
			PhaseID:     "phase-2",
			Title:       "Wire API handlers, store persistence, and UI integration",
			FilePaths:   targetFilesPhase2,
			Details:     buildTaskDetails(in.Prompt, in.Attachments, in.FeedbackNotes, "Phase 2: service wiring & integration"),
			VerifySteps: "Run integration tests, typecheck, and end-to-end verification.",
		},
	}

	p1Prompt := buildPhaseAgentPrompt(in.Title, in.RepoNamespace, in.BaseCommitSHA, "Phase 1 — Foundations & Contracts", phase1Tasks, designChoices, in.FeedbackNotes)
	p2Prompt := buildPhaseAgentPrompt(in.Title, in.RepoNamespace, in.BaseCommitSHA, "Phase 2 — Wiring, UI & Verification", phase2Tasks, designChoices, in.FeedbackNotes)

	phases := []PlanPhase{
		{
			PhaseID:          "phase-1",
			Order:            1,
			Title:            "Phase 1: Foundations & Contracts",
			Goal:             "Establish schema, domain models, and validation invariants.",
			Tasks:            phase1Tasks,
			PhaseAgentPrompt: p1Prompt,
		},
		{
			PhaseID:          "phase-2",
			Order:            2,
			Title:            "Phase 2: Integration, UI & End-to-End Verification",
			Goal:             "Connect backend endpoints, frontend controls, and automated tests.",
			Tasks:            phase2Tasks,
			PhaseAgentPrompt: p2Prompt,
		},
	}
	allTasks := append(append([]PlanTask{}, phase1Tasks...), phase2Tasks...)

	combinedPrompt := fmt.Sprintf("# Coding Plan Execution Prompt: %s\nRepository: %s (base SHA: `%s`)\n\n## Goal\n%s\n\n## Phase 1\n%s\n\n## Phase 2\n%s",
		in.Title, nonEmptyStr(in.RepoNamespace, "selected-repository"), nonEmptyStr(in.BaseCommitSHA, "HEAD"),
		in.Prompt, p1Prompt, p2Prompt)

	summary := fmt.Sprintf("Implementation plan for **%s** targeting `%s` (%d phase(s), %d task(s), base SHA `%s`).",
		in.Title, nonEmptyStr(in.RepoNamespace, "unresolved"), len(phases), len(allTasks), nonEmptyStr(in.BaseCommitSHA, "HEAD"))
	if len(in.FeedbackNotes) > 0 {
		summary += fmt.Sprintf(" Refined across %d collaborative feedback note(s).", len(in.FeedbackNotes))
	}

	ctxSources := make([]string, 0, len(kb)+len(relIssues)+len(in.Attachments))
	ctxSources = append(ctxSources, kb...)
	ctxSources = append(ctxSources, relIssues...)
	for _, a := range in.Attachments {
		ctxSources = append(ctxSources, "attachment:"+a.Filename)
	}

	version := &CodingPlanVersion{
		ID:                  uuid.New(),
		WorkspaceID:         in.WorkspaceID,
		PlanID:              in.PlanID,
		VersionNum:          in.VersionNum,
		BaseCommitSHA:       in.BaseCommitSHA,
		SummaryMD:           summary,
		Research:            research,
		DesignChoices:       designChoices,
		Phases:              phases,
		Tasks:               allTasks,
		CombinedAgentPrompt: combinedPrompt,
		ContextSources:      nonNilSlice(ctxSources),
		TriggerReason:       in.TriggerReason,
		CreatedByUserID:     in.CreatedByUserID,
		CreatedAt:           time.Now().UTC(),
	}

	// Scrub untrusted issue/attachment content before returning Agent Prompts.
	SanitizePlanAgentPrompts(version)
	return version
}

// CompileSelectedPhasesPrompt assembles an agent-ready prompt for only the selected phase IDs.
func CompileSelectedPhasesPrompt(plan *CodingPlan, v *CodingPlanVersion, selectedPhaseIDs []string) string {
	if v == nil {
		return ""
	}
	if len(selectedPhaseIDs) == 0 {
		return v.CombinedAgentPrompt
	}
	want := make(map[string]bool, len(selectedPhaseIDs))
	for _, id := range selectedPhaseIDs {
		want[id] = true
	}
	var sb strings.Builder
	title := "Coding Plan"
	if plan != nil && plan.Title != "" {
		title = plan.Title
	}
	sb.WriteString(fmt.Sprintf("# %s (v%d, base `%s`)\n\n", title, v.VersionNum, nonEmptyStr(v.BaseCommitSHA, "HEAD")))
	matched := 0
	for _, ph := range v.Phases {
		if want[ph.PhaseID] {
			matched++
			sb.WriteString(ph.PhaseAgentPrompt + "\n\n")
		}
	}
	if matched == 0 {
		return v.CombinedAgentPrompt
	}
	return strings.TrimSpace(sb.String())
}

// EvaluateAutoPlanningRules implements `!exclude` > `include` precedence and bot-label guard.
func EvaluateAutoPlanningRules(ruleset AutoPlanningRuleset, issueLabels []string, appliedByBot bool) (shouldPlan bool, reason string) {
	if !ruleset.Enabled {
		return false, "auto_planning_disabled"
	}
	if appliedByBot && !ruleset.AllowBotLabels {
		return false, "bot_applied_labels_blocked"
	}
	labelSet := make(map[string]bool, len(issueLabels))
	for _, l := range issueLabels {
		labelSet[strings.ToLower(strings.TrimSpace(l))] = true
	}
	// Exclusion labels (!no-plan or excludeLabels) always beat inclusion labels.
	for _, ex := range ruleset.ExcludeLabels {
		clean := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(ex), "!"))
		if clean != "" && labelSet[clean] {
			return false, "excluded_by_label:" + clean
		}
	}
	for _, inc := range ruleset.IncludeLabels {
		trimmed := strings.TrimSpace(inc)
		if strings.HasPrefix(trimmed, "!") {
			clean := strings.ToLower(strings.TrimPrefix(trimmed, "!"))
			if clean != "" && labelSet[clean] {
				return false, "excluded_by_bang_label:" + clean
			}
		}
	}
	for _, inc := range ruleset.IncludeLabels {
		trimmed := strings.TrimSpace(inc)
		if trimmed == "" || strings.HasPrefix(trimmed, "!") {
			continue
		}
		if labelSet[strings.ToLower(trimmed)] {
			return true, "matched_include_label:" + trimmed
		}
	}
	return false, "no_matching_include_label"
}

// CheckPlanDrift compares the version's base_commit_sha against live HEAD SHA and changed files.
func CheckPlanDrift(v *CodingPlanVersion, liveHeadSHA string, changedFilesSinceBase []string) PlanDriftReport {
	if v == nil {
		return PlanDriftReport{}
	}
	base := strings.TrimSpace(v.BaseCommitSHA)
	live := strings.TrimSpace(liveHeadSHA)
	if base == "" || live == "" || base == live {
		return PlanDriftReport{
			Drifted:       false,
			BaseCommitSHA: base,
			LiveHeadSHA:   live,
		}
	}
	referenced := make(map[string]bool)
	for _, f := range v.Research.ReferencedFiles {
		referenced[f] = true
	}
	for _, t := range v.Tasks {
		for _, f := range t.FilePaths {
			referenced[f] = true
		}
	}
	var impacted []string
	for _, cf := range changedFilesSinceBase {
		if referenced[cf] || len(referenced) == 0 {
			impacted = append(impacted, cf)
		}
	}
	if len(impacted) == 0 && len(changedFilesSinceBase) > 0 {
		impacted = append([]string(nil), changedFilesSinceBase...)
	}
	return PlanDriftReport{
		Drifted:           true,
		BaseCommitSHA:     base,
		LiveHeadSHA:       live,
		ChangedFilesCount: len(impacted),
		ChangedFiles:      nonNilSlice(impacted),
		Message:           fmt.Sprintf("Base branch moved (%s -> %s) — %d referenced file(s) changed; Redo plan?", shortSHA(base), shortSHA(live), len(impacted)),
	}
}

func buildTaskDetails(prompt string, attachments []AttachmentSpec, notes []string, prefix string) string {
	var sb strings.Builder
	sb.WriteString(prefix + ": " + truncateText(strings.TrimSpace(prompt), 600))
	for _, a := range attachments {
		if strings.TrimSpace(a.ExtractedText) != "" {
			sb.WriteString(fmt.Sprintf("\n[From %s]: %s", a.Filename, truncateText(a.ExtractedText, 400)))
		}
	}
	if len(notes) > 0 {
		sb.WriteString("\n[Refinement]: " + truncateText(notes[len(notes)-1], 300))
	}
	return sb.String()
}

func buildPhaseAgentPrompt(title, repoNS, baseSHA, phaseTitle string, tasks []PlanTask, choices []DesignChoice, notes []string) string {
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("### %s — %s\n", title, phaseTitle))
	if repoNS != "" {
		sb.WriteString(fmt.Sprintf("- **Target Repository:** `%s` (base `%s`)\n", repoNS, nonEmptyStr(baseSHA, "HEAD")))
	}
	sb.WriteString("- **Design Constraints:**\n")
	for _, c := range choices {
		sb.WriteString(fmt.Sprintf("  - %s (%s)\n", c.Decision, c.Rationale))
	}
	sb.WriteString("- **Tasks:**\n")
	for _, t := range tasks {
		sb.WriteString(fmt.Sprintf("  1. **%s** (`%s`): %s\n", t.Title, strings.Join(t.FilePaths, "`, `"), t.Details))
		if t.VerifySteps != "" {
			sb.WriteString(fmt.Sprintf("     - Verify: %s\n", t.VerifySteps))
		}
	}
	if len(notes) > 0 {
		sb.WriteString("- **Refinement Notes:** " + strings.Join(notes, " | ") + "\n")
	}
	return strings.TrimSpace(sb.String())
}

func dedupeNonEmpty(in []string, max int) []string {
	seen := make(map[string]bool)
	var out []string
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
		if len(out) >= max {
			break
		}
	}
	if out == nil {
		return []string{}
	}
	return out
}

func sliceOrFallback(in []string, start, end int, fallback []string) []string {
	if start >= len(in) {
		return fallback
	}
	if end > len(in) {
		end = len(in)
	}
	return append([]string(nil), in[start:end]...)
}

func nonNilSlice(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}

func nonEmptyStr(v, fb string) string {
	if strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	return fb
}

func shortSHA(s string) string {
	if len(s) > 7 {
		return s[:7]
	}
	return s
}
