package enclave

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	sandbox "github.com/scandrix/backend/internal/sandbox/contracts"
)

const (
	defaultCloneTimeout = 2 * time.Minute
)

// ExecutorConfig configures the isolated disposable git clone enclave runner.
type ExecutorConfig struct {
	Timeout         time.Duration
	EgressProxyURL  string // e.g. http://vpc-allowlist-proxy.internal:3128 (github.com/gitlab.com/bitbucket.org :443 ONLY)
	MaxArchiveBytes int64
	MaxUnpackedSize int64
	MaxFiles        int
	allowLoopback   bool // unexported: unit-test loopback git server hook only
}

// Executor performs shell-free disposable git clones and returns <=16 MiB opaque .tar.gz archives.
type Executor struct {
	cfg ExecutorConfig
}

// NewExecutor creates a hardened clone enclave executor adhering to P0-05 limits.
func NewExecutor(cfg ExecutorConfig) *Executor {
	if cfg.Timeout <= 0 {
		cfg.Timeout = defaultCloneTimeout
	}
	if cfg.MaxArchiveBytes <= 0 {
		cfg.MaxArchiveBytes = sandbox.MaxLaunchArchiveBytes
	}
	if cfg.MaxUnpackedSize <= 0 {
		cfg.MaxUnpackedSize = sandbox.MaxUnpackedRepoBytes
	}
	if cfg.MaxFiles <= 0 {
		cfg.MaxFiles = sandbox.MaxArchiveEntries
	}
	return &Executor{cfg: cfg}
}

// Clone validates inputs, fetches the pinned PR ref in a shell-free temp directory,
// verifies fetched HEAD == 40-hex HeadSHA, removes .git completely, and packs an opaque
// compressed tarball strictly <= 16 MiB / 25,000 files (degrading gracefully to "skipped").
func (e *Executor) Clone(ctx context.Context, req CloneRequest) (*CloneResult, error) {
	if e == nil {
		return nil, errors.New("enclave executor is nil")
	}
	plan, err := validateCloneRequestInternal(req, e.cfg.allowLoopback)
	if err != nil {
		if errors.Is(err, ErrBitbucketForkDiffOnly) {
			return &CloneResult{
				Status:     "skipped",
				SkipReason: "bitbucket_cloud_fork_diff_only",
			}, nil
		}
		return nil, err
	}

	runCtx, cancel := context.WithTimeout(ctx, e.cfg.Timeout)
	defer cancel()

	workDir, err := os.MkdirTemp("", "sdrx-enclave-*")
	if err != nil {
		return nil, fmt.Errorf("failed creating enclave temp workspace: %w", err)
	}
	defer func() { _ = os.RemoveAll(workDir) }()

	// Construct stripped environment for git subprocesses (never expose host secrets or interactive prompts).
	baseEnv := e.gitEnv(plan.AuthHeader)

	if err := runGitArgv(runCtx, "", baseEnv, "init", "--quiet", "--", workDir); err != nil {
		return nil, fmt.Errorf("git init failed: %w", err)
	}

	// Fetch either pinned PR refspec first, verifying FETCH_HEAD strictly matches expected 40-hex HeadSHA.
	fetchArgs := []string{
		"-C", workDir,
		"-c", "protocol.ext.allow=never",
		"-c", "protocol.file.allow=never",
		"-c", "core.hooksPath=/dev/null",
		"-c", "core.fsmonitor=false",
		"-c", "core.sshCommand=/bin/false",
		"-c", "submodule.recurse=false",
		"-c", "transfer.fsckObjects=true",
		"-c", "fetch.fsckObjects=true",
		"fetch", "--depth=1", "--", plan.CleanURL, plan.Refspec,
	}
	if err := runGitArgv(runCtx, "", baseEnv, fetchArgs...); err != nil {
		return nil, fmt.Errorf("git fetch failed: %w", err)
	}

	fetchedSHAOut, err := runGitOutputArgv(runCtx, "", clearAuthEnv(baseEnv), "-C", workDir, "rev-parse", "FETCH_HEAD")
	if err != nil {
		return nil, fmt.Errorf("failed verifying FETCH_HEAD SHA: %w", err)
	}
	resolvedSHA := strings.ToLower(strings.TrimSpace(fetchedSHAOut))
	if resolvedSHA != plan.HeadSHA {
		return nil, fmt.Errorf("%w: fetched %q != expected %q (possible force-push TOCTOU)", ErrCommitSHAMismatch, resolvedSHA, plan.HeadSHA)
	}

	// Detach cleanly at verified HeadSHA without invoking hooks or submodules.
	checkoutArgs := []string{
		"-C", workDir,
		"-c", "core.hooksPath=/dev/null",
		"-c", "core.fsmonitor=false",
		"-c", "submodule.recurse=false",
		"checkout", "--quiet", "--detach", plan.HeadSHA, "--",
	}
	if err := runGitArgv(runCtx, "", clearAuthEnv(baseEnv), checkoutArgs...); err != nil {
		return nil, fmt.Errorf("git checkout failed: %w", err)
	}

	if plan.UnifiedDiff != "" {
		if err := applyDiffNoShell(runCtx, workDir, clearAuthEnv(baseEnv), plan.UnifiedDiff); err != nil {
			return nil, fmt.Errorf("git apply diff failed: %w", err)
		}
	}

	// Purge .git metadata completely BEFORE archiving so repository objects, hooks,
	// and remotes never reach the untrusted E2B microVM.
	if err := os.RemoveAll(filepath.Join(workDir, ".git")); err != nil {
		return nil, fmt.Errorf("failed stripping .git directory: %w", err)
	}

	archiveBytes, filesCount, skipReason, err := packDirectorySafely(workDir, e.cfg.MaxArchiveBytes, e.cfg.MaxUnpackedSize, e.cfg.MaxFiles)
	if err != nil {
		return nil, err
	}
	if skipReason != "" {
		return &CloneResult{
			Status:      "skipped",
			SkipReason:  skipReason,
			ResolvedSHA: resolvedSHA,
			FileCount:   filesCount,
		}, nil
	}

	return &CloneResult{
		Status:       "ok",
		ResolvedSHA:  resolvedSHA,
		FileCount:    filesCount,
		ArchiveBytes: int64(len(archiveBytes)),
		ArchiveTarGz: archiveBytes,
	}, nil
}

