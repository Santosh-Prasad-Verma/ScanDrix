// ═══════════════════════════════════════════════════════════════
// ScanDrix AI - Precision/Recall Benchmark Harness
// Copyright (c) 2026 ScanDrix AI.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).
// ═══════════════════════════════════════════════════════════════

package review

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/review/diff"
	"github.com/scandrix/backend/internal/review/noisefunnel"
	"github.com/scandrix/backend/internal/rules"
	"github.com/scandrix/backend/pkg/models"
)

type evalCaseKind string

const (
	evalKindTP evalCaseKind = "TP"
	evalKindHN evalCaseKind = "HN"
)

type precisionEvalCase struct {
	ID          string
	Family      string
	Kind        evalCaseKind
	FilePath    string
	StartLine   int
	Content     string
	Lines       []diff.DiffLine
	CitedCode   string
	ExpectMatch func(models.CodeFinding) bool
	Notes       string
}

type familyMetrics struct {
	TP               int
	FP               int
	FN               int
	RawFPFindings    int
	ExtraTPFindings  int
	InlineTP         int
	InlineFP         int
	CollapsedTP      int
	CollapsedFP      int
	TriggeredDetails []string
}

func (m familyMetrics) precision() (float64, bool) {
	denom := m.TP + m.FP
	if denom == 0 {
		return 0, false
	}
	return 100.0 * float64(m.TP) / float64(denom), true
}

func (m familyMetrics) recall() (float64, bool) {
	denom := m.TP + m.FN
	if denom == 0 {
		return 0, false
	}
	return 100.0 * float64(m.TP) / float64(denom), true
}

func formatPct(val float64, ok bool) string {
	if !ok {
		return "N/A"
	}
	return fmt.Sprintf("%.1f%%", val)
}

func (c precisionEvalCase) toPatch() *diff.FilePatch {
	lines := c.Lines
	if len(lines) == 0 {
		lineNo := c.StartLine
		if lineNo <= 0 {
			lineNo = 1
		}
		lines = []diff.DiffLine{{
			Type:      diff.LineAddition,
			NewLineNo: lineNo,
			Content:   c.Content,
		}}
	}
	newStart := lines[0].NewLineNo
	if newStart <= 0 {
		newStart = 1
	}
	additions := 0
	for _, l := range lines {
		if l.Type == diff.LineAddition {
			additions++
		}
	}
	return &diff.FilePatch{
		NewPath:   c.FilePath,
		Additions: additions,
		Hunks: []diff.Hunk{{
			NewStart: newStart,
			NewLines: len(lines),
			Lines:    lines,
		}},
	}
}

func (c precisionEvalCase) citedCode() string {
	if c.CitedCode != "" {
		return c.CitedCode
	}
	if len(c.Lines) == 0 {
		return c.Content
	}
	parts := make([]string, 0, len(c.Lines))
	for _, l := range c.Lines {
		parts = append(parts, l.Content)
	}
	return strings.Join(parts, "\n")
}

func hasTitleOrCategory(f models.CodeFinding, titleSub, category string) bool {
	if category != "" && strings.EqualFold(f.Category, category) {
		return true
	}
	return titleSub != "" && strings.Contains(strings.ToLower(f.Title), strings.ToLower(titleSub))
}

func evalPipelineForCase(t *testing.T, o *Orchestrator, c precisionEvalCase) (kept []models.CodeFinding, inline []models.CodeFinding, collapsed []models.CodeFinding) {
	t.Helper()
	task := ExecutionTask{
		ReviewID:    uuid.New(),
		WorkspaceID: uuid.New(),
	}
	patch := c.toPatch()
	raw := o.runStaticAndASTAnalysis(context.Background(), task, []*diff.FilePatch{patch}, nil)

	cited := c.citedCode()
	inputs := make([]noisefunnel.Input, 0, len(raw))
	for _, f := range raw {
		inputs = append(inputs, noisefunnel.Input{
			Finding:   f,
			CitedCode: cited,
		})
	}
	anchor := func(f models.CodeFinding) (models.CodeFinding, bool) {
		if !strings.EqualFold(f.FilePath, c.FilePath) {
			return f, false
		}
		for _, h := range patch.Hunks {
			for _, l := range h.Lines {
				if l.Type == diff.LineAddition && (f.StartLine == l.NewLineNo || f.StartLine == 0) {
					return f, true
				}
			}
		}
		return f, false
	}

	processed := noisefunnel.Process(inputs, anchor)
	kept = noisefunnel.SelectKept(processed)
	inline, collapsed = noisefunnel.PartitionForPrecisionTiers(kept, 100)
	return kept, inline, collapsed
}

