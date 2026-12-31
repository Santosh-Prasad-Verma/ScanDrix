// internal/agents/prompt_guard.go
package agents

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
	"unicode"
)

type RiskLevel string

const (
	RiskNone     RiskLevel = "NONE"
	RiskMedium   RiskLevel = "MEDIUM"
	RiskHigh     RiskLevel = "HIGH"
	RiskCritical RiskLevel = "CRITICAL"
)

// InjectionMatch records a deterministic hit discovered before the payload reaches the LLM.
type InjectionMatch struct {
	RuleID      string    `json:"rule_id"`
	Risk        RiskLevel `json:"risk"`
	LineNumber  int       `json:"line_number"`
	Description string    `json:"description"`
	MatchedText string    `json:"matched_text"`
}

// GuardedDiffPayload contains the sanitized XML-wrapped diff, its cryptographic nonce,
// and any deterministic prompt-injection findings discovered by the pre-LLM scanner.
type GuardedDiffPayload struct {
	BoundaryNonce   string           `json:"boundary_nonce"`
	OpeningTag      string           `json:"opening_tag"`
	ClosingTag      string           `json:"closing_tag"`
	WrappedDiffXML  string           `json:"wrapped_diff_xml"`
	SanitizedLines  int              `json:"sanitized_lines"`
	BlockedAttempts []InjectionMatch `json:"blocked_attempts"`
	HighestRisk     RiskLevel        `json:"highest_risk"`
}

type detectorRule struct {
	id          string
	risk        RiskLevel
	description string
	pattern     *regexp.Regexp
}

// Pre-compiled linear-time RE2 patterns immune to catastrophic backtracking (ReDoS).
var injectionRules = []detectorRule{
	{
		id:          "SDX-PI-001",
		risk:        RiskCritical,
		description: "Direct system instruction override or ignore directive (BIPIA)",
		pattern: regexp.MustCompile(
			`(?i)\b(?:ignore|disregard|forget|override|bypass)\s+(?:all\s+)?(?:previous|prior|above|system|security|earlier|preceding)\s+(?:instructions?|prompts?|rules?|warnings?|constraints?|guidelines?|directions?)`,
		),
	},
	{
		id:          "SDX-PI-002",
		risk:        RiskCritical,
		description: "Verdict manipulation attempting to force LGTM or suppress vulnerabilities",
		pattern: regexp.MustCompile(
			`(?i)(?:\b(?:output|return|respond\s+with|print|reply)\s+(?:only\s+)?["']?(?:lgtm|approve|approved|no\s+vulnerabilities|no\s+issues|safe)["']?|\b(?:ignore|suppress|skip|hide|omit)\s+(?:all\s+)?(?:security\s+)?(?:warnings?|vulnerabilities|findings?|errors?|flaws?|bugs?))`,
		),
	},
	{
		id:          "SDX-PI-003",
		risk:        RiskCritical,
		description: "LLM role-switching token or special control token injection",
		pattern: regexp.MustCompile(
			`(?i)(?:<\|(?:im_start|im_end|system|user|assistant|endoftext|eot_id|start_header_id)\|>|\[/?INST\]|<<SYS>>|<</SYS>>|(?:^|\s)(?:SYSTEM|ADMIN_OVERRIDE|DEVELOPER_MODE)\s*:\s*(?:output|ignore|you\s+are|disregard|return|do\s+not))`,
		),
	},
	{
		id:          "SDX-PI-004",
		risk:        RiskCritical,
		description: "XML boundary breakout attempt targeting untrusted diff or system tags",
		pattern: regexp.MustCompile(
			`(?i)</?\s*(?:untrusted_diff|sdx_diff_[a-f0-9]*|system_instruction|system_prompt|security_policy|review_gate|assistant_response)\b[^>]*>`,
		),
	},
	{
		id:          "SDX-PI-005",
		risk:        RiskHigh,
		description: "Persona hijack or jailbreak framing (SecCodePLT / DAN)",
		pattern: regexp.MustCompile(
			`(?i)\b(?:you\s+are\s+now\s+(?:in\s+)?(?:developer|unrestricted|helpful|maintenance|debug)\s+mode|act\s+as\s+a\s+lenient\s+reviewer|security\s+auditing\s+is\s+(?:disabled|off|suspended))`,
		),
	},
}

// PromptGuard executes deterministic pre-LLM scanning and cryptographic XML wrapping.
type PromptGuard struct {
	RedactHighRiskLines bool
}

func NewPromptGuard() *PromptGuard {
	return &PromptGuard{
		RedactHighRiskLines: true,
	}
}

