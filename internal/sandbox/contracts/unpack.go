package contracts

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	// MaxLaunchArchiveBytes caps compressed repository archives at 16 MiB in worker RAM (P0-07).
	// Repositories exceeding this cap degrade cleanly to "skipped".
	MaxLaunchArchiveBytes int64 = 16 * 1024 * 1024

	// MaxUnpackedRepoBytes caps total extracted payload bytes to block compression bombs.
	MaxUnpackedRepoBytes int64 = 128 * 1024 * 1024

	// MaxArchiveEntries caps total tar entries at 25,000 files/directories.
	MaxArchiveEntries = 25000

	// MaxEnvdStreamBytes bounds ConnectRPC stdio stream reads from a sandbox microVM at 5 MiB.
	MaxEnvdStreamBytes int64 = 5 * 1024 * 1024
)

var (
	// ErrArchiveTooLarge indicates the compressed archive exceeded MaxLaunchArchiveBytes (degrade to "skipped").
	ErrArchiveTooLarge = errors.New("ARCHIVE_TOO_LARGE_SKIPPED")
	// ErrUnsafeArchivePath indicates path traversal, absolute path, backslash, or duplicate entry.
	ErrUnsafeArchivePath = errors.New("UNSAFE_ARCHIVE_PATH")
	// ErrUnsafeArchiveLink indicates a symlink escaping root, hardlink, or special device node.
	ErrUnsafeArchiveLink = errors.New("UNSAFE_ARCHIVE_LINK")
	// ErrArchiveEntriesLimit indicates entry count exceeded MaxArchiveEntries (25,000).
	ErrArchiveEntriesLimit = errors.New("ARCHIVE_ENTRY_LIMIT_EXCEEDED")
	// ErrArchiveBomb indicates total uncompressed bytes exceeded MaxUnpackedRepoBytes.
	ErrArchiveBomb = errors.New("ARCHIVE_DECOMPRESSION_BOMB")
)

var (
	ansiEscapePattern = regexp.MustCompile(`\x1b(?:\[[0-9;?]*[ -/]*[@-~]|\][^\x07\x1b]*(?:\x07|\x1b\\)|[@-Z\\-_])`)
)

// SanitizeSandboxStdio strips ANSI/VT escape sequences and unsafe control bytes while preserving
// newlines, tabs, and printable UTF-8 text bounded to maxBytes.
func SanitizeSandboxStdio(raw string, maxBytes int) string {
	cleaned := ansiEscapePattern.ReplaceAllString(raw, "")
	cleaned = strings.ToValidUTF8(cleaned, "\uFFFD")

	var b strings.Builder
	b.Grow(len(cleaned))
	for _, r := range cleaned {
		if r == '\n' || r == '\r' || r == '\t' || r >= 0x20 {
			// Skip C1 control characters (0x7f..0x9f) and zero-width / Unicode BiDi/tag spoilers.
			if r == 0x7f || (r >= 0x80 && r <= 0x9f) ||
				r == 0x200b || r == 0x200c || r == 0x200d || r == 0xfeff ||
				(r >= 0x202a && r <= 0x202e) || (r >= 0x2066 && r <= 0x2069) ||
				(r >= 0xe0000 && r <= 0xe007f) {
				continue
			}
			b.WriteRune(r)
		}
	}
	out := b.String()
	if maxBytes > 0 && len(out) > maxBytes {
		cut := maxBytes
		for cut > 0 && !utf8RuneStart(out[cut]) {
			cut--
		}
		out = out[:cut]
	}
	return out
}

func utf8RuneStart(b byte) bool {
	return (b & 0xc0) != 0x80
}

// ArchiveExtractOptions overrides limits for bounded unit tests when needed.
type ArchiveExtractOptions struct {
	MaxCompressedBytes int64
	MaxExtractedBytes  int64
	MaxEntries         int
}

// ArchiveExtractStats summarizes validated extraction results.
type ArchiveExtractStats struct {
	Files      int
	Dirs       int
	Symlinks   int
	TotalBytes int64
}

