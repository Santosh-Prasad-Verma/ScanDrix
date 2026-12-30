// ═══════════════════════════════════════════════════════════════
// ScanDrix AI - Deterministic false-positive funnel
// Copyright (c) 2026 ScanDrix AI.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).
// ═══════════════════════════════════════════════════════════════

// Package noisefunnel applies deterministic, evidence-scoped checks to raw
// review findings. It never invents a confidence value and never treats a
// missing check as a successful check: uncertainty is reported as "unverified",
// and a finding is only dropped when positive counter-evidence exists.
package noisefunnel

import (
	"os"
	"regexp"
	"sort"
	"strings"
	"unicode"

	"github.com/scandrix/backend/pkg/models"
)

var (
	staticGoShellCmdRx  = regexp.MustCompile(`exec\.Command\(\s*["'](sh|bash|zsh)["']\s*,\s*["']-c["']\s*,\s*(?:"(?:[^"\\]|\\.)*"|` + "`[^`]*`" + `)\s*\)`)
	anyGoShellCmdRx     = regexp.MustCompile(`exec\.Command\(\s*["'](sh|bash|zsh)["']\s*,\s*["']-c["']`)
	mallocNullCheckRx   = regexp.MustCompile(`(?i)if\s*\(\s*!|(?:==|!=)\s*(?:NULL|nullptr)\b|\bassert\s*\(`)
	javaReadObjectDeclR = regexp.MustCompile(`(?i)\bvoid\s+readobject\s*\(\s*objectinputstream\b`)
	deserSinkRx         = regexp.MustCompile(`(?i)(?:pickle\.loads|yaml\.load\s*\(|unserialize\s*\(|readobject\s*\(\s*\))`)
	anyPyShellRx        = regexp.MustCompile(`subprocess\.(?:Popen|call|run|check_output)\s*\([^)]*shell\s*=\s*True`)
	staticPyShellRx     = regexp.MustCompile(`subprocess\.(?:Popen|call|run|check_output)\s*\(\s*(?:"(?:[^"\\]|\\.)*"|'(?:[^'\\]|\\.)*')\s*,\s*shell\s*=\s*True\s*[,)]`)
)

// Verdict describes the funnel outcome for one finding.
type Verdict string

const (
	VerdictKeep       Verdict = "keep"
	VerdictDrop       Verdict = "drop"
	VerdictUnverified Verdict = "unverified"
)

// Reason is a machine-readable explanation of a verdict.
type Reason string

const (
	ReasonNone                   Reason = ""
	ReasonUnmeasuredConfidence   Reason = "confidence_unmeasured"
	ReasonRefutedNoOpFix         Reason = "refuted_no_op_fix"
	ReasonRefutedInRangeEvidence Reason = "refuted_in_range_evidence"
	ReasonDuplicate              Reason = "duplicate"
	ReasonUnanchored             Reason = "unanchored"
)

// Input pairs a finding with the exact cited code available to the verifier.
// An empty CitedCode means the claim cannot be checked; it is never proof of
// absence.
type Input struct {
	Finding   models.CodeFinding
	CitedCode string
}

// Result carries the (possibly annotated) finding and its funnel verdict.
type Result struct {
	Finding models.CodeFinding
	Verdict Verdict
	Reason  Reason
	Detail  string
}

// AnchorFn deterministically maps a finding onto a changed hunk. It returns
// the anchored finding and false when no hunk can be proven.
type AnchorFn func(f models.CodeFinding) (models.CodeFinding, bool)

// Process normalizes, refutes, deduplicates and anchors findings. The returned
// slice includes dropped findings so callers can log every decision.
func Process(inputs []Input, anchor AnchorFn) []Result {
	results := make([]Result, 0, len(inputs))
	for _, in := range inputs {
		f := normalize(in.Finding)
		res := Result{Finding: f, Verdict: VerdictKeep}

		if f.Evidence != nil && f.Evidence.Confidence == nil {
			res.Verdict = VerdictUnverified
			res.Reason = ReasonUnmeasuredConfidence
		}

		if refuted, reason, detail := refute(f, strings.TrimSpace(in.CitedCode)); refuted {
			results = append(results, Result{
				Finding: f,
				Verdict: VerdictDrop,
				Reason:  reason,
				Detail:  detail,
			})
			continue
		}

		results = append(results, res)
	}

	results = deduplicate(results)

	if anchor != nil {
		for i := range results {
			if results[i].Verdict == VerdictDrop {
				continue
			}
			f, ok := anchor(results[i].Finding)
			if !ok && (results[i].Finding.StartLine > 0 || results[i].Finding.EndLine > 0) {
				results[i].Verdict = VerdictDrop
				results[i].Reason = ReasonUnanchored
				results[i].Detail = "finding cites a line that is not in any changed hunk"
				continue
			}
			if ok {
				results[i].Finding = f
			}
		}
	}
	return results
}

