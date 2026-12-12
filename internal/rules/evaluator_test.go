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
