// ScanDrix AI - Decoupled Fixed-Model Severity Classifier (Kodus classify-severity pattern)
// Copyright (c) 2026 ScanDrix AI.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).

package review

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/scandrix/backend/internal/review/noisefunnel"
	"github.com/scandrix/backend/pkg/models"
)

// SeverityClassifierPromptFunc invokes a single consistent/pinned cheap model for severity rating
// so weak Finder models cannot inflate cosmetic nits to HIGH/CRITICAL.
type SeverityClassifierPromptFunc func(ctx context.Context, systemPrompt, userPrompt string) (string, error)

const severityClassifierSystemPrompt = `You classify code review finding severities consistently regardless of which model discovered them.
Return ONLY valid JSON: {"items":[{"index":0,"severity":"CRITICAL|HIGH|MEDIUM|LOW|INFO"}]}.
Rubric:
- CRITICAL: directly exploitable security breach, remote code execution, auth/tenant bypass, data loss, secret leak.
- HIGH: concrete runtime crash/panic, race condition, money/billing bug, broken production flow, serious injection/SSRF.
- MEDIUM: real behavioral bug on edge cases, resource leak, N+1 on hot path, missing error check with impact.
- LOW: minor maintainability, defensive hardening without reachable defect, non-hot-path inefficiency.
- INFO: pure style, naming, comments, docs, or FYI.`

// ReclassifyFindingsSeverity re-rates non-deterministic LLM findings via a single pinned classifier.
// Deterministic analyzer findings (Evidence.RuleID prefixed with "analyzer:") keep their original severity.
// On classifier error or invalid JSON, original severities are preserved cleanly.
func ReclassifyFindingsSeverity(
	ctx context.Context,
	findings []models.CodeFinding,
	classify SeverityClassifierPromptFunc,
) []models.CodeFinding {
	if len(findings) == 0 || classify == nil {
		return findings
	}

	out := append([]models.CodeFinding(nil), findings...)
	type itemRef struct {
		sliceIdx int
		payload  map[string]any
	}
	var refs []itemRef
	batchPayload := make([]map[string]any, 0, len(out))
	for i, f := range out {
		if f.Evidence != nil && strings.HasPrefix(strings.ToLower(f.Evidence.RuleID), "analyzer:") && !noisefunnel.IsUnverifiedHeuristicFinding(f) {
			continue // Never let LLM override verified deterministic scanner severity.
		}
		entry := map[string]any{
			"index":       len(refs),
			"category":    f.Category,
			"title":       f.Title,
			"description": truncateProse(f.Description, 320),
			"filePath":    f.FilePath,
		}
		refs = append(refs, itemRef{sliceIdx: i, payload: entry})
		batchPayload = append(batchPayload, entry)
	}
	if len(refs) == 0 {
		return out
	}

	rawInput, err := json.Marshal(batchPayload)
	if err != nil {
		return out
	}
	rawResp, err := classify(ctx, severityClassifierSystemPrompt, "Classify these findings:\n"+string(rawInput))
	if err != nil || strings.TrimSpace(rawResp) == "" {
		return out
	}

	clean := strings.TrimSpace(rawResp)
	if strings.HasPrefix(clean, "```json") {
		clean = strings.TrimPrefix(clean, "```json")
		if idx := strings.LastIndex(clean, "```"); idx != -1 {
			clean = clean[:idx]
		}
		clean = strings.TrimSpace(clean)
	} else if strings.HasPrefix(clean, "```") {
		clean = strings.TrimPrefix(clean, "```")
		if idx := strings.LastIndex(clean, "```"); idx != -1 {
			clean = clean[:idx]
		}
		clean = strings.TrimSpace(clean)
	}

	var parsed struct {
		Items []struct {
			Index    int    `json:"index"`
			Severity string `json:"severity"`
		} `json:"items"`
	}
	if err := json.Unmarshal([]byte(clean), &parsed); err != nil {
		return out
	}

	for _, it := range parsed.Items {
		if it.Index < 0 || it.Index >= len(refs) {
			continue
		}
		sev := parseFindingSeverity(it.Severity)
		if sev == "" {
			continue
		}
		out[refs[it.Index].sliceIdx].Severity = sev
	}
	return out
}

func parseFindingSeverity(raw string) models.FindingSeverity {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "CRITICAL":
		return models.SeverityCritical
	case "HIGH":
		return models.SeverityHigh
	case "MEDIUM":
		return models.SeverityMedium
	case "LOW":
		return models.SeverityLow
	case "INFO":
		return models.SeverityInfo
	default:
		return ""
	}
}

func truncateProse(s string, maxLen int) string {
	s = strings.TrimSpace(s)
	if len(s) <= maxLen {
		return s
	}
	return fmt.Sprintf("%s...", s[:maxLen-3])
}