// SelectKept returns only findings that survived the funnel.
func SelectKept(results []Result) []models.CodeFinding {
	out := make([]models.CodeFinding, 0, len(results))
	for _, r := range results {
		if r.Verdict != VerdictDrop {
			out = append(out, r.Finding)
		}
	}
	return out
}

// FilterForInline filters out LOW/INFO noise from inline PR comments and caps the
// remaining CRITICAL/HIGH/MEDIUM findings to max. Stored findings are not truncated.
func FilterForInline(findings []models.CodeFinding, max int) []models.CodeFinding {
	filtered := make([]models.CodeFinding, 0, len(findings))
	for _, f := range findings {
		if f.Severity == models.SeverityLow || f.Severity == models.SeverityInfo {
			continue
		}
		filtered = append(filtered, f)
	}
	return RankForInline(filtered, max)
}

// RankForInline caps the findings that may be posted as inline comments. It
// is stable and deterministic; the stored finding set is not capped.
func RankForInline(findings []models.CodeFinding, max int) []models.CodeFinding {
	if max <= 0 || len(findings) <= max {
		return findings
	}
	ranked := append([]models.CodeFinding(nil), findings...)
	sort.SliceStable(ranked, func(i, j int) bool {
		pi, pj := inlinePriority(ranked[i]), inlinePriority(ranked[j])
		if pi != pj {
			return pi > pj
		}
		return ranked[i].Title < ranked[j].Title
	})
	return ranked[:max]
}

func normalize(f models.CodeFinding) models.CodeFinding {
	if f.Evidence == nil {
		f.Evidence = &models.FindingEvidence{}
	}
	if f.Evidence.VerifierVerdict == "" {
		f.Evidence.VerifierVerdict = string(VerdictUnverified)
	}
	if f.Evidence.Confidence == nil && !contains(f.Evidence.Unavailable, "confidence") {
		f.Evidence.Unavailable = append(f.Evidence.Unavailable, "confidence")
	}
	return f
}