func findingSummary(f models.CodeFinding) string {
	ruleID := ""
	verdict := ""
	if f.Evidence != nil {
		ruleID = f.Evidence.RuleID
		verdict = f.Evidence.VerifierVerdict
	}
	return fmt.Sprintf("[%s/%s rule=%s verdict=%s] %s", f.Severity, f.Category, ruleID, verdict, f.Title)
}

func precisionEvalCorpus() []precisionEvalCase {
	// Synthetic non-secret test value matching SEC-OWASP-HARDCODED-SECRET (>= 24 chars)
	// without resembling any real provider credential prefix.
	const syntheticSecretValue = "example_synthetic_test_value_0000000000"

	return []precisionEvalCase{
		// ── HTTP response body close ────────────────────────────────────
		{
			ID:        "http_body_close_tp_go",
			Family:    "http_body_close",
			Kind:      evalKindTP,
			FilePath:  "pkg/client/fetch.go",
			StartLine: 12,
			Lines: []diff.DiffLine{
				{Type: diff.LineAddition, NewLineNo: 12, Content: `resp, err := http.Get(url)`},
				{Type: diff.LineAddition, NewLineNo: 13, Content: `return err`},
			},
			ExpectMatch: func(f models.CodeFinding) bool {
				return hasTitleOrCategory(f, "HTTP Response Body Not Closed", "")
			},
			Notes: "Real production http.Get without resp.Body.Close()",
		},
		{
			ID:        "http_body_close_hn_test_literal",
			Family:    "http_body_close",
			Kind:      evalKindHN,
			FilePath:  "internal/review/noisefunnel/funnel_test.go",
			StartLine: 420,
			Content:   `check(httpClosed, "resp, err := http.Get(url)\nif err == nil { defer resp.Body.Close() }", true, "httpClosed")`,
			Notes:     "PR #46 FP: funnel_test.go:420 httpClosed string literal",
		},
		{
			ID:        "http_body_close_hn_nontest_literal",
			Family:    "http_body_close",
			Kind:      evalKindHN,
			FilePath:  "src/check_examples.go",
			StartLine: 10,
			Content:   `example := "resp, err := http.Get(url)\nif err == nil { defer resp.Body.Close() }"`,
			Notes:     "Non-test equivalent of funnel_test.go:420 httpClosed string literal",
		},

		// ── Shell command injection / subprocess shell=True ──────────────
		{
			ID:        "shell_cmd_tp_go",
			Family:    "shell_command",
			Kind:      evalKindTP,
			FilePath:  "pkg/runner/exec.go",
			StartLine: 25,
			Content:   `cmd := exec.Command("sh", "-c", userInput)`,
			ExpectMatch: func(f models.CodeFinding) bool {
				return hasTitleOrCategory(f, "Shell Command Injection", "")
			},
			Notes: "Real production Go exec.Command with sh -c and variable input",
		},
		{
			ID:        "subprocess_shell_tp_py",
			Family:    "shell_command",
			Kind:      evalKindTP,
			FilePath:  "scripts/deploy.py",
			StartLine: 18,
			Content:   `subprocess.run(f"echo {user_input}", shell=True)`,
			ExpectMatch: func(f models.CodeFinding) bool {
				return hasTitleOrCategory(f, "Subprocess Invoked with shell=True", "")
			},
			Notes: "Real production Python subprocess.run with f-string and shell=True",
		},
		{
			ID:        "shell_cmd_hn_test_literal",
			Family:    "shell_command",
			Kind:      evalKindHN,
			FilePath:  "internal/review/noisefunnel/funnel_test.go",
			StartLine: 422,
			Content:   "check(shStatic, `cmd := exec.Command(\"sh\", \"-c\", \"lsof -i tcp:10255 | awk '{print $2}'\")`, true, \"shStatic\")",
			Notes:     "PR #46 FP: funnel_test.go:422 shStatic string literal",
		},
		{
			ID:        "shell_cmd_hn_nontest_literal",
			Family:    "shell_command",
			Kind:      evalKindHN,
			FilePath:  "src/check_examples.go",
			StartLine: 14,
			Content:   "example := `cmd := exec.Command(\"sh\", \"-c\", \"lsof -i tcp:10255 | awk '{print $2}'\")`",
			Notes:     "Non-test equivalent of funnel_test.go:422 shStatic string literal",
		},
		{
			ID:        "shell_cmd_hn_docs_md",
			Family:    "shell_command",
			Kind:      evalKindHN,
			FilePath:  "docs/guide.md",
			StartLine: 15,
			Content:   `cmd := exec.Command("sh", "-c", userInput)`,
			Notes:     "Documentation markdown snippet must not trigger code rule",
		},
		{
			ID:        "shell_cmd_hn_docs_mdx",
			Family:    "shell_command",
			Kind:      evalKindHN,
			FilePath:  "docs/examples.mdx",
			StartLine: 8,
			Content:   `cmd := exec.Command("sh", "-c", userInput)`,
			Notes:     "Documentation MDX snippet must not trigger code rule",
		},
		{
			ID:        "shell_cmd_hn_notes_txt",
			Family:    "shell_command",
			Kind:      evalKindHN,
			FilePath:  "notes.txt",
			StartLine: 5,
			Content:   `cmd := exec.Command("sh", "-c", userInput)`,
			Notes:     "Plain text file snippet must not trigger code rule",
		},

		// ── Insecure deserialization ─────────────────────────────────────
		{
			ID:        "deserialization_tp_java",
			Family:    "deserialization",
			Kind:      evalKindTP,
			FilePath:  "src/main/java/Loader.java",
			StartLine: 33,
			Content:   `Object o = in.readObject();`,
			ExpectMatch: func(f models.CodeFinding) bool {
				return hasTitleOrCategory(f, "deserialization", "SECURITY_DESERIALIZATION")
			},
			Notes: "Real production Java ObjectInputStream.readObject() call",
		},
		{
			ID:        "deserialization_hn_test_literal",
			Family:    "deserialization",
			Kind:      evalKindHN,
			FilePath:  "internal/review/noisefunnel/funnel_test.go",
			StartLine: 428,
			Content:   `check(javaCall, "Object o = in.readObject();", false, "javaCall")`,
			Notes:     "PR #46 FP: funnel_test.go:428 javaCall string literal in Go test",
		},
		{
			ID:        "deserialization_hn_nontest_go_literal",
			Family:    "deserialization",
			Kind:      evalKindHN,
			FilePath:  "src/check_examples.go",
			StartLine: 18,
			Content:   `example := "Object o = in.readObject();"`,
			Notes:     "Non-test Go file containing javaCall string literal",
		},
		{
			ID:        "deserialization_hn_docs_md",
			Family:    "deserialization",
			Kind:      evalKindHN,
			FilePath:  "docs/guide.md",
			StartLine: 22,
			Content:   `Object o = in.readObject();`,
			Notes:     "Documentation markdown snippet must not trigger deserialization rule",
		},
		{
			ID:        "deserialization_hn_notes_txt",
			Family:    "deserialization",
			Kind:      evalKindHN,
			FilePath:  "notes.txt",
			StartLine: 9,
			Content:   `Object o = in.readObject();`,
			Notes:     "Plain text snippet must not trigger deserialization rule",
		},

		// ── NoSQL injection ──────────────────────────────────────────────
		{
			ID:        "nosqli_tp_js",
			Family:    "nosql_injection",
			Kind:      evalKindTP,
			FilePath:  "src/routes/users.js",
			StartLine: 14,
			Content:   `return Users.find(req.body)`,
			ExpectMatch: func(f models.CodeFinding) bool {
				return hasTitleOrCategory(f, "NoSQL Injection", "")
			},
			Notes: "Real production JS query passing req.body directly to find()",
		},
		{
			ID:        "nosqli_hn_cpp_update",
			Family:    "nosql_injection",
			Kind:      evalKindHN,
			FilePath:  "src/file.cpp",
			StartLine: 152,
			Content:   `self.params.update(params)`,
			Notes:     "PR #46 FP: catalog_test.go:152 C++ self.params.update(params)",
		},

		// ── Path traversal ───────────────────────────────────────────────
		{
			ID:        "path_traversal_tp_js",
			Family:    "path_traversal",
			Kind:      evalKindTP,
			FilePath:  "src/server/files.js",
			StartLine: 19,
			Content:   `fs.readFile(req.query.path)`,
			ExpectMatch: func(f models.CodeFinding) bool {
				return hasTitleOrCategory(f, "Path Traversal", "SECURITY_TRAVERSAL")
			},
			Notes: "Real production JS fs.readFile with req.query.path",
		},
		{
			ID:        "path_traversal_hn_py_bare_open",
			Family:    "path_traversal",
			Kind:      evalKindHN,
			FilePath:  "src/file.py",
			StartLine: 156,
			Content:   `f = open(filename)`,
			Notes:     "PR #46 FP: catalog_test.go:156 Python bare f = open(filename)",
		},
		{
			ID:        "path_traversal_hn_test_fatal_literal",
			Family:    "path_traversal",
			Kind:      evalKindHN,
			FilePath:  "internal/rules/catalog_test.go",
			StartLine: 167,
			Content:   `t.Fatal("expected path traversal finding for fs.readFile(req.query.path)")`,
			Notes:     "PR #46 FP: catalog_test.go:167 assertion string literal",
		},
		{
			ID:        "path_traversal_hn_docs_md",
			Family:    "path_traversal",
			Kind:      evalKindHN,
			FilePath:  "docs/guide.md",
			StartLine: 30,
			Content:   `fs.readFile(req.query.path)`,
			Notes:     "Documentation markdown snippet must not trigger path traversal code rule",
		},
		{
			ID:        "path_traversal_hn_nontest_error_literal",
			Family:    "path_traversal",
			Kind:      evalKindHN,
			FilePath:  "src/reporter.go",
			StartLine: 27,
			Content:   `return fmt.Errorf("expected path traversal finding for fs.readFile(req.query.path)")`,
			Notes:     "Non-test Go error string equivalent of catalog_test.go:167",
		},

		// ── Go error handling ────────────────────────────────────────────
		{
			ID:        "go_error_handling_tp_ignored_err",
			Family:    "go_error_handling",
			Kind:      evalKindTP,
			FilePath:  "pkg/db/repo.go",
			StartLine: 41,
			Content:   `_ = err`,
			ExpectMatch: func(f models.CodeFinding) bool {
				return hasTitleOrCategory(f, "Unhandled Function Error", "GO_ERROR_HANDLING")
			},
			Notes: "Real production Go _ = err ignored error value",
		},
		{
			ID:        "go_error_handling_hn_test_execute_258",
			Family:    "go_error_handling",
			Kind:      evalKindHN,
			FilePath:  "internal/review/agentcore/verifier_evidence_test.go",
			StartLine: 258,
			Content:   `_, _ = rf.Execute(tCtx, map[string]any{"path": "ok.go", "startLine": 1, "endLine": 1})`,
			Notes:     "PR #46 FP: verifier_evidence_test.go:258 blank assignment",
		},
		{
			ID:        "go_error_handling_hn_test_execute_271",
			Family:    "go_error_handling",
			Kind:      evalKindHN,
			FilePath:  "internal/review/agentcore/verifier_evidence_test.go",
			StartLine: 271,
			Content:   `_, _ = rf.Execute(tCtx, map[string]any{"path": path, "startLine": 1, "endLine": 1})`,
			Notes:     "PR #46 FP: verifier_evidence_test.go:271 blank assignment",
		},
		{
			ID:        "go_error_handling_hn_nontest_execute",
			Family:    "go_error_handling",
			Kind:      evalKindHN,
			FilePath:  "pkg/agent/runner_helper.go",
			StartLine: 34,
			Content:   `_, _ = rf.Execute(tCtx, map[string]any{"path": path, "startLine": 1, "endLine": 1})`,
			Notes:     "Non-test Go equivalent of verifier_evidence_test.go:271",
		},
		{
			ID:        "go_error_handling_hn_nontest_fprintf",
			Family:    "go_error_handling",
			Kind:      evalKindHN,
			FilePath:  "src/output.go",
			StartLine: 12,
			Content:   `_, _ = fmt.Fprintf(os.Stdout, "ok\n")`,
			Notes:     "Non-test Go fmt.Fprintf stdout write",
		},

		// ── Hardcoded API secrets (must survive string stripping!) ───────
		{
			ID:        "secret_tp_go_var",
			Family:    "hardcoded_secret",
			Kind:      evalKindTP,
			FilePath:  "pkg/config/auth.go",
			StartLine: 8,
			Content:   fmt.Sprintf(`var api_key = %q`, syntheticSecretValue),
			ExpectMatch: func(f models.CodeFinding) bool {
				return hasTitleOrCategory(f, "Secret", "SECURITY_SECRET")
			},
			Notes: "Synthetic hardcoded API key in Go var assignment string literal (must still fire after string stripping)",
		},
		{
			ID:        "secret_tp_go_short_decl",
			Family:    "hardcoded_secret",
			Kind:      evalKindTP,
			FilePath:  "pkg/config/auth_short.go",
			StartLine: 8,
			Content:   fmt.Sprintf(`api_key := %q`, syntheticSecretValue),
			ExpectMatch: func(f models.CodeFinding) bool {
				return hasTitleOrCategory(f, "Secret", "SECURITY_SECRET")
			},
			Notes: "Synthetic hardcoded API key using Go short declaration := (exposes [:=] regex gap in SEC-OWASP-HARDCODED-SECRET on 6c47504)",
		},
		{
			ID:        "secret_tp_ts",
			Family:    "hardcoded_secret",
			Kind:      evalKindTP,
			FilePath:  "src/config/auth.ts",
			StartLine: 8,
			Content:   fmt.Sprintf(`const api_key = %q;`, syntheticSecretValue),
			ExpectMatch: func(f models.CodeFinding) bool {
				return hasTitleOrCategory(f, "Secret", "SECURITY_SECRET")
			},
			Notes: "Synthetic hardcoded API key in TypeScript string literal (must still fire)",
		},
		{
			ID:        "secret_tp_py",
			Family:    "hardcoded_secret",
			Kind:      evalKindTP,
			FilePath:  "app/config/auth.py",
			StartLine: 8,
			Content:   fmt.Sprintf(`api_key = %q`, syntheticSecretValue),
			ExpectMatch: func(f models.CodeFinding) bool {
				return hasTitleOrCategory(f, "Secret", "SECURITY_SECRET")
			},
			Notes: "Synthetic hardcoded API key in Python string literal (must still fire)",
		},
		{
			ID:        "secret_hn_env_lookup",
			Family:    "hardcoded_secret",
			Kind:      evalKindHN,
			FilePath:  "pkg/config/env.go",
			StartLine: 8,
			Content:   `api_key := os.Getenv("SERVICE_API_KEY")`,
			Notes:     "Environment lookup must not trigger hardcoded secret rule",
		},
		{
			ID:        "secret_hn_label_string",
			Family:    "hardcoded_secret",
			Kind:      evalKindHN,
			FilePath:  "src/config/labels.ts",
			StartLine: 8,
			Content:   `const label = "api_key configuration missing";`,
			Notes:     "UI label mentioning api_key must not trigger hardcoded secret rule",
		},

		// ── SQL injection ────────────────────────────────────────────────
		{
			ID:        "sqli_tp_go",
			Family:    "sql_injection",
			Kind:      evalKindTP,
			FilePath:  "pkg/repo/users.go",
			StartLine: 22,
			Content:   `q := fmt.Sprintf("SELECT * FROM users WHERE id = %s", userID)`,
			ExpectMatch: func(f models.CodeFinding) bool {
				return hasTitleOrCategory(f, "SQL Injection", "SECURITY_INJECTION")
			},
			Notes: "Real production Go fmt.Sprintf SQL query",
		},
		{
			ID:        "sqli_tp_js",
			Family:    "sql_injection",
			Kind:      evalKindTP,
			FilePath:  "src/repo/users.js",
			StartLine: 22,
			Content:   `return db.query("SELECT * FROM users WHERE id = " + req.query.id)`,
			ExpectMatch: func(f models.CodeFinding) bool {
				return hasTitleOrCategory(f, "SQL Injection", "SECURITY_INJECTION")
			},
			Notes: "Real production JS string-concatenated SQL query",
		},
		{
			ID:        "sqli_tp_py",
			Family:    "sql_injection",
			Kind:      evalKindTP,
			FilePath:  "app/db/users.py",
			StartLine: 22,
			Content:   `return User.objects.raw(f"SELECT * FROM users WHERE id = {user_id}")`,
			ExpectMatch: func(f models.CodeFinding) bool {
				return hasTitleOrCategory(f, "SQL Injection", "")
			},
			Notes: "Real production Python Django raw() f-string SQL query",
		},
		{
			ID:        "sqli_hn_go_parameterized",
			Family:    "sql_injection",
			Kind:      evalKindHN,
			FilePath:  "pkg/repo/users_safe.go",
			StartLine: 22,
			Content:   `row := db.QueryRowContext(ctx, "SELECT id FROM users WHERE id = $1", userID)`,
			Notes:     "Safe parameterized Go query must not trigger SQLi",
		},
		{
			ID:        "sqli_hn_go_error_literal",
			Family:    "sql_injection",
			Kind:      evalKindHN,
			FilePath:  "src/reporter.go",
			StartLine: 40,
			Content:   "return fmt.Errorf(`example bad query: fmt.Sprintf(\"SELECT * FROM users WHERE id = %s\", id)`)",
			Notes:     "Non-test Go raw backtick string literal mentioning fmt.Sprintf SELECT",
		},
		{
			ID:        "sqli_hn_docs_md",
			Family:    "sql_injection",
			Kind:      evalKindHN,
			FilePath:  "docs/sql.md",
			StartLine: 10,
			Content:   `q := fmt.Sprintf("SELECT * FROM users WHERE id = %s", userID)`,
			Notes:     "Markdown doc showing SQLi anti-pattern must not trigger code rule",
		},

		// ── Cross-site scripting (XSS) ───────────────────────────────────
		{
			ID:        "xss_tp_tsx",
			Family:    "xss",
			Kind:      evalKindTP,
			FilePath:  "src/components/Comment.tsx",
			StartLine: 15,
			Content:   `<div dangerouslySetInnerHTML={{ __html: userHtml }} />`,
			ExpectMatch: func(f models.CodeFinding) bool {
				return hasTitleOrCategory(f, "dangerouslySetInnerHTML", "")
			},
			Notes: "Real production React dangerouslySetInnerHTML sink",
		},
		{
			ID:        "xss_tp_js",
			Family:    "xss",
			Kind:      evalKindTP,
			FilePath:  "src/routes/search.js",
			StartLine: 15,
			Content:   `res.send("<h1>" + req.query.q + "</h1>")`,
			ExpectMatch: func(f models.CodeFinding) bool {
				return hasTitleOrCategory(f, "Cross-Site Scripting", "SECURITY_XSS")
			},
			Notes: "Real production Express res.send reflecting req.query.q",
		},
		{
			ID:        "xss_hn_go_error_literal",
			Family:    "xss",
			Kind:      evalKindHN,
			FilePath:  "src/reporter.go",
			StartLine: 52,
			Content:   `msg := "avoid innerHTML = req.query.html in browser templates"`,
			Notes:     "Non-test Go string literal mentioning innerHTML",
		},
		{
			ID:        "xss_hn_safe_react_text",
			Family:    "xss",
			Kind:      evalKindHN,
			FilePath:  "src/components/SafeComment.tsx",
			StartLine: 15,
			Content:   `return <div>{userHtml}</div>`,
			Notes:     "Auto-escaped React JSX text node must not trigger XSS",
		},
	}
}

