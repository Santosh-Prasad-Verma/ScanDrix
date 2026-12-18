package scan

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestAnalyzeTaintFlows_IntraAndInterProcedural(t *testing.T) {
	files := []ScannedFile{
		{
			RelativePath: "handler/user.go",
			Content: `package handler
import "net/http"
func HandleUser(w http.ResponseWriter, r *http.Request) {
	uid := r.URL.Query().Get("id")
	LookupUser(uid)
}
`,
		},
		{
			RelativePath: "store/user.go",
			Content: `package store
func LookupUser(targetID string) {
	q := fmt.Sprintf("SELECT * FROM users WHERE id = '%s'", targetID)
	_ = q
	db.Query(fmt.Sprintf("SELECT * FROM users WHERE id = '%s'", targetID))
}
`,
		},
	}

	findings := AnalyzeTaintFlows(files)
	if len(findings) == 0 {
		t.Fatalf("expected inter-procedural source-to-sink SQL injection finding, got 0")
	}
	foundInter := false
	for _, f := range findings {
		if f.RuleID == "taint.sql_injection" && f.FilePath == "store/user.go" {
			foundInter = true
		}
	}
	if !foundInter {
		t.Fatalf("expected finding attributed to sink in store/user.go, got %+v", findings)
	}
}

func TestRunDeterministicEngines_HonestUnavailableAndJSONParsers(t *testing.T) {
	files := []ScannedFile{
		{RelativePath: "app/main.go", Content: "package main\nfunc main() {}\n"},
	}

	// Simulate runner where semgrep is installed (returns JSON), gitleaks & trivy are absent (ErrNotFound).
	mockRunner := func(ctx context.Context, name string, args ...string) ([]byte, error) {
		switch name {
		case "semgrep":
			targetDir := args[len(args)-1]
			return []byte(fmt.Sprintf(`{
				"results": [{
					"check_id": "go.lang.security.audit.xss",
					"path": %q,
					"start": {"line": 2},
					"end": {"line": 2},
					"extra": {"message": "Direct HTML write", "severity": "ERROR"}
				}]
			}`, filepath.Join(targetDir, "app/main.go"))), nil
		default:
			return nil, exec.ErrNotFound
		}
	}

	findings, statuses := RunDeterministicEngines(context.Background(), files, ModeSecurity, mockRunner)
	byEng := make(map[string]EngineStatus)
	for _, s := range statuses {
		byEng[s.Engine] = s
	}
	if byEng["semgrep"].Status != "completed" || byEng["semgrep"].FindingCount != 1 {
		t.Fatalf("expected completed semgrep telemetry with 1 finding, got %+v", byEng["semgrep"])
	}
	if byEng["gitleaks"].Status != "unavailable" || byEng["gitleaks"].Reason != "binary_not_installed_on_runner" {
		t.Fatalf("expected honest unavailable status for gitleaks, got %+v", byEng["gitleaks"])
	}
	if byEng["trivy"].Status != "unavailable" {
		t.Fatalf("expected honest unavailable status for trivy, got %+v", byEng["trivy"])
	}
	foundSG := false
	for _, f := range findings {
		if f.RuleID == "go.lang.security.audit.xss" && f.FilePath == "app/main.go" {
			foundSG = true
		}
	}
	if !foundSG {
		t.Fatalf("expected parsed Semgrep finding stripped to app/main.go, got %+v", findings)
	}
}

func TestSelectFocusModeFindings_MediumSpilloverAndClassFirstSort(t *testing.T) {
	var in []FocusModeFinding
	in = append(in, FocusModeFinding{ID: "low-1", Severity: "LOW", VulnerabilityClass: "style", FilePath: "a.go", StartLine: 1})
	in = append(in, FocusModeFinding{ID: "high-ssrf", Severity: "HIGH", VulnerabilityClass: "ssrf", FilePath: "b.go", StartLine: 10})
	in = append(in, FocusModeFinding{ID: "crit-sqli", Severity: "CRITICAL", VulnerabilityClass: "sqli", FilePath: "c.go", StartLine: 5})
	in = append(in, FocusModeFinding{ID: "med-sqli", Severity: "MEDIUM", VulnerabilityClass: "sqli", FilePath: "a.go", StartLine: 3})
	for i := 0; i < 25; i++ {
		in = append(in, FocusModeFinding{
			ID:                 fmt.Sprintf("med-%d", i),
			Severity:           "MEDIUM",
			VulnerabilityClass: "xss",
			FilePath:           fmt.Sprintf("f%02d.tsx", i),
			StartLine:          i + 1,
		})
	}

	out := SelectFocusModeFindings(in, true)
	if len(out) != 22 { // 1 CRIT + 1 HIGH + 20 MEDIUM cap
		t.Fatalf("expected Focus Mode cap of 22 findings (2 crit/high + 20 med, excluding low), got %d", len(out))
	}
	// Class-first ordering puts sqli (CRITICAL max) first, keeping med-sqli right after crit-sqli!
	if out[0].VulnerabilityClass != "sqli" || out[1].VulnerabilityClass != "sqli" {
		t.Fatalf("expected sqli vulnerability class grouped together first, got %s then %s", out[0].VulnerabilityClass, out[1].VulnerabilityClass)
	}
	for _, item := range out {
		if item.Severity == "LOW" {
			t.Fatalf("expected LOW finding excluded in Focus Mode")
		}
	}
}

func TestAnalyzeTaintFlows_MultiHopArrowAndLongHelperBody(t *testing.T) {
	// Build a helper function >35 lines long so the old 30-line cutoff would miss the sink.
	var filler string
	for i := 0; i < 33; i++ {
		filler += fmt.Sprintf("\tstep_%d := \"ok\"\n\t_ = step_%d\n", i, i)
	}

	files := []ScannedFile{
		{
			RelativePath: "api/orders.ts",
			Content: `export const createOrder = async (req, res) => {
	const rawQuery = req.query.filter;
	dispatchWrap(rawQuery);
};
`,
		},
		{
			RelativePath: "service/wrapper.go",
			Content: fmt.Sprintf(`package service
func dispatchWrap(inputVal string) {
%s	normalized := inputVal
	runRawLookup(normalized)
}
`, filler),
		},
		{
			RelativePath: "repo/db.py",
			Content: `def runRawLookup(targetExpr):
    sql = "SELECT * FROM orders WHERE q = " + targetExpr
    cursor.execute("SELECT * FROM orders WHERE q = " + targetExpr)
`,
		},
	}

	findings := AnalyzeTaintFlows(files)
	foundMultiHop := false
	for _, f := range findings {
		if f.RuleID == "taint.sql_injection" && f.FilePath == "repo/db.py" {
			foundMultiHop = true
		}
	}
	if !foundMultiHop {
		t.Fatalf("expected 2-hop taint finding reaching repo/db.py past >35-line helper body, got %+v", findings)
	}
}