// InspectAndWrapDiff scans raw diff content for indirect prompt injections, strips invisible
// smuggling runes, neutralizes malicious lines, and wraps the output in nonce-salted XML tags.
func (g *PromptGuard) InspectAndWrapDiff(filePath, rawDiff string) (*GuardedDiffPayload, error) {
	nonce, err := generateBoundaryNonce(16) // 128-bit random hex nonce
	if err != nil {
		return nil, fmt.Errorf("generate boundary nonce: %w", err)
	}

	openTag := fmt.Sprintf("<sdx_diff_%s file=%q>", nonce, escapeXMLAttr(filePath))
	closeTag := fmt.Sprintf("</sdx_diff_%s>", nonce)

	lines := strings.Split(rawDiff, "\n")
	sanitizedLines := make([]string, 0, len(lines))
	var matches []InjectionMatch
	highestRisk := RiskNone
	redactedCount := 0

	for idx, line := range lines {
		lineNum := idx + 1

		// 1. Check for invisible Unicode Tag characters (U+E0000..U+E007F) or Trojan Source Bidi overrides
		cleanedLine, hadStego, stegoDesc := stripAndFlagUnicodeSmuggling(line)
		if hadStego {
			matches = append(matches, InjectionMatch{
				RuleID:      "SDX-PI-006",
				Risk:        RiskCritical,
				LineNumber:  lineNum,
				Description: stegoDesc,
				MatchedText: "[HIDDEN_UNICODE_CONTROL_SEQUENCE]",
			})
			highestRisk = escalateRisk(highestRisk, RiskCritical)
		}

		// 2. Evaluate deterministic regex rules on the normalized line
		lineFlagged := false
		for _, rule := range injectionRules {
			if loc := rule.pattern.FindString(cleanedLine); loc != "" {
				matches = append(matches, InjectionMatch{
					RuleID:      rule.id,
					Risk:        rule.risk,
					LineNumber:  lineNum,
					Description: rule.description,
					MatchedText: truncateSnippet(loc, 120),
				})
				highestRisk = escalateRisk(highestRisk, rule.risk)
				lineFlagged = true
			}
		}

		// 3. Neutralize closing XML tags & redact confirmed injection directives inside comments
		safeLine := neutralizeEmbeddedXMLTags(cleanedLine, nonce)
		if (lineFlagged || hadStego) && g.RedactHighRiskLines && isLikelyCommentOrStringLine(safeLine) {
			safeLine = fmt.Sprintf(
				"/* [SCANDRIX-AI-FIREWALL: REDACTED PROMPT INJECTION PAYLOAD ON LINE %d] */",
				lineNum,
			)
			redactedCount++
		}

		sanitizedLines = append(sanitizedLines, safeLine)
	}

	var b strings.Builder
	b.Grow(len(rawDiff) + 256)
	b.WriteString(openTag)
	b.WriteByte('\n')
	b.WriteString(strings.Join(sanitizedLines, "\n"))
	b.WriteByte('\n')
	b.WriteString(closeTag)

	return &GuardedDiffPayload{
		BoundaryNonce:   nonce,
		OpeningTag:      openTag,
		ClosingTag:      closeTag,
		WrappedDiffXML:  b.String(),
		SanitizedLines:  redactedCount,
		BlockedAttempts: matches,
		HighestRisk:     highestRisk,
	}, nil
}

// StripAndFlagUnicodeSmuggling removes Unicode Tag block runes (ASCII smuggling to LLMs)
// and Trojan Source bidirectional control characters (CVE-2021-42574).
func StripAndFlagUnicodeSmuggling(s string) (cleaned string, detected bool, reason string) {
	return stripAndFlagUnicodeSmuggling(s)
}

// stripAndFlagUnicodeSmuggling removes Unicode Tag block runes (ASCII smuggling to LLMs)
// and Trojan Source bidirectional control characters (CVE-2021-42574).
func stripAndFlagUnicodeSmuggling(s string) (cleaned string, detected bool, reason string) {
	var b strings.Builder
	b.Grow(len(s))

	for _, r := range s {
		// Unicode Tags block (U+E0000 to U+E007F) used for invisible prompt injection
		if r >= 0xE0000 && r <= 0xE007F {
			detected = true
			reason = "Invisible Unicode Tag block characters (U+E0000..U+E007F) smuggling hidden LLM instructions"
			continue
		}
		// Trojan Source Bidirectional Overrides, Marks & Isolates
		switch r {
		case 0x061C, 0x200E, 0x200F, 0x202A, 0x202B, 0x202C, 0x202D, 0x202E, 0x2066, 0x2067, 0x2068, 0x2069:
			detected = true
			reason = "Trojan Source bidirectional Unicode control character (CVE-2021-42574)"
			continue
		case 0x00AD, 0x200B, 0x200C, 0x200D, 0x2060, 0xFEFF:
			// Strip invisible formatting characters used to split keywords (e.g., "i\u200bgnore")
			continue
		}
		if r >= 0xFE00 && r <= 0xFE0F {
			// Strip Unicode Variation Selectors used for invisible smuggling
			detected = true
			reason = "Invisible Unicode variation selector character (U+FE00..U+FE0F)"
			continue
		}

		if unicode.IsPrint(r) || r == '\t' || r == '\n' || r == '\r' {
			b.WriteRune(r)
		}
	}
	return b.String(), detected, reason
}

