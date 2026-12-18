// ScanDrix AI - Golden Benchmark Evaluation Engine (SDRX-Bench)
// Copyright (c) 2026 ScanDrix AI.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).

package benchmark

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/scandrix/backend/pkg/models"
)

func TestLoadBenchmarkCases(t *testing.T) {
	datasetPath := filepath.Join("datasets", "sdrx_golden_benchmark.json")
	cases, err := LoadBenchmarkCases(datasetPath)
	if err != nil {
		t.Fatalf("LoadBenchmarkCases failed: %v", err)
	}

	if len(cases) < 16 {
		t.Fatalf("expected >= 16 benchmark cases (buggy + clean), got %d", len(cases))
	}

	langSet := make(map[string]bool)
	cleanCount := 0
	buggyCount := 0
	for _, c := range cases {
		langSet[c.Language] = true
		if c.Clean || len(c.AnnotatedDefects) == 0 {
			cleanCount++
		} else {
			buggyCount++
		}
	}

	expectedLangs := []string{"go", "python", "typescript", "rust", "java"}
	for _, l := range expectedLangs {
		if !langSet[l] {
			t.Errorf("missing expected language %q in benchmark dataset", l)
		}
	}
	if cleanCount < 8 || buggyCount < 8 {
		t.Errorf("expected at least 8 clean and 8 buggy cases, got clean=%d buggy=%d", cleanCount, buggyCount)
	}
}

func TestEvaluateCase_PrecisionRecallF1(t *testing.T) {
	bCase := BenchmarkCase{
		ID:         "test-case-1",
		Repository: "scandrix/test-repo",
		Language:   "go",
		AnnotatedDefects: []AnnotatedDefect{
			{
				DefectID:   "d1",
				FilePath:   "pkg/auth/token.go",
				LineNumber: 42,
				Category:   "security",
				Severity:   "CRITICAL",
			},
			{
				DefectID:   "d2",
				FilePath:   "pkg/auth/token.go",
				LineNumber: 88,
				Category:   "bug",
				Severity:   "HIGH",
			},
		},
	}

	findings := []ModelFindingAdapter{
		{
			FilePath:  "pkg/auth/token.go",
			StartLine: 42,
			Category:  "security",
			Severity:  models.SeverityCritical,
			Title:     "SQL Injection in token generator",
		},
		{
			FilePath:  "pkg/auth/token.go",
			StartLine: 89,
			Category:  "bug",
			Severity:  models.SeverityHigh,
			Title:     "Potential nil pointer dereference",
		},
		{
			FilePath:  "pkg/auth/token.go",
			StartLine: 120,
			Category:  "style",
			Severity:  models.SeverityLow,
			Title:     "Consider renaming variable",
		},
	}

	res := EvaluateCase(bCase, findings, DefaultLineTolerance)

	if res.TruePositives != 2 || res.FalsePositives != 1 || res.FalseNegatives != 0 {
		t.Fatalf("unexpected TP/FP/FN: %+v", res)
	}

	expectedPrecision := 2.0 / 3.0
	if diff := res.Precision - expectedPrecision; diff > 0.001 || diff < -0.001 {
		t.Errorf("precision mismatch: got %.4f, want %.4f", res.Precision, expectedPrecision)
	}
	if res.Recall != 1.0 {
		t.Errorf("recall mismatch: got %.4f, want 1.0", res.Recall)
	}
	if diff := res.F1Score - 0.8; diff > 0.001 || diff < -0.001 {
		t.Errorf("F1 score mismatch: got %.4f, want 0.8", res.F1Score)
	}
}

func TestEvaluateCase_CleanPRZeroFindingsVsFalsePositive(t *testing.T) {
	cleanCase := BenchmarkCase{
		ID:       "clean-go-1",
		Language: "go",
		Clean:    true,
	}

	resClean := EvaluateCase(cleanCase, nil, DefaultLineTolerance)
	if !resClean.IsClean || resClean.Precision != 1.0 || resClean.Recall != 1.0 || resClean.FalsePositives != 0 {
		t.Fatalf("expected clean zero-finding case to score 1.0 precision/recall with 0 FP, got: %+v", resClean)
	}

	resFP := EvaluateCase(cleanCase, []ModelFindingAdapter{{FilePath: "a.go", StartLine: 5, Category: "security", Title: "Bogus SQLi"}}, DefaultLineTolerance)
	if resFP.FalsePositives != 1 || resFP.Precision != 0.0 {
		t.Fatalf("expected false positive on clean PR to drop precision to 0.0 and FP=1, got: %+v", resFP)
	}
}