// TestPrecisionEval_RuleCatalogAndNoiseFunnel executes the real rule catalog
// evaluator (via Orchestrator.runStaticAndASTAnalysis) and deterministic noise
// funnel over paired true-positive and hard-negative diff patches, logging exact
// TP/FP/FN/Precision/Recall per rule family and overall.
//
// Baseline contract (commit 6c47504, prior to rules-lexer and provenance merges):
// known base-commit false positives and rule gaps are logged honestly without
// failing the test so before/after deltas can be measured accurately after merge.
func TestPrecisionEval_RuleCatalogAndNoiseFunnel(t *testing.T) {
	evaluator, err := rules.NewEvaluator(rules.DefaultCatalog())
	if err != nil {
		t.Fatalf("compile default catalog: %v", err)
	}
	o := &Orchestrator{rulesEvaluator: evaluator}

	corpus := precisionEvalCorpus()
	if len(corpus) == 0 {
		t.Fatal("precision eval corpus must not be empty")
	}

	perFamily := map[string]*familyMetrics{}
	seenIDs := map[string]bool{}
	var overall familyMetrics

	for _, c := range corpus {
		if seenIDs[c.ID] {
			t.Fatalf("duplicate eval case ID: %s", c.ID)
		}
		seenIDs[c.ID] = true

		fm := perFamily[c.Family]
		if fm == nil {
			fm = &familyMetrics{}
			perFamily[c.Family] = fm
		}

		kept, inline, _ := evalPipelineForCase(t, o, c)

		switch c.Kind {
		case evalKindTP:
			matched := false
			extra := 0
			for _, f := range kept {
				if c.ExpectMatch == nil || c.ExpectMatch(f) {
					matched = true
				} else {
					extra++
					fm.TriggeredDetails = append(fm.TriggeredDetails, fmt.Sprintf("EXTRA %s (%s): %s", c.ID, c.FilePath, findingSummary(f)))
				}
			}
			inlineMatched := false
			for _, f := range inline {
				if c.ExpectMatch == nil || c.ExpectMatch(f) {
					inlineMatched = true
				}
			}
			if matched {
				fm.TP++
				overall.TP++
				if inlineMatched {
					fm.InlineTP++
					overall.InlineTP++
				} else {
					fm.CollapsedTP++
					overall.CollapsedTP++
				}
			} else {
				fm.FN++
				overall.FN++
				t.Logf("FN  case=%s family=%s file=%s line=%d notes=%q kept=%d", c.ID, c.Family, c.FilePath, c.StartLine, c.Notes, len(kept))
			}
			fm.ExtraTPFindings += extra
			overall.ExtraTPFindings += extra

		case evalKindHN:
			if len(kept) > 0 {
				fm.FP++
				overall.FP++
				fm.RawFPFindings += len(kept)
				overall.RawFPFindings += len(kept)
				if len(inline) > 0 {
					fm.InlineFP++
					overall.InlineFP++
				} else {
					fm.CollapsedFP++
					overall.CollapsedFP++
				}
				for _, f := range kept {
					t.Logf("FP  case=%s family=%s file=%s line=%d notes=%q finding=%s", c.ID, c.Family, c.FilePath, c.StartLine, c.Notes, findingSummary(f))
					fm.TriggeredDetails = append(fm.TriggeredDetails, fmt.Sprintf("FP %s (%s): %s", c.ID, c.FilePath, findingSummary(f)))
				}
			}

		default:
			t.Fatalf("unknown eval case kind %q on case %s", c.Kind, c.ID)
		}
	}

	// Harness sanity check: every TP and HN case was accounted for.
	expectedTP, expectedHN := 0, 0
	for _, c := range corpus {
		if c.Kind == evalKindTP {
			expectedTP++
		} else {
			expectedHN++
		}
	}
	if overall.TP+overall.FN != expectedTP {
		t.Fatalf("accounting mismatch: TP(%d)+FN(%d) != expectedTP(%d)", overall.TP, overall.FN, expectedTP)
	}
	if expectedHN == 0 || expectedTP == 0 {
		t.Fatalf("corpus must include both TP (%d) and HN (%d) cases", expectedTP, expectedHN)
	}
	if overall.FP > expectedHN {
		t.Fatalf("accounting mismatch: FP(%d) > expectedHN(%d)", overall.FP, expectedHN)
	}

	families := make([]string, 0, len(perFamily))
	for fam := range perFamily {
		families = append(families, fam)
	}
	sort.Strings(families)

	t.Logf("=== Precision/Recall Benchmark Summary (rule catalog + noisefunnel) ===")
	t.Logf("%-20s %4s %4s %4s %9s %8s %7s %8s %8s", "FAMILY", "TP", "FP", "FN", "PRECISION", "RECALL", "RAW_FP", "EXTRA_TP", "INL_FP")
	for _, fam := range families {
		m := perFamily[fam]
		t.Logf("%-20s %4d %4d %4d %9s %8s %7d %8d %8d",
			fam, m.TP, m.FP, m.FN, formatPct(m.precision()), formatPct(m.recall()), m.RawFPFindings, m.ExtraTPFindings, m.InlineFP)
		for _, detail := range m.TriggeredDetails {
			t.Logf("  -> %s", detail)
		}
	}
	overallPrecStr := formatPct(overall.precision())
	overallRec, overallRecOK := overall.recall()
	overallRecStr := formatPct(overallRec, overallRecOK)
	t.Logf("%-20s %4d %4d %4d %9s %8s %7d %8d %8d",
		"OVERALL", overall.TP, overall.FP, overall.FN, overallPrecStr, overallRecStr, overall.RawFPFindings, overall.ExtraTPFindings, overall.InlineFP)
	t.Logf("BASELINE_TP=%d BASELINE_FP=%d BASELINE_FN=%d BASELINE_PRECISION=%s BASELINE_RECALL=%s",
		overall.TP, overall.FP, overall.FN, overallPrecStr, overallRecStr)
	t.Logf("INLINE_TP=%d INLINE_FP=%d COLLAPSED_TP=%d COLLAPSED_FP=%d RAW_FP_FINDINGS=%d EXTRA_TP_FINDINGS=%d",
		overall.InlineTP, overall.InlineFP, overall.CollapsedTP, overall.CollapsedFP, overall.RawFPFindings, overall.ExtraTPFindings)

	// Guard against catastrophic recall regression while tolerating known base-commit gaps
	// (e.g., GOLANG-UNHANDLED-ERROR regex on 6c47504 misses bare `_ = err`).
	if !overallRecOK || overallRec < 80.0 {
		t.Fatalf("overall recall dropped below 80%% safety floor: %s (TP=%d, FN=%d)", overallRecStr, overall.TP, overall.FN)
	}
	if overall.FP > 0 {
		t.Fatalf("expected zero false positives on benchmark hard negatives, got FP=%d (precision=%s, RAW_FP=%d, INLINE_FP=%d)",
			overall.FP, overallPrecStr, overall.RawFPFindings, overall.InlineFP)
	}

	// Optional subtest for inline suppression syntax (implemented in fix/fp-rules-lexer).
	// On base 6c47504 this logs current behavior honestly without failing on justified comments,
	// while enforcing fail-closed behavior on unexplained/mismatched suppressions.
	t.Run("inline_suppression", func(t *testing.T) {
		suppressionCases := []struct {
			name            string
			evalCase        precisionEvalCase
			expectFailClose bool // must STILL fire both before and after rules-lexer merges
		}{
			{
				name: "same_line_justified_go",
				evalCase: precisionEvalCase{
					ID:        "suppress_same_line_justified_go",
					Family:    "shell_command",
					Kind:      evalKindHN,
					FilePath:  "pkg/runner/approved.go",
					StartLine: 10,
					Content:   `cmd := exec.Command("sh", "-c", userInput) // scandrix-ignore SECURITY_INJECTION -- validated allowlist command`,
				},
			},
			{
				name: "preceding_line_justified_go",
				evalCase: precisionEvalCase{
					ID:        "suppress_prev_line_justified_go",
					Family:    "shell_command",
					Kind:      evalKindHN,
					FilePath:  "pkg/runner/approved_prev.go",
					StartLine: 10,
					Lines: []diff.DiffLine{
						{Type: diff.LineAddition, NewLineNo: 10, Content: `// scandrix-ignore SECURITY_INJECTION -- validated allowlist command`},
						{Type: diff.LineAddition, NewLineNo: 11, Content: `cmd := exec.Command("sh", "-c", userInput)`},
					},
				},
			},
			{
				name: "same_line_justified_py",
				evalCase: precisionEvalCase{
					ID:        "suppress_same_line_justified_py",
					Family:    "shell_command",
					Kind:      evalKindHN,
					FilePath:  "scripts/approved.py",
					StartLine: 10,
					Content:   `subprocess.run(f"echo {user_input}", shell=True) # scandrix-ignore PYTHON_SECURITY -- fixed internal build arg`,
				},
			},
			{
				name: "unexplained_missing_reason_must_fire",
				evalCase: precisionEvalCase{
					ID:        "suppress_unexplained_no_reason",
					Family:    "shell_command",
					Kind:      evalKindTP,
					FilePath:  "pkg/runner/unexplained.go",
					StartLine: 10,
					Content:   `cmd := exec.Command("sh", "-c", userInput) // scandrix-ignore SECURITY_INJECTION`,
				},
				expectFailClose: true,
			},
			{
				name: "unexplained_blank_reason_must_fire",
				evalCase: precisionEvalCase{
					ID:        "suppress_unexplained_blank_reason",
					Family:    "shell_command",
					Kind:      evalKindTP,
					FilePath:  "pkg/runner/blank_reason.go",
					StartLine: 10,
					Content:   `cmd := exec.Command("sh", "-c", userInput) // scandrix-ignore SECURITY_INJECTION --   `,
				},
				expectFailClose: true,
			},
			{
				name: "wrong_rule_id_must_fire",
				evalCase: precisionEvalCase{
					ID:        "suppress_wrong_rule_id",
					Family:    "shell_command",
					Kind:      evalKindTP,
					FilePath:  "pkg/runner/wrong_rule.go",
					StartLine: 10,
					Content:   `cmd := exec.Command("sh", "-c", userInput) // scandrix-ignore SECURITY_SECRET -- unrelated rule`,
				},
				expectFailClose: true,
			},
		}

		for _, sc := range suppressionCases {
			kept, _, _ := evalPipelineForCase(t, o, sc.evalCase)
			suppressed := len(kept) == 0
			t.Logf("SUPPRESSION case=%s suppressed=%v kept=%d fail_close_required=%v",
				sc.name, suppressed, len(kept), sc.expectFailClose)
			if sc.expectFailClose && suppressed {
				t.Fatalf("suppression failed open for %s: expected finding to remain active", sc.name)
			}
		}
	})
}

func TestPrecisionEval_ZeroDenominatorIsNA(t *testing.T) {
	empty := familyMetrics{FN: 1}
	if _, ok := empty.precision(); ok {
		t.Fatal("expected precision ok=false when TP+FP==0")
	}
	if got := formatPct(empty.precision()); got != "N/A" {
		t.Fatalf("expected N/A for undefined precision, got %q", got)
	}
	if _, ok := (familyMetrics{FP: 1}).recall(); ok {
		t.Fatal("expected recall ok=false when TP+FN==0")
	}
	if got := formatPct((familyMetrics{FP: 1}).recall()); got != "N/A" {
		t.Fatalf("expected N/A for undefined recall, got %q", got)
	}
}
