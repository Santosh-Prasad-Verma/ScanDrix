// ScanDrix AI - Golden Benchmark Evaluation Engine (SDRX-Bench)
// Copyright (c) 2026 ScanDrix AI.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).

package benchmark

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// DefaultLineTolerance defines allowable line offset between ground truth and detection (+/- 3 lines).
const DefaultLineTolerance = 3

// EvaluateCase matches detected findings against annotated ground-truth defects for a single case.
func EvaluateCase(bCase BenchmarkCase, findings []ModelFindingAdapter, lineTolerance int) BenchmarkEvaluationResult {
	if lineTolerance <= 0 {
		lineTolerance = DefaultLineTolerance
	}

	isClean := bCase.Clean || len(bCase.AnnotatedDefects) == 0
	annotatedCount := len(bCase.AnnotatedDefects)
	matchedDefects := make([]bool, annotatedCount)
	matchedFindings := make(map[int]bool)

	defectCats := make(map[string]int)
	findingCats := make(map[string]int)
	matchedCats := make(map[string]int)

	for _, d := range bCase.AnnotatedDefects {
		cat := strings.ToLower(strings.TrimSpace(d.Category))
		if cat == "" {
			cat = "general"
		}
		defectCats[cat]++
	}
	for _, f := range findings {
		cat := strings.ToLower(strings.TrimSpace(f.Category))
		if cat == "" {
			cat = "general"
		}
		findingCats[cat]++
	}

	for defectIdx, defect := range bCase.AnnotatedDefects {
		cleanDefectPath := normalizeBenchmarkPath(defect.FilePath)
		if cleanDefectPath == "" || defect.LineNumber <= 0 {
			continue
		}

		for findingIdx, finding := range findings {
			if matchedFindings[findingIdx] {
				continue
			}

			cleanFindingPath := normalizeBenchmarkPath(finding.FilePath)
			if cleanFindingPath == "" || finding.StartLine <= 0 {
				continue
			}

			// Permit repository-root prefixes, but do not match partial path components.
			if !benchmarkPathsMatch(cleanFindingPath, cleanDefectPath) {
				continue
			}

			lineDiff := finding.StartLine - defect.LineNumber
			if lineDiff < 0 {
				lineDiff = -lineDiff
			}
			if lineDiff <= lineTolerance {
				matchedDefects[defectIdx] = true
				matchedFindings[findingIdx] = true
				cat := strings.ToLower(strings.TrimSpace(defect.Category))
				if cat == "" {
					cat = "general"
				}
				matchedCats[cat]++
				break
			}
		}
	}

	tp := 0
	for _, matched := range matchedDefects {
		if matched {
			tp++
		}
	}
	fp := len(findings) - len(matchedFindings)
	if fp < 0 {
		fp = 0
	}
	fn := annotatedCount - tp
	if fn < 0 {
		fn = 0
	}

	var precision, recall, f1 float64
	if isClean {
		// Clean PR: zero findings yields 1.0 precision and 1.0 recall; any finding yields 0 precision.
		recall = 1.0
		if fp == 0 {
			precision = 1.0
			f1 = 1.0
		}
	} else {
		if tp+fp > 0 {
			precision = float64(tp) / float64(tp+fp)
		}
		if tp+fn > 0 {
			recall = float64(tp) / float64(tp+fn)
		}
		if precision+recall > 0 {
			f1 = 2 * (precision * recall) / (precision + recall)
		}
	}

	return BenchmarkEvaluationResult{
		CaseID:         bCase.ID,
		Repository:     bCase.Repository,
		Language:       bCase.Language,
		DiffSizeBucket: classifyDiffSizeBucket(bCase.DiffContent),
		IsClean:        isClean,
		DefectCats:     defectCats,
		FindingCats:    findingCats,
		MatchedCats:    matchedCats,
		TruePositives:  tp,
		FalsePositives: fp,
		FalseNegatives: fn,
		Precision:      precision,
		Recall:         recall,
		F1Score:        f1,
	}
}

func classifyDiffSizeBucket(diffContent string) string {
	changed := 0
	for _, line := range strings.Split(diffContent, "\n") {
		if strings.HasPrefix(line, "+++ ") || strings.HasPrefix(line, "--- ") {
			continue
		}
		if strings.HasPrefix(line, "+") || strings.HasPrefix(line, "-") {
			changed++
		}
	}
	switch {
	case changed <= 50:
		return "small"
	case changed <= 300:
		return "medium"
	default:
		return "large"
	}
}

func normalizeBenchmarkPath(path string) string {
	clean := filepath.ToSlash(filepath.Clean(strings.TrimSpace(path)))
	if clean == "." {
		return ""
	}
	return strings.TrimPrefix(clean, "./")
}