func (e *Executor) gitEnv(authHeader string) []string {
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=/tmp",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_ASKPASS=/bin/false",
		"SSH_ASKPASS=/bin/false",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
	}
	if proxyURL := strings.TrimSpace(e.cfg.EgressProxyURL); proxyURL != "" {
		env = append(env, "HTTPS_PROXY="+proxyURL, "HTTP_PROXY="+proxyURL, "ALL_PROXY="+proxyURL)
	}
	if authHeader != "" {
		// Pass HTTP auth strictly via env config pairs so tokens never appear in /proc/*/cmdline.
		env = append(env,
			"GIT_CONFIG_COUNT=1",
			"GIT_CONFIG_KEY_0=http.extraHeader",
			"GIT_CONFIG_VALUE_0="+authHeader,
		)
	}
	return env
}

func clearAuthEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		if strings.HasPrefix(kv, "GIT_CONFIG_COUNT=") ||
			strings.HasPrefix(kv, "GIT_CONFIG_KEY_") ||
			strings.HasPrefix(kv, "GIT_CONFIG_VALUE_") {
			continue
		}
		out = append(out, kv)
	}
	return out
}

func runGitArgv(ctx context.Context, dir string, env []string, args ...string) error {
	_, err := runGitOutputArgv(ctx, dir, env, args...)
	return err
}

func runGitOutputArgv(ctx context.Context, dir string, env []string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = env
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &cappedOutputWriter{buf: &stdout, limit: 64 * 1024}
	cmd.Stderr = &cappedOutputWriter{buf: &stderr, limit: 64 * 1024}
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return "", errors.New(msg)
	}
	return stdout.String(), nil
}

func applyDiffNoShell(ctx context.Context, workDir string, env []string, unifiedDiff string) error {
	pf, err := os.CreateTemp("", "sdrx-patch-*.diff")
	if err != nil {
		return err
	}
	patchPath := pf.Name()
	defer func() { _ = os.Remove(patchPath) }()
	if _, err := pf.WriteString(unifiedDiff); err != nil {
		_ = pf.Close()
		return err
	}
	if err := pf.Close(); err != nil {
		return err
	}

	applyArgs := []string{
		"-C", workDir,
		"-c", "core.hooksPath=/dev/null",
		"-c", "core.fsmonitor=false",
		"-c", "submodule.recurse=false",
		"apply", "--whitespace=nowarn", "--", patchPath,
	}
	return runGitArgv(ctx, "", env, applyArgs...)
}

