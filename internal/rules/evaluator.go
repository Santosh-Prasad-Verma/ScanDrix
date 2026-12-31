package rules

import (
	"crypto/sha256"
	"fmt"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/review/diff"
	"github.com/scandrix/backend/internal/rules/catalog"
	drixyutils "github.com/scandrix/backend/internal/rules/drixy/domain/utils"
	"github.com/scandrix/backend/pkg/models"
)

// ═══════════════════════════════════════════════════════════════
// 1. RULE SPECIFICATIONS & STRATEGIES (Regex patterns & rule metadata)
// ═══════════════════════════════════════════════════════════════

// RuleType defines the evaluation strategy.
type RuleType string

const (
	RuleTypePatternMatch   RuleType = "PATTERN_MATCH"
	RuleTypeProhibitedCode RuleType = "PROHIBITED_CODE"
)

// RuleSpec defines a user or organization custom review rule.
// RuleSpec is a single compiled rule definition.
//
// The JSON tags match dtos.RuleResponse, which is what the workspace rule
// endpoints return. Without them this type serialised with its Go field names
// (ID, Name, PathPattern), so GET /rules/catalog answered in a different casing
// from GET /rules and every client had to accept both spellings.
type RuleSpec struct {
	ID           uuid.UUID              `json:"id"`
	Name         string                 `json:"name"`
	PathPattern  string                 `json:"path_pattern"` // Glob matching file paths, e.g. "*.go", "api/**"
	RegexRule    string                 `json:"regex_rule"`   // Regular expression searched across added lines
	MatchStrings bool                   `json:"match_strings,omitempty"`
	Severity     models.FindingSeverity `json:"severity"`
	Category     string                 `json:"category"`
	Description  string                 `json:"description"`
	Remediation  string                 `json:"remediation"`
}

type matchMode uint8

const (
	// matchModeStripStrings blanks quoted string literal contents before matching.
	matchModeStripStrings matchMode = iota
	// matchModeOutsideStringStart runs against the raw line (preserving quoted
	// argument tokens like "sh", "-c"), but requires the match start to fall
	// outside string literals and comments.
	matchModeOutsideStringStart
	// matchModeRaw matches the raw line unconditionally (secrets & payload rules).
	matchModeRaw
)

// ═══════════════════════════════════════════════════════════════
// 2. COMPILED RULE REGISTRY (Precompiled regex map for high performance)
// ═══════════════════════════════════════════════════════════════

// Evaluator checks git diff patches against active workspace policy rules.
type Evaluator struct {
	compiledRules map[uuid.UUID]*compiledRule
}

type compiledRule struct {
	spec  RuleSpec
	code  string
	mode  matchMode
	regex *regexp.Regexp
}

// ═══════════════════════════════════════════════════════════════
// 3. EVALUATOR COMPILATION (Rule validation & regex compilation)
// ═══════════════════════════════════════════════════════════════

// NewEvaluator compiles and validates custom policy rules.
func NewEvaluator(specs []RuleSpec) (*Evaluator, error) {
	compiled := make(map[uuid.UUID]*compiledRule)
	for _, spec := range specs {
		rx, err := regexp.Compile(spec.RegexRule)
		if err != nil {
			return nil, fmt.Errorf("invalid regex in rule '%s': %w", spec.Name, err)
		}
		code := catalog.RuleCodeByID(spec.ID)
		compiled[spec.ID] = &compiledRule{
			spec:  spec,
			code:  code,
			mode:  resolveRuleMatchMode(spec, code),
			regex: rx,
		}
	}
	return &Evaluator{compiledRules: compiled}, nil
}

func isSecretRule(spec RuleSpec) bool {
	upperCat := strings.ToUpper(spec.Category)
	if strings.Contains(upperCat, "SECRET") || strings.Contains(upperCat, "CREDENTIAL") {
		return true
	}
	upperName := strings.ToUpper(spec.Name)
	for _, kw := range []string{
		"SECRET",
		"API KEY",
		"ACCESS KEY",
		"PRIVATE KEY",
		"PASSWORD",
		"ACCESS TOKEN",
		"AUTH TOKEN",
		"CREDENTIAL",
	} {
		if strings.Contains(upperName, kw) {
			return true
		}
	}
	return false
}

