package utils

import (
	"archive/zip"
	"bytes"
	"context"
	"os"
	"strings"
	"testing"
)

func TestIsBotUser(t *testing.T) {
	if !IsBotUser("dependabot[bot]") {
		t.Fatalf("expected dependabot[bot] to be recognized")
	}
	if !IsBotUser("renovate-bot") {
		t.Fatalf("expected renovate-bot to be recognized")
	}
	if !IsBotUser("project_123_bot") {
		t.Fatalf("expected gitlab project bot to be recognized")
	}
	if !IsBotUser("scandrix[bot]") {
		t.Fatalf("expected scandrix[bot] to be recognized")
	}
	if IsBotUser("tarun") {
		t.Fatalf("expected tarun not to be recognized as bot")
	}
}

func TestBatchExecute(t *testing.T) {
	items := []string{"apple", "banana", "cherry", "date"}

	results, err := BatchExecute(context.Background(), items, 2, func(ctx context.Context, item string, idx int) (string, error) {
		return strings.ToUpper(item), nil
	})

	if err != nil {
		t.Fatalf("BatchExecute failed: %v", err)
	}

	if len(results) != 4 || results[0] != "APPLE" || results[3] != "DATE" {
		t.Fatalf("unexpected results from BatchExecute: %v", results)
	}
}

func TestZipArchiveRoundTrip(t *testing.T) {
	files := map[string][]byte{
		".scandrix/config.yaml": []byte("version: 1\nreview:\n  strict: true\n"),
		"rules/security.md":     []byte("# Security rule\nCheck SQL injection.\n"),
	}

	zipBytes, err := CreateZipArchive(files)
	if err != nil {
		t.Fatalf("CreateZipArchive failed: %v", err)
	}
	if len(zipBytes) == 0 {
		t.Fatalf("expected non-empty zip bytes")
	}

	extracted, err := ExtractZipArchive(zipBytes)
	if err != nil {
		t.Fatalf("ExtractZipArchive failed: %v", err)
	}

	if len(extracted) != 2 {
		t.Fatalf("expected 2 files extracted, got %d", len(extracted))
	}

	if string(extracted[".scandrix/config.yaml"]) != string(files[".scandrix/config.yaml"]) {
		t.Fatalf("extracted content mismatch")
	}
}

func TestExtractZipArchive_BlocksTraversalSymlinksAndDuplicates(t *testing.T) {
	buildZip := func(build func(zw *zip.Writer)) []byte {
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		build(zw)
		_ = zw.Close()
		return buf.Bytes()
	}

	// 1. Path traversal ../
	zTrav := buildZip(func(zw *zip.Writer) {
		w, _ := zw.Create("../../etc/passwd")
		_, _ = w.Write([]byte("root:x:0:0"))
	})
	if _, err := ExtractZipArchive(zTrav); err == nil {
		t.Fatal("expected traversal zip entry ../../etc/passwd to be rejected")
	}

	// 2. Backslash traversal
	zBackslash := buildZip(func(zw *zip.Writer) {
		w, _ := zw.Create(`dir\..\..\secret`)
		_, _ = w.Write([]byte("nope"))
	})
	if _, err := ExtractZipArchive(zBackslash); err == nil {
		t.Fatal("expected backslash traversal zip entry to be rejected")
	}

	// 3. Absolute path
	zAbs := buildZip(func(zw *zip.Writer) {
		w, _ := zw.Create("/etc/shadow")
		_, _ = w.Write([]byte("nope"))
	})
	if _, err := ExtractZipArchive(zAbs); err == nil {
		t.Fatal("expected absolute path zip entry to be rejected")
	}

	// 4. Unix symlink
	zSym := buildZip(func(zw *zip.Writer) {
		hdr := &zip.FileHeader{Name: "link.txt", Method: zip.Deflate}
		hdr.SetMode(os.ModeSymlink | 0o777)
		w, _ := zw.CreateHeader(hdr)
		_, _ = w.Write([]byte("/etc/passwd"))
	})
	if _, err := ExtractZipArchive(zSym); err == nil {
		t.Fatal("expected symlink zip entry to be rejected")
	}

	// 5. Duplicate normalized entry
	zDup := buildZip(func(zw *zip.Writer) {
		w1, _ := zw.Create("a/b.txt")
		_, _ = w1.Write([]byte("one"))
		w2, _ := zw.Create("./a/b.txt")
		_, _ = w2.Write([]byte("two"))
	})
	if _, err := ExtractZipArchive(zDup); err == nil {
		t.Fatal("expected duplicate normalized entry to be rejected")
	}
}