func benchmarkPathsMatch(findingPath, defectPath string) bool {
	return findingPath == defectPath ||
		strings.HasSuffix(findingPath, "/"+defectPath) ||
		strings.HasSuffix(defectPath, "/"+findingPath)
}

// AggregateSuite aggregates results across all benchmark cases and computes per-language, per-category, and clean FPR metrics.
func AggregateSuite(results []BenchmarkEvaluationResult, duration time.Duration) BenchmarkSuiteReport {
	report := BenchmarkSuiteReport{
		TotalCases:        len(results),
		ResultsByLanguage: make(map[string]LanguageMetrics),
		ResultsByCategory: make(map[string]CategoryMetrics),
		ResultsByDiffSize: make(map[string]DiffSizeMetrics),
		Runtime: RuntimeTelemetry{
			Unavailable: []string{"tool_hit_rate", "no_verdict_timeout_rate", "cost_per_pr_usd", "latency_p95_ms"},
		},
		CaseResults: results,
		Duration:    duration,
	}

	if len(results) == 0 {
		return report
	}

	var totalTP, totalFP, totalFN int
	var sumPrecision, sumRecall, sumF1 float64

	for _, res := range results {
		totalTP += res.TruePositives
		totalFP += res.FalsePositives
		totalFN += res.FalseNegatives

		sumPrecision += res.Precision
		sumRecall += res.Recall
		sumF1 += res.F1Score

		isClean := res.IsClean || (res.TruePositives+res.FalseNegatives == 0)
		if isClean {
			report.CleanPRsTested++
			if res.FalsePositives > 0 {
				report.CleanPRsWithFP++
				report.CleanFalsePositives += res.FalsePositives
			}
		}

		lang := strings.TrimSpace(res.Language)
		if lang == "" {
			lang = "unknown"
		}
		metrics := report.ResultsByLanguage[lang]
		metrics.Cases++
		if isClean {
			metrics.CleanCases++
			if res.FalsePositives > 0 {
				metrics.CleanCasesFlagged++
			}
		}
		metrics.TotalDefects += (res.TruePositives + res.FalseNegatives)
		metrics.TruePositives += res.TruePositives
		metrics.FalsePositives += res.FalsePositives
		report.ResultsByLanguage[lang] = metrics

		bucket := strings.TrimSpace(res.DiffSizeBucket)
		if bucket == "" {
			bucket = "small"
		}
		dm := report.ResultsByDiffSize[bucket]
		dm.Cases++
		dm.TruePositives += res.TruePositives
		dm.FalsePositives += res.FalsePositives
		dm.TotalDefects += res.TruePositives + res.FalseNegatives
		report.ResultsByDiffSize[bucket] = dm

		for cat, count := range res.DefectCats {
			cm := report.ResultsByCategory[cat]
			cm.TotalDefects += count
			report.ResultsByCategory[cat] = cm
		}
		for cat, matched := range res.MatchedCats {
			cm := report.ResultsByCategory[cat]
			cm.TruePositives += matched
			report.ResultsByCategory[cat] = cm
		}
		for cat, count := range res.FindingCats {
			matched := res.MatchedCats[cat]
			cm := report.ResultsByCategory[cat]
			if count > matched {
				cm.FalsePositives += (count - matched)
			}
			report.ResultsByCategory[cat] = cm
		}
	}

	for lang, metrics := range report.ResultsByLanguage {
		if metrics.CleanCases > 0 {
			metrics.CleanFalsePositiveRate = float64(metrics.CleanCasesFlagged) / float64(metrics.CleanCases)
		}
		if metrics.TruePositives+metrics.FalsePositives > 0 {
			metrics.Precision = float64(metrics.TruePositives) / float64(metrics.TruePositives+metrics.FalsePositives)
		} else if metrics.CleanCases > 0 && metrics.FalsePositives == 0 {
			metrics.Precision = 1.0
		}
		if metrics.TotalDefects > 0 {
			metrics.Recall = float64(metrics.TruePositives) / float64(metrics.TotalDefects)
		} else if metrics.CleanCases > 0 {
			metrics.Recall = 1.0
		}
		if metrics.Precision+metrics.Recall > 0 {
			metrics.F1Score = 2 * (metrics.Precision * metrics.Recall) / (metrics.Precision + metrics.Recall)
		}
		report.ResultsByLanguage[lang] = metrics
	}

	for cat, cm := range report.ResultsByCategory {
		if cm.TruePositives+cm.FalsePositives > 0 {
			cm.Precision = float64(cm.TruePositives) / float64(cm.TruePositives+cm.FalsePositives)
		}
		if cm.TotalDefects > 0 {
			cm.Recall = float64(cm.TruePositives) / float64(cm.TotalDefects)
		}
		if cm.Precision+cm.Recall > 0 {
			cm.F1Score = 2 * (cm.Precision * cm.Recall) / (cm.Precision + cm.Recall)
		}
		report.ResultsByCategory[cat] = cm
	}

	for bucket, dm := range report.ResultsByDiffSize {
		if dm.TruePositives+dm.FalsePositives > 0 {
			dm.Precision = float64(dm.TruePositives) / float64(dm.TruePositives+dm.FalsePositives)
		}
		if dm.TotalDefects > 0 {
			dm.Recall = float64(dm.TruePositives) / float64(dm.TotalDefects)
		}
		if dm.Precision+dm.Recall > 0 {
			dm.F1Score = 2 * (dm.Precision * dm.Recall) / (dm.Precision + dm.Recall)
		}
		if dm.Cases > 0 {
			dm.FPPerPR = float64(dm.FalsePositives) / float64(dm.Cases)
		}
		report.ResultsByDiffSize[bucket] = dm
	}

	n := float64(len(results))
	report.TotalGroundTruthDefects = totalTP + totalFN
	report.TotalDetectedFindings = totalTP + totalFP
	if n > 0 {
		report.FPPerPR = float64(totalFP) / n
	}
	if report.CleanPRsTested > 0 {
		report.CleanFalsePositiveRate = float64(report.CleanPRsWithFP) / float64(report.CleanPRsTested)
	}
	if totalTP+totalFP > 0 {
		report.FalseDiscoveryRate = float64(totalFP) / float64(totalTP+totalFP)
	}
	report.MacroPrecision = sumPrecision / n
	report.MacroRecall = sumRecall / n
	report.MacroF1Score = sumF1 / n

	return report
}