func resolveRuleMatchMode(spec RuleSpec, code string) matchMode {
	if isSecretRule(spec) {
		return matchModeRaw
	}
	// Payload/header rules whose entire signature commonly lives inside quotes.
	if code == "JAVA-LOG4SHELL-JNDI" || code == "SEC-OWASP-CORS-WILDCARD" {
		return matchModeRaw
	}
	if spec.MatchStrings || catalog.RuleMatchesStrings(spec.ID) {
		return matchModeOutsideStringStart
	}
	// Custom (non-catalog) rules written without MatchStrings may still match quoted
	// literals such as exec\.Command\("sh",\s*"-c". Run against the raw line while
	// still requiring the match start to lie outside strings and comments.
	if code == "" && strings.ContainsAny(spec.RegexRule, "\"'`") {
		return matchModeOutsideStringStart
	}
	return matchModeStripStrings
}

// ═══════════════════════════════════════════════════════════════
// 4. CODE LEXER (String-literal stripping & comment extraction)
// ═══════════════════════════════════════════════════════════════

type lexerState struct {
	inBlockComment bool
	inBacktick     bool
	tripleQuote    byte // '"' or '\'' for Python multiline strings
	tripleFString  bool
}

type scannedLine struct {
	stripped          string
	mask              []bool // true for bytes inside string literals or comments
	commentOnly       bool
	inMultilineString bool
	suppressions      []inlineSuppression
	newLineNo         int
	isDeletion        bool
	skipMetaLine      bool
	raw               string
}

type fileLangFlags struct {
	configOrMarkup       bool
	slashComments        bool
	hashComments         bool
	htmlComments         bool
	backtickStrings      bool
	templateLiterals     bool // JS/TS `${...}` inside backticks
	goRawBackticks       bool // Go backticks have no backslash escapes
	pythonStrings        bool // triple quotes + f-strings
	rustLifetimes        bool // avoid treating `'a` as opening a string
	noStringStripAllowed bool // config/data/markup formats keep quotes intact
}

func classifyFileForLexer(filePath string) fileLangFlags {
	lower := strings.ToLower(filepath.ToSlash(strings.TrimSpace(filePath)))
	base := filepath.Base(lower)
	ext := filepath.Ext(lower)

	// Container / IaC / data / markup files keep values intact because keys and
	// values routinely live inside quotes or DSL directives.
	if strings.Contains(base, "dockerfile") || strings.Contains(base, "docker-compose") {
		return fileLangFlags{configOrMarkup: true, hashComments: true, noStringStripAllowed: true}
	}
	switch ext {
	case ".tf", ".tfvars", ".yaml", ".yml", ".toml", ".ini", ".conf", ".env":
		return fileLangFlags{configOrMarkup: true, hashComments: true, noStringStripAllowed: true}
	case ".json", ".csv", ".lock":
		return fileLangFlags{configOrMarkup: true, noStringStripAllowed: true}
	case ".html", ".htm", ".xml", ".xhtml", ".svg":
		return fileLangFlags{configOrMarkup: true, htmlComments: true, noStringStripAllowed: true}
	case ".md", ".mdx", ".txt":
		return fileLangFlags{configOrMarkup: true, htmlComments: true, noStringStripAllowed: true}
	case ".go":
		return fileLangFlags{slashComments: true, backtickStrings: true, goRawBackticks: true}
	case ".js", ".jsx", ".ts", ".tsx", ".mjs", ".cjs", ".vue", ".svelte":
		return fileLangFlags{slashComments: true, backtickStrings: true, templateLiterals: true}
	case ".py":
		return fileLangFlags{hashComments: true, pythonStrings: true}
	case ".sh", ".bash", ".zsh", ".rb":
		return fileLangFlags{hashComments: true}
	case ".sql":
		return fileLangFlags{slashComments: true, backtickStrings: true}
	case ".rs":
		return fileLangFlags{slashComments: true, rustLifetimes: true}
	case ".php":
		return fileLangFlags{slashComments: true, hashComments: true}
	default:
		// Java, Kotlin, C/C++, C#, Scala, Groovy, Swift, Dart, etc.
		return fileLangFlags{slashComments: true}
	}
}

// stripCodeStringLiterals blanks quoted string literal contents on a single line
// (and strips comments) while preserving surrounding code syntax and interpolated
// expressions inside JS template literals and Python f-strings.
func stripCodeStringLiterals(filePath, line string) string {
	sl, _ := scanCodeLine(filePath, line, lexerState{})
	return sl.stripped
}

