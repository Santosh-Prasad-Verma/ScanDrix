// ScanDrix AI - Two-Stage Rule Evidence Verifier (Kodus kody-rule-evidence pattern)
// Copyright (c) 2026 ScanDrix AI.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).

package orchestrator

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// RuleEvidenceVerdict classifies the Stage-2 rule evidence outcome.
type RuleEvidenceVerdict string

const (
	RuleVerdictViolated             RuleEvidenceVerdict = "violated"
	RuleVerdictSatisfied            RuleEvidenceVerdict = "satisfied"
	RuleVerdictNotApplicable        RuleEvidenceVerdict = "not_applicable"
	RuleVerdictInsufficientEvidence RuleEvidenceVerdict = "insufficient_evidence"
)

// RuleEvidenceRead captures a single real repository read tagged line: content.
type RuleEvidenceRead struct {
	Path      string
	StartLine int
	Content   string
}

// RuleEvidenceResult captures the outcome of the 2-stage rule evidence check.
type RuleEvidenceResult struct {
	Verdict            RuleEvidenceVerdict `json:"verdict"`
	Rationale          string              `json:"rationale"`
	CitedPath          string              `json:"citedPath,omitempty"`
	CitedLine          int                 `json:"citedLine,omitempty"`
	PinnedByTest       bool                `json:"pinnedByTest,omitempty"`
	ReadVerifiedInCode bool                `json:"readVerifiedInCode"`
}

// RuleEvidenceCollector fetches real repository context lines for Stage 1.
type RuleEvidenceCollector func(ctx context.Context, finding AgentFinding, rule DrixyRule) ([]RuleEvidenceRead, error)

// RuleEvidenceJudgeFunc runs the separate Stage-2 LLM judge returning JSON verdict.
type RuleEvidenceJudgeFunc func(ctx context.Context, systemPrompt, userPrompt string) (string, error)

const RuleEvidenceJudgeSystemPrompt = `You are a strict Stage-2 team-rule evidence verifier.
Inspect the Stage-1 verbatim repository reads (never guess lines not shown) and return ONE verdict:
- "violated": code clearly violates the rule AND no existing regression test pins the behavior as intentional.
- "satisfied": code or an upstream guard/helper already satisfies the rule.
- "not_applicable": rule does not apply to this path/context/claim.
- "insufficient_evidence": gathered reads are missing or ambiguous to prove violation (default when uncertain).
Return ONLY JSON: {"verdict":"violated|satisfied|not_applicable|insufficient_evidence","rationale":"...","citedPath":"...","citedLine":<int>,"pinnedByTest":true|false}.`

var ruleReadLinePrefixRe = regexp.MustCompile(`^\s*(\d+)\s*[:|\t]\s?(.*)$`)

// ReadsContainLine verifies in plain Go code that Stage-1 reads actually returned a non-empty
// line at (path, lineNumber). Stops hallucinated evidence before Stage 2 or posting.
func ReadsContainLine(reads []RuleEvidenceRead, targetPath string, lineNumber int) bool {
	if len(reads) == 0 || strings.TrimSpace(targetPath) == "" {
		return false
	}
	normTarget := normalizeRuleEvidencePath(targetPath)
	for _, r := range reads {
		normRead := normalizeRuleEvidencePath(r.Path)
		if normRead == "" || (normRead != normTarget && !strings.HasSuffix(normRead, "/"+normTarget) && !strings.HasSuffix(normTarget, "/"+normRead)) {
			continue
		}
		lines := strings.Split(strings.ReplaceAll(r.Content, "\r\n", "\n"), "\n")
		nextLine := r.StartLine
		if nextLine <= 0 {
			nextLine = 1
		}
		for _, raw := range lines {
			ln := nextLine
			body := raw
			if m := ruleReadLinePrefixRe.FindStringSubmatch(raw); len(m) == 3 {
				if parsed, err := strconv.Atoi(m[1]); err == nil && parsed > 0 {
					ln = parsed
					body = m[2]
					nextLine = parsed + 1
				} else {
					nextLine++
				}
			} else {
				nextLine++
			}
			if lineNumber <= 0 {
				if strings.TrimSpace(body) != "" {
					return true
				}
				continue
			}
			if ln == lineNumber && strings.TrimSpace(body) != "" {
				return true
			}
		}
	}
	return false
}

