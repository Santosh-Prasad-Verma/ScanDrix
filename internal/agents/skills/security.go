// ═══════════════════════════════════════════════════════════════
// ScanDrix AI - Enterprise Dynamic Skills Security Validator
// Copyright (c) 2026 ScanDrix AI.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).
// ═══════════════════════════════════════════════════════════════

package skills

import (
	"fmt"
	"regexp"
	"strings"
)

var (
	unsafeSkillInstructionRe = regexp.MustCompile(`(?i)(?:<!--|<script\b|\$\([^\)]+\)|(?:curl|wget)\s+[^\n]*\|\s*(?:bash|sh)\b|rm\s+-rf\s+/)`)
	blockedSkillTools        = map[string]bool{
		"exec_unrestricted": true,
		"host_shell":        true,
		"raw_socket":        true,
	}
)

// ValidateSkillManifestSafety audits a parsed skill manifest before serving,
// enabling, or injecting it into a review prompt, rejecting prompt/HTML
// injections, command-substitution payloads, or unpermitted host tools.
func ValidateSkillManifestSafety(m *SkillManifest) error {
	if m == nil {
		return fmt.Errorf("skill manifest is nil")
	}
	if strings.TrimSpace(m.Name) == "" {
		return fmt.Errorf("skill manifest missing required name")
	}
	if unsafeSkillInstructionRe.MatchString(m.Instructions) || unsafeSkillInstructionRe.MatchString(m.Description) {
		return fmt.Errorf("skill %q rejected by security audit: unsafe embedded directive or shell payload detected", m.Name)
	}
	for _, tool := range m.AllowedTools {
		if blockedSkillTools[strings.ToLower(strings.TrimSpace(tool))] {
			return fmt.Errorf("skill %q rejected by security audit: dangerous tool %q not permitted", m.Name, tool)
		}
	}
	return nil
}