func refute(f models.CodeFinding, cited string) (bool, Reason, string) {
	if IsNoOpUnifiedDiff(f.SuggestedDiff) {
		return true, ReasonRefutedNoOpFix, "suggested fix is a no-op (no substantive added lines)"
	}

	// Never drop when cited evidence is missing: absence of snippet is never proof of safety.
	if cited == "" {
		return false, ReasonNone, ""
	}

	if IsAlreadyAppliedUnifiedDiff(f.SuggestedDiff, cited) {
		return true, ReasonRefutedNoOpFix, "suggested fix is already applied verbatim in post-change code"
	}

	lowerTitle := strings.ToLower(f.Title + " " + f.Description)
	lowerCited := strings.ToLower(cited)

	// Multi-language SQL injection refutation (applies to ALL severities, including CRITICAL/HIGH,
	// only when positive parameterized-query evidence exists with zero string-interpolation markers).
	if strings.Contains(lowerTitle, "sql injection") &&
		!hasSQLInterpolationMarker(cited, lowerCited) &&
		hasPlaceholder(cited) &&
		hasParameterizedCall(cited, lowerCited) {
		return true, ReasonRefutedInRangeEvidence, "cited range uses a parameterized query/ORM call with bound placeholders and no string interpolation"
	}

	// Multi-language XSS refutation (Go html/template, JS/TS/React, Python/Jinja).
	if (strings.Contains(lowerTitle, "xss") || strings.Contains(lowerTitle, "cross-site scripting")) &&
		!hasUnsafeHTMLMarker(lowerCited) &&
		hasHTMLEscapeGuard(cited, lowerCited) {
		return true, ReasonRefutedInRangeEvidence, "cited range explicitly HTML-escapes output without unsafe raw HTML sinks"
	}

	// Multi-language path traversal refutation (Go, Python, Node/TS).
	if strings.Contains(lowerTitle, "path traversal") && hasPathContainmentGuard(cited, lowerCited) {
		return true, ReasonRefutedInRangeEvidence, "cited range enforces canonical base-directory containment"
	}

	// Single-op stdlib/GIL atomic refutation: drop bogus TOCTOU / dictionary-changed-size
	// claims when cited code performs a single atomic setdefault or sync.Map.LoadOrStore
	// with no iteration or multi-step check-then-set sequence.
	if refuted, detail := refutedByAtomicSingleOp(lowerTitle, cited, lowerCited); refuted {
		return true, ReasonRefutedInRangeEvidence, detail
	}

	// Go HTTP response body close refutation: only drop when Body.Close() is visible in-range.
	if strings.Contains(lowerTitle, "http response body not closed") && strings.Contains(lowerCited, "body.close()") {
		return true, ReasonRefutedInRangeEvidence, "cited range closes the HTTP response body via Body.Close()"
	}

	// Go shell command injection refutation: only drop when every exec.Command(sh|bash|zsh, "-c", ...)
	// in the cited range passes a single closed static string literal (no interpolation or concatenation).
	if strings.Contains(lowerTitle, "shell command injection") && allGoShellCommandsStatic(cited) {
		return true, ReasonRefutedInRangeEvidence, "cited exec.Command shell invocation uses a static string literal with no dynamic arguments"
	}

	// C/C++ malloc/calloc NULL-check refutation: only drop when an explicit NULL/!ptr/assert guard is in-range.
	if strings.Contains(lowerTitle, "malloc / calloc") && mallocNullCheckRx.MatchString(cited) {
		return true, ReasonRefutedInRangeEvidence, "cited range checks the allocation result against NULL/nullptr or asserts non-null"
	}

	// Java readObject(ObjectInputStream ...) method declaration is not a deserialization sink call site.
	if strings.Contains(lowerTitle, "insecure deserialization") && javaReadObjectDeclR.MatchString(cited) && !deserSinkRx.MatchString(cited) {
		return true, ReasonRefutedInRangeEvidence, "cited range is a Java readObject(ObjectInputStream) method declaration, not an untrusted deserialization call site"
	}

	// Python subprocess shell=True refutation: only drop when every call passes a single closed
	// non-interpolated string literal directly before shell=True (no f-string, +, %, or .format).
	if strings.Contains(lowerTitle, "subprocess invoked with shell=true") && allPyShellCommandsStatic(cited) {
		return true, ReasonRefutedInRangeEvidence, "cited subprocess call uses a static string literal with no dynamic interpolation"
	}
	return false, ReasonNone, ""
}

func allPyShellCommandsStatic(cited string) bool {
	total := len(anyPyShellRx.FindAllStringIndex(cited, -1))
	if total == 0 {
		return false
	}
	return len(staticPyShellRx.FindAllStringIndex(cited, -1)) == total
}

func allGoShellCommandsStatic(cited string) bool {
	total := len(anyGoShellCmdRx.FindAllStringIndex(cited, -1))
	if total == 0 {
		return false
	}
	return len(staticGoShellCmdRx.FindAllStringIndex(cited, -1)) == total
}

func refutedByAtomicSingleOp(lowerClaim, cited, lowerCited string) (bool, string) {
	claimsRace := strings.Contains(lowerClaim, "toctou") ||
		strings.Contains(lowerClaim, "race") ||
		strings.Contains(lowerClaim, "dictionary changed size")
	if !claimsRace {
		return false, ""
	}
	// Python dict.setdefault is atomic under the GIL for built-in hashable keys;
	// it cannot raise "dictionary changed size during iteration" without iteration.
	if strings.Contains(lowerClaim, "setdefault") &&
		strings.Contains(lowerCited, ".setdefault(") &&
		!strings.Contains(lowerCited, "for ") &&
		!strings.Contains(lowerCited, "while ") &&
		!(strings.Contains(lowerCited, " not in ") && strings.Contains(lowerCited, "if ")) {
		return true, "cited single-op Python dict.setdefault is atomic under the GIL without dict iteration or check-then-set"
	}
	// Go sync.Map.LoadOrStore is safe for concurrent use without an external mutex.
	if strings.Contains(lowerClaim, "loadorstore") &&
		strings.Contains(cited, ".LoadOrStore(") &&
		!(strings.Contains(cited, ".Load(") && strings.Contains(cited, ".Store(")) {
		return true, "cited Go sync.Map.LoadOrStore is concurrency-safe as a single atomic operation"
	}
	return false, ""
}

