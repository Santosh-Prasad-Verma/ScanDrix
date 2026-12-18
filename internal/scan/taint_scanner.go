package scan

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/google/uuid"
	"github.com/scandrix/backend/pkg/models"
)

var (
	taintSourceAssignRe = regexp.MustCompile(`([a-zA-Z_][a-zA-Z0-9_]*)\s*(?::=|=)\s*.*(?:r\.URL\.Query|r\.FormValue|r\.Header\.Get|r\.Body|req\.body|req\.query|req\.params|request\.args|request\.json|request\.form|chi\.URLParam|c\.Param|os\.Getenv)`)
	taintCopyAssignRe   = regexp.MustCompile(`([a-zA-Z_][a-zA-Z0-9_]*)\s*(?::=|=)\s*(.+)$`)
	taintFuncDefRe      = regexp.MustCompile(`(?:func\s+(?:\([^)]+\)\s*)?([A-Za-z_][A-Za-z0-9_]*)\(([^)]*)\)|(?:async\s+)?function\s+([A-Za-z_][A-Za-z0-9_]*)\(([^)]*)\)|def\s+([A-Za-z_][A-Za-z0-9_]*)\(([^)]*)\))`)
	taintArrowFuncDefRe = regexp.MustCompile(`(?:export\s+)?(?:const|let|var)\s+([A-Za-z_][A-Za-z0-9_]*)\s*=\s*(?:async\s*)?\(([^)]*)\)\s*(?::\s*[^=]+)?=>\s*\{`)
	taintCallRe         = regexp.MustCompile(`([A-Za-z_][A-Za-z0-9_]*)\(([^)]*)\)`)
	taintSanitizerRe    = regexp.MustCompile(`(?i)(filepath\.Clean|pathguard|netguard|strconv\.Atoi|uuid\.Parse|html\.EscapeString|escapeHtml|parameterize|sql\.Named)`)
)

type taintSinkSpec struct {
	RuleID   string
	CWE      string
	Title    string
	Severity models.FindingSeverity
	Pattern  *regexp.Regexp
	Rem      string
}

var taintSinks = []taintSinkSpec{
	{
		RuleID:   "taint.sql_injection",
		CWE:      "CWE-89",
		Title:    "Source-to-Sink Tainted SQL Execution",
		Severity: models.SeverityCritical,
		Pattern:  regexp.MustCompile(`(?i)(?:db|tx|pool|conn)\.(?:Query|QueryRow|Exec)\w*\(([^)]*(?:fmt\.Sprintf|\+)` + `[^)]*)\)|cursor\.execute\(([^)]*(?:f"|f'|\+|%))`),
		Rem:      "Pass tainted values exclusively as parameterized query placeholders ($1, $2) instead of string formatting or concatenation.",
	},
	{
		RuleID:   "taint.command_injection",
		CWE:      "CWE-78",
		Title:    "Source-to-Sink Tainted OS Command Execution",
		Severity: models.SeverityCritical,
		Pattern:  regexp.MustCompile(`(?:exec\.Command(?:Context)?|child_process\.exec(?:Sync)?|os\.system|subprocess\.(?:run|Popen))\(`),
		Rem:      "Pass strict allowlisted command names and separate argv arguments without shell interpolation.",
	},
	{
		RuleID:   "taint.ssrf",
		CWE:      "CWE-918",
		Title:    "Source-to-Sink Tainted Outbound HTTP Request (SSRF)",
		Severity: models.SeverityHigh,
		Pattern:  regexp.MustCompile(`(?:http\.Get|http\.NewRequest|fetch|axios\.(?:get|post)|requests\.(?:get|post))\(`),
		Rem:      "Validate outbound URLs with private-IP/DNS-rebinding SSRF guards (netguard) before issuing network requests.",
	},
	{
		RuleID:   "taint.path_traversal",
		CWE:      "CWE-22",
		Title:    "Source-to-Sink Tainted Filesystem Access (Path Traversal)",
		Severity: models.SeverityHigh,
		Pattern:  regexp.MustCompile(`(?:os\.ReadFile|os\.Open|ioutil\.ReadFile|fs\.readFile|open)\(`),
		Rem:      "Canonicalize target paths with filepath.Clean and verify prefix containment inside the designated workspace root.",
	},
}

type taintHelperFunc struct {
	Name   string
	File   string
	Line   int
	Params []string
	Lines  []string
}

type taintHelperIndex struct {
	byQualified map[string]taintHelperFunc
	bySimple    map[string][]taintHelperFunc
}