func scanCodeLine(filePath, line string, state lexerState) (scannedLine, lexerState) {
	flags := classifyFileForLexer(filePath)
	n := len(line)
	mask := make([]bool, n)
	var out strings.Builder
	out.Grow(n)

	var suppressions []inlineSuppression
	addCommentSuppressions := func(text string) {
		suppressions = append(suppressions, parseInlineSuppressions(text)...)
	}

	trimmed := strings.TrimSpace(line)
	skipMeta := strings.Contains(line, "Prompt:") ||
		strings.Contains(line, "Description:") ||
		strings.Contains(line, "Remediation:") ||
		strings.Contains(line, "CodeFinding{") ||
		strings.Contains(line, "RegexRule:")

	// Config/data/markup files: do not strip quoted literals; only parse comment
	// lines and trailing comments for inline suppressions.
	if flags.noStringStripAllowed {
		commentOnly := false
		if strings.HasPrefix(trimmed, "//") ||
			strings.HasPrefix(trimmed, "/*") ||
			strings.HasPrefix(trimmed, "*") ||
			strings.HasPrefix(trimmed, "#") ||
			strings.HasPrefix(trimmed, "<!--") {
			commentOnly = true
			addCommentSuppressions(stripCommentMarkers(trimmed))
		} else if flags.hashComments {
			if idx := findUnquotedHashComment(line); idx >= 0 {
				addCommentSuppressions(line[idx+1:])
			}
		} else if flags.htmlComments {
			if idx := strings.Index(line, "<!--"); idx >= 0 {
				end := strings.Index(line[idx+4:], "-->")
				if end >= 0 {
					addCommentSuppressions(line[idx+4 : idx+4+end])
				} else {
					addCommentSuppressions(line[idx+4:])
				}
			}
		}
		return scannedLine{
			stripped:     line,
			mask:         mask,
			commentOnly:  commentOnly,
			suppressions: suppressions,
			skipMetaLine: skipMeta,
			raw:          line,
		}, state
	}

	enteredInMultilineString := state.inBacktick || state.tripleQuote != 0
	enteredInBlockComment := state.inBlockComment
	sawCode := false

	i := 0
	scanExpr := func(start int, isTemplate bool) int {
		// Called right after opening `${` or `{`. Tracks balanced braces until
		// the matching `}`, leaving interpolated code unmasked in `out`.
		depth := 1
		pos := start
		for pos < n && depth > 0 {
			ch := line[pos]
			if ch == '"' || ch == '\'' {
				quote := ch
				out.WriteByte(quote)
				pos++
				for pos < n {
					if line[pos] == '\\' && pos+1 < n {
						mask[pos] = true
						mask[pos+1] = true
						pos += 2
						continue
					}
					if line[pos] == quote {
						out.WriteByte(quote)
						pos++
						break
					}
					mask[pos] = true
					pos++
				}
				continue
			}
			if ch == '`' && isTemplate {
				out.WriteByte('`')
				pos++
				for pos < n {
					if line[pos] == '\\' && pos+1 < n {
						mask[pos] = true
						mask[pos+1] = true
						pos += 2
						continue
					}
					if line[pos] == '`' {
						out.WriteByte('`')
						pos++
						break
					}
					mask[pos] = true
					pos++
				}
				continue
			}
			if ch == '{' {
				depth++
				out.WriteByte(ch)
				pos++
				continue
			}
			if ch == '}' {
				depth--
				out.WriteByte(ch)
				pos++
				continue
			}
			out.WriteByte(ch)
			pos++
		}
		return pos
	}

	// Continue multiline states from previous lines in the same hunk.
	if state.inBlockComment {
		end := strings.Index(line, "*/")
		if end < 0 {
			for k := 0; k < n; k++ {
				mask[k] = true
			}
			addCommentSuppressions(strings.TrimPrefix(trimmed, "*"))
			return scannedLine{
				stripped:     "",
				mask:         mask,
				commentOnly:  true,
				suppressions: suppressions,
				skipMetaLine: skipMeta,
				raw:          line,
			}, state
		}
		for k := 0; k < end+2; k++ {
			mask[k] = true
		}
		addCommentSuppressions(strings.TrimPrefix(strings.TrimSpace(line[:end]), "*"))
		state.inBlockComment = false
		i = end + 2
	} else if state.inBacktick {
		for i < n {
			if flags.templateLiterals && line[i] == '\\' && i+1 < n {
				mask[i] = true
				mask[i+1] = true
				i += 2
				continue
			}
			if flags.templateLiterals && line[i] == '$' && i+1 < n && line[i+1] == '{' {
				out.WriteString("${")
				sawCode = true
				i = scanExpr(i+2, true)
				continue
			}
			if line[i] == '`' {
				out.WriteByte('`')
				state.inBacktick = false
				i++
				break
			}
			mask[i] = true
			i++
		}
	} else if state.tripleQuote != 0 {
		q := state.tripleQuote
		for i < n {
			if line[i] == '\\' && i+1 < n {
				mask[i] = true
				mask[i+1] = true
				i += 2
				continue
			}
			if state.tripleFString && line[i] == '{' {
				if i+1 < n && line[i+1] == '{' {
					mask[i] = true
					mask[i+1] = true
					i += 2
					continue
				}
				out.WriteByte('{')
				sawCode = true
				i = scanExpr(i+1, false)
				continue
			}
			if i+2 < n && line[i] == q && line[i+1] == q && line[i+2] == q {
				out.WriteByte(q)
				out.WriteByte(q)
				out.WriteByte(q)
				state.tripleQuote = 0
				state.tripleFString = false
				i += 3
				break
			}
			mask[i] = true
			i++
		}
	}

	// Normal code scanning for the remainder of the line.
	for i < n {
		ch := line[i]

		// Slash line comment `//...`
		if flags.slashComments && ch == '/' && i+1 < n && line[i+1] == '/' {
			for k := i; k < n; k++ {
				mask[k] = true
			}
			addCommentSuppressions(line[i+2:])
			break
		}

		// Slash block comment `/*...*/`
		if flags.slashComments && ch == '/' && i+1 < n && line[i+1] == '*' {
			end := strings.Index(line[i+2:], "*/")
			if end < 0 {
				for k := i; k < n; k++ {
					mask[k] = true
				}
				addCommentSuppressions(line[i+2:])
				state.inBlockComment = true
				break
			}
			closeEnd := i + 2 + end + 2
			for k := i; k < closeEnd; k++ {
				mask[k] = true
			}
			addCommentSuppressions(line[i+2 : i+2+end])
			i = closeEnd
			continue
		}

		// Hash line comment `#...`
		if flags.hashComments && ch == '#' {
			for k := i; k < n; k++ {
				mask[k] = true
			}
			addCommentSuppressions(line[i+1:])
			break
		}

		// Backtick raw / template literal
		if flags.backtickStrings && ch == '`' {
			sawCode = true
			out.WriteByte('`')
			i++
			closed := false
			for i < n {
				if flags.templateLiterals && line[i] == '\\' && i+1 < n {
					mask[i] = true
					mask[i+1] = true
					i += 2
					continue
				}
				if flags.templateLiterals && line[i] == '$' && i+1 < n && line[i+1] == '{' {
					out.WriteString("${")
					i = scanExpr(i+2, true)
					continue
				}
				if line[i] == '`' {
					out.WriteByte('`')
					i++
					closed = true
					break
				}
				mask[i] = true
				i++
			}
			if !closed {
				state.inBacktick = true
			}
			continue
		}

		// Python triple-quoted string `"""..."""` or `'''...'''`
		if flags.pythonStrings && (ch == '"' || ch == '\'') && i+2 < n && line[i+1] == ch && line[i+2] == ch {
			sawCode = true
			isF := isPythonFStringPrefix(line, i)
			out.WriteByte(ch)
			out.WriteByte(ch)
			out.WriteByte(ch)
			i += 3
			closed := false
			for i < n {
				if line[i] == '\\' && i+1 < n {
					mask[i] = true
					mask[i+1] = true
					i += 2
					continue
				}
				if isF && line[i] == '{' {
					if i+1 < n && line[i+1] == '{' {
						mask[i] = true
						mask[i+1] = true
						i += 2
						continue
					}
					out.WriteByte('{')
					i = scanExpr(i+1, false)
					continue
				}
				if i+2 < n && line[i] == ch && line[i+1] == ch && line[i+2] == ch {
					out.WriteByte(ch)
					out.WriteByte(ch)
					out.WriteByte(ch)
					i += 3
					closed = true
					break
				}
				mask[i] = true
				i++
			}
			if !closed {
				state.tripleQuote = ch
				state.tripleFString = isF
			}
			continue
		}

		// Double-quoted or single-quoted string literal
		if ch == '"' || ch == '\'' {
			if ch == '\'' && flags.rustLifetimes && !looksLikeRustCharLiteral(line, i) {
				sawCode = true
				out.WriteByte(ch)
				i++
				continue
			}
			sawCode = true
			isF := flags.pythonStrings && isPythonFStringPrefix(line, i)
			out.WriteByte(ch)
			i++
			for i < n {
				if line[i] == '\\' && i+1 < n {
					mask[i] = true
					mask[i+1] = true
					i += 2
					continue
				}
				if isF && line[i] == '{' {
					if i+1 < n && line[i+1] == '{' {
						mask[i] = true
						mask[i+1] = true
						i += 2
						continue
					}
					out.WriteByte('{')
					i = scanExpr(i+1, false)
					continue
				}
				if line[i] == ch {
					out.WriteByte(ch)
					i++
					break
				}
				mask[i] = true
				i++
			}
			continue
		}

		if ch != ' ' && ch != '\t' && ch != '\r' {
			sawCode = true
		}
		out.WriteByte(ch)
		i++
	}

	commentOnly := !enteredInMultilineString && (strings.HasPrefix(trimmed, "//") ||
		strings.HasPrefix(trimmed, "/*") ||
		strings.HasPrefix(trimmed, "*") ||
		strings.HasPrefix(trimmed, "#") ||
		strings.HasPrefix(trimmed, "<!--") ||
		(enteredInBlockComment && !sawCode))

	inMultilineStr := enteredInMultilineString && !sawCode
	// Preserve existing behavior when a comment line uses a prefix in a language
	// whose flag didn't match (e.g. C preprocessor `#include` or HTML comment).
	if commentOnly && len(suppressions) == 0 {
		addCommentSuppressions(stripCommentMarkers(trimmed))
	}

	return scannedLine{
		stripped:          out.String(),
		mask:              mask,
		commentOnly:       commentOnly,
		inMultilineString: inMultilineStr,
		suppressions:      suppressions,
		skipMetaLine:      skipMeta,
		raw:               line,
	}, state
}