func hasSQLInterpolationMarker(cited, lowerCited string) bool {
	for _, m := range []string{
		"fmt.sprintf",
		"$queryrawunsafe",
		"$executerawunsafe",
		".format(",
		"f\"select", "f'select",
		"f\"insert", "f'insert",
		"f\"update", "f'update",
		"f\"delete", "f'delete",
		"\" +", "' +", "+ \"", "+ '",
		"\" % ", "' % ", "\"%", "'%",
		"`select", "`insert", "`update", "`delete",
	} {
		if strings.Contains(lowerCited, m) && !(m[0] == '`' && !strings.Contains(cited, "${")) {
			return true
		}
	}
	return false
}

func hasPlaceholder(cited string) bool {
	// A bare "?" occurs in unrelated code (error messages, ternaries, comments).
	// Only accept explicit named/ordinal placeholders or bound parameter positions.
	for _, token := range []string{"$1", "$2", ":param", ":id", "?,", "?)", "?\n", "?\"", "?'", "%s,", "%s)", "%s\"", "%s'", "%s ", "setString(", "setInt("} {
		if strings.Contains(cited, token) {
			return true
		}
	}
	return false
}

func hasParameterizedCall(cited, lowerCited string) bool {
	for _, token := range []string{
		// Go
		"ExecContext(", "QueryContext(", "QueryRowContext(", "Exec(", "Query(", "QueryRow(",
		// Python (psycopg / sqlite3 / sqlalchemy)
		".execute(", ".executemany(", "text(",
		// JS / TS (pg / mysql2 / prisma / knex)
		".query(", "$queryRaw`", "prisma.", ".where(",
		// Java (JDBC / JPA)
		"PreparedStatement", "prepareStatement(", "createQuery(", "setParameter(",
	} {
		if strings.Contains(cited, token) || strings.Contains(lowerCited, strings.ToLower(token)) {
			return true
		}
	}
	return false
}

func hasUnsafeHTMLMarker(lowerCited string) bool {
	for _, m := range []string{
		"dangerouslysetinnerhtml",
		"innerhtml",
		"outerhtml",
		"document.write",
		"v-html",
		"|safe",
		"mark_safe",
		"template.html(",
	} {
		if strings.Contains(lowerCited, m) {
			return true
		}
	}
	return false
}

func hasHTMLEscapeGuard(cited, lowerCited string) bool {
	for _, g := range []string{
		"html.EscapeString",
		"template.HTMLEscape",
		"DOMPurify.sanitize",
		"escapeHtml(",
		"html.escape(",
		"markupsafe.escape",
		"HtmlUtils.htmlEscape",
	} {
		if strings.Contains(cited, g) || strings.Contains(lowerCited, strings.ToLower(g)) {
			return true
		}
	}
	return false
}

func hasPathContainmentGuard(cited, lowerCited string) bool {
	// Go
	if strings.Contains(cited, "filepath.Clean") && strings.Contains(cited, "HasPrefix") {
		return true
	}
	if strings.Contains(cited, "os.Root") || strings.Contains(cited, "filepath.Rel") && strings.Contains(cited, "..") {
		return true
	}
	// Python
	if strings.Contains(lowerCited, ".resolve(") && strings.Contains(lowerCited, "is_relative_to(") {
		return true
	}
	// Node / TypeScript
	if strings.Contains(lowerCited, "path.resolve(") && strings.Contains(lowerCited, ".startswith(") {
		return true
	}
	return false
}

// IsNoOpUnifiedDiff reports whether a unified diff only replaces lines with
// byte-identical copies. Advisory findings without a diff are never no-ops.
func IsNoOpUnifiedDiff(diff string) bool {
	trimmed := strings.TrimSpace(diff)
	if trimmed == "" {
		return false
	}
	var removed, added []string
	for _, line := range strings.Split(trimmed, "\n") {
		if strings.HasPrefix(line, "--- ") || strings.HasPrefix(line, "+++ ") {
			continue
		}
		if strings.HasPrefix(line, "-") {
			removed = append(removed, strings.TrimRight(strings.TrimPrefix(line, "-"), " \t\r"))
		}
		if strings.HasPrefix(line, "+") {
			added = append(added, strings.TrimRight(strings.TrimPrefix(line, "+"), " \t\r"))
		}
	}
	if len(removed) == 0 || len(added) == 0 || len(removed) != len(added) {
		return false
	}
	for i := range removed {
		if removed[i] != added[i] {
			return false
		}
	}
	return true
}

