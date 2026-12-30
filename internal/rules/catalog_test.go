package rules

import (
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/review/diff"
	"github.com/scandrix/backend/pkg/models"
)

func TestDefaultCatalogCatchesCriticalVulnerabilities(t *testing.T) {
	catalog := DefaultCatalog()
	evaluator, err := NewEvaluator(catalog)
	if err != nil {
		t.Fatalf("failed compiling default catalog: %v", err)
	}

	reviewID := uuid.New()
	workspaceID := uuid.New()

	vulnerablePatches := []*diff.FilePatch{
		{
			NewPath: "deploy/aws.go",
			Hunks: []diff.Hunk{
				{
					Lines: []diff.DiffLine{
						{
							Type:      diff.LineAddition,
							NewLineNo: 15,
							Content:   `    awsKey := "AKIAIOSFODNN7EXAMPLE"`,
						},
					},
				},
			},
		},
		{
			NewPath: "auth/github.go",
			Hunks: []diff.Hunk{
				{
					Lines: []diff.DiffLine{
						{
							Type:      diff.LineAddition,
							NewLineNo: 20,
							Content:   `    ghToken := "ghp_1234567890abcdefghijklmnopqrstuvwxyz"`,
						},
					},
				},
			},
		},
		{
			NewPath: "certs/server.key",
			Hunks: []diff.Hunk{
				{
					Lines: []diff.DiffLine{
						{
							Type:      diff.LineAddition,
							NewLineNo: 1,
							Content:   `-----BEGIN RSA PRIVATE KEY-----`,
						},
					},
				},
			},
		},
		{
			NewPath: "os/shell.go",
			Hunks: []diff.Hunk{
				{
					Lines: []diff.DiffLine{
						{
							Type:      diff.LineAddition,
							NewLineNo: 50,
							Content:   `    cmd := exec.Command("bash", "-c", userInput)`,
						},
					},
				},
			},
		},
		{
			NewPath: "crypto/hash.go",
			Hunks: []diff.Hunk{
				{
					Lines: []diff.DiffLine{
						{
							Type:      diff.LineAddition,
							NewLineNo: 30,
							Content:   `    h := md5.New()`,
						},
					},
				},
			},
		},
	}

	findings := evaluator.EvaluatePatches(reviewID, workspaceID, vulnerablePatches)

	// We expect 4 detections (AWS Key, GitHub Token, Private Key, Shell Command)
	// (md5.New() won't match crypto/md5.New() unless imported or regex matches md5.New())
	if len(findings) < 4 {
		t.Fatalf("expected at least 4 critical findings, got %d", len(findings))
	}

	foundAWS := false
	foundGitHub := false
	foundKey := false
	foundCommand := false

	for _, f := range findings {
		switch f.Title {
		case "Hardcoded AWS Access Key":
			foundAWS = true
		case "Hardcoded GitHub Personal Access Token":
			foundGitHub = true
		case "Hardcoded Private Key Block":
			foundKey = true
		case "Shell Command Injection Vulnerability":
			foundCommand = true
		}
		if f.Severity != models.SeverityCritical && f.Severity != models.SeverityHigh {
			t.Errorf("expected high/critical severity, got %s for %s", f.Severity, f.Title)
		}
	}

	if !foundAWS {
		t.Error("expected AWS key detection")
	}
	if !foundGitHub {
		t.Error("expected GitHub token detection")
	}
	if !foundKey {
		t.Error("expected Private key detection")
	}
	if !foundCommand {
		t.Error("expected Shell command injection detection")
	}
}