func isPythonFStringPrefix(line string, quoteIdx int) bool {
	if quoteIdx == 0 {
		return false
	}
	j := quoteIdx
	hasF := false
	for j > 0 && (quoteIdx-j) < 2 {
		c := line[j-1]
		if c == 'f' || c == 'F' {
			hasF = true
			j--
			continue
		}
		if c == 'r' || c == 'R' || c == 'u' || c == 'U' || c == 'b' || c == 'B' {
			j--
			continue
		}
		break
	}
	if !hasF {
		return false
	}
	if j == 0 {
		return true
	}
	prev := line[j-1]
	return !((prev >= 'a' && prev <= 'z') || (prev >= 'A' && prev <= 'Z') || (prev >= '0' && prev <= '9') || prev == '_')
}

func looksLikeRustCharLiteral(line string, idx int) bool {
	n := len(line)
	if idx+2 < n && line[idx+2] == '\'' {
		return true
	}
	if idx+3 < n && line[idx+1] == '\\' && line[idx+3] == '\'' {
		return true
	}
	return false
}

func findUnquotedHashComment(line string) int {
	var quote byte
	for i := 0; i < len(line); i++ {
		ch := line[i]
		if quote != 0 {
			if ch == '\\' && i+1 < len(line) {
				i++
				continue
			}
			if ch == quote {
				quote = 0
			}
			continue
		}
		if ch == '"' || ch == '\'' {
			quote = ch
			continue
		}
		if ch == '#' {
			return i
		}
	}
	return -1
}