// IsAlreadyAppliedUnifiedDiff reports whether a proposed unified diff's added lines
// already appear verbatim (in exact contiguous order) inside the post-change cited code
// and none of its deleted lines remain present in the cited code.
func IsAlreadyAppliedUnifiedDiff(diff, cited string) bool {
	if strings.TrimSpace(diff) == "" || strings.TrimSpace(cited) == "" {
		return false
	}
	var added, removed []string
	for _, line := range strings.Split(diff, "\n") {
		if strings.HasPrefix(line, "--- ") || strings.HasPrefix(line, "+++ ") {
			continue
		}
		if strings.HasPrefix(line, "+") {
			t := strings.TrimSpace(strings.TrimPrefix(line, "+"))
			if t != "" {
				added = append(added, t)
			}
		} else if strings.HasPrefix(line, "-") {
			t := strings.TrimSpace(strings.TrimPrefix(line, "-"))
			if t != "" {
				removed = append(removed, t)
			}
		}
	}
	if len(added) == 0 || len(removed) == 0 {
		return false
	}
	var citedLines []string
	for _, line := range strings.Split(cited, "\n") {
		t := strings.TrimSpace(line)
		if t != "" {
			citedLines = append(citedLines, t)
		}
	}
	if len(citedLines) < len(added) {
		return false
	}
	// None of the net-removed lines (removed and not also present in added) may remain in citedLines.
	addedSet := make(map[string]struct{}, len(added))
	for _, al := range added {
		addedSet[al] = struct{}{}
	}
	citedSet := make(map[string]struct{}, len(citedLines))
	for _, cl := range citedLines {
		citedSet[cl] = struct{}{}
	}
	for _, rl := range removed {
		if _, readded := addedSet[rl]; readded {
			continue
		}
		if _, stillThere := citedSet[rl]; stillThere {
			return false
		}
	}
	// Added lines must match a contiguous sequence in citedLines in exact order.
	for i := 0; i <= len(citedLines)-len(added); i++ {
		matched := true
		for j := range added {
			if citedLines[i+j] != added[j] {
				matched = false
				break
			}
		}
		if matched {
			return true
		}
	}
	return false
}

func deduplicate(results []Result) []Result {
	var survivors []int
	for i := range results {
		if results[i].Verdict == VerdictDrop {
			continue
		}
		matchedIdx := -1
		for pos, prev := range survivors {
			if areDuplicates(results[i].Finding, results[prev].Finding) {
				matchedIdx = pos
				break
			}
		}
		if matchedIdx < 0 {
			survivors = append(survivors, i)
			continue
		}
		prev := survivors[matchedIdx]
		keepNew := betterEvidence(results[i].Finding, results[prev].Finding)
		loser, winner := i, prev
		if keepNew {
			loser, winner = prev, i
		}
		results[loser].Verdict = VerdictDrop
		results[loser].Reason = ReasonDuplicate
		results[loser].Detail = "same file, defect concept/title, and line proximity"
		survivors[matchedIdx] = winner
	}
	return results
}

func areDuplicates(a, b models.CodeFinding) bool {
	if !strings.EqualFold(strings.TrimSpace(a.FilePath), strings.TrimSpace(b.FilePath)) {
		return false
	}
	aHasLine := a.StartLine > 0 || a.EndLine > 0
	bHasLine := b.StartLine > 0 || b.EndLine > 0
	if !aHasLine || !bHasLine {
		return strings.EqualFold(strings.TrimSpace(a.Category), strings.TrimSpace(b.Category)) &&
			normalizeTitle(a.Title) == normalizeTitle(b.Title)
	}
	if !linesCloseOrOverlap(a, b, 5) {
		return false
	}
	normTitleA, normTitleB := normalizeTitle(a.Title), normalizeTitle(b.Title)
	if strings.EqualFold(strings.TrimSpace(a.Category), strings.TrimSpace(b.Category)) && normTitleA == normTitleB {
		return true
	}
	crossStream := isDeterministicAnalyzerFinding(a) != isDeterministicAnalyzerFinding(b)
	conceptTol := 1
	if crossStream {
		conceptTol = 3
	}
	if linesCloseOrOverlap(a, b, conceptTol) {
		if ca, cb := defectConcept(a), defectConcept(b); ca != "" && ca == cb {
			return true
		}
		if titleTokenJaccard(normTitleA, normTitleB) >= 0.50 {
			return true
		}
	}
	return false
}

