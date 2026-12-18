// ═══════════════════════════════════════════════════════════════
// ScanDrix AI - Enterprise Rule System
// File: file_patterns.go
// ═══════════════════════════════════════════════════════════════

package utils

import (
	"path"
	"path/filepath"
	"strings"
)

// RuleFilePatterns lists the recognized IDE and repo rule files.
var RuleFilePatterns = []string{
	// Cursor
	".cursorrules",
	".cursor/rules/**/*.mdc",
	".cursor/rules/**/*.md",

	// GitHub Copilot
	".github/copilot-instructions.md",
	".github/instructions/**/*.instructions.md",

	// Agentic
	"AGENTS.md",
	".agents.md",
	".agent.md",
	".agents/rules/**",

	// Claude
	"CLAUDE.md",
	".claude/settings.json",

	// Windsurf
	".windsurfrules",

	// Sourcegraph Cody
	".sourcegraph/**/*.rule.md",

	// OpenCode
	".opencode.json",

	// Aider
	".aider.conf.yml",
	".aiderignore",

	// ScanDrix / generic repo rules
	".scandrix/rules/**",
	".drixy/rules/**",
	".drixy/rules.yaml",
	".drixy/rules.yml",
	".drixy/rules.json",
	".rules/**/*",
	"rules/**/*.md",
	"docs/coding-standards/**/*",
}

// RuleFileDiscoveryPatterns expands root patterns to also discover nested per-directory rule files in monorepos.
var RuleFileDiscoveryPatterns = func() []string {
	res := make([]string, 0, len(RuleFilePatterns)*2)
	res = append(res, RuleFilePatterns...)
	for _, p := range RuleFilePatterns {
		res = append(res, "**/"+p)
	}
	return res
}()

// MatchDoublestarGlob evaluates glob patterns including zero-or-more directory wildcards (`**`)
// cleanly without regex compilation or backtracking (safe for untrusted repo paths).
func MatchDoublestarGlob(pattern, target string) bool {
	pClean := strings.TrimPrefix(strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(pattern)), "./"), "/")
	tClean := strings.TrimPrefix(strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(target)), "./"), "/")
	if pClean == "" || tClean == "" {
		return false
	}
	if pClean == "**" || pClean == "**/*" || strings.EqualFold(pClean, tClean) {
		return true
	}

	if expanded := expandBracePattern(pClean); len(expanded) > 1 {
		tSegs := strings.Split(strings.ToLower(tClean), "/")
		for _, exp := range expanded {
			pSegs := strings.Split(strings.ToLower(exp), "/")
			if matchSegments(pSegs, tSegs) {
				return true
			}
		}
		return false
	}

	pSegs := strings.Split(strings.ToLower(pClean), "/")
	tSegs := strings.Split(strings.ToLower(tClean), "/")
	return matchSegments(pSegs, tSegs)
}

// expandBracePattern expands a single "{a,b,c}" glob group (e.g. "*.{ts,tsx,js,jsx}").
func expandBracePattern(pattern string) []string {
	open := strings.IndexByte(pattern, '{')
	if open < 0 {
		return []string{pattern}
	}
	close := strings.IndexByte(pattern[open:], '}')
	if close < 0 {
		return []string{pattern}
	}
	close += open
	prefix := pattern[:open]
	suffix := pattern[close+1:]
	parts := strings.Split(pattern[open+1:close], ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		out = append(out, prefix+part+suffix)
	}
	if len(out) == 0 {
		return []string{pattern}
	}
	return out
}

func matchSegments(pat, seg []string) bool {
	// Iterative DP avoids exponential branching if a pattern repeats `**`.
	pi, si := 0, 0
	starPatIdx, starSegIdx := -1, -1

	for si < len(seg) {
		if pi < len(pat) && pat[pi] == "**" {
			starPatIdx = pi
			starSegIdx = si
			pi++
			continue
		}
		if pi < len(pat) {
			if matched, err := path.Match(pat[pi], seg[si]); err == nil && matched {
				pi++
				si++
				continue
			}
		}
		if starPatIdx != -1 {
			pi = starPatIdx + 1
			starSegIdx++
			si = starSegIdx
			continue
		}
		return false
	}

	for pi < len(pat) && pat[pi] == "**" {
		pi++
	}
	return pi == len(pat)
}

// IsIdeRuleSource checks whether the given path corresponds to a known IDE or coding-agent instruction file,
// including nested monorepo subdirectories (`RuleFileDiscoveryPatterns`).
func IsIdeRuleSource(sourcePath string) bool {
	if sourcePath == "" {
		return false
	}
	clean := strings.TrimPrefix(strings.TrimPrefix(filepath.ToSlash(filepath.Clean(sourcePath)), "./"), "/")
	if clean == "" || clean == "." {
		return false
	}
	lower := strings.ToLower(clean)

	for _, p := range RuleFilePatterns {
		lp := strings.ToLower(p)
		if lower == lp || strings.HasSuffix(lower, "/"+lp) {
			return true
		}
		if MatchDoublestarGlob(lp, lower) || MatchDoublestarGlob("**/"+lp, lower) {
			return true
		}
	}
	return false
}

