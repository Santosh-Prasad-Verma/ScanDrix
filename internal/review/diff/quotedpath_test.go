// Copyright (c) ScanDrix Authors. All rights reserved.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).

package diff

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestUnquoteGitPath(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
		rest string
		ok   bool
	}{
		{"plain", `"a/file.go"`, "a/file.go", "", true},
		{"tab", `"a/tab\tname.go"`, "a/tab\tname.go", "", true},
		{"newline", `"a/nl\nname.go"`, "a/nl\nname.go", "", true},
		{"double quote", `"a/quote\".go"`, `a/quote".go`, "", true},
		{"backslash", `"a/back\\slash.go"`, `a/back\slash.go`, "", true},
		{"other escapes", `"a/\a\b\f\r\v.go"`, "a/\a\b\f\r\v.go", "", true},
		{"octal utf8", `"a/\303\251.go"`, "a/\xc3\xa9.go", "", true},
		{"trailing text", `"a/x.go" b/y.go`, "a/x.go", " b/y.go", true},
		{"not quoted", `a/file.go`, "", `a/file.go`, false},
		{"unterminated", `"a/file.go`, "", `"a/file.go`, false},
		{"dangling backslash", `"a/file.go\`, "", `"a/file.go\`, false},
		{"unknown escape", `"a/\q.go"`, "", `"a/\q.go"`, false},
		{"short octal", `"a/\30"`, "", `"a/\30"`, false},
		{"bad octal digit", `"a/\398"`, "", `"a/\398"`, false},
		{"octal above 255", `"a/\400.go"`, "", `"a/\400.go"`, false},
		{"octal at the top of the range", `"a/\777.go"`, "", `"a/\777.go"`, false},
		{"octal at the top of a byte", `"a/\377.go"`, "a/\xff.go", "", true},
		{"empty", "", "", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, rest, ok := decodeGitCPath(tt.in)
			if ok != tt.ok || got != tt.want || rest != tt.rest {
				t.Errorf("decodeGitCPath(%q) = (%q, %q, %v), want (%q, %q, %v)",
					tt.in, got, rest, ok, tt.want, tt.rest, tt.ok)
			}
		})
	}
}

func TestParseDiffHeaderLine_QuotingCombinations(t *testing.T) {
	tests := []struct {
		name    string
		line    string
		wantOld string
		wantNew string
		wantOK  bool
	}{
		{
			name:    "neither quoted",
			line:    `diff --git a/plain.go b/plain.go`,
			wantOld: "plain.go", wantNew: "plain.go", wantOK: true,
		},
		{
			name:    "both quoted",
			line:    "diff --git \"a/tab\\tname.go\" \"b/tab\\tname.go\"",
			wantOld: "tab\tname.go", wantNew: "tab\tname.go", wantOK: true,
		},
		{
			name:    "only the new side quoted",
			line:    "diff --git a/plain.go \"b/tab\\tname.go\"",
			wantOld: "plain.go", wantNew: "tab\tname.go", wantOK: true,
		},
		{
			name:    "only the old side quoted",
			line:    "diff --git \"a/tab\\tname.go\" b/plain.go",
			wantOld: "tab\tname.go", wantNew: "plain.go", wantOK: true,
		},
		{
			name:    "unquoted spaces still parse",
			line:    `diff --git a/plain space.go b/plain space.go`,
			wantOld: "plain space.go", wantNew: "plain space.go", wantOK: true,
		},
		{
			name:    "same path containing b/ token",
			line:    `diff --git a/x b/y.go b/x b/y.go`,
			wantOld: "x b/y.go", wantNew: "x b/y.go", wantOK: true,
		},
		{
			name: "not a header",
			line: `+++ b/file.go`,
		},
		{
			name: "malformed quoting is refused rather than guessed",
			line: `diff --git "a/unterminated.go b/unterminated.go`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotOld, gotNew, ok := parseDiffHeaderLine(tt.line)
			if ok != tt.wantOK || gotOld != tt.wantOld || gotNew != tt.wantNew {
				t.Errorf("parseDiffHeaderLine(%q) = (%q, %q, %v), want (%q, %q, %v)",
					tt.line, gotOld, gotNew, ok, tt.wantOld, tt.wantNew, tt.wantOK)
			}
		})
	}
}