func linesCloseOrOverlap(a, b models.CodeFinding, tol int) bool {
	aStart, aEnd := normalizeSpan(a)
	bStart, bEnd := normalizeSpan(b)
	return aStart <= bEnd+tol && bStart <= aEnd+tol
}

func normalizeSpan(f models.CodeFinding) (int, int) {
	s, e := f.StartLine, f.EndLine
	if s <= 0 {
		s = e
	}
	if e < s {
		e = s
	}
	return s, e
}

func defectConcept(f models.CodeFinding) string {
	// Classify well-known defect families from category + title (+ short description prefix)
	// so deterministic analyzer rules ("SECURITY_INJECTION: SQL Injection via String Formatting")
	// deduplicate cleanly against LLM findings ("security: SQL injection vulnerability...")
	// without merging unrelated defects on the same line (e.g., nil deref vs SQLi).
	desc := f.Description
	if len(desc) > 200 {
		desc = desc[:200]
	}
	text := strings.ToLower(f.Category + " " + f.Title + " " + desc)
	switch {
	case strings.Contains(text, "sql injection") || strings.Contains(text, "sqli") || strings.Contains(text, "jdbc") && strings.Contains(text, "sql"):
		return "sqli"
	case strings.Contains(text, "nosql injection"):
		return "nosqli"
	case strings.Contains(text, "command injection") || strings.Contains(text, "subprocess") && strings.Contains(text, "shell") || strings.Contains(text, "child_process") || strings.Contains(text, "os_command"):
		return "cmd_injection"
	case strings.Contains(text, "path traversal") || strings.Contains(text, "directory traversal") || strings.Contains(text, "security_traversal") || strings.Contains(text, "file overwrite via unvalidated filename"):
		return "path_traversal"
	case strings.Contains(text, "cross-site scripting") || strings.Contains(text, "xss") || strings.Contains(text, "dangerouslysetinnerhtml"):
		return "xss"
	case strings.Contains(text, "ssrf") || strings.Contains(text, "server-side request forgery"):
		return "ssrf"
	case strings.Contains(text, "xxe") || strings.Contains(text, "xml external entity"):
		return "xxe"
	case strings.Contains(text, "open redirect") || strings.Contains(text, "security_redirect"):
		return "open_redirect"
	case strings.Contains(text, "deserialization") || strings.Contains(text, "pickle"):
		return "deserialization"
	case strings.Contains(text, "hardcoded") && (strings.Contains(text, "secret") || strings.Contains(text, "key") || strings.Contains(text, "password") || strings.Contains(text, "token")):
		return "hardcoded_secret"
	case strings.Contains(text, "nil deref") || strings.Contains(text, "null pointer") || strings.Contains(text, "cannot read properties of undefined"):
		return "nil_deref"
	case strings.Contains(text, "mutex") || strings.Contains(text, "deadlock"):
		return "mutex_race"
	case strings.Contains(text, "toctou") || strings.Contains(text, "race condition") || strings.Contains(text, "data race") || strings.Contains(text, "time-of-check"):
		return "race_toctou"
	case strings.Contains(text, "resource leak") || strings.Contains(text, "connection leak") || strings.Contains(text, "file handle leak") || strings.Contains(text, "goroutine leak") || strings.Contains(text, "unclosed"):
		return "resource_leak"
	case (strings.Contains(text, "negative slice") || strings.Contains(text, "negative offset") || strings.Contains(text, "negative index")) &&
		(strings.Contains(text, "paginat") || strings.Contains(text, "queryset") || strings.Contains(text, "cursor")):
		return "pagination_negative_offset"
	default:
		return ""
	}
}

func titleTokenJaccard(normA, normB string) float64 {
	setA := meaningfulTokens(normA)
	setB := meaningfulTokens(normB)
	if len(setA) == 0 || len(setB) == 0 {
		return 0
	}
	inter := 0
	for k := range setA {
		if setB[k] {
			inter++
		}
	}
	if inter < 2 {
		return 0
	}
	union := len(setA) + len(setB) - inter
	if union <= 0 {
		return 0
	}
	return float64(inter) / float64(union)
}