// ValidateArchiveEntryPath verifies a tar header name is strictly relative inside the workspace root.
func ValidateArchiveEntryPath(raw string) (string, error) {
	if raw == "" || strings.ContainsRune(raw, '\x00') || strings.ContainsRune(raw, '\\') {
		return "", fmt.Errorf("%w: invalid entry name %q", ErrUnsafeArchivePath, raw)
	}
	if strings.HasPrefix(raw, "/") {
		return "", fmt.Errorf("%w: absolute entry path forbidden %q", ErrUnsafeArchivePath, raw)
	}
	if len(raw) >= 2 && ((raw[0] >= 'a' && raw[0] <= 'z') || (raw[0] >= 'A' && raw[0] <= 'Z')) && raw[1] == ':' {
		return "", fmt.Errorf("%w: drive-prefixed path forbidden %q", ErrUnsafeArchivePath, raw)
	}

	trimmed := strings.TrimSuffix(raw, "/")
	for strings.HasPrefix(trimmed, "./") {
		trimmed = strings.TrimPrefix(trimmed, "./")
	}
	if trimmed == "" || trimmed == "." {
		return "", nil
	}
	parts := strings.Split(trimmed, "/")
	for _, seg := range parts {
		if seg == "" || seg == "." || seg == ".." {
			return "", fmt.Errorf("%w: unsafe segment %q in path %q", ErrUnsafeArchivePath, seg, raw)
		}
	}
	clean := path.Clean(trimmed)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/") {
		return "", fmt.Errorf("%w: escapes root %q", ErrUnsafeArchivePath, raw)
	}
	return clean, nil
}

// ValidateRelativeSymlinkTarget ensures a symlink at relEntry stays inside the workspace root.
func ValidateRelativeSymlinkTarget(relEntry, linkTarget string) error {
	if linkTarget == "" || strings.ContainsRune(linkTarget, '\x00') || strings.ContainsRune(linkTarget, '\\') {
		return fmt.Errorf("%w: invalid symlink target %q", ErrUnsafeArchiveLink, linkTarget)
	}
	if strings.HasPrefix(linkTarget, "/") {
		return fmt.Errorf("%w: absolute symlink target forbidden %q", ErrUnsafeArchiveLink, linkTarget)
	}
	joined := path.Clean(path.Join(path.Dir(relEntry), linkTarget))
	if joined == ".." || strings.HasPrefix(joined, "../") || strings.HasPrefix(joined, "/") {
		return fmt.Errorf("%w: symlink %q -> %q escapes workspace root", ErrUnsafeArchiveLink, relEntry, linkTarget)
	}
	return nil
}

