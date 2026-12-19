// ScanDrix AI - Golden Benchmark Evaluation Engine (SDRX-Bench)
// Copyright (c) 2026 ScanDrix AI.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).

package benchmark

import (
	"time"

	"github.com/scandrix/backend/pkg/models"
)

// AnnotatedDefect represents an expected defect label in a benchmark case.
type AnnotatedDefect struct {
	DefectID    string `json:"defect_id"`
	FilePath    string `json:"file_path"`
	LineNumber  int    `json:"line_number"`
	Category    string `json:"category"` // security, bug, performance, concurrency, resource_leak
	Severity    string `json:"severity"` // CRITICAL, HIGH, MEDIUM, LOW
	Description string `json:"description"`
}

// BenchmarkCase represents a diff scenario with expected defect labels.
// When Clean is true and AnnotatedDefects is empty, any reported finding counts as a false positive.
type BenchmarkCase struct {
	ID                string            `json:"id"`
	Repository        string            `json:"repository"`
	PullRequestNumber int               `json:"pull_request_number"`
	Language          string            `json:"language"`
	Category          string            `json:"category,omitempty"`
	Clean             bool              `json:"clean,omitempty"`
	Title             string            `json:"title"`
	DiffContent       string            `json:"diff_content"`
	AnnotatedDefects  []AnnotatedDefect `json:"annotated_defects"`
}

// BenchmarkEvaluationResult captures precision, recall, and F1 for a single benchmark case.
type BenchmarkEvaluationResult struct {
	CaseID         string         `json:"case_id"`
	Repository     string         `json:"repository"`
	Language       string         `json:"language"`
	DiffSizeBucket string         `json:"diff_size_bucket,omitempty"` // "small" | "medium" | "large"
	IsClean        bool           `json:"is_clean"`
	DefectCats     map[string]int `json:"defect_categories,omitempty"`
	FindingCats    map[string]int `json:"finding_categories,omitempty"`
	MatchedCats    map[string]int `json:"matched_categories,omitempty"`
	TruePositives  int            `json:"true_positives"`
	FalsePositives int            `json:"false_positives"`
	FalseNegatives int            `json:"false_negatives"`
	Precision      float64        `json:"precision"`
	Recall         float64        `json:"recall"`
	F1Score        float64        `json:"f1_score"`
	Latency        time.Duration  `json:"latency"`
}

// LanguageMetrics provides breakdown metrics for a specific programming language.
type LanguageMetrics struct {
	Cases                  int     `json:"cases"`
	CleanCases             int     `json:"clean_cases"`
	CleanCasesFlagged      int     `json:"clean_cases_flagged"`
	CleanFalsePositiveRate float64 `json:"clean_false_positive_rate"`
	TotalDefects           int     `json:"total_defects"`
	TruePositives          int     `json:"true_positives"`
	FalsePositives         int     `json:"false_positives"`
	Precision              float64 `json:"precision"`
	Recall                 float64 `json:"recall"`
	F1Score                float64 `json:"f1_score"`
}

// CategoryMetrics provides breakdown metrics for a finding/defect category.
type CategoryMetrics struct {
	TotalDefects   int     `json:"total_defects"`
	TruePositives  int     `json:"true_positives"`
	FalsePositives int     `json:"false_positives"`
	Precision      float64 `json:"precision"`
	Recall         float64 `json:"recall"`
	F1Score        float64 `json:"f1_score"`
}

// DiffSizeMetrics breaks down evaluation results by PR diff size bucket.
type DiffSizeMetrics struct {
	Cases          int     `json:"cases"`
	TruePositives  int     `json:"true_positives"`
	FalsePositives int     `json:"false_positives"`
	TotalDefects   int     `json:"total_defects"`
	Precision      float64 `json:"precision"`
	Recall         float64 `json:"recall"`
	F1Score        float64 `json:"f1_score"`
	FPPerPR        float64 `json:"fp_per_pr"`
}

// RuntimeTelemetry captures optional live-run operational metrics. Per AGENTS.md Rule 2.7,
// unmeasured metrics stay nil and are listed in Unavailable rather than defaulted to 0.
type RuntimeTelemetry struct {
	ToolHitRate          *float64 `json:"tool_hit_rate"`
	NoVerdictTimeoutRate *float64 `json:"no_verdict_timeout_rate"`
	CostPerPRUSD         *float64 `json:"cost_per_pr_usd"`
	LatencyP95Ms         *float64 `json:"latency_p95_ms"`
	Unavailable          []string `json:"unavailable,omitempty"`
}

// BenchmarkSuiteReport aggregates precision, recall, F1, and clean-PR false-positive rate across cases.
type BenchmarkSuiteReport struct {
	TotalCases              int                         `json:"total_cases"`
	CleanPRsTested          int                         `json:"clean_prs_tested"`
	CleanPRsWithFP          int                         `json:"clean_prs_with_fp"`
	CleanFalsePositives     int                         `json:"clean_false_positives"`
	CleanFalsePositiveRate  float64                     `json:"clean_false_positive_rate"`
	FPPerPR                 float64                     `json:"fp_per_pr"`
	FalseDiscoveryRate      float64                     `json:"false_discovery_rate"`
	TotalGroundTruthDefects int                         `json:"total_ground_truth_defects"`
	TotalDetectedFindings   int                         `json:"total_detected_findings"`
	MacroPrecision          float64                     `json:"macro_precision"`
	MacroRecall             float64                     `json:"macro_recall"`
	MacroF1Score            float64                     `json:"macro_f1_score"`
	ResultsByLanguage       map[string]LanguageMetrics  `json:"results_by_language"`
	ResultsByCategory       map[string]CategoryMetrics  `json:"results_by_category"`
	ResultsByDiffSize       map[string]DiffSizeMetrics  `json:"results_by_diff_size"`
	Runtime                 RuntimeTelemetry            `json:"runtime"`
	CaseResults             []BenchmarkEvaluationResult `json:"case_results"`
	Duration                time.Duration               `json:"duration"`
}

// BenchmarkThresholds defines caller-selected thresholds for an evaluation report.
// Threshold values are not empirically calibrated quality claims.
type BenchmarkThresholds struct {
	MinPrecision            float64
	MinRecall               float64
	MaxCleanFalsePosRate    float64
	MaxFalseDiscoveryRate   float64
	MinLanguagePrecision    float64
	MinLanguageRecall       float64
	RequireCleanCasesTested bool
}

// DefaultBenchmarkThresholds returns placeholder thresholds for testing gate behavior.
// They must not be used to claim production model quality.
func DefaultBenchmarkThresholds() BenchmarkThresholds {
	return BenchmarkThresholds{
		MinPrecision:            0.90,
		MinRecall:               0.90,
		MaxCleanFalsePosRate:    0.05,
		MaxFalseDiscoveryRate:   0.10,
		MinLanguagePrecision:    0.85,
		MinLanguageRecall:       0.85,
		RequireCleanCasesTested: true,
	}
}

// ModelFindingAdapter provides a standard interface to adapt findings from any internal ScanDrix model.
type ModelFindingAdapter struct {
	FilePath  string
	StartLine int
	EndLine   int
	Category  string
	Severity  models.FindingSeverity
	Title     string
}
