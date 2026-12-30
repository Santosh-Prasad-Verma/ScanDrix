package rules

import (
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/review/diff"
	"github.com/scandrix/backend/pkg/models"
)

func TestEvaluatorDetectsProhibitedCode(t *testing.T) {
	ruleID := uuid.New()
	specs := []RuleSpec{
		{
			ID:          ruleID,
			Name:        "No Raw FMT Debugging",
			PathPattern: "*.go",
			RegexRule:   `fmt\.Println\(`,
			Severity:    models.SeverityLow,
			Category:    "CLEAN_CODE",
			Description: "Avoid fmt.Println in production; use slog instead.",
			Remediation: "Replace with slog.Info()",
		},
	}

	evaluator, err := NewEvaluator(specs)
	if err != nil {
		t.Fatalf("failed to create evaluator: %v", err)
	}

	reviewID := uuid.New()
	workspaceID := uuid.New()

	patches := []*diff.FilePatch{
		{
			NewPath: "cmd/main.go",
			Hunks: []diff.Hunk{
				{
					Lines: []diff.DiffLine{
						{
							Type:      diff.LineAddition,
							NewLineNo: 42,
							Content:   `    fmt.Println("debugging something")`,
						},
						{
							Type:      diff.LineAddition,
							NewLineNo: 43,
							Content:   `    return nil`,
						},
					},
				},
			},
		},
	}

	findings := evaluator.EvaluatePatches(reviewID, workspaceID, patches)
	if len(findings) != 1 {
		t.Fatalf("expected 1 finding, got %d", len(findings))
	}

	f := findings[0]
	if f.StartLine != 42 || f.Title != "No Raw FMT Debugging" {
		t.Errorf("unexpected finding attributes: line=%d title=%s", f.StartLine, f.Title)
	}
}

func TestEvaluatorDoublestarAndDirectoryGlobs(t *testing.T) {
	specs := []RuleSpec{
		{
			ID:          uuid.New(),
			Name:        "No Console Log in API Routes",
			PathPattern: "api/**",
			RegexRule:   `console\.log\(`,
			Severity:    models.SeverityMedium,
			Category:    "SECURITY",
			Description: "Avoid console.log in API handlers.",
		},
		{
			ID:          uuid.New(),
			Name:        "No InnerHTML in Auth Components",
			PathPattern: "src/auth/*.ts",
			RegexRule:   `innerHTML`,
			Severity:    models.SeverityHigh,
			Category:    "XSS",
			Description: "Avoid innerHTML in auth modules.",
		},
	}

	evaluator, err := NewEvaluator(specs)
	if err != nil {
		t.Fatalf("NewEvaluator failed: %v", err)
	}

	patches := []*diff.FilePatch{
		{
			NewPath: "api/v1/users/handler.ts",
			Hunks: []diff.Hunk{{Lines: []diff.DiffLine{
				{Type: diff.LineAddition, NewLineNo: 10, Content: `  console.log("debug");`},
			}}},
		},
		{
			NewPath: "src/auth/login.ts",
			Hunks: []diff.Hunk{{Lines: []diff.DiffLine{
				{Type: diff.LineAddition, NewLineNo: 14, Content: `  el.innerHTML = val;`},
			}}},
		},
		{
			NewPath: "web/other.ts",
			Hunks: []diff.Hunk{{Lines: []diff.DiffLine{
				{Type: diff.LineAddition, NewLineNo: 5, Content: `  console.log("ok");`},
				{Type: diff.LineAddition, NewLineNo: 6, Content: `  el.innerHTML = safe;`},
			}}},
		},
	}

	findings := evaluator.EvaluatePatches(uuid.New(), uuid.New(), patches)
	if len(findings) != 2 {
		t.Fatalf("expected 2 findings (api/** and src/auth/*.ts), got %d: %+v", len(findings), findings)
	}
}

