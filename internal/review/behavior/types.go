// Copyright (c) ScanDrix Authors. All rights reserved.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).

package behavior

import "time"

// ImpactLevel communicates runtime/caller blast radius separately from bug severity.
type ImpactLevel string

const (
	ImpactLow      ImpactLevel = "low"
	ImpactMedium   ImpactLevel = "medium"
	ImpactHigh     ImpactLevel = "high"
	ImpactBreaking ImpactLevel = "breaking"
)

// ScopeChange records a file-level scope delta included in behavioral analysis.
type ScopeChange struct {
	OldPath   string `json:"oldPath,omitempty"`
	NewPath   string `json:"newPath"`
	Status    string `json:"status"` // added | modified | deleted | renamed
	Additions int    `json:"additions"`
	Deletions int    `json:"deletions"`
}

// ObservationRecord represents a grounded code, AST, or diff observation produced
// deterministically before/during behavior analysis and cited via [[obs-NNNNNN]].
type ObservationRecord struct {
	ID       string `json:"id"`
	Kind     string `json:"kind"` // diff_hunk | ast_definition | ast_caller | file_read
	FilePath string `json:"filePath"`
	Symbol   string `json:"symbol,omitempty"`
	Line     int    `json:"line,omitempty"`
	Snippet  string `json:"snippet"`
}

// BehaviorDelta describes a concrete runtime behavior, API, config, or state change.
type BehaviorDelta struct {
	Area                  string   `json:"area"`
	Summary               string   `json:"summary"`
	EntryPoints           []string `json:"entryPoints,omitempty"`
	CitedObservationIDs []string `json:"citedObservationIds,omitempty"`
}

// CallerImpact captures AST-derived caller exposure for a modified symbol.
type CallerImpact struct {
	Symbol         string      `json:"symbol"`
	DefinedIn      string      `json:"definedIn"`
	CallersCount   int         `json:"callersCount"`
	SampleCallers  []string    `json:"sampleCallers,omitempty"`
	RiskAssessment string      `json:"riskAssessment,omitempty"`
	Impact         ImpactLevel `json:"impact"`
}

// LLMStructuredOutput defines the JSON contract returned by the dedicated Behavior & Impact pass.
type LLMStructuredOutput struct {
	ExecutiveSummary   string          `json:"executiveSummary"`
	RuntimeChanges     []BehaviorDelta `json:"runtimeChanges"`
	CallerImpactNotes  []CallerImpact  `json:"callerImpactNotes,omitempty"`
	BreakingRisks      []string        `json:"breakingRisks,omitempty"`
	DeclaredCompletion string          `json:"declaredCompletion,omitempty"` // complete | partial | unknown
}

// BehaviorAnalysis holds the complete output of ScanDrix's dedicated Behavior & Impact Summary Pass.
type BehaviorAnalysis struct {
	Status             string              `json:"status"` // completed | ast_only | budget_exhausted
	UnavailableReason  string              `json:"unavailableReason,omitempty"`
	ExecutiveSummary   string              `json:"executiveSummary"`
	RuntimeChanges     []BehaviorDelta     `json:"runtimeChanges,omitempty"`
	CallerImpacts      []CallerImpact      `json:"callerImpacts,omitempty"`
	BreakingRisks      []string            `json:"breakingRisks,omitempty"`
	Scope              []ScopeChange       `json:"scope,omitempty"`
	Observations       []ObservationRecord `json:"observations,omitempty"`
	CitedObservations  []string            `json:"citedObservations,omitempty"`
	Warnings           []string            `json:"warnings,omitempty"`
	Markdown           string              `json:"markdown"`
	DeclaredCompletion string              `json:"declaredCompletion,omitempty"`
	InputTokens        int64               `json:"inputTokens"`
	OutputTokens       int64               `json:"outputTokens"`
	TotalTokens        int64               `json:"totalTokens"`
	Duration           time.Duration       `json:"duration"`
}