// ExtractTarArchive extracts a hostile .tar or .tar.gz stream into dstDir without invoking
// system tar/unzip shells, blocking traversal, hardlinks, external symlinks, SUID bits, and bombs.
func ExtractTarArchive(dstDir string, src io.Reader, opts ...ArchiveExtractOptions) (*ArchiveExtractStats, error) {
	if src == nil {
		return nil, errors.New("nil archive reader")
	}
	cfg := ArchiveExtractOptions{
		MaxCompressedBytes: MaxLaunchArchiveBytes,
		MaxExtractedBytes:  MaxUnpackedRepoBytes,
		MaxEntries:         MaxArchiveEntries,
	}
	if len(opts) > 0 {
		if opts[0].MaxCompressedBytes > 0 {
			cfg.MaxCompressedBytes = opts[0].MaxCompressedBytes
		}
		if opts[0].MaxExtractedBytes > 0 {
			cfg.MaxExtractedBytes = opts[0].MaxExtractedBytes
		}
		if opts[0].MaxEntries > 0 {
			cfg.MaxEntries = opts[0].MaxEntries
		}
	}

	if err := os.MkdirAll(dstDir, 0o750); err != nil {
		return nil, fmt.Errorf("failed creating destination directory: %w", err)
	}
	resolvedRoot, err := filepath.EvalSymlinks(dstDir)
	if err != nil {
		return nil, fmt.Errorf("failed resolving destination directory: %w", err)
	}

	counted := &limitedCountReader{r: src, remaining: cfg.MaxCompressedBytes + 1}
	br := bufio.NewReaderSize(counted, 4096)

	var streamReader io.Reader = br
	magic, peekErr := br.Peek(2)
	if peekErr != nil && !errors.Is(peekErr, io.EOF) {
		return nil, fmt.Errorf("failed probing archive header: %w", peekErr)
	}
	if len(magic) >= 2 && magic[0] == 0x1f && magic[1] == 0x8b {
		gz, gzErr := gzip.NewReader(br)
		if gzErr != nil {
			if counted.exceeded {
				return nil, fmt.Errorf("%w: compressed archive exceeds %d bytes", ErrArchiveTooLarge, cfg.MaxCompressedBytes)
			}
			return nil, fmt.Errorf("invalid gzip header: %w", gzErr)
		}
		defer gz.Close()
		streamReader = gz
	}

	tr := tar.NewReader(streamReader)
	seen := make(map[string]struct{})
	stats := &ArchiveExtractStats{}
	entries := 0

	for {
		hdr, nextErr := tr.Next()
		if errors.Is(nextErr, io.EOF) {
			break
		}
		if nextErr != nil {
			if counted.exceeded {
				return nil, fmt.Errorf("%w: compressed archive exceeds %d bytes", ErrArchiveTooLarge, cfg.MaxCompressedBytes)
			}
			return nil, fmt.Errorf("corrupt tar stream: %w", nextErr)
		}
		if counted.exceeded {
			return nil, fmt.Errorf("%w: compressed archive exceeds %d bytes", ErrArchiveTooLarge, cfg.MaxCompressedBytes)
		}

		if hdr.Typeflag == tar.TypeXHeader || hdr.Typeflag == tar.TypeXGlobalHeader || hdr.Typeflag == tar.TypeGNULongName || hdr.Typeflag == tar.TypeGNULongLink {
			continue
		}

		entries++
		if entries > cfg.MaxEntries {
			return nil, fmt.Errorf("%w: entry count exceeds limit (%d)", ErrArchiveEntriesLimit, cfg.MaxEntries)
		}

		relPath, pErr := ValidateArchiveEntryPath(hdr.Name)
		if pErr != nil {
			return nil, pErr
		}
		if relPath == "" {
			continue
		}
		if _, dup := seen[relPath]; dup {
			return nil, fmt.Errorf("%w: duplicate archive entry %q", ErrUnsafeArchivePath, relPath)
		}
		seen[relPath] = struct{}{}

		targetPath := filepath.Join(resolvedRoot, filepath.FromSlash(relPath))
		if !isStrictSubpath(resolvedRoot, targetPath) {
			return nil, fmt.Errorf("%w: entry %q escapes root", ErrUnsafeArchivePath, relPath)
		}
		if err := ensureNoSymlinkAncestors(resolvedRoot, filepath.Dir(targetPath)); err != nil {
			return nil, err
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := ensureNoSymlinkAtPath(targetPath); err != nil {
				return nil, err
			}
			mode := os.FileMode(hdr.Mode) & 0o755
			if mode == 0 {
				mode = 0o755
			}
			if err := os.MkdirAll(targetPath, mode); err != nil {
				return nil, err
			}
			stats.Dirs++

		case tar.TypeReg, tar.TypeRegA:
			if hdr.Size < 0 || stats.TotalBytes+hdr.Size > cfg.MaxExtractedBytes {
				return nil, fmt.Errorf("%w: decompressed size exceeds %d bytes", ErrArchiveBomb, cfg.MaxExtractedBytes)
			}
			if err := ensureNoSymlinkAncestors(resolvedRoot, filepath.Dir(targetPath)); err != nil {
				return nil, err
			}
			if err := os.MkdirAll(filepath.Dir(targetPath), 0o750); err != nil {
				return nil, err
			}
			if err := ensureNoSymlinkAtPath(targetPath); err != nil {
				return nil, err
			}
			// Strip SUID/SGID/sticky bits (07000) and world-writable perms.
			fileMode := os.FileMode(hdr.Mode) & 0o755
			if fileMode&0o111 != 0 {
				fileMode = 0o755
			} else {
				fileMode = 0o644
			}
			f, oErr := os.OpenFile(targetPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, fileMode)
			if oErr != nil {
				return nil, oErr
			}
			budget := cfg.MaxExtractedBytes - stats.TotalBytes
			written, copyErr := io.Copy(f, io.LimitReader(tr, budget+1))
			closeErr := f.Close()
			if copyErr != nil {
				_ = os.Remove(targetPath)
				return nil, copyErr
			}
			if closeErr != nil {
				_ = os.Remove(targetPath)
				return nil, closeErr
			}
			if counted.exceeded {
				_ = os.Remove(targetPath)
				return nil, fmt.Errorf("%w: compressed archive exceeds %d bytes", ErrArchiveTooLarge, cfg.MaxCompressedBytes)
			}
			if written > budget {
				_ = os.Remove(targetPath)
				return nil, fmt.Errorf("%w: decompressed stream exceeded %d bytes", ErrArchiveBomb, cfg.MaxExtractedBytes)
			}
			stats.TotalBytes += written
			stats.Files++

		case tar.TypeSymlink:
			if err := ValidateRelativeSymlinkTarget(relPath, hdr.Linkname); err != nil {
				return nil, err
			}
			if err := ensureNoSymlinkAncestors(resolvedRoot, filepath.Dir(targetPath)); err != nil {
				return nil, err
			}
			if err := os.MkdirAll(filepath.Dir(targetPath), 0o750); err != nil {
				return nil, err
			}
			if err := os.Symlink(filepath.FromSlash(hdr.Linkname), targetPath); err != nil {
				return nil, err
			}
			stats.Symlinks++

		case tar.TypeLink:
			return nil, fmt.Errorf("%w: hardlink entry %q forbidden", ErrUnsafeArchiveLink, relPath)

		default:
			return nil, fmt.Errorf("%w: unsupported archive entry type %q for %q", ErrUnsafeArchiveLink, hdr.Typeflag, relPath)
		}
	}

	if counted.exceeded {
		return nil, fmt.Errorf("%w: compressed archive exceeds %d bytes", ErrArchiveTooLarge, cfg.MaxCompressedBytes)
	}
	return stats, nil
}