func packDirectorySafely(root string, maxCompressedBytes, maxUnpackedBytes int64, maxFiles int) ([]byte, int, string, error) {
	var rawBuf bytes.Buffer
	limitWriter := &boundedBufferWriter{buf: &rawBuf, limit: maxCompressedBytes}
	gw := gzip.NewWriter(limitWriter)
	tw := tar.NewWriter(gw)

	fileCount := 0
	var unpackedBytes int64
	var skipReason string

	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		relSlash := filepath.ToSlash(rel)
		if relSlash == "." {
			return nil
		}
		if relSlash == ".git" || strings.HasPrefix(relSlash, ".git/") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}

		cleanRel, err := sandbox.ValidateArchiveEntryPath(relSlash)
		if err != nil {
			return err
		}

		fileCount++
		if fileCount > maxFiles {
			skipReason = fmt.Sprintf("archive_entry_limit_exceeded_%d", maxFiles)
			return errStopPackSkip
		}

		info, err := os.Lstat(p)
		if err != nil {
			return err
		}

		switch {
		case info.Mode()&os.ModeSymlink != 0:
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}
			if err := sandbox.ValidateRelativeSymlinkTarget(cleanRel, filepath.ToSlash(target)); err != nil {
				skipReason = "unsafe_external_symlink_rejected"
				return errStopPackSkip
			}
			hdr := &tar.Header{
				Name:     cleanRel,
				Typeflag: tar.TypeSymlink,
				Linkname: filepath.ToSlash(target),
				Mode:     0o777,
			}
			if err := tw.WriteHeader(hdr); err != nil {
				return err
			}
		case info.IsDir():
			hdr := &tar.Header{
				Name:     cleanRel + "/",
				Typeflag: tar.TypeDir,
				Mode:     0o755,
			}
			if err := tw.WriteHeader(hdr); err != nil {
				return err
			}
		case info.Mode().IsRegular():
			sz := info.Size()
			if unpackedBytes+sz > maxUnpackedBytes {
				skipReason = fmt.Sprintf("unpacked_size_exceeded_%d_bytes", maxUnpackedBytes)
				return errStopPackSkip
			}
			mode := int64(0o644)
			if info.Mode()&0o111 != 0 {
				mode = 0o755
			}
			hdr := &tar.Header{
				Name:     cleanRel,
				Typeflag: tar.TypeReg,
				Mode:     mode,
				Size:     sz,
			}
			if err := tw.WriteHeader(hdr); err != nil {
				return err
			}
			f, err := os.Open(p)
			if err != nil {
				return err
			}
			_, copyErr := io.CopyN(tw, f, sz)
			_ = f.Close()
			if copyErr != nil {
				return copyErr
			}
			unpackedBytes += sz
		}
		if limitWriter.exceeded {
			skipReason = fmt.Sprintf("compressed_archive_exceeds_%d_bytes", maxCompressedBytes)
			return errStopPackSkip
		}
		return nil
	})
	if errors.Is(err, errStopPackSkip) {
		_ = tw.Close()
		_ = gw.Close()
		return nil, fileCount, skipReason, nil
	}
	if err != nil {
		return nil, fileCount, "", err
	}
	if err := tw.Close(); err != nil {
		if limitWriter.exceeded {
			return nil, fileCount, fmt.Sprintf("compressed_archive_exceeds_%d_bytes", maxCompressedBytes), nil
		}
		return nil, fileCount, "", err
	}
	if err := gw.Close(); err != nil {
		if limitWriter.exceeded {
			return nil, fileCount, fmt.Sprintf("compressed_archive_exceeds_%d_bytes", maxCompressedBytes), nil
		}
		return nil, fileCount, "", err
	}
	if limitWriter.exceeded || int64(rawBuf.Len()) > maxCompressedBytes {
		return nil, fileCount, fmt.Sprintf("compressed_archive_exceeds_%d_bytes", maxCompressedBytes), nil
	}
	return rawBuf.Bytes(), fileCount, "", nil
}

var errStopPackSkip = errors.New("stop packing skipped")

type boundedBufferWriter struct {
	buf      *bytes.Buffer
	limit    int64
	exceeded bool
}

func (w *boundedBufferWriter) Write(p []byte) (int, error) {
	if int64(w.buf.Len())+int64(len(p)) > w.limit {
		w.exceeded = true
		return 0, errStopPackSkip
	}
	return w.buf.Write(p)
}

type cappedOutputWriter struct {
	buf   *bytes.Buffer
	limit int
}

func (w *cappedOutputWriter) Write(p []byte) (int, error) {
	rem := w.limit - w.buf.Len()
	if rem > 0 {
		if len(p) <= rem {
			_, _ = w.buf.Write(p)
		} else {
			_, _ = w.buf.Write(p[:rem])
		}
	}
	return len(p), nil
}