func meaningfulTokens(norm string) map[string]bool {
	out := map[string]bool{}
	for _, tok := range strings.Fields(norm) {
		if len(tok) < 3 {
			continue
		}
		switch tok {
		case "the", "and", "for", "with", "via", "from", "into", "that", "this", "are", "was", "use", "using", "code", "file", "line", "bug", "issue", "vulnerability", "risk", "potential":
			continue
		}
		out[tok] = true
	}
	return out
}

func normalizeTitle(title string) string {
	var b strings.Builder
	space := false
	for _, r := range strings.ToLower(title) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
			space = false
			continue
		}
		if !space {
			b.WriteByte(' ')
			space = true
		}
	}
	return strings.TrimSpace(b.String())
}

func isDeterministicAnalyzerFinding(f models.CodeFinding) bool {
	if f.Evidence == nil {
		return false
	}
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(f.Evidence.RuleID)), "analyzer:") {
		return true
	}
	for _, span := range f.Evidence.ASTSpans {
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(span)), "analyzer:") {
			return true
		}
	}
	return false
}

// IsHeuristicAnalyzerFinding reports whether f originated from a pattern/heuristic
// rule engine (Semgrep, ast-grep, built-in regex rules, or custom T0 detectors)
// rather than a compiler/SAST deterministic analyzer such as go vet, gosec, CodeQL,
// or govulncheck.
func IsHeuristicAnalyzerFinding(f models.CodeFinding) bool {
	if f.Evidence == nil {
		return false
	}
	if isHeuristicAnalyzerTag(f.Evidence.RuleID) {
		return true
	}
	for _, span := range f.Evidence.ASTSpans {
		if isHeuristicAnalyzerTag(span) {
			return true
		}
	}
	return false
}

// IsUnverifiedHeuristicFinding reports whether f is a heuristic/pattern analyzer
// finding that has not been explicitly promoted to VerifierVerdict="verified".
func IsUnverifiedHeuristicFinding(f models.CodeFinding) bool {
	if !IsHeuristicAnalyzerFinding(f) {
		return false
	}
	return f.Evidence == nil || !strings.EqualFold(strings.TrimSpace(f.Evidence.VerifierVerdict), "verified")
}

func isHeuristicAnalyzerTag(raw string) bool {
	tag := strings.ToLower(strings.TrimSpace(raw))
	return strings.HasPrefix(tag, "analyzer:semgrep:") ||
		strings.HasPrefix(tag, "analyzer:ast-grep:") ||
		strings.HasPrefix(tag, "analyzer:rule:") ||
		strings.HasPrefix(tag, "analyzer:t0:")
}

func isHeuristicAnalyzerFinding(f models.CodeFinding) bool {
	return IsHeuristicAnalyzerFinding(f)
}

func isVerifiedDeterministicAnalyzer(f models.CodeFinding) bool {
	if !isDeterministicAnalyzerFinding(f) {
		return false
	}
	if !isHeuristicAnalyzerFinding(f) {
		return true
	}
	return f.Evidence != nil && strings.EqualFold(strings.TrimSpace(f.Evidence.VerifierVerdict), "verified")
}

func findingLineSpan(f models.CodeFinding) int {
	if f.StartLine <= 0 && f.EndLine <= 0 {
		return 1 << 30
	}
	start := f.StartLine
	end := f.EndLine
	if start <= 0 {
		start = end
	}
	if end < start {
		end = start
	}
	return end - start + 1
}

func betterEvidence(a, b models.CodeFinding) bool {
	// PreferAnalyzerKeep (Kodus pattern): verified deterministic scanner provenance beats LLM prose,
	// while unverified heuristic Semgrep/AST/rule/T0 alerts must not override verified LLM findings.
	anA, anB := isVerifiedDeterministicAnalyzer(a), isVerifiedDeterministicAnalyzer(b)
	if anA != anB {
		return anA
	}
	verifiedA := a.Evidence != nil && strings.EqualFold(strings.TrimSpace(a.Evidence.VerifierVerdict), "verified")
	verifiedB := b.Evidence != nil && strings.EqualFold(strings.TrimSpace(b.Evidence.VerifierVerdict), "verified")
	if verifiedA != verifiedB {
		return verifiedA
	}
	var ca, cb float64
	if a.Evidence != nil && a.Evidence.Confidence != nil {
		ca = *a.Evidence.Confidence
	}
	if b.Evidence != nil && b.Evidence.Confidence != nil {
		cb = *b.Evidence.Confidence
	}
	if ca != cb {
		return ca > cb
	}
	if srA, srB := severityRank(a.Severity), severityRank(b.Severity); srA != srB {
		return srA > srB
	}
	// PreferSpecificKeep (Kodus pattern): promote the narrowest line span inside duplicate group.
	return findingLineSpan(a) < findingLineSpan(b)
}

