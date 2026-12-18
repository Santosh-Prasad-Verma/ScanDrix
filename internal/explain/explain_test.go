package explain

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/pkg/models"
)

func TestComputeSemanticDiffs_AllSixStatesAndIntraEntityTokens(t *testing.T) {
	oldFileA := `package auth

func KeepMe() int {
	return 1
}

func ModifyMe(x int) int {
	return x + 1
}

func MoveAcrossFiles(v string) string {
	return "hello " + v
}

func DeleteMe() bool {
	return false
}
`
	newFileA := `package auth

func KeepMe() int {
	return 1
}

func ModifyMe(x int) int {
	return x + 42
}

func AddedHelper() string {
	return "new"
}
`
	newFileB := `package util

func MoveAcrossFiles(v string) string {
	return "hello " + v
}
` + strings.Repeat("\n", 30) + `
func RenamedMoved(v string) string {
	a := v + "!"
	b := a + "?"
	c := b + "#"
	return c
}
`
	oldFileB := `package util

func OldMovedRefactored(v string) string {
	a := v + "!"
	b := a + "?"
	c := b + "$"
	return c
}
`

	diffs := ComputeSemanticDiffs([]SemanticFileInput{
		{FilePath: "auth/service.go", OldContent: oldFileA, NewContent: newFileA, Status: "modified"},
		{FilePath: "util/helpers.go", OldContent: oldFileB, NewContent: newFileB, Status: "modified"},
		{FilePath: "broken/syntax.go", OldContent: "package broken\nfunc (", NewContent: "package broken\nfunc (", Status: "modified"},
		{FilePath: "docs/README.mdx", OldContent: "# Old", NewContent: "# New", Status: "modified"},
		{FilePath: "assets/logo.png", OldContent: "old", NewContent: "new", Status: "modified"},
	}, false)

	statesSeen := map[EntityState]bool{}
	var modifyTokenSpans []TokenSpan
	var brokenFallback bool
	var proseKind, imageKind string

	for _, f := range diffs {
		switch f.FilePath {
		case "broken/syntax.go":
			brokenFallback = f.FallbackLineDiff
		case "docs/README.mdx":
			proseKind = f.RichKind
		case "assets/logo.png":
			imageKind = f.RichKind
		}
		for _, e := range f.Entities {
			statesSeen[e.State] = true
			if e.Name == "ModifyMe" {
				modifyTokenSpans = e.TokenSpans
			}
		}
	}

	for _, want := range []EntityState{
		EntityUnchanged,
		EntityModifiedInPlace,
		EntityMoved,
		EntityMovedAndModified,
		EntityAdded,
		EntityDeleted,
	} {
		if !statesSeen[want] {
			t.Fatalf("expected entity state %q to be detected; seen=%v", want, statesSeen)
		}
	}

	// Intra-entity token diff should pinpoint 1 -> 42 rather than blanking the whole entity
	hasDelete1, hasInsert42 := false, false
	for _, sp := range modifyTokenSpans {
		if sp.Kind == TokenDelete && strings.Contains(sp.Text, "1") {
			hasDelete1 = true
		}
		if sp.Kind == TokenInsert && strings.Contains(sp.Text, "42") {
			hasInsert42 = true
		}
	}
	if !hasDelete1 || !hasInsert42 {
		t.Fatalf("expected intra-entity token diff for 1 -> 42, got %+v", modifyTokenSpans)
	}

	if !brokenFallback {
		t.Fatalf("expected broken/syntax.go to gracefully degrade to FallbackLineDiff")
	}
	if proseKind != "prose" || imageKind != "image" {
		t.Fatalf("unexpected rich kinds: prose=%q image=%q", proseKind, imageKind)
	}
}