func TestParseUnifiedDiff_QuotedPathsAndRenames(t *testing.T) {
	diffText := "diff --git a/plain.go b/plain.go\n" +
		"--- a/plain.go\n" +
		"+++ b/plain.go\n" +
		"@@ -1 +1,2 @@\n" +
		" package p\n" +
		"+// changed\n" +
		"diff --git \"a/tab\\tname.go\" \"b/tab\\tname.go\"\n" +
		"--- \"a/tab\\tname.go\"\n" +
		"+++ \"b/tab\\tname.go\"\n" +
		"@@ -1 +1,2 @@\n" +
		" package q\n" +
		"+// changed too\n" +
		"diff --git a/old.go \"b/renamed\\tfile.go\"\n" +
		"similarity index 100%\n" +
		"rename from old.go\n" +
		"rename to \"renamed\\tfile.go\"\n"

	patches, err := ParseUnifiedDiff(strings.NewReader(diffText))
	if err != nil {
		t.Fatalf("ParseUnifiedDiff: %v", err)
	}
	if len(patches) != 3 {
		t.Fatalf("parsed %d files, want 3", len(patches))
	}
	if patches[1].OldPath != "tab\tname.go" || patches[1].NewPath != "tab\tname.go" {
		t.Errorf("patch[1] paths = (%q, %q), want tab\\tname.go", patches[1].OldPath, patches[1].NewPath)
	}
	if patches[1].Additions != 1 {
		t.Errorf("patch[1].Additions = %d, want 1", patches[1].Additions)
	}
	if patches[2].OldPath != "old.go" || patches[2].NewPath != "renamed\tfile.go" {
		t.Errorf("patch[2] paths = (%q, %q), want (old.go, renamed\\tfile.go)", patches[2].OldPath, patches[2].NewPath)
	}

	extPatches, err := ParseExtendedUnifiedDiff(strings.NewReader(diffText))
	if err != nil {
		t.Fatalf("ParseExtendedUnifiedDiff: %v", err)
	}
	if len(extPatches) != 3 {
		t.Fatalf("ext parsed %d files, want 3", len(extPatches))
	}
	if !extPatches[2].IsRename || extPatches[2].RenameTo != "renamed\tfile.go" || extPatches[2].NewPath != "renamed\tfile.go" {
		t.Errorf("extPatches[2] = %+v, want unquoted rename target", extPatches[2])
	}
}

func TestParseUnifiedDiff_QuotedPathFromRealGit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a tab is not a legal filename character on windows")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	repo := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		return string(out)
	}
	git("init", "-b", "main")
	git("config", "user.email", "test@example.com")
	git("config", "user.name", "test")
	git("config", "commit.gpgsign", "false")

	name := "tab\tname.go"
	if err := os.WriteFile(filepath.Join(repo, name), []byte("package q\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	git("add", "-A")
	git("commit", "-m", "init")
	if err := os.WriteFile(filepath.Join(repo, name), []byte("package q\n\nfunc Changed() {}\n"), 0o644); err != nil {
		t.Fatalf("rewrite: %v", err)
	}

	diffText := git("-c", "core.quotepath=false", "diff", "--no-ext-diff", "--no-color", "--unified=3", "HEAD", "--")
	if !strings.Contains(diffText, `"a/tab\tname.go"`) {
		t.Fatalf("git did not quote header as expected:\n%s", diffText)
	}

	patches, err := ParseUnifiedDiff(strings.NewReader(diffText))
	if err != nil {
		t.Fatalf("ParseUnifiedDiff: %v", err)
	}
	if len(patches) != 1 || patches[0].NewPath != name {
		t.Fatalf("got %+v, want 1 patch with NewPath=%q", patches, name)
	}
}