// SplitRulePathGlobs splits a comma-joined rule path into individual glob patterns, respecting brace expansion.
func SplitRulePathGlobs(rulePath string) []string {
	var globs []string
	var current strings.Builder
	braceDepth := 0
	bracketDepth := 0
	parenDepth := 0
	escaped := false

	for _, r := range rulePath {
		if escaped {
			escaped = false
			current.WriteRune(r)
			continue
		}
		if r == '\\' {
			escaped = true
			current.WriteRune(r)
			continue
		}

		if r == '{' && bracketDepth == 0 {
			braceDepth++
		} else if r == '}' && braceDepth > 0 && bracketDepth == 0 {
			braceDepth--
		} else if r == '[' && bracketDepth == 0 {
			bracketDepth++
		} else if r == ']' && bracketDepth > 0 {
			bracketDepth--
		} else if r == '(' && bracketDepth == 0 {
			parenDepth++
		} else if r == ')' && parenDepth > 0 && bracketDepth == 0 {
			parenDepth--
		}

		if r == ',' && braceDepth == 0 && bracketDepth == 0 && parenDepth == 0 {
			trimmed := strings.TrimSpace(current.String())
			if trimmed != "" {
				globs = append(globs, trimmed)
			}
			current.Reset()
			continue
		}
		current.WriteRune(r)
	}

	trimmed := strings.TrimSpace(current.String())
	if trimmed != "" {
		globs = append(globs, trimmed)
	}
	return globs
}

// ExtractRepoSubdirFromIdeSource returns the repository sub-directory prefix for a nested rule file.
func ExtractRepoSubdirFromIdeSource(sourceFilePath string) string {
	if sourceFilePath == "" {
		return ""
	}
	clean := filepath.ToSlash(sourceFilePath)
	dir := path.Dir(clean)
	if dir == "." || dir == "/" || dir == "" {
		return ""
	}

	markers := []string{
		".cursor/rules",
		".cursor",
		".github/instructions",
		".github",
		".agents/rules",
		".agents",
		".scandrix/rules",
		".scandrix",
		".drixy/rules",
		".drixy",
		".sourcegraph",
		".rules",
		"rules",
		"docs/coding-standards",
	}

	for _, marker := range markers {
		if dir == marker {
			return ""
		}
		if strings.HasSuffix(dir, "/"+marker) {
			trimmed := strings.TrimSuffix(dir, "/"+marker)
			return strings.TrimPrefix(trimmed, "/")
		}
	}

	return dir
}

// ValidateAndScopeIdeRulePath ensures rule path globs target actual code rather than the rule file itself.
func ValidateAndScopeIdeRulePath(llmPath, sourceFilePath string) string {
	subdir := ExtractRepoSubdirFromIdeSource(sourceFilePath)
	subdirGlob := "**/*"
	if subdir != "" {
		subdirGlob = subdir + "/**/*"
	}

	trimmed := strings.TrimSpace(llmPath)
	if trimmed == "" || trimmed == sourceFilePath {
		return subdirGlob
	}

	// If the path targets the rule definitions directory, redirect to source subdir
	if strings.Contains(trimmed, ".cursor") || strings.Contains(trimmed, ".drixy") || strings.Contains(trimmed, ".agents") {
		return subdirGlob
	}

	if trimmed == "**/*" && subdir != "" {
		return subdirGlob
	}

	return trimmed
}

// FileMatchesRulePath tests whether a given repository file path matches a rule glob pattern.
func FileMatchesRulePath(filePath, pattern string) bool {
	cleanFile := strings.TrimPrefix(strings.TrimPrefix(filepath.ToSlash(filePath), "./"), "/")
	globs := SplitRulePathGlobs(pattern)
	if len(globs) == 0 {
		return true
	}

	for _, g := range globs {
		g = strings.TrimPrefix(strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(g)), "./"), "/")
		if g == "" || g == "**/*" || g == "*" || g == "**" {
			return true
		}
		if g == cleanFile {
			return true
		}
		if strings.HasSuffix(g, "/") && strings.HasPrefix(cleanFile, g) {
			return true
		}
		if MatchDoublestarGlob(g, cleanFile) {
			return true
		}
		if !strings.Contains(g, "/") {
			if matched, err := path.Match(g, path.Base(cleanFile)); err == nil && matched {
				return true
			}
		}
	}
	return false
}