// PartitionForPrecisionTiers separates findings into inline-eligible candidates
// (deterministic-confirmed or evidence-verified CRITICAL/HIGH/MEDIUM, or stricter when
// SCANDRIX_INLINE_MIN_SEVERITY is set to "high" or "critical") and collapsed summary-only items.
func PartitionForPrecisionTiers(findings []models.CodeFinding, maxInline int) (inline []models.CodeFinding, collapsed []models.CodeFinding) {
	return PartitionForPrecisionTiersWithMinSeverity(findings, maxInline, inlineMinSeverityFromEnv())
}

func inlineMinSeverityFromEnv() models.FindingSeverity {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("SCANDRIX_INLINE_MIN_SEVERITY"))) {
	case "critical":
		return models.SeverityCritical
	case "high":
		return models.SeverityHigh
	default:
		return models.SeverityMedium
	}
}

// PartitionForPrecisionTiersWithMinSeverity applies the precision-tier split with an explicit
// minimum inline severity floor (LOW/INFO are always collapsed).
func PartitionForPrecisionTiersWithMinSeverity(findings []models.CodeFinding, maxInline int, minSeverity models.FindingSeverity) (inline []models.CodeFinding, collapsed []models.CodeFinding) {
	minRank := severityRank(minSeverity)
	if minRank < severityRank(models.SeverityMedium) {
		minRank = severityRank(models.SeverityMedium)
	}
	eligible := make([]models.CodeFinding, 0, len(findings))
	for _, f := range findings {
		if severityRank(f.Severity) < minRank {
			collapsed = append(collapsed, f)
			continue
		}
		cat := strings.ToLower(strings.TrimSpace(f.Category))
		isPureDocOrStyle := cat == "documentation" || cat == "docs" || cat == "style" || cat == "formatting" || cat == "naming"
		isAdvisoryArch := cat == "api-architecture" || cat == "refactor" || cat == "maintainability"
		if isPureDocOrStyle && f.Severity != models.SeverityCritical {
			collapsed = append(collapsed, f)
			continue
		}
		if isAdvisoryArch && f.Severity == models.SeverityMedium {
			collapsed = append(collapsed, f)
			continue
		}
		// Collapse unverified findings AND unverified heuristic Semgrep/AST scanner alerts.
		if IsUnverifiedHeuristicFinding(f) {
			collapsed = append(collapsed, f)
			continue
		}
		if f.Evidence != nil {
			v := strings.ToLower(strings.TrimSpace(f.Evidence.VerifierVerdict))
			if v == "unverified" && (!isDeterministicAnalyzerFinding(f) || isHeuristicAnalyzerFinding(f)) {
				collapsed = append(collapsed, f)
				continue
			}
		}
		eligible = append(eligible, f)
	}
	ranked := RankForInline(eligible, 0)
	if maxInline > 0 && len(ranked) > maxInline {
		return ranked[:maxInline], append(collapsed, ranked[maxInline:]...)
	}
	return ranked, collapsed
}

func inlinePriority(f models.CodeFinding) int {
	score := severityRank(f.Severity) * 10
	if isVerifiedDeterministicAnalyzer(f) {
		score += 8
	}
	if f.Evidence != nil && strings.EqualFold(strings.TrimSpace(f.Evidence.VerifierVerdict), "verified") {
		score += 5
	}
	if f.Evidence != nil && f.Evidence.Confidence != nil {
		if *f.Evidence.Confidence >= 0.8 {
			score += 2
		}
	}
	return score
}

func severityRank(s models.FindingSeverity) int {
	switch s {
	case models.SeverityCritical:
		return 4
	case models.SeverityHigh:
		return 3
	case models.SeverityMedium:
		return 2
	case models.SeverityLow:
		return 1
	default:
		return 0
	}
}

func contains(values []string, want string) bool {
	for _, v := range values {
		if v == want {
			return true
		}
	}
	return false
}
