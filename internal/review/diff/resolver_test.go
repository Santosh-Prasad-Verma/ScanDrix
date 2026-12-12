// Copyright (c) ScanDrix Authors. All rights reserved.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).

package diff

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestResolveCommentOnPatch(t *testing.T) {
	rawDiff := `diff --git a/service.go b/service.go
--- a/service.go
+++ b/service.go
@@ -10,4 +10,6 @@ func Handle() {
 	checkAuth()
-	query := fmt.Sprintf("SELECT * FROM users WHERE id = '%s'", id)
+	query := "SELECT * FROM users WHERE id = $1"
+
+	row := db.QueryRow(query, id)
 	return row
 }
`
	patches, err := ParseUnifiedDiff(strings.NewReader(rawDiff))
	if err != nil {
		t.Fatalf("ParseUnifiedDiff: %v", err)
	}
	patch := patches[0]

	// New-side match with blank-line skipping
	s, e, ok := ResolveCommentOnPatch(patch, "query := \"SELECT * FROM users WHERE id = $1\"\nrow := db.QueryRow(query, id)")
	if !ok || s != 11 || e != 13 {
		t.Fatalf("new-side blank-skip match = (%d, %d, %v), want (11, 13, true)", s, e, ok)
	}

	// Old-side fallback match
	s, e, ok = ResolveCommentOnPatch(patch, `query := fmt.Sprintf("SELECT * FROM users WHERE id = '%s'", id)`)
	if !ok || s != 11 || e != 11 {
		t.Fatalf("old-side fallback = (%d, %d, %v), want (11, 11, true)", s, e, ok)
	}

	// Leading '+'/'-' tolerance
	s, e, ok = ResolveCommentOnPatch(patch, "+row := db.QueryRow(query, id)")
	if !ok || s != 13 || e != 13 {
		t.Fatalf("marker tolerance = (%d, %d, %v), want (13, 13, true)", s, e, ok)
	}
}

func TestRelocateAcrossPatches(t *testing.T) {
	rawDiff := `diff --git a/api/handler.go b/api/handler.go
--- a/api/handler.go
+++ b/api/handler.go
@@ -1,3 +1,4 @@
 package api
+func Handle() { callRepo() }
diff --git a/repo/users.go b/repo/users.go
--- a/repo/users.go
+++ b/repo/users.go
@@ -20,2 +20,3 @@
 package repo
+func callRepo() { db.Exec(rawSQL) }
diff --git a/repo/dup_a.go b/repo/dup_a.go
--- a/repo/dup_a.go
+++ b/repo/dup_a.go
@@ -1,1 +1,2 @@
+return nil
diff --git a/repo/dup_b.go b/repo/dup_b.go
--- a/repo/dup_b.go
+++ b/repo/dup_b.go
@@ -1,1 +1,2 @@
+return nil
`
	patches, err := ParseUnifiedDiff(strings.NewReader(rawDiff))
	if err != nil {
		t.Fatalf("ParseUnifiedDiff: %v", err)
	}

	// Unique cross-file relocation succeeds
	newPath, s, e, ok := RelocateAcrossPatches("api/handler.go", "func callRepo() { db.Exec(rawSQL) }", patches)
	if !ok || newPath != "repo/users.go" || s != 21 || e != 21 {
		t.Fatalf("unique relocation = (%q, %d, %d, %v), want (repo/users.go, 21, 21, true)", newPath, s, e, ok)
	}

	// Ambiguous snippet appearing in two other files declines
	_, _, _, ok = RelocateAcrossPatches("api/handler.go", "return nil", patches)
	if ok {
		t.Fatalf("expected ambiguous relocation across dup_a.go & dup_b.go to decline")
	}
}

func TestRelocateCommentWithModel(t *testing.T) {
	rawDiff := `diff --git a/auth.go b/auth.go
--- a/auth.go
+++ b/auth.go
@@ -5,3 +5,4 @@ func Login() {
 	ok := check(user)
+	token := signInsecure(user)
 	return ok
`
	patches, err := ParseUnifiedDiff(strings.NewReader(rawDiff))
	if err != nil {
		t.Fatalf("ParseUnifiedDiff: %v", err)
	}
	patch := patches[0]

	code, s, e, ok := RelocateCommentWithModel(
		context.Background(),
		"auth.go",
		patch,
		"token := sign(user)",
		"Weak token signing",
		func(_ context.Context, _ string, _ string) (string, error) {
			return "Here is the line:\n```go\ntoken := signInsecure(user)\n```", nil
		},
	)
	if !ok || code != "token := signInsecure(user)" || s != 6 || e != 6 {
		t.Fatalf("RelocateCommentWithModel = (%q, %d, %d, %v), want line 6", code, s, e, ok)
	}

	// Model error fails gracefully
	_, _, _, ok = RelocateCommentWithModel(context.Background(), "auth.go", patch, "x", "claim", func(context.Context, string, string) (string, error) {
		return "", errors.New("timeout")
	})
	if ok {
		t.Fatalf("expected error from model to fail cleanly")
	}
}