func stripCommentMarkers(trimmed string) string {
	s := trimmed
	switch {
	case strings.HasPrefix(s, "//"):
		s = strings.TrimPrefix(s, "//")
	case strings.HasPrefix(s, "/*"):
		s = strings.TrimPrefix(s, "/*")
		s = strings.TrimSuffix(s, "*/")
	case strings.HasPrefix(s, "<!--"):
		s = strings.TrimPrefix(s, "<!--")
		s = strings.TrimSuffix(s, "-->")
	case strings.HasPrefix(s, "*"):
		s = strings.TrimPrefix(s, "*")
		s = strings.TrimSuffix(s, "*/")
	case strings.HasPrefix(s, "#"):
		s = strings.TrimPrefix(s, "#")
	}
	return strings.TrimSpace(s)
}

// ═══════════════════════════════════════════════════════════════
// 5. JUSTIFIED INLINE SUPPRESSIONS (Fail-closed)
// ═══════════════════════════════════════════════════════════════

type inlineSuppression struct {
	targets []string // lowercased rule codes, names, categories, or glob IDs
	reason  string
}

var inlineSuppressionRx = regexp.MustCompile(`(?i)(?:^|[\s;:,])scandrix-ignore\s+([^\r\n]+)`)

// parseInlineSuppressions parses `scandrix-ignore <targets> -- <reason>` directives
// from comment text. Directives missing `-- <reason>` or having an empty/punctuation-only
// reason are rejected (fail closed).
func parseInlineSuppressions(commentText string) []inlineSuppression {
	cleaned := strings.TrimSpace(commentText)
	cleaned = strings.TrimSuffix(cleaned, "*/")
	cleaned = strings.TrimSuffix(cleaned, "-->")
	cleaned = strings.TrimSpace(cleaned)
	if cleaned == "" {
		return nil
	}

	var out []inlineSuppression
	matches := inlineSuppressionRx.FindAllStringSubmatch(cleaned, -1)
	for _, m := range matches {
		if len(m) < 2 {
			continue
		}
		rest := strings.TrimSpace(m[1])
		// Require an explicit `--` separator between target(s) and justification.
		sepIdx := strings.Index(rest, "--")
		if sepIdx <= 0 {
			continue
		}
		targetPart := strings.TrimSpace(rest[:sepIdx])
		reason := strings.TrimSpace(rest[sepIdx+2:])
		if targetPart == "" || !hasAlphaNumeric(reason) {
			continue
		}

		rawTargets := strings.Split(targetPart, ",")
		targets := make([]string, 0, len(rawTargets))
		for _, rt := range rawTargets {
			t := strings.ToLower(strings.TrimSpace(rt))
			if t != "" {
				targets = append(targets, t)
			}
		}
		if len(targets) == 0 {
			continue
		}
		out = append(out, inlineSuppression{
			targets: targets,
			reason:  reason,
		})
	}
	return out
}