func TestCatalogNoisyRuleTightening(t *testing.T) {
	evaluator, err := NewEvaluator(DefaultCatalog())
	if err != nil {
		t.Fatalf("failed compiling default catalog: %v", err)
	}
	reviewID, wsID := uuid.New(), uuid.New()
	evalLine := func(path, content string) []models.CodeFinding {
		patches := []*diff.FilePatch{{
			NewPath: path,
			Hunks:   []diff.Hunk{{Lines: []diff.DiffLine{{Type: diff.LineAddition, NewLineNo: 10, Content: content}}}},
		}}
		return evaluator.EvaluatePatches(reviewID, wsID, patches)
	}

	// Non-JS/DB language must not trigger NoSQL injection on map/dict update(params).
	if fs := evalLine("src/file.cpp", `self.params.update(params)`); len(fs) != 0 {
		t.Fatalf("expected 0 findings for C++ update(params), got %+v", fs)
	}
	// Bare open(filename) without user input or traversal must not trigger path traversal.
	if fs := evalLine("src/file.py", `f = open(filename)`); len(fs) != 0 {
		t.Fatalf("expected 0 findings for bare open(filename), got %+v", fs)
	}
	// Explicit request input must still trigger path traversal.
	hasPath := false
	for _, f := range evalLine("src/file.js", `fs.readFile(req.query.path)`) {
		if f.Title == "Directory and Path Traversal Vulnerability" {
			hasPath = true
		}
	}
	if !hasPath {
		t.Fatal("expected path traversal finding for fs.readFile(req.query.path)")
	}
	// Arbitrary Go `_, _ = fn()` must not trigger _ = err; actual `_ = err` must trigger.
	if fs := evalLine("src/file.go", `_, _ = fmt.Fprintf(os.Stdout, "ok\n")`); len(fs) != 0 {
		t.Fatalf("expected 0 findings for _, _ = fmt.Fprintf, got %+v", fs)
	}
	hasIgnoredErr := false
	for _, f := range evalLine("src/file.go", `_ = err`) {
		if f.Title == "Unhandled Function Error Return Value (_ = err)" {
			hasIgnoredErr = true
		}
	}
	if !hasIgnoredErr {
		t.Fatal("expected Go ignored error finding for `_ = err`")
	}
	// flb_free(ctx) must not trigger free(); bare free(ptr); must be LOW (not inline CRITICAL).
	if fs := evalLine("src/file.c", `flb_free(context);`); len(fs) != 0 {
		t.Fatalf("expected 0 findings for flb_free(context), got %+v", fs)
	}
	for _, f := range evalLine("src/file.c", `free(ptr);`) {
		if f.Title == "Potential Use-After-Free of Deallocated Pointer" && f.Severity != models.SeverityLow {
			t.Fatalf("expected CPP-USE-AFTER-FREE severity LOW, got %s", f.Severity)
		}
	}
	// C++ constructor `Random rand(seed);` and method calls must not trigger rand()/srand(); real calls must.
	if fs := evalLine("src/file.cpp", `Random rand(io_config.data_random_seed);`); len(fs) != 0 {
		t.Fatalf("expected 0 findings for C++ Random rand(seed) declaration, got %+v", fs)
	}
	if fs := evalLine("src/file.cpp", `obj->rand();`); len(fs) != 0 {
		t.Fatalf("expected 0 findings for obj->rand(), got %+v", fs)
	}
	for _, sample := range []string{`x = rand();`, `std::srand(1);`} {
		foundRand := false
		for _, f := range evalLine("src/file.cpp", sample) {
			if f.Category == "CPP_CRYPTO" {
				foundRand = true
			}
		}
		if !foundRand {
			t.Fatalf("expected CPP_CRYPTO rand/srand finding for %q", sample)
		}
	}
	// Noisy style/reliability rules stay at LOW (summary/DB, not inline spam).
	for _, tc := range []struct{ path, line, title string }{
		{"src/svc.go", `panic("implement me")`, "Direct panic() Call in Production Service Code"},
		{"src/app.py", `def f(items=[]):`, "Mutable Object Used as Default Function Argument"},
		{"src/app.py", `except:`, "Bare except: Clause Catching SystemExit & KeyboardInterrupt"},
	} {
		for _, f := range evalLine(tc.path, tc.line) {
			if f.Title == tc.title && f.Severity != models.SeverityLow {
				t.Fatalf("expected %s severity LOW, got %s", tc.title, f.Severity)
			}
		}
	}
}