func TestStripCodeStringLiterals(t *testing.T) {
	tests := []struct {
		name string
		path string
		line string
		want string
	}{
		{
			name: "go double quoted with escaped quotes",
			path: "src/reporter.go",
			line: `log.Printf("exec.Command(\"sh\", \"-c\", x)")`,
			want: `log.Printf("")`,
		},
		{
			name: "go escaped backslash before closing quote",
			path: "src/reporter.go",
			line: `s := "trailing \\"; _ = err`,
			want: `s := ""; _ = err`,
		},
		{
			name: "go raw backtick string",
			path: "src/examples.go",
			line: "javaCall := `Object o = in.readObject();`",
			want: "javaCall := ``",
		},
		{
			name: "go trailing comment with apostrophe stripped",
			path: "src/handler.go",
			line: `x := "ok" // don't match fs.readFile(req.query.path)`,
			want: `x := "" `,
		},
		{
			name: "python single quoted with escaped apostrophe",
			path: "app/fmt.py",
			line: `msg = 'it\'s eval(req.args)'; x = 1`,
			want: `msg = ''; x = 1`,
		},
		{
			name: "python f-string preserves interpolated expression",
			path: "app/cmd.py",
			line: `subprocess.run(f"echo {user_input}", shell=True)`,
			want: `subprocess.run(f"{user_input}", shell=True)`,
		},
		{
			name: "js template literal preserves interpolated expression",
			path: "src/cmd.ts",
			line: "child_process.exec(`echo ${req.query.cmd}`)",
			want: "child_process.exec(`${req.query.cmd}`)",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := stripCodeStringLiterals(tc.path, tc.line); got != tc.want {
				t.Fatalf("stripCodeStringLiterals(%q, %q) = %q, want %q", tc.path, tc.line, got, tc.want)
			}
		})
	}
}

func TestEvaluatorMultilineStringsAndSecrets(t *testing.T) {
	eval, err := NewEvaluator(DefaultCatalog())
	if err != nil {
		t.Fatalf("NewEvaluator failed: %v", err)
	}
	reviewID, wsID := uuid.New(), uuid.New()

	// Multiline Go raw backtick string must NOT trigger non-secret code rules.
	goRawDoc := []*diff.FilePatch{{
		NewPath: "pkg/examples/snippets.go",
		Hunks: []diff.Hunk{{Lines: []diff.DiffLine{
			{Type: diff.LineAddition, NewLineNo: 1, Content: "const snippet = `"},
			{Type: diff.LineAddition, NewLineNo: 2, Content: `    resp, err := http.Get(url)`},
			{Type: diff.LineAddition, NewLineNo: 3, Content: `    cmd := exec.Command("sh", "-c", userInput)`},
			{Type: diff.LineAddition, NewLineNo: 4, Content: `    _ = err`},
			{Type: diff.LineAddition, NewLineNo: 5, Content: "`"},
		}}},
	}}
	if fs := eval.EvaluatePatches(reviewID, wsID, goRawDoc); len(fs) != 0 {
		t.Fatalf("expected 0 findings inside Go multiline backtick string, got %+v", fs)
	}

	// Multiline Python triple-quoted docstring must NOT trigger non-secret code rules.
	pyDoc := []*diff.FilePatch{{
		NewPath: "scripts/helper.py",
		Hunks: []diff.Hunk{{Lines: []diff.DiffLine{
			{Type: diff.LineAddition, NewLineNo: 1, Content: `DOC = """`},
			{Type: diff.LineAddition, NewLineNo: 2, Content: `subprocess.run(cmd, shell=True)`},
			{Type: diff.LineAddition, NewLineNo: 3, Content: `pickle.loads(data)`},
			{Type: diff.LineAddition, NewLineNo: 4, Content: `"""`},
		}}},
	}}
	if fs := eval.EvaluatePatches(reviewID, wsID, pyDoc); len(fs) != 0 {
		t.Fatalf("expected 0 findings inside Python triple-quoted string, got %+v", fs)
	}

	// Multiline Go raw string containing a REAL private key MUST still fire secret rule!
	goPEM := []*diff.FilePatch{{
		NewPath: "pkg/creds/key.go",
		Hunks: []diff.Hunk{{Lines: []diff.DiffLine{
			{Type: diff.LineAddition, NewLineNo: 1, Content: "const key = `"},
			{Type: diff.LineAddition, NewLineNo: 2, Content: "-----BEGIN RSA PRIVATE KEY-----"},
			{Type: diff.LineAddition, NewLineNo: 3, Content: "`"},
		}}},
	}}
	foundPEM := false
	for _, f := range eval.EvaluatePatches(reviewID, wsID, goPEM) {
		if f.Title == "Hardcoded Private Key Block" {
			foundPEM = true
		}
	}
	if !foundPEM {
		t.Fatal("expected Hardcoded Private Key Block finding even inside multiline raw string")
	}

	// Deleted lines inside a hunk must not corrupt multiline backtick state.
	delState := []*diff.FilePatch{{
		NewPath: "pkg/runner/exec.go",
		Hunks: []diff.Hunk{{Lines: []diff.DiffLine{
			{Type: diff.LineDeletion, OldLineNo: 1, Content: "const old = `"},
			{Type: diff.LineAddition, NewLineNo: 1, Content: `cmd := exec.Command("sh", "-c", userInput)`},
		}}},
	}}
	if fs := eval.EvaluatePatches(reviewID, wsID, delState); len(fs) == 0 {
		t.Fatal("expected exec.Command finding after deleted opening backtick line")
	}
}