func TestCompileChangeStack_TopologicalOrderAndRepairGate(t *testing.T) {
	wsID := uuid.New()
	repoID := uuid.New()

	files := []SemanticFileInput{
		{
			FilePath:   "ui/page.tsx",
			NewContent: "export function Page() { return <div/> }\n",
			Patch:      "@@ -1,1 +1,2 @@\n+export function Page() { return <div/> }",
		},
		{
			FilePath:   "migrations/109_test.sql",
			NewContent: "CREATE TABLE t (id INT);",
			Patch:      "@@ -1,0 +1,1 @@\n+CREATE TABLE t (id INT);",
		},
		{
			FilePath:   "package-lock.json",
			NewContent: "{}",
			Patch:      "@@ -1,0 +1,1 @@\n+{}",
		},
	}

	snap := CompileChangeStack(CompileInput{
		WorkspaceID:  wsID,
		RepositoryID: repoID,
		Provider:     "github",
		PullNumber:   42,
		HeadSHA:      "abc1234",
		Files:        files,
		Findings: []models.CodeFinding{
			{ID: uuid.New(), Title: "Missing check", Severity: models.SeverityHigh, Category: "SECURITY", FilePath: "ui/page.tsx", StartLine: 1},
		},
	})

	if snap.InScopeFileCount != 2 || snap.ExcludedFileCount != 1 {
		t.Fatalf("unexpected scope counts: in=%d excluded=%d", snap.InScopeFileCount, snap.ExcludedFileCount)
	}
	if snap.Provenance != ProvenanceGenerated {
		t.Fatalf("expected clean provenance 'generated', got %q", snap.Provenance)
	}
	if len(snap.Layers) < 2 {
		t.Fatalf("expected at least 2 topological layers, got %d", len(snap.Layers))
	}
	// Foundations (migrations/SQL) must precede UI
	if snap.Layers[0].CohortName != "foundations" {
		t.Fatalf("expected first topological layer to be foundations, got %q", snap.Layers[0].CohortName)
	}
	if snap.ReadinessBand != ReadinessRisky {
		t.Fatalf("expected readiness 'risky' with high finding, got %q", snap.ReadinessBand)
	}

	// Now force Structural Repair Gate by passing incomplete ProposedLayers missing ui/page.tsx
	repairedSnap := CompileChangeStack(CompileInput{
		WorkspaceID:  wsID,
		RepositoryID: repoID,
		Provider:     "github",
		PullNumber:   42,
		HeadSHA:      "abc1234",
		Files:        files,
		ProposedLayers: []ExplainLayer{
			{
				CohortName: "foundations",
				Title:      "Schema",
				FileRanges: []LayerFileRange{{FilePath: "migrations/109_test.sql", StartLine: 1, EndLine: 1}},
			},
		},
	})
	if repairedSnap.Provenance != ProvenanceGeneratedRepaired {
		t.Fatalf("expected Structural Repair Gate to set provenance=generated_repaired, got %q", repairedSnap.Provenance)
	}
	foundUI := false
	for _, l := range repairedSnap.Layers {
		for _, r := range l.FileRanges {
			if r.FilePath == "ui/page.tsx" {
				foundUI = true
			}
		}
	}
	if !foundUI {
		t.Fatalf("expected Structural Repair Gate to recover uncovered hunk for ui/page.tsx")
	}
}

func TestComputeSemanticDiffs_TypeScriptClassMethodsAndPythonTrailingComments(t *testing.T) {
	tsOld := `export class AuthService {
    async login(user: string) {
        return user.trim();
    }
    logout() {
        return true;
    }
}`
	tsNew := `export class AuthService {
    async login(user: string) {
        return user.trim().toLowerCase();
    }
    logout() {
        return true;
    }
}`
	pyOld := `def first():
    return 1

# Next function comment
def second():
    return 2
`
	pyNew := `def first():
    return 1

# Next function comment
def second():
    return 3
`
	diffs := ComputeSemanticDiffs([]SemanticFileInput{
		{FilePath: "src/auth.ts", OldContent: tsOld, NewContent: tsNew, Status: "modified"},
		{FilePath: "app/mod.py", OldContent: pyOld, NewContent: pyNew, Status: "modified"},
	}, false)

	var loginState EntityState
	var firstEndLine int
	for _, fd := range diffs {
		if fd.FilePath == "src/auth.ts" {
			for _, e := range fd.Entities {
				if e.Name == "login" {
					loginState = e.State
				}
			}
		}
		if fd.FilePath == "app/mod.py" {
			for _, e := range fd.Entities {
				if e.Name == "first" {
					firstEndLine = e.NewEndLine
				}
			}
		}
	}
	if loginState != EntityModifiedInPlace {
		t.Fatalf("expected TS class method 'login' to be extracted and marked modified_in_place, got %q", loginState)
	}
	if firstEndLine != 2 {
		t.Fatalf("expected Python 'first' end line to stop at line 2 without swallowing comment, got %d", firstEndLine)
	}
}