func (idx taintHelperIndex) lookup(callerFile, callee string) []taintHelperFunc {
	if h, ok := idx.byQualified[callerFile+"::"+callee]; ok {
		out := []taintHelperFunc{h}
		for _, other := range idx.bySimple[callee] {
			if other.File != callerFile || other.Line != h.Line {
				out = append(out, other)
			}
		}
		return out
	}
	return idx.bySimple[callee]
}

// AnalyzeTaintFlows traces untrusted entry-point values through intra-file assignments and
// multi-hop inter-procedural helper calls across ScannedFile entries into dangerous execution sinks.
func AnalyzeTaintFlows(files []ScannedFile) []ScanFinding {
	helpers := buildHelperIndex(files)
	var findings []ScanFinding
	seen := make(map[string]bool)

	for _, f := range files {
		if strings.TrimSpace(f.Content) == "" || strings.HasSuffix(f.RelativePath, "_test.go") {
			continue
		}
		lines := strings.Split(f.Content, "\n")
		taintedVars := make(map[string]string) // var -> trace origin string

		for idx, raw := range lines {
			lineNo := idx + 1
			line := strings.TrimSpace(raw)
			if line == "" || strings.HasPrefix(line, "//") || strings.HasPrefix(line, "#") {
				continue
			}

			// Isolate intra-file taint map per function definition so unrelated handlers stay clean.
			if isFuncDefinitionLine(raw) {
				taintedVars = make(map[string]string)
			}

			// 1. Direct entry-point taint source assignment
			if m := taintSourceAssignRe.FindStringSubmatch(line); len(m) >= 2 {
				taintedVars[m[1]] = fmt.Sprintf("%s:%d", f.RelativePath, lineNo)
			} else if m := taintCopyAssignRe.FindStringSubmatch(line); len(m) >= 3 && !taintSanitizerRe.MatchString(m[2]) {
				lhs := strings.TrimSpace(m[1])
				rhs := m[2]
				for tv, origin := range taintedVars {
					if containsIdentifier(rhs, tv) {
						taintedVars[lhs] = fmt.Sprintf("%s -> %s:%d(%s)", origin, f.RelativePath, lineNo, tv)
						break
					}
				}
			}

			// If line passes through a sanitizer, remove LHS var taint if reassigned cleanly
			if taintSanitizerRe.MatchString(line) {
				if m := taintCopyAssignRe.FindStringSubmatch(line); len(m) >= 2 {
					delete(taintedVars, strings.TrimSpace(m[1]))
				}
				continue
			}

			// 2. Direct sink check on tainted variables in this file
			for _, sink := range taintSinks {
				if sink.Pattern.MatchString(line) {
					if origin, matchedVar, ok := findTaintedVarInLine(line, taintedVars); ok {
						key := fmt.Sprintf("%s|%s|%d", sink.RuleID, f.RelativePath, lineNo)
						if !seen[key] {
							seen[key] = true
							findings = append(findings, ScanFinding{
								ID:          uuid.NewString(),
								FilePath:    f.RelativePath,
								StartLine:   lineNo,
								EndLine:     lineNo,
								Category:    "security",
								Severity:    sink.Severity,
								Title:       fmt.Sprintf("%s (%s)", sink.Title, sink.CWE),
								Description: fmt.Sprintf("Tainted variable %q flows from %s into %s sink at %s:%d without sanitization.", matchedVar, origin, sink.CWE, f.RelativePath, lineNo),
								Remediation: sink.Rem,
								RuleID:      sink.RuleID,
								Confidence:  0.89,
							})
						}
					}
				}
			}

			// 3. Multi-hop inter-procedural propagation: call(taintedVar) -> h1(param) -> [h2(param) ->] sink
			for _, cm := range taintCallRe.FindAllStringSubmatch(line, -1) {
				if len(cm) < 3 {
					continue
				}
				callee := cm[1]
				args := splitArgs(cm[2])
				cands := helpers.lookup(f.RelativePath, callee)
				if len(cands) == 0 {
					continue
				}
				for _, helper := range cands {
					if len(helper.Params) == 0 {
						continue
					}
					for argIdx, argExpr := range args {
						if argIdx >= len(helper.Params) {
							break
						}
						origin, matchedVar, tainted := findTaintedVarInLine(argExpr, taintedVars)
						if !tainted {
							continue
						}
						visited := make(map[string]bool)
						callOrigin := fmt.Sprintf("%s=%s via call %s:%d -> %s(%s)", matchedVar, origin, f.RelativePath, lineNo, helper.Name, helper.Params[argIdx])
						traceTaintedHelper(helpers, helper, argIdx, callOrigin, 2, visited, &findings, seen)
					}
				}
			}
		}
	}

	return findings
}