func TestEvaluateCase_RequiresPathComponentAndOneToOneMatches(t *testing.T) {
	bCase := BenchmarkCase{
		ID: "path-boundary",
		AnnotatedDefects: []AnnotatedDefect{
			{DefectID: "duplicate-id", FilePath: "auth/token.go", LineNumber: 10, Category: "security"},
			{DefectID: "duplicate-id", FilePath: "auth/token.go", LineNumber: 10, Category: "security"},
		},
	}

	findings := []ModelFindingAdapter{
		{FilePath: "not-auth/token.go", StartLine: 10, Category: "security"},
		{FilePath: "repo/auth/token.go", StartLine: 10, Category: "security"},
		{FilePath: "", StartLine: 10, Category: "security"},
	}
	result := EvaluateCase(bCase, findings, DefaultLineTolerance)

	if result.TruePositives != 1 || result.FalsePositives != 2 || result.FalseNegatives != 1 {
		t.Fatalf("expected one-to-one path-component match, got TP=%d FP=%d FN=%d",
			result.TruePositives, result.FalsePositives, result.FalseNegatives)
	}
}

func TestAggregateSuiteAndThresholdGate(t *testing.T) {
	results := []BenchmarkEvaluationResult{
		EvaluateCase(BenchmarkCase{
			ID:       "c1",
			Language: "go",
			AnnotatedDefects: []AnnotatedDefect{
				{DefectID: "d1", FilePath: "auth.go", LineNumber: 10, Category: "security"},
			},
		}, []ModelFindingAdapter{
			{FilePath: "auth.go", StartLine: 10, Category: "security"},
		}, DefaultLineTolerance),
		EvaluateCase(BenchmarkCase{
			ID:       "c2",
			Language: "typescript",
			Clean:    true,
		}, nil, DefaultLineTolerance),
	}

	report := AggregateSuite(results, 120*time.Millisecond)
	if report.CleanPRsTested != 1 || report.CleanFalsePositives != 0 || report.CleanFalsePositiveRate != 0.0 {
		t.Fatalf("unexpected clean metrics: %+v", report)
	}
	if _, ok := report.ResultsByCategory["security"]; !ok {
		t.Fatalf("expected security category breakdown")
	}
	if _, ok := report.ResultsByDiffSize["small"]; !ok {
		t.Fatalf("expected diff-size bucket breakdown")
	}
	if report.FPPerPR != 0.0 {
		t.Fatalf("expected FPPerPR 0.0, got %.3f", report.FPPerPR)
	}
	if report.Runtime.ToolHitRate != nil || len(report.Runtime.Unavailable) != 4 {
		t.Fatalf("expected unmeasured runtime telemetry to stay nil with unavailable reasons, got %+v", report.Runtime)
	}

	if err := EvaluateThresholds(report, DefaultBenchmarkThresholds()); err != nil {
		t.Fatalf("expected clean high-precision report to pass CI gate: %v", err)
	}

	// Simulate noisy regression on a clean PR and verify the CI gate fails hard.
	badResults := append(results, EvaluateCase(BenchmarkCase{
		ID:       "c3",
		Language: "typescript",
		Clean:    true,
	}, []ModelFindingAdapter{
		{FilePath: "ui.tsx", StartLine: 12, Category: "security", Title: "False XSS"},
	}, DefaultLineTolerance))
	badReport := AggregateSuite(badResults, 100*time.Millisecond)
	err := EvaluateThresholds(badReport, DefaultBenchmarkThresholds())
	if err == nil || !strings.Contains(err.Error(), "benchmark quality gate failed") {
		t.Fatalf("expected EvaluateThresholds to reject regression, got: %v", err)
	}
}
