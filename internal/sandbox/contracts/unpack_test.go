package contracts

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type tarFixtureEntry struct {
	name     string
	typeflag byte
	body     string
	linkname string
	mode     int64
}

func buildTarBytes(t *testing.T, gzipped bool, entries []tarFixtureEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	var tw *tar.Writer
	var gw *gzip.Writer
	if gzipped {
		gw = gzip.NewWriter(&buf)
		tw = tar.NewWriter(gw)
	} else {
		tw = tar.NewWriter(&buf)
	}

	for _, e := range entries {
		mode := e.mode
		if mode == 0 {
			if e.typeflag == tar.TypeDir {
				mode = 0o755
			} else {
				mode = 0o644
			}
		}
		hdr := &tar.Header{
			Name:     e.name,
			Typeflag: e.typeflag,
			Mode:     mode,
			Size:     int64(len(e.body)),
			Linkname: e.linkname,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("WriteHeader(%s): %v", e.name, err)
		}
		if e.typeflag == tar.TypeReg && len(e.body) > 0 {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatalf("Write(%s): %v", e.name, err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("tar Close: %v", err)
	}
	if gw != nil {
		if err := gw.Close(); err != nil {
			t.Fatalf("gzip Close: %v", err)
		}
	}
	return buf.Bytes()
}

func TestExtractTarArchive_RejectsHostilePayloads(t *testing.T) {
	t.Run("rejects path traversal .. and absolute paths", func(t *testing.T) {
		for _, badPath := range []string{
			"../etc/passwd",
			"src/../../etc/shadow",
			"/etc/cron.d/pwn",
			`foo\..\..\bar`,
		} {
			raw := buildTarBytes(t, true, []tarFixtureEntry{
				{name: badPath, typeflag: tar.TypeReg, body: "pwned"},
			})
			dest := t.TempDir()
			_, err := ExtractTarArchive(dest, bytes.NewReader(raw))
			if !errors.Is(err, ErrUnsafeArchivePath) {
				t.Fatalf("path %q: expected ErrUnsafeArchivePath, got %v", badPath, err)
			}
		}
		if _, err := ValidateArchiveEntryPath("bad\x00file"); !errors.Is(err, ErrUnsafeArchivePath) {
			t.Fatalf("NUL entry path: expected ErrUnsafeArchivePath, got %v", err)
		}
	})

	t.Run("rejects external symlinks, symlink directory traversal chains, and hardlinks", func(t *testing.T) {
		extSym := buildTarBytes(t, false, []tarFixtureEntry{
			{name: "leak", typeflag: tar.TypeSymlink, linkname: "../../etc/passwd"},
		})
		if _, err := ExtractTarArchive(t.TempDir(), bytes.NewReader(extSym)); !errors.Is(err, ErrUnsafeArchiveLink) {
			t.Fatalf("external symlink: expected ErrUnsafeArchiveLink, got %v", err)
		}

		absSym := buildTarBytes(t, false, []tarFixtureEntry{
			{name: "leak", typeflag: tar.TypeSymlink, linkname: "/etc/passwd"},
		})
		if _, err := ExtractTarArchive(t.TempDir(), bytes.NewReader(absSym)); !errors.Is(err, ErrUnsafeArchiveLink) {
			t.Fatalf("absolute symlink: expected ErrUnsafeArchiveLink, got %v", err)
		}

		// Write through internal symlink dir that targets a pre-existing dir (ancestor symlink check)
		chainSym := buildTarBytes(t, false, []tarFixtureEntry{
			{name: "sub", typeflag: tar.TypeSymlink, linkname: "other"},
			{name: "sub/evil.txt", typeflag: tar.TypeReg, body: "payload"},
		})
		if _, err := ExtractTarArchive(t.TempDir(), bytes.NewReader(chainSym)); !errors.Is(err, ErrUnsafeArchiveLink) {
			t.Fatalf("symlink ancestor overwrite: expected ErrUnsafeArchiveLink, got %v", err)
		}

		hardLink := buildTarBytes(t, false, []tarFixtureEntry{
			{name: "hl", typeflag: tar.TypeLink, linkname: "/etc/passwd"},
		})
		if _, err := ExtractTarArchive(t.TempDir(), bytes.NewReader(hardLink)); !errors.Is(err, ErrUnsafeArchiveLink) {
			t.Fatalf("hardlink: expected ErrUnsafeArchiveLink, got %v", err)
		}
	})

	t.Run("enforces entry count >25000, compressed 16MiB limit, and bomb limits", func(t *testing.T) {
		entries := make([]tarFixtureEntry, 0, 5)
		for i := 0; i < 6; i++ {
			entries = append(entries, tarFixtureEntry{
				name:     fmt.Sprintf("f%d.txt", i),
				typeflag: tar.TypeReg,
				body:     "ok",
			})
		}
		rawMany := buildTarBytes(t, false, entries)
		if _, err := ExtractTarArchive(t.TempDir(), bytes.NewReader(rawMany), ArchiveExtractOptions{MaxEntries: 5}); !errors.Is(err, ErrArchiveEntriesLimit) {
			t.Fatalf("expected ErrArchiveEntriesLimit, got %v", err)
		}

		if MaxArchiveEntries != 25000 || MaxLaunchArchiveBytes != 16*1024*1024 {
			t.Fatalf("unexpected P0-07 limit constants: entries=%d bytes=%d", MaxArchiveEntries, MaxLaunchArchiveBytes)
		}

		rawLarge := buildTarBytes(t, false, []tarFixtureEntry{
			{name: "big.bin", typeflag: tar.TypeReg, body: strings.Repeat("A", 4096)},
		})
		if _, err := ExtractTarArchive(t.TempDir(), bytes.NewReader(rawLarge), ArchiveExtractOptions{MaxCompressedBytes: 1024}); !errors.Is(err, ErrArchiveTooLarge) {
			t.Fatalf("expected ErrArchiveTooLarge, got %v", err)
		}
		if _, err := ExtractTarArchive(t.TempDir(), bytes.NewReader(rawLarge), ArchiveExtractOptions{MaxExtractedBytes: 1024}); !errors.Is(err, ErrArchiveBomb) {
			t.Fatalf("expected ErrArchiveBomb, got %v", err)
		}
	})

	t.Run("extracts clean tar.gz and strips SUID/SGID/sticky bits", func(t *testing.T) {
		raw := buildTarBytes(t, true, []tarFixtureEntry{
			{name: "./src/", typeflag: tar.TypeDir, mode: 0o4777},
			{name: "./src/run.sh", typeflag: tar.TypeReg, body: "#!/bin/sh\necho hi\n", mode: 0o6777},
			{name: "./src/main.go", typeflag: tar.TypeReg, body: "package main\n", mode: 0o644},
			{name: "./src/link.go", typeflag: tar.TypeSymlink, linkname: "main.go"},
		})
		dest := t.TempDir()
		stats, err := ExtractTarArchive(dest, bytes.NewReader(raw))
		if err != nil {
			t.Fatalf("clean tar.gz failed: %v", err)
		}
		if stats.Files != 2 || stats.Dirs != 1 || stats.Symlinks != 1 {
			t.Fatalf("unexpected stats: %+v", stats)
		}
		info, err := os.Stat(filepath.Join(dest, "src/run.sh"))
		if err != nil {
			t.Fatalf("stat run.sh: %v", err)
		}
		if info.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) != 0 {
			t.Fatalf("SUID/SGID/sticky bits were not stripped: %v", info.Mode())
		}
	})
}

func TestSanitizeSandboxStdio(t *testing.T) {
	raw := "\x1b[31mERROR\x1b[0m \x1b]0;title\x07line\u202Espoof\u200B\x00ok\n\t"
	clean := SanitizeSandboxStdio(raw, 1024)
	if strings.Contains(clean, "\x1b") || strings.ContainsRune(clean, '\x00') || strings.ContainsRune(clean, '\u202E') || strings.ContainsRune(clean, '\u200B') {
		t.Fatalf("control/ANSI/BiDi sequences were not stripped: %q", clean)
	}
	if !strings.Contains(clean, "ERROR linespoofok\n\t") {
		t.Fatalf("unexpected cleaned output: %q", clean)
	}
}