func TestEvaluatorInlineSuppressionsFailClosed(t *testing.T) {
	eval, err := NewEvaluator(DefaultCatalog())
	if err != nil {
		t.Fatalf("NewEvaluator failed: %v", err)
	}
	reviewID, wsID := uuid.New(), uuid.New()

	evalHunk := func(path string, lines []diff.DiffLine) []models.CodeFinding {
		return eval.EvaluatePatches(reviewID, wsID, []*diff.FilePatch{{
			NewPath: path,
			Hunks:   []diff.Hunk{{Lines: lines}},
		}})
	}

	// 1. Unexplained suppression (missing `-- <reason>`) must NOT suppress.
	unexplained := []struct {
		name    string
		comment string
	}{
		{"missing separator", `// scandrix-ignore GOLANG-SHELL-COMMAND-INJECTION`},
		{"blank reason", `// scandrix-ignore GOLANG-SHELL-COMMAND-INJECTION --   `},
		{"punctuation-only reason", `// scandrix-ignore GOLANG-SHELL-COMMAND-INJECTION -- ---`},
		{"missing target", `// scandrix-ignore -- just ignore everything`},
		{"wrong rule", `// scandrix-ignore GOLANG-UNHANDLED-ERROR -- unrelated suppression`},
	}
	for _, tc := range unexplained {
		t.Run("unexplained_"+tc.name, func(t *testing.T) {
			fs := evalHunk("pkg/cmd/exec.go", []diff.DiffLine{
				{Type: diff.LineAddition, NewLineNo: 10, Content: tc.comment},
				{Type: diff.LineAddition, NewLineNo: 11, Content: `cmd := exec.Command("sh", "-c", userInput)`},
			})
			if len(fs) == 0 {
				t.Fatalf("expected finding NOT to be suppressed by %q", tc.comment)
			}
		})
	}

	// 2. Justified same-line trailing suppression suppresses ONLY matching rule.
	sameLine := evalHunk("pkg/cmd/exec.go", []diff.DiffLine{
		{Type: diff.LineAddition, NewLineNo: 10, Content: `cmd := exec.Command("sh", "-c", staticCmd) // scandrix-ignore GOLANG-SHELL-COMMAND-INJECTION -- vetted static allowlist`},
	})
	if len(sameLine) != 0 {
		t.Fatalf("expected justified same-line suppression to silence finding, got %+v", sameLine)
	}

	// 3. Trailing suppression on line 10 must NOT leak to line 11.
	noLeak := evalHunk("pkg/cmd/exec.go", []diff.DiffLine{
		{Type: diff.LineAddition, NewLineNo: 10, Content: `cmd := exec.Command("sh", "-c", staticCmd) // scandrix-ignore GOLANG-SHELL-COMMAND-INJECTION -- line 10 only`},
		{Type: diff.LineAddition, NewLineNo: 11, Content: `cmd2 := exec.Command("sh", "-c", userInput)`},
	})
	if len(noLeak) != 1 || noLeak[0].StartLine != 11 {
		t.Fatalf("expected exactly 1 finding on line 11, got %+v", noLeak)
	}

	// 4. Immediately-preceding standalone comment suppresses line 21 (context or addition).
	for _, targetType := range []struct {
		name  string
		ltype diff.LineType
		line  string
	}{
		{"rule code", diff.LineContext, `// scandrix-ignore GOLANG-UNHANDLED-ERROR -- error handled upstream`},
		{"rule name", diff.LineAddition, `// scandrix-ignore Unhandled Function Error Return Value (_ = err) -- intentional discard`},
		{"category", diff.LineAddition, `// scandrix-ignore GO_ERROR_HANDLING -- intentional discard`},
		{"wildcard id", diff.LineAddition, `// scandrix-ignore GOLANG-* -- reviewed waiver`},
	} {
		t.Run("preceding_"+targetType.name, func(t *testing.T) {
			fs := evalHunk("pkg/db/repo.go", []diff.DiffLine{
				{Type: targetType.ltype, NewLineNo: 20, Content: targetType.line},
				{Type: diff.LineAddition, NewLineNo: 21, Content: `_ = err`},
			})
			if len(fs) != 0 {
				t.Fatalf("expected finding suppressed by %q, got %+v", targetType.line, fs)
			}
		})
	}

	// 5. Python `# scandrix-ignore` works with justification and fails closed without it.
	pySuppressed := evalHunk("scripts/deploy.py", []diff.DiffLine{
		{Type: diff.LineAddition, NewLineNo: 5, Content: `# scandrix-ignore PY-SUBPROCESS-SHELL-TRUE -- constant migration command`},
		{Type: diff.LineAddition, NewLineNo: 6, Content: `subprocess.run("echo ok", shell=True)`},
	})
	if len(pySuppressed) != 0 {
		t.Fatalf("expected Python justified suppression to silence finding, got %+v", pySuppressed)
	}
	pyGap := evalHunk("scripts/deploy.py", []diff.DiffLine{
		{Type: diff.LineAddition, NewLineNo: 5, Content: `# scandrix-ignore PY-SUBPROCESS-SHELL-TRUE -- constant migration command`},
		{Type: diff.LineAddition, NewLineNo: 6, Content: `x = 1`},
		{Type: diff.LineAddition, NewLineNo: 7, Content: `subprocess.run(cmd, shell=True)`},
	})
	if len(pyGap) == 0 {
		t.Fatal("expected suppression on line 5 NOT to apply to line 7")
	}

	// 6. Fake suppression inside a string literal must NOT suppress a real finding.
	smuggled := evalHunk("pkg/db/repo.go", []diff.DiffLine{
		{Type: diff.LineAddition, NewLineNo: 30, Content: `msg := "// scandrix-ignore GOLANG-UNHANDLED-ERROR -- fake"; _ = err`},
		{Type: diff.LineAddition, NewLineNo: 31, Content: `_ = err // note`},
	})
	if len(smuggled) != 1 || smuggled[0].StartLine != 31 {
		// Note: line 30 doesn't match ^\s*_ = err because msg := precedes it,
		// and line 31 must NOT be suppressed by the fake comment string on line 30.
		t.Fatalf("expected finding on line 31 not suppressed by string literal, got %+v", smuggled)
	}
	smuggledSameLine := evalHunk("pkg/cmd/exec.go", []diff.DiffLine{
		{Type: diff.LineAddition, NewLineNo: 32, Content: `cmd := exec.Command("sh", "-c", "// scandrix-ignore GOLANG-SHELL-COMMAND-INJECTION -- fake")`},
	})
	if len(smuggledSameLine) == 0 {
		t.Fatal("expected finding NOT suppressed by scandrix-ignore inside a string literal")
	}

	// 7. Suppression for one rule must NOT silence a different rule on the same line.
	mixed := evalHunk("pkg/cmd/exec.go", []diff.DiffLine{
		{Type: diff.LineAddition, NewLineNo: 40, Content: `cmd := exec.Command("sh", "-c", req.query.cmd) // scandrix-ignore GOLANG-UNHANDLED-ERROR -- wrong rule`},
	})
	foundShell := false
	for _, f := range mixed {
		if f.Title == "Shell Command Injection Vulnerability" {
			foundShell = true
		}
	}
	if !foundShell {
		t.Fatalf("expected Shell Command Injection Vulnerability not suppressed by unrelated rule ignore, got %+v", mixed)
	}
}

