package diff

import (
	"fmt"
	"strings"
	"testing"
)

func TestParseUnifiedDiff(t *testing.T) {
	rawDiff := `diff --git a/main.go b/main.go
index 83db48f..bf269f4 100644
--- a/main.go
+++ b/main.go
@@ -1,5 +1,6 @@ package main
 
 func main() {
-	println("hello")
+	// Modified greeting
+	println("hello world")
 }
`

	patches, err := ParseUnifiedDiff(strings.NewReader(rawDiff))
	if err != nil {
		t.Fatalf("ParseUnifiedDiff failed: %v", err)
	}

	if len(patches) != 1 {
		t.Fatalf("expected 1 patch, got %d", len(patches))
	}

	p := patches[0]
	if p.OldPath != "main.go" || p.NewPath != "main.go" {
		t.Errorf("unexpected paths: %s -> %s", p.OldPath, p.NewPath)
	}

	if p.Additions != 2 || p.Deletions != 1 {
		t.Errorf("expected 2 additions and 1 deletion, got +%d -%d", p.Additions, p.Deletions)
	}

	if len(p.Hunks) != 1 {
		t.Fatalf("expected 1 hunk, got %d", len(p.Hunks))
	}

	h := p.Hunks[0]
	if h.OldStart != 1 || h.NewStart != 1 {
		t.Errorf("unexpected hunk line numbers: old=%d, new=%d", h.OldStart, h.NewStart)
	}
}

func TestParseUnifiedDiffWithExtremeLongLines(t *testing.T) {
	// Create a minified line of 2MB (exceeding old 1MB scanner buffer limit)
	longLine := strings.Repeat("var a = 1; ", 200000) // ~2.2 MB line
	rawDiff := "diff --git a/bundle.min.js b/bundle.min.js\n" +
		"--- a/bundle.min.js\n" +
		"+++ b/bundle.min.js\n" +
		"@@ -1,1 +1,1 @@\n" +
		"+" + longLine + "\n" +
		"diff --git a/normal.go b/normal.go\n" +
		"--- a/normal.go\n" +
		"+++ b/normal.go\n" +
		"@@ -1,1 +1,1 @@\n" +
		"+func Normal() {}\n"

	patches, err := ParseUnifiedDiff(strings.NewReader(rawDiff))
	if err != nil {
		t.Fatalf("ParseUnifiedDiff failed on extreme line length: %v", err)
	}

	if len(patches) != 2 {
		t.Fatalf("expected 2 patches despite extreme line length, got %d", len(patches))
	}

	if patches[1].NewPath != "normal.go" {
		t.Errorf("expected second patch to be normal.go, got %s", patches[1].NewPath)
	}
}

func TestParseUnifiedDiff_EdgeCases(t *testing.T) {
	tests := []struct {
		name       string
		rawDiff    string
		expectLen  int
		expectHunk int
	}{
		{
			name:       "Empty string",
			rawDiff:    "",
			expectLen:  0,
			expectHunk: 0,
		},
		{
			name:       "Only git diff header without body",
			rawDiff:    "diff --git a/test.go b/test.go\n",
			expectLen:  1,
			expectHunk: 0,
		},
		{
			name: "New file creation",
			rawDiff: "diff --git a/new.go b/new.go\n" +
				"new file mode 100644\n" +
				"--- /dev/null\n" +
				"+++ b/new.go\n" +
				"@@ -0,0 +1,2 @@\n" +
				"+package main\n" +
				"+func init() {}\n",
			expectLen:  1,
			expectHunk: 1,
		},
		{
			name: "Deleted file",
			rawDiff: "diff --git a/deleted.go b/deleted.go\n" +
				"deleted file mode 100644\n" +
				"--- a/deleted.go\n" +
				"+++ /dev/null\n" +
				"@@ -1,2 +0,0 @@\n" +
				"-package old\n" +
				"-func remove() {}\n",
			expectLen:  1,
			expectHunk: 1,
		},
		{
			name: "Binary file diff",
			rawDiff: "diff --git a/image.png b/image.png\n" +
				"Binary files a/image.png and b/image.png differ\n",
			expectLen:  1,
			expectHunk: 0,
		},
		{
			name: "CRLF line endings",
			rawDiff: "diff --git a/crlf.go b/crlf.go\r\n" +
				"--- a/crlf.go\r\n" +
				"+++ b/crlf.go\r\n" +
				"@@ -1,1 +1,2 @@\r\n" +
				" existing\r\n" +
				"+added\r\n",
			expectLen:  1,
			expectHunk: 1,
		},
		{
			name: "No newline at end of file indicator",
			rawDiff: "diff --git a/nonewline.go b/nonewline.go\n" +
				"--- a/nonewline.go\n" +
				"+++ b/nonewline.go\n" +
				"@@ -1,1 +1,1 @@\n" +
				"-old\n" +
				"+new\n" +
				"\\ No newline at end of file\n",
			expectLen:  1,
			expectHunk: 1,
		},
		{
			name: "Unicode and emoji content in diff",
			rawDiff: "diff --git a/unicode.go b/unicode.go\n" +
				"--- a/unicode.go\n" +
				"+++ b/unicode.go\n" +
				"@@ -1,1 +1,1 @@\n" +
				"+// 🚀 High-performance scanner: 日本語テスト\n",
			expectLen:  1,
			expectHunk: 1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			patches, err := ParseUnifiedDiff(strings.NewReader(tc.rawDiff))
			if err != nil {
				t.Fatalf("unexpected error for %q: %v", tc.name, err)
			}
			if len(patches) != tc.expectLen {
				t.Fatalf("expected %d patches, got %d", tc.expectLen, len(patches))
			}
			if tc.expectLen > 0 && len(patches[0].Hunks) != tc.expectHunk {
				t.Fatalf("expected %d hunks, got %d", tc.expectHunk, len(patches[0].Hunks))
			}
		})
	}
}

func TestParseUnifiedDiff_CapLimits(t *testing.T) {
	// Generate diff with more than MaxDiffFiles (1000)
	var sb strings.Builder
	for i := 0; i < 1100; i++ {
		sb.WriteString(fmt.Sprintf("diff --git a/file%d.go b/file%d.go\n--- a/file%d.go\n+++ b/file%d.go\n@@ -1,1 +1,1 @@\n+line\n", i, i, i, i))
	}

	patches, err := ParseUnifiedDiff(strings.NewReader(sb.String()))
	if err != nil {
		t.Fatalf("unexpected error on high file count: %v", err)
	}

	if len(patches) > MaxDiffFiles {
		t.Fatalf("expected patches to be capped at %d, got %d", MaxDiffFiles, len(patches))
	}
}

// FuzzParseUnifiedDiff ensures the diff parser never panics on arbitrary or corrupted inputs.
func FuzzParseUnifiedDiff(f *testing.F) {
	// Seed corpus with valid and edge cases
	f.Add("diff --git a/a.go b/a.go\n@@ -1,1 +1,1 @@\n+test\n")
	f.Add("")
	f.Add("diff --git a/ b/\n")
	f.Add("@@ -0,0 +0,0 @@\n")
	f.Add("@@ -999999999999999999999999999999999999 +999999999999999999999999999999999999 @@\n")
	f.Add("diff --git a/a.go b/a.go\nBinary files a/a.png and b/a.png differ\n")
	f.Add("diff --git a/x b/x\n@@ -1 +1 @@\n\\ No newline at end of file\n")
	f.Add(strings.Repeat("+line\n", 500))

	f.Fuzz(func(t *testing.T, data string) {
		// Must not panic
		_, _ = ParseUnifiedDiff(strings.NewReader(data))
	})
}