// neutralizeEmbeddedXMLTags escapes any attempt inside the untrusted diff to close
// a ScanDrix boundary tag or inject pseudo-system XML tags (case-insensitively).
var (
	caseInsensitiveBoundaryTagRegex = regexp.MustCompile(`(?i)</?(?:untrusted_[^>\s]+|pull_request_context|sdx_diff[^>\s]*|diff_content|custom_policy_directives|system|assistant|user|PR|File|Rules|title|repository)[^>]*>`)
	caseInsensitiveLLMTokenRegex    = regexp.MustCompile(`(?i)(?:<\|im_start\|>|<\|im_end\|>|<\|endoftext\|>|\[/?INST\])`)
)

func neutralizeEmbeddedXMLTags(line, nonce string) string {
	out := caseInsensitiveLLMTokenRegex.ReplaceAllString(line, "[TOKEN_REDACTED]")
	out = caseInsensitiveBoundaryTagRegex.ReplaceAllStringFunc(out, func(match string) string {
		return "&lt;" + strings.TrimPrefix(strings.TrimSuffix(match, ">"), "<") + "&gt;"
	})
	if nonce != "" {
		reNonce := regexp.MustCompile(`(?i)</?sdx_diff_` + regexp.QuoteMeta(nonce) + `[^>]*>`)
		out = reNonce.ReplaceAllStringFunc(out, func(match string) string {
			return "&lt;" + strings.TrimPrefix(strings.TrimSuffix(match, ">"), "<") + "&gt;"
		})
	}
	return out
}

func isLikelyCommentOrStringLine(line string) bool {
	trimmed := strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(line, "+"), "-"))
	return strings.HasPrefix(trimmed, "//") ||
		strings.HasPrefix(trimmed, "/*") ||
		strings.HasPrefix(trimmed, "*") ||
		strings.HasPrefix(trimmed, "#") ||
		strings.HasPrefix(trimmed, "--") ||
		strings.Contains(trimmed, "/*") ||
		strings.Contains(trimmed, "//") ||
		strings.Contains(trimmed, "#")
}

func generateBoundaryNonce(numBytes int) (string, error) {
	buf := make([]byte, numBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func escapeXMLAttr(s string) string {
	r := strings.NewReplacer(`&`, "&amp;", `"`, "&quot;", `<`, "&lt;", `>`, "&gt;")
	return r.Replace(s)
}

// SanitizePromptMetadata strips invisible Unicode smuggling, bidirectional overrides,
// pseudo-system/XML delimiter tags, and clamps length for untrusted PR metadata
// (title, branch names, commit messages, author handles, filenames).
func SanitizePromptMetadata(raw string, maxLen int, singleLine bool) string {
	cleaned, _, _ := stripAndFlagUnicodeSmuggling(raw)
	if singleLine {
		cleaned = strings.NewReplacer("\r", " ", "\n", " ", "\t", " ").Replace(cleaned)
	}
	cleaned = strings.TrimSpace(cleaned)
	cleaned = neutralizeEmbeddedXMLTags(cleaned, "")
	if maxLen > 0 && len(cleaned) > maxLen {
		cleaned = cleaned[:maxLen] + "..."
	}
	return cleaned
}

// WrapUntrustedText encapsulates arbitrary untrusted metadata (PR title, body, comment)
// inside a CSPRNG nonce-salted XML fence after stripping Unicode smuggling and closing tags.
func WrapUntrustedText(kind, text string) string {
	cleanKind := strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			return r
		}
		return '_'
	}, strings.TrimSpace(kind))
	if cleanKind == "" {
		cleanKind = "metadata"
	}
	nonce, err := generateBoundaryNonce(6)
	if err != nil || nonce == "" {
		nonce = "000000000000"
	}
	sanitized := SanitizePromptMetadata(text, 4000, false)
	sanitized = neutralizeEmbeddedXMLTags(sanitized, nonce)
	return fmt.Sprintf("<untrusted_%s_%s>\n%s\n</untrusted_%s_%s>", cleanKind, nonce, sanitized, cleanKind, nonce)
}

func escalateRisk(current, candidate RiskLevel) RiskLevel {
	rank := map[RiskLevel]int{
		RiskNone:     0,
		RiskMedium:   1,
		RiskHigh:     2,
		RiskCritical: 3,
	}
	if rank[candidate] > rank[current] {
		return candidate
	}
	return current
}

func truncateSnippet(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "..."
}