func TestEvaluatorCustomRuleWithQuotedLiterals(t *testing.T) {
	eval, err := NewEvaluator([]RuleSpec{
		{
			ID:          uuid.New(),
			Name:        "Custom Shell Exec",
			PathPattern: "*.go",
			RegexRule:   `exec\.Command\("sh",\s*"-c"`,
			Severity:    models.SeverityHigh,
			Category:    "security",
			Description: "Custom rule without explicit MatchStrings",
		},
	})
	if err != nil {
		t.Fatalf("NewEvaluator failed: %v", err)
	}

	realHit := eval.EvaluatePatches(uuid.New(), uuid.New(), []*diff.FilePatch{{
		NewPath: "cmd/run.go",
		Hunks: []diff.Hunk{{Lines: []diff.DiffLine{
			{Type: diff.LineAddition, NewLineNo: 3, Content: `	exec.Command("sh", "-c", arg)`},
		}}},
	}})
	if len(realHit) != 1 {
		t.Fatalf("expected custom quoted-literal rule to match real call, got %+v", realHit)
	}

	strFP := eval.EvaluatePatches(uuid.New(), uuid.New(), []*diff.FilePatch{{
		NewPath: "cmd/log.go",
		Hunks: []diff.Hunk{{Lines: []diff.DiffLine{
			{Type: diff.LineAddition, NewLineNo: 4, Content: `	log.Printf("example: exec.Command(\"sh\", \"-c\", arg)")`},
		}}},
	}})
	if len(strFP) != 0 {
		t.Fatalf("expected custom quoted-literal rule not to match inside string literal, got %+v", strFP)
	}
}