func traceTaintedHelper(
	helpers taintHelperIndex,
	helper taintHelperFunc,
	paramIdx int,
	callOrigin string,
	remainingHops int,
	visited map[string]bool,
	findings *[]ScanFinding,
	seen map[string]bool,
) {
	if paramIdx < 0 || paramIdx >= len(helper.Params) {
		return
	}
	paramName := helper.Params[paramIdx]
	visitKey := fmt.Sprintf("%s::%s:%d#%s", helper.File, helper.Name, helper.Line, paramName)
	if visited[visitKey] {
		return
	}
	visited[visitKey] = true

	helperTainted := map[string]string{paramName: callOrigin}
	for hIdx, hRaw := range helper.Lines {
		hLineNo := helper.Line + hIdx + 1
		hLine := strings.TrimSpace(hRaw)
		if hLine == "" || strings.HasPrefix(hLine, "//") || strings.HasPrefix(hLine, "#") {
			continue
		}

		if m := taintCopyAssignRe.FindStringSubmatch(hLine); len(m) >= 3 && !taintSanitizerRe.MatchString(m[2]) {
			lhs := strings.TrimSpace(m[1])
			rhs := m[2]
			for tv, origin := range helperTainted {
				if containsIdentifier(rhs, tv) {
					helperTainted[lhs] = fmt.Sprintf("%s -> %s:%d(%s)", origin, helper.File, hLineNo, tv)
					break
				}
			}
		}
		if taintSanitizerRe.MatchString(hLine) {
			if m := taintCopyAssignRe.FindStringSubmatch(hLine); len(m) >= 2 {
				delete(helperTainted, strings.TrimSpace(m[1]))
			}
			continue
		}

		for _, sink := range taintSinks {
			if sink.Pattern.MatchString(hLine) {
				if origin, matchedVar, ok := findTaintedVarInLine(hLine, helperTainted); ok {
					key := fmt.Sprintf("%s|%s|%d", sink.RuleID, helper.File, hLineNo)
					if !seen[key] {
						seen[key] = true
						*findings = append(*findings, ScanFinding{
							ID:          uuid.NewString(),
							FilePath:    helper.File,
							StartLine:   hLineNo,
							EndLine:     hLineNo,
							Category:    "security",
							Severity:    sink.Severity,
							Title:       fmt.Sprintf("Inter-procedural %s (%s)", sink.Title, sink.CWE),
							Description: fmt.Sprintf("Entry-point taint (%s -> %s) reaches %s sink at %s:%d.", origin, matchedVar, sink.CWE, helper.File, hLineNo),
							Remediation: sink.Rem,
							RuleID:      sink.RuleID,
							Confidence:  0.91,
						})
					}
				}
			}
		}

		if remainingHops <= 0 {
			continue
		}
		for _, cm := range taintCallRe.FindAllStringSubmatch(hLine, -1) {
			if len(cm) < 3 {
				continue
			}
			nextCallee := cm[1]
			nextArgs := splitArgs(cm[2])
			for _, nextHelper := range helpers.lookup(helper.File, nextCallee) {
				if len(nextHelper.Params) == 0 {
					continue
				}
				for argIdx, argExpr := range nextArgs {
					if argIdx >= len(nextHelper.Params) {
						break
					}
					origin, matchedVar, tainted := findTaintedVarInLine(argExpr, helperTainted)
					if !tainted {
						continue
					}
					nextOrigin := fmt.Sprintf("%s -> %s:%d -> %s(%s=%s)", origin, helper.File, hLineNo, nextHelper.Name, nextHelper.Params[argIdx], matchedVar)
					traceTaintedHelper(helpers, nextHelper, argIdx, nextOrigin, remainingHops-1, visited, findings, seen)
				}
			}
		}
	}
}

func isFuncDefinitionLine(raw string) bool {
	return taintFuncDefRe.MatchString(raw) || taintArrowFuncDefRe.MatchString(raw)
}

func extractFuncDefinition(raw string) (string, string, bool) {
	if m := taintFuncDefRe.FindStringSubmatch(raw); len(m) > 0 {
		name, paramStr := firstNonEmptyPair(m[1], m[2], m[3], m[4], m[5], m[6])
		if name != "" {
			return name, paramStr, true
		}
	}
	if m := taintArrowFuncDefRe.FindStringSubmatch(raw); len(m) >= 3 && m[1] != "" {
		return m[1], m[2], true
	}
	return "", "", false
}