func hasAlphaNumeric(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return true
		}
	}
	return false
}

func (s inlineSuppression) matchesRule(cr *compiledRule) bool {
	lowerCode := strings.ToLower(cr.code)
	lowerName := strings.ToLower(cr.spec.Name)
	lowerCat := strings.ToLower(cr.spec.Category)

	for _, target := range s.targets {
		if target == "*" {
			return true
		}
		if strings.Contains(target, "*") {
			if lowerCode != "" {
				if ok, err := path.Match(target, lowerCode); err == nil && ok {
					return true
				}
			}
			if lowerCat != "" {
				if ok, err := path.Match(target, lowerCat); err == nil && ok {
					return true
				}
			}
			if lowerName != "" {
				if ok, err := path.Match(target, lowerName); err == nil && ok {
					return true
				}
			}
			continue
		}
		if (lowerCode != "" && target == lowerCode) ||
			(lowerName != "" && target == lowerName) ||
			(lowerCat != "" && target == lowerCat) {
			return true
		}
	}
	return false
}

func isLineSuppressed(scanned []scannedLine, idx int, cr *compiledRule) bool {
	// 1. Same-line trailing suppression comment.
	for _, sup := range scanned[idx].suppressions {
		if sup.matchesRule(cr) {
			return true
		}
	}
	// 2. Immediately preceding standalone comment line within the same hunk.
	lineNo := scanned[idx].newLineNo
	for j := idx - 1; j >= 0; j-- {
		if scanned[j].isDeletion {
			continue
		}
		if lineNo > 0 && scanned[j].newLineNo > 0 && scanned[j].newLineNo != lineNo-1 {
			break
		}
		if !scanned[j].commentOnly {
			break
		}
		for _, sup := range scanned[j].suppressions {
			if sup.matchesRule(cr) {
				return true
			}
		}
		break
	}
	return false
}

func matchOutsideStringStart(rx *regexp.Regexp, line string, mask []bool) bool {
	locs := rx.FindAllStringIndex(line, -1)
	for _, loc := range locs {
		if loc[0] < len(mask) && !mask[loc[0]] {
			return true
		}
	}
	return false
}