func TestEvaluatorMultilineStringDoesNotHonorInlineSuppression(t *testing.T) {
	ruleID := uuid.New()
	eval, err := NewEvaluator([]RuleSpec{
		{
			ID:          ruleID,
			Name:        "Dangerous Exec",
			PathPattern: "*.{go,py,js}",
			RegexRule:   `\bdangerExec\(`,
			Severity:    models.SeverityHigh,
			Category:    "security",
			Description: "Avoid dangerExec",
		},
	})
	if err != nil {
		t.Fatalf("NewEvaluator failed: %v", err)
	}

	cases := []struct {
		name  string
		path  string
		lines []string
	}{
		{
			name: "go_raw_backtick_string",
			path: "pkg/a.go",
			lines: []string{
				"s := `hello",
				"// scandrix-ignore Dangerous Exec -- smuggled inside raw string",
				"`",
				"dangerExec(userInput)",
			},
		},
		{
			name: "python_triple_quote_string",
			path: "pkg/a.py",
			lines: []string{
				`msg = """hello`,
				"# scandrix-ignore Dangerous Exec -- smuggled inside triple quote",
				`"""`,
				"dangerExec(user_input)",
			},
		},
		{
			name: "js_template_literal",
			path: "pkg/a.js",
			lines: []string{
				"const msg = `hello",
				"// scandrix-ignore Dangerous Exec -- smuggled inside template",
				"`;",
				"dangerExec(userInput);",
			},
		},
		{
			name: "go_raw_string_closing_line",
			path: "pkg/b.go",
			lines: []string{
				"s := `hello",
				"// scandrix-ignore Dangerous Exec -- closing line`",
				"dangerExec(userInput)",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			diffLines := make([]diff.DiffLine, 0, len(tc.lines))
			for i, l := range tc.lines {
				diffLines = append(diffLines, diff.DiffLine{Type: diff.LineAddition, NewLineNo: i + 1, Content: l})
			}
			got := eval.EvaluatePatches(uuid.New(), uuid.New(), []*diff.FilePatch{{
				NewPath: tc.path,
				Hunks:   []diff.Hunk{{Lines: diffLines}},
			}})
			if len(got) != 1 {
				t.Fatalf("%s: expected 1 finding (multiline string must not suppress next line), got %+v", tc.name, got)
			}
		})
	}
}
