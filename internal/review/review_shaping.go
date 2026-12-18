// ScanDrix AI - Strict Finding Output Shaping & Fix Simplicity Check
// Copyright (c) 2026 ScanDrix AI.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).

package review

import (
	"regexp"
	"strings"

	"github.com/scandrix/backend/pkg/models"
)

const (
	// DefaultMaxCommentSentences caps LLM finding prose to stay scannable (Kodus format-and-shape).
	DefaultMaxCommentSentences = 2
	// MaxSimpleFixLineDelta flags bloated speculative rewrites as non-simple fixes.
	MaxSimpleFixLineDelta = 40
)

var scaffoldingLabelRe = regexp.MustCompile(`(?i)(?:^|\s+)(?:\*\*)?(?:what|why|how|impact|problem|explanation|recommendation|root\s*cause)\s*:?(?:\*\*)?\s*:?\s*`)

// ShapeFindingForComment strips verbose WHAT/WHY/HOW scaffolding and caps LLM prose
// to at most 2 sentences. Deterministic analyzer findings are returned verbatim to preserve
// exact rule provenance and wording.
func ShapeFindingForComment(f models.CodeFinding) models.CodeFinding {
	if isAnalyzerCodeFinding(f) {
		return f
	}
	shaped := f
	desc := strings.TrimSpace(scaffoldingLabelRe.ReplaceAllString(f.Description, " "))
	// Preserve quoted/callout sandbox proof lines appended by the microVM verifier.
	mainPart, proofSuffix := splitVerifierCallout(desc)
	mainPart = collapseWhitespace(mainPart)
	mainPart = capSentences(mainPart, DefaultMaxCommentSentences)
	if proofSuffix != "" {
		shaped.Description = strings.TrimSpace(mainPart + "\n\n" + proofSuffix)
	} else {
		shaped.Description = mainPart
	}
	return shaped
}

// CheckFixSimplicity reports whether a proposed fix patch is minimal and safe to show as a
// one-click suggestion block (rejects empty no-ops and sprawling >40-line rewrites).
func CheckFixSimplicity(f models.CodeFinding) (simple bool, reason string) {
	sdiff := strings.TrimSpace(f.SuggestedDiff)
	if sdiff == "" {
		return true, ""
	}
	isUnified := strings.HasPrefix(sdiff, "@@") ||
		strings.Contains(sdiff, "\n@@") ||
		strings.HasPrefix(sdiff, "--- ") ||
		strings.HasPrefix(sdiff, "+++ ") ||
		strings.HasPrefix(sdiff, "-") ||
		strings.HasPrefix(sdiff, "+") ||
		strings.Contains(sdiff, "\n-") ||
		strings.Contains(sdiff, "\n+")
	if !isUnified {
		// Raw replacement snippet (committable ```suggestion``` block): check line count directly.
		lines := strings.Count(sdiff, "\n") + 1
		if lines > MaxSimpleFixLineDelta {
			return false, "rewrite_too_large"
		}
		return true, ""
	}
	changedLines := 0
	for _, line := range strings.Split(sdiff, "\n") {
		if strings.HasPrefix(line, "--- ") || strings.HasPrefix(line, "+++ ") || strings.HasPrefix(line, "@@") {
			continue
		}
		if strings.HasPrefix(line, "+") || strings.HasPrefix(line, "-") {
			changedLines++
		}
	}
	if changedLines == 0 {
		return false, "no_changed_lines"
	}
	if changedLines > MaxSimpleFixLineDelta {
		return false, "rewrite_too_large"
	}
	return true, ""
}

func isAnalyzerCodeFinding(f models.CodeFinding) bool {
	if f.Evidence == nil {
		return false
	}
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(f.Evidence.RuleID)), "analyzer:")
}

func splitVerifierCallout(desc string) (main, suffix string) {
	idx := strings.Index(desc, "\n\n> ")
	if idx < 0 {
		return desc, ""
	}
	return strings.TrimSpace(desc[:idx]), strings.TrimSpace(desc[idx+2:])
}

func collapseWhitespace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func capSentences(text string, maxSentences int) string {
	if maxSentences <= 0 || text == "" {
		return text
	}
	count := 0
	for i := 0; i < len(text); i++ {
		ch := text[i]
		if ch == '.' || ch == '!' || ch == '?' {
			// Skip abbreviations/file extensions like "foo.go" or "e.g."
			if i+1 < len(text) && text[i+1] != ' ' && text[i+1] != '\n' {
				continue
			}
			count++
			if count >= maxSentences {
				return strings.TrimSpace(text[:i+1])
			}
		}
	}
	return text
}