// ═══════════════════════════════════════════════════════════════
// 6. DIFF PATCH RULE ENGINE (Diff hunks traversal & finding fingerprinting)
// ═══════════════════════════════════════════════════════════════

// isTestSourceFile returns true for unit-test and fixture files where regex
// security rules routinely match intentional attack strings or test stubs.
func isTestSourceFile(path string) bool {
	lower := strings.ToLower(filepath.ToSlash(strings.TrimSpace(path)))
	base := filepath.Base(lower)
	return strings.HasSuffix(lower, "_test.go") ||
		strings.HasSuffix(lower, ".test.ts") ||
		strings.HasSuffix(lower, ".test.tsx") ||
		strings.HasSuffix(lower, ".spec.ts") ||
		strings.HasSuffix(lower, ".spec.tsx") ||
		strings.HasSuffix(lower, ".test.js") ||
		strings.HasSuffix(lower, ".spec.js") ||
		strings.HasPrefix(base, "test_") && strings.HasSuffix(base, ".py") ||
		strings.HasSuffix(lower, "_test.py") ||
		strings.Contains(lower, "/fixtures/") ||
		strings.Contains(lower, "/testdata/")
}

// EvaluatePatches runs all active rules against changed hunks in a pull request.
func (e *Evaluator) EvaluatePatches(reviewID, workspaceID uuid.UUID, patches []*diff.FilePatch) []models.CodeFinding {
	var findings []models.CodeFinding

	for _, patch := range patches {
		if patch.IsBinary || patch.IsDeleted {
			continue
		}

		targetPath := patch.NewPath
		if isTestSourceFile(targetPath) {
			continue
		}

		// Filter matching rules for this file before scanning hunks.
		var applicable []*compiledRule
		for _, cr := range e.compiledRules {
			if cr.spec.PathPattern != "" {
				cleanPattern := strings.TrimPrefix(strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(cr.spec.PathPattern)), "./"), "/")
				matched := drixyutils.MatchDoublestarGlob(cleanPattern, targetPath)
				if !matched && cleanPattern != "" && !strings.Contains(cleanPattern, "/") {
					matched = drixyutils.MatchDoublestarGlob("**/"+cleanPattern, targetPath)
				}
				if !matched {
					continue
				}
			}
			applicable = append(applicable, cr)
		}
		if len(applicable) == 0 {
			continue
		}

		// Pre-scan each hunk once so multiline string/comment state and inline
		// suppressions are tracked consistently across all rules.
		for _, hunk := range patch.Hunks {
			state := lexerState{}
			scanned := make([]scannedLine, len(hunk.Lines))
			for i, line := range hunk.Lines {
				if line.Type == diff.LineDeletion {
					scanned[i] = scannedLine{isDeletion: true}
					continue
				}
				sl, next := scanCodeLine(targetPath, line.Content, state)
				state = next
				sl.newLineNo = line.NewLineNo
				scanned[i] = sl
			}

			for i, line := range hunk.Lines {
				if line.Type != diff.LineAddition {
					continue
				}
				sl := scanned[i]
				// Skip comment lines and rule/prompt metadata lines.
				if sl.commentOnly || sl.skipMetaLine {
					continue
				}

				for _, cr := range applicable {
					// Non-secret rules skip lines entirely inside multiline strings.
					if cr.mode != matchModeRaw && sl.inMultilineString {
						continue
					}

					var matched bool
					switch cr.mode {
					case matchModeRaw:
						matched = cr.regex.MatchString(sl.raw)
					case matchModeOutsideStringStart:
						matched = matchOutsideStringStart(cr.regex, sl.raw, sl.mask)
					default:
						matched = cr.regex.MatchString(sl.stripped)
					}
					if !matched {
						continue
					}
					if isLineSuppressed(scanned, i, cr) {
						continue
					}

					fingerprint := fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%s:%s:%d", cr.spec.Name, targetPath, line.NewLineNo))))
					findings = append(findings, models.CodeFinding{
						ID:          uuid.New(),
						ReviewID:    reviewID,
						WorkspaceID: workspaceID,
						FilePath:    targetPath,
						StartLine:   line.NewLineNo,
						EndLine:     line.NewLineNo,
						Severity:    cr.spec.Severity,
						Category:    cr.spec.Category,
						Title:       cr.spec.Name,
						Description: cr.spec.Description,
						Remediation: cr.spec.Remediation,
						Fingerprint: fingerprint,
					})
				}
			}
		}
	}

	return findings
}