// EvaluateThresholds checks caller-selected limits against a report.
// Passing this check does not establish model quality unless the input predictions
// come from a representative, independently labeled evaluation set.
func EvaluateThresholds(report BenchmarkSuiteReport, thresh BenchmarkThresholds) error {
	var failures []string

	if thresh.RequireCleanCasesTested && report.CleanPRsTested == 0 {
		failures = append(failures, "clean_prs_tested is 0: clean-code false-positive suite is required")
	}
	if report.MacroPrecision < thresh.MinPrecision {
		failures = append(failures, fmt.Sprintf("macro precision %.3f below minimum %.3f", report.MacroPrecision, thresh.MinPrecision))
	}
	if report.MacroRecall < thresh.MinRecall {
		failures = append(failures, fmt.Sprintf("macro recall %.3f below minimum %.3f", report.MacroRecall, thresh.MinRecall))
	}
	if report.CleanPRsTested > 0 && report.CleanFalsePositiveRate > thresh.MaxCleanFalsePosRate {
		failures = append(failures, fmt.Sprintf("clean PR false-positive rate %.3f exceeds maximum %.3f (%d/%d clean PRs flagged)",
			report.CleanFalsePositiveRate, thresh.MaxCleanFalsePosRate, report.CleanPRsWithFP, report.CleanPRsTested))
	}
	if report.FalseDiscoveryRate > thresh.MaxFalseDiscoveryRate {
		failures = append(failures, fmt.Sprintf("false-discovery rate %.3f exceeds maximum %.3f",
			report.FalseDiscoveryRate, thresh.MaxFalseDiscoveryRate))
	}

	langs := make([]string, 0, len(report.ResultsByLanguage))
	for lang := range report.ResultsByLanguage {
		langs = append(langs, lang)
	}
	sort.Strings(langs)
	for _, lang := range langs {
		lm := report.ResultsByLanguage[lang]
		if lm.Precision < thresh.MinLanguagePrecision {
			failures = append(failures, fmt.Sprintf("language %q precision %.3f below minimum %.3f", lang, lm.Precision, thresh.MinLanguagePrecision))
		}
		if lm.TotalDefects > 0 && lm.Recall < thresh.MinLanguageRecall {
			failures = append(failures, fmt.Sprintf("language %q recall %.3f below minimum %.3f", lang, lm.Recall, thresh.MinLanguageRecall))
		}
	}

	if len(failures) > 0 {
		return fmt.Errorf("benchmark quality gate failed: %s", strings.Join(failures, "; "))
	}
	return nil
}

// LoadBenchmarkCases reads benchmark cases from a JSON dataset file.
func LoadBenchmarkCases(filePath string) ([]BenchmarkCase, error) {
	data, err := os.ReadFile(filePath)
	if err != nil {
		return nil, fmt.Errorf("failed reading benchmark cases from %s: %w", filePath, err)
	}

	var cases []BenchmarkCase
	if err := json.Unmarshal(data, &cases); err != nil {
		return nil, fmt.Errorf("failed unmarshaling benchmark cases: %w", err)
	}

	return cases, nil
}