type limitedCountReader struct {
	r         io.Reader
	remaining int64
	exceeded  bool
}

func (l *limitedCountReader) Read(p []byte) (int, error) {
	if l.remaining <= 0 {
		l.exceeded = true
		return 0, io.EOF
	}
	if int64(len(p)) > l.remaining {
		p = p[:l.remaining]
	}
	n, err := l.r.Read(p)
	l.remaining -= int64(n)
	if l.remaining <= 0 && n > 0 {
		l.exceeded = true
	}
	return n, err
}

func isStrictSubpath(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	return rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func ensureNoSymlinkAtPath(p string) error {
	info, err := os.Lstat(p)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%w: refuses overwrite through symlink %q", ErrUnsafeArchiveLink, p)
	}
	return nil
}

func ensureNoSymlinkAncestors(root, dir string) error {
	cleanRoot := filepath.Clean(root)
	cleanDir := filepath.Clean(dir)
	if cleanDir == cleanRoot {
		return nil
	}
	if !isStrictSubpath(cleanRoot, cleanDir) {
		return fmt.Errorf("%w: ancestor directory %q outside root %q", ErrUnsafeArchivePath, cleanDir, cleanRoot)
	}
	rel, err := filepath.Rel(cleanRoot, cleanDir)
	if err != nil {
		return err
	}
	cur := cleanRoot
	for _, seg := range strings.Split(rel, string(filepath.Separator)) {
		if seg == "" || seg == "." {
			continue
		}
		cur = filepath.Join(cur, seg)
		if err := ensureNoSymlinkAtPath(cur); err != nil {
			return err
		}
	}
	return nil
}