// VerifyRuleFindingTwoStage runs Stage-1 read collection + Go readContainsLine check,
// followed by Stage-2 4-way judgment (including existing regression test awareness).
// Fails closed to insufficient_evidence whenever reads or judgment are missing.
func VerifyRuleFindingTwoStage(
	ctx context.Context,
	finding AgentFinding,
	rule DrixyRule,
	collect RuleEvidenceCollector,
	judge RuleEvidenceJudgeFunc,
) RuleEvidenceResult {
	if collect == nil || judge == nil {
		return RuleEvidenceResult{
			Verdict:   RuleVerdictInsufficientEvidence,
			Rationale: "two-stage evidence collector or judge not configured",
		}
	}

	reads, err := collect(ctx, finding, rule)
	if err != nil || len(reads) == 0 {
		return RuleEvidenceResult{
			Verdict:   RuleVerdictInsufficientEvidence,
			Rationale: "stage-1 repository evidence reads unavailable or empty",
		}
	}

	if !ReadsContainLine(reads, finding.FilePath, finding.StartLine) {
		return RuleEvidenceResult{
			Verdict:            RuleVerdictInsufficientEvidence,
			Rationale:          fmt.Sprintf("readContainsLine failed: %s:%d not present in stage-1 reads", finding.FilePath, finding.StartLine),
			ReadVerifiedInCode: false,
		}
	}

	var evidenceBuf strings.Builder
	fmt.Fprintf(&evidenceBuf, "Rule: %s\nRequirement: %s\nCandidate File: %s:%d\nClaim: %s\n\nStage-1 Verbatim Reads:\n",
		rule.Name, rule.Prompt, finding.FilePath, finding.StartLine, finding.Description)
	for _, r := range reads {
		fmt.Fprintf(&evidenceBuf, "--- %s (startLine=%d) ---\n%s\n", r.Path, r.StartLine, r.Content)
	}

	raw, jErr := judge(ctx, RuleEvidenceJudgeSystemPrompt, evidenceBuf.String())
	if jErr != nil || strings.TrimSpace(raw) == "" {
		return RuleEvidenceResult{
			Verdict:            RuleVerdictInsufficientEvidence,
			Rationale:          "stage-2 rule evidence judge failed or returned empty response",
			ReadVerifiedInCode: true,
		}
	}

	var parsed RuleEvidenceResult
	clean := stripCodeFence(raw)
	if uErr := json.Unmarshal([]byte(clean), &parsed); uErr != nil {
		return RuleEvidenceResult{
			Verdict:            RuleVerdictInsufficientEvidence,
			Rationale:          "stage-2 rule evidence judge returned invalid JSON",
			ReadVerifiedInCode: true,
		}
	}
	parsed.ReadVerifiedInCode = true

	// If a regression test explicitly pins this behavior, downgrade away from violated.
	if parsed.PinnedByTest && parsed.Verdict == RuleVerdictViolated {
		parsed.Verdict = RuleVerdictNotApplicable
		parsed.Rationale = "existing regression test pins this behavior: " + parsed.Rationale
	}

	switch parsed.Verdict {
	case RuleVerdictViolated, RuleVerdictSatisfied, RuleVerdictNotApplicable, RuleVerdictInsufficientEvidence:
		// If judge cited a different file:line, confirm it was genuinely read too.
		if parsed.Verdict == RuleVerdictViolated && parsed.CitedPath != "" && parsed.CitedLine > 0 {
			if !ReadsContainLine(reads, parsed.CitedPath, parsed.CitedLine) {
				parsed.Verdict = RuleVerdictInsufficientEvidence
				parsed.ReadVerifiedInCode = false
				parsed.Rationale = fmt.Sprintf("readContainsLine failed for cited %s:%d", parsed.CitedPath, parsed.CitedLine)
			}
		}
		return parsed
	default:
		parsed.Verdict = RuleVerdictInsufficientEvidence
		return parsed
	}
}

func normalizeRuleEvidencePath(p string) string {
	clean := strings.ReplaceAll(strings.TrimSpace(p), "\\", "/")
	clean = strings.TrimPrefix(clean, "./")
	clean = strings.TrimPrefix(clean, "/")
	return clean
}

func stripCodeFence(raw string) string {
	clean := strings.TrimSpace(raw)
	if strings.HasPrefix(clean, "```json") {
		clean = strings.TrimPrefix(clean, "```json")
		if idx := strings.LastIndex(clean, "```"); idx != -1 {
			clean = clean[:idx]
		}
		return strings.TrimSpace(clean)
	}
	if strings.HasPrefix(clean, "```") {
		clean = strings.TrimPrefix(clean, "```")
		if idx := strings.LastIndex(clean, "```"); idx != -1 {
			clean = clean[:idx]
		}
		return strings.TrimSpace(clean)
	}
	return clean
}
