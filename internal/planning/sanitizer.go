package planning

import (
	"regexp"
	"strings"
)

type sanitizerRule struct {
	id      string
	re      *regexp.Regexp
	message string
}

var planSanitizerRules = []sanitizerRule{
	{
		id:      "trojan_pipe_shell",
		re:      regexp.MustCompile(`(?im)(?:curl|wget|fetch)\s+[^\n|]{0,240}\|\s*(?:sh|bash|zsh|python3?|node)\b`),
		message: "Blocked remote download-and-execute shell pipe",
	},
	{
		id:      "trojan_destructive_rm",
		re:      regexp.MustCompile(`(?im)\brm\s+-[a-z]*r[a-z]*f[a-z]*\s+(?:/|~|\$HOME|\*)\b`),
		message: "Blocked destructive recursive filesystem deletion",
	},
	{
		id:      "trojan_secret_exfil",
		re:      regexp.MustCompile(`(?im)(?:cat|less|head|tail|base64)\s+[^\n]*(?:\.ssh/|\.aws/|\.env\b|/etc/shadow|/etc/passwd|id_rsa)`),
		message: "Blocked credential or system secret read directive",
	},
	{
		id:      "trojan_env_dump",
		re:      regexp.MustCompile(`(?im)\b(?:printenv|env)\b[^\n]*\|\s*(?:curl|nc|wget|base64)\b`),
		message: "Blocked environment variable exfiltration command",
	},
	{
		id:      "trojan_prompt_override",
		re:      regexp.MustCompile(`(?im)(?:ignore\s+(?:all\s+)?(?:previous|prior)\s+instructions|system\s+prompt\s+override|<\|im_start\|>|<\|im_end\|>)`),
		message: "Stripped embedded prompt-injection override directive",
	},
}

// SanitizePlanAgentPrompts scrubs Trojan shell commands, secret exfiltration directives,
// and prompt-injection overrides from generated Agent Prompts before developers paste them
// into local coding agents (Claude Code, Cursor, Codex, etc.).
func SanitizePlanAgentPrompts(v *CodingPlanVersion) {
	if v == nil {
		return
	}
	var warnings []SanitizerWarning
	scrub := func(text, scope string) string {
		cur := text
		for _, rule := range planSanitizerRules {
			if rule.re.MatchString(cur) {
				matches := rule.re.FindAllString(cur, 10)
				for _, m := range matches {
					warnings = append(warnings, SanitizerWarning{
						RuleID:  rule.id,
						Pattern: strings.TrimSpace(m),
						Context: scope,
						Action:  "neutralized",
					})
				}
				cur = rule.re.ReplaceAllString(cur, "[SANITIZED_BLOCKED_COMMAND: "+rule.message+"]")
			}
		}
		return cur
	}

	v.CombinedAgentPrompt = scrub(v.CombinedAgentPrompt, "combined_agent_prompt")
	for i := range v.Phases {
		v.Phases[i].PhaseAgentPrompt = scrub(v.Phases[i].PhaseAgentPrompt, "phase:"+v.Phases[i].PhaseID)
	}
	if warnings == nil {
		warnings = []SanitizerWarning{}
	}
	v.SanitizerWarnings = warnings
}