func buildHelperIndex(files []ScannedFile) taintHelperIndex {
	idx := taintHelperIndex{
		byQualified: make(map[string]taintHelperFunc),
		bySimple:    make(map[string][]taintHelperFunc),
	}
	for _, f := range files {
		if strings.TrimSpace(f.Content) == "" || strings.HasSuffix(f.RelativePath, "_test.go") {
			continue
		}
		lines := strings.Split(f.Content, "\n")
		for i, raw := range lines {
			name, paramStr, ok := extractFuncDefinition(raw)
			if !ok {
				continue
			}
			bodyLines := extractFuncBodyLines(lines, i)
			h := taintHelperFunc{
				Name:   name,
				File:   f.RelativePath,
				Line:   i + 1,
				Params: parseParamNames(paramStr),
				Lines:  bodyLines,
			}
			idx.byQualified[f.RelativePath+"::"+name] = h
			idx.bySimple[name] = append(idx.bySimple[name], h)
		}
	}
	return idx
}

func extractFuncBodyLines(lines []string, startIdx int) []string {
	if startIdx < 0 || startIdx >= len(lines) {
		return nil
	}
	maxScan := startIdx + 250
	if maxScan > len(lines) {
		maxScan = len(lines)
	}
	trimmedStart := strings.TrimSpace(lines[startIdx])
	// Python indentation block: `def foo(...):` without `{`
	if strings.HasPrefix(trimmedStart, "def ") && strings.HasSuffix(trimmedStart, ":") && !strings.Contains(trimmedStart, "{") {
		baseIndent := leadingSpaces(lines[startIdx])
		end := startIdx + 1
		for end < maxScan {
			raw := lines[end]
			t := strings.TrimSpace(raw)
			if t == "" || strings.HasPrefix(t, "#") {
				end++
				continue
			}
			if leadingSpaces(raw) <= baseIndent {
				break
			}
			end++
		}
		return lines[startIdx+1 : end]
	}

	// Brace-balanced body extraction (Go, JS, TS, Java, C#)
	depth := countBracesIgnoringStrings(lines[startIdx])
	sawOpen := depth > 0
	end := startIdx + 1
	for end < maxScan {
		delta := countBracesIgnoringStrings(lines[end])
		if delta > 0 {
			sawOpen = true
		}
		depth += delta
		end++
		if sawOpen && depth <= 0 {
			break
		}
	}
	if !sawOpen {
		fallbackEnd := startIdx + 30
		if fallbackEnd > len(lines) {
			fallbackEnd = len(lines)
		}
		return lines[startIdx+1 : fallbackEnd]
	}
	return lines[startIdx+1 : end]
}

func leadingSpaces(s string) int {
	count := 0
	for i := 0; i < len(s); i++ {
		if s[i] == ' ' {
			count++
		} else if s[i] == '\t' {
			count += 4
		} else {
			break
		}
	}
	return count
}

func countBracesIgnoringStrings(line string) int {
	delta := 0
	var quote byte
	escaped := false
	for i := 0; i < len(line); i++ {
		ch := line[i]
		if quote != 0 {
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' && quote != '`' {
				escaped = true
				continue
			}
			if ch == quote {
				quote = 0
			}
			continue
		}
		if ch == '/' && i+1 < len(line) && line[i+1] == '/' {
			break
		}
		if ch == '"' || ch == '\'' || ch == '`' {
			quote = ch
			continue
		}
		if ch == '{' {
			delta++
		} else if ch == '}' {
			delta--
		}
	}
	return delta
}

func firstNonEmptyPair(a1, a2, b1, b2, c1, c2 string) (string, string) {
	if a1 != "" {
		return a1, a2
	}
	if b1 != "" {
		return b1, b2
	}
	return c1, c2
}

func parseParamNames(raw string) []string {
	parts := strings.Split(raw, ",")
	var out []string
	for _, p := range parts {
		fields := strings.Fields(strings.TrimSpace(p))
		if len(fields) == 0 {
			continue
		}
		// Handle Go (`ctx context.Context, userID string`) vs Python/JS (`userID`)
		name := strings.TrimRight(strings.TrimSpace(fields[0]), ":)")
		name = strings.TrimPrefix(name, "*")
		if name != "" {
			out = append(out, name)
		}
	}
	return out
}

func splitArgs(raw string) []string {
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		out = append(out, strings.TrimSpace(p))
	}
	return out
}

func findTaintedVarInLine(line string, vars map[string]string) (string, string, bool) {
	for v, origin := range vars {
		if containsIdentifier(line, v) {
			return origin, v, true
		}
	}
	return "", "", false
}

func isIdentByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

func containsIdentifier(haystack, ident string) bool {
	if ident == "" || len(haystack) < len(ident) {
		return false
	}
	offset := 0
	for {
		idx := strings.Index(haystack[offset:], ident)
		if idx < 0 {
			return false
		}
		pos := offset + idx
		beforeOK := pos == 0 || !isIdentByte(haystack[pos-1])
		afterPos := pos + len(ident)
		afterOK := afterPos == len(haystack) || !isIdentByte(haystack[afterPos])
		if beforeOK && afterOK {
			return true
		}
		offset = pos + 1
	}
}
