// ═══════════════════════════════════════════════════════════════
// ScanDrix AI - Mandatory deterministic false-positive funnel
// Copyright (c) 2026 ScanDrix AI.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).
// ═══════════════════════════════════════════════════════════════

package review

import (
	"context"
	"log/slog"
	"strings"

	"github.com/scandrix/backend/internal/review/diff"
	"github.com/scandrix/backend/internal/review/noisefunnel"
	"github.com/scandrix/backend/pkg/models"
)

// applyNoiseFunnel is the single verification gate for findings produced by
// every synthesis path (default gateway, AgentCore and multi-agent). It only
// drops a finding on positive counter-evidence; a missing check keeps the
// finding but marks it unverified.
func (o *Orchestrator) applyNoiseFunnel(
	ctx context.Context,
	task ExecutionTask,
	patches []*diff.FilePatch,
	findings []models.CodeFinding,
) []models.CodeFinding {
	if len(findings) == 0 {
		return findings
	}

	patchByPath, intervalsByFile := indexPatchesAndIntervals(patches)
	anchor := func(f models.CodeFinding) (models.CodeFinding, bool) {
		resolved, end, ok := resolveFindingToHunk(patches, patchByPath, intervalsByFile, f)
		return resolved, ok && end > 0
	}

	inputs := make([]noisefunnel.Input, 0, len(findings))
	for _, f := range findings {
		cited := strings.TrimSpace(f.ExistingCode)
		if cited == "" {
			cited = citedCodeForFinding(patches, f)
		}
		inputs = append(inputs, noisefunnel.Input{Finding: f, CitedCode: cited})
	}

	results := noisefunnel.Process(inputs, anchor)
	kept := noisefunnel.SelectKept(results)
	for _, r := range results {
		if r.Verdict != noisefunnel.VerdictDrop {
			continue
		}
		slog.Info("Noise funnel dropped review finding",
			"review_id", task.ReviewID,
			"fingerprint", r.Finding.Fingerprint,
			"file", r.Finding.FilePath,
			"reason", string(r.Reason),
			"detail", r.Detail)
	}
	if len(results) > len(kept) {
		slog.Info("Noise funnel summary",
			"review_id", task.ReviewID,
			"candidates", len(results),
			"kept", len(kept),
			"dropped", len(results)-len(kept))
	}
	return kept
}

// citedCodeForFinding returns the exact post-change lines around a finding
// from the parsed diff. It never summarizes or paraphrases code.
func citedCodeForFinding(patches []*diff.FilePatch, f models.CodeFinding) string {
	if f.StartLine <= 0 || f.EndLine <= 0 {
		return ""
	}
	lo, hi := f.StartLine-3, f.EndLine+3
	if lo < 1 {
		lo = 1
	}
	var lines []string
	for _, patch := range patches {
		if patch == nil {
			continue
		}
		path := patch.NewPath
		if path == "" {
			path = patch.OldPath
		}
		if path != f.FilePath && patch.OldPath != f.FilePath {
			continue
		}
		for _, hunk := range patch.Hunks {
			for _, line := range hunk.Lines {
				if line.Type == diff.LineDeletion || line.NewLineNo < lo || line.NewLineNo > hi {
					continue
				}
				lines = append(lines, line.Content)
				if len(lines) >= 80 {
					return strings.Join(lines, "\n")
				}
			}
		}
	}
	return strings.Join(lines, "\n")
}
