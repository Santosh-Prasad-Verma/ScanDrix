package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/scandrix/backend/internal/pathguard"
)

const (
	maxFileBytes         int64 = 2 * 1024 * 1024
	maxTotalPayloadBytes int   = 3670016 // 3.5 MiB
	maxReviewFiles       int   = 200
)

var (
	oscSeqPattern = regexp.MustCompile(`\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)`)
	csiSeqPattern = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)
	escSeqPattern = regexp.MustCompile(`\x1b[@-Z\\-_]`)

	secretPatterns = []*regexp.Regexp{
		regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----[\s\S]*?-----END [A-Z0-9 ]*PRIVATE KEY-----`),
		regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`),
		regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9_]{20,}\b`),
		regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{20,}\b`),
		regexp.MustCompile(`\bglpat-[A-Za-z0-9_-]{20,}\b`),
		regexp.MustCompile(`\b[sr]k_(?:live|test)_[0-9A-Za-z]{16,}\b`),
		regexp.MustCompile(`\bsk-ant-[A-Za-z0-9_-]{20,}\b`),
		regexp.MustCompile(`\bsk-(?:proj-|svcacct-)?[A-Za-z0-9_-]{20,}\b`),
		regexp.MustCompile(`\bxox[baprs]-[0-9A-Za-z-]{10,}\b`),
		regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\b`),
		regexp.MustCompile(`\b(?:postgres(?:ql)?|mysql|mongodb(?:\+srv)?|redis|rediss|amqp)://[^:\s]+:[^@\s]+@[^\s]+`),
		regexp.MustCompile(`"private_key_id"\s*:\s*"[a-f0-9]{16,}"`),
		regexp.MustCompile(`(?i)\b(?:api[_-]?key|secret|password|passwd|access[_-]?token|auth[_-]?token|client[_-]?secret)\s*[:=]\s*["'][A-Za-z0-9+/=._-]{12,}["']`),
		regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{35}\b`),
	}

	skippedExactNames = map[string]struct{}{
		"id_rsa":            {},
		"id_ed25519":        {},
		"id_ecdsa":          {},
		"id_dsa":            {},
		".npmrc":            {},
		".pypirc":           {},
		".netrc":            {},
		".htpasswd":         {},
		"package-lock.json": {},
		"yarn.lock":         {},
		"pnpm-lock.yaml":    {},
		"cargo.lock":        {},
		"go.sum":            {},
		"gemfile.lock":      {},
		"poetry.lock":       {},
		"composer.lock":     {},
	}

	skippedExtensions = map[string]struct{}{
		".pem": {}, ".key": {}, ".p12": {}, ".pfx": {}, ".jks": {}, ".keystore": {},
		".map": {},
		".png": {}, ".jpg": {}, ".jpeg": {}, ".gif": {}, ".webp": {}, ".ico": {},
		".pdf": {}, ".zip": {}, ".tar": {}, ".gz": {}, ".wasm": {},
		".exe": {}, ".dll": {}, ".so": {}, ".dylib": {}, ".bin": {},
		".class": {}, ".jar": {}, ".pyc": {}, ".o": {}, ".a": {},
	}

	windowsReservedDeviceNames = map[string]struct{}{
		"CON": {}, "PRN": {}, "AUX": {}, "NUL": {},
		"COM1": {}, "COM2": {}, "COM3": {}, "COM4": {}, "COM5": {}, "COM6": {}, "COM7": {}, "COM8": {}, "COM9": {},
		"LPT1": {}, "LPT2": {}, "LPT3": {}, "LPT4": {}, "LPT5": {}, "LPT6": {}, "LPT7": {}, "LPT8": {}, "LPT9": {},
	}
)

var hardenedGitPrefixArgs = []string{
	"-c", "safe.bareRepository=explicit",
	"-c", "core.fsmonitor=false",
	"-c", "core.hooksPath=/dev/null",
	"-c", "core.pager=cat",
	"-c", "core.sshCommand=false",
	"-c", "protocol.ext.allow=never",
	"-c", "core.quotePath=false",
	"--no-optional-locks",
}

// resolveTrustedGitBinary resolves the absolute git binary path and rejects binaries located inside repoDir.
func resolveTrustedGitBinary(repoDir string) (string, error) {
	gitPath, err := exec.LookPath("git")
	if err != nil {
		return "", fmt.Errorf("git binary not found in PATH: %w", err)
	}
	absGit, err := filepath.Abs(gitPath)
	if err != nil {
		return "", fmt.Errorf("resolve git path: %w", err)
	}
	resolvedGit, err := filepath.EvalSymlinks(absGit)
	if err == nil {
		absGit = resolvedGit
	}
	info, err := os.Stat(absGit)
	if err != nil || !info.Mode().IsRegular() {
		return "", errors.New("resolved git binary is not a regular executable")
	}
	if repoDir != "" {
		absRepo, repoErr := filepath.Abs(repoDir)
		if repoErr == nil {
			if resolvedRepo, symErr := filepath.EvalSymlinks(absRepo); symErr == nil {
				absRepo = resolvedRepo
			}
			rel, relErr := filepath.Rel(absRepo, absGit)
			if relErr == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				return "", fmt.Errorf("refusing untrusted git binary inside repository: %s", absGit)
			}
		}
	}
	return absGit, nil
}

// scrubbedGitEnv builds a subprocess environment without ScanDrix tokens or dangerous git hook/filter overrides.
func scrubbedGitEnv() []string {
	blockedPrefixes := []string{
		"SCANDRIX_TOKEN=",
		"SCANDRIX_API_URL=",
		"GIT_EXTERNAL_DIFF=",
		"GIT_PAGER=",
		"GIT_SSH=",
		"GIT_SSH_COMMAND=",
		"GIT_FSMONITOR_TEST=",
		"GIT_CONFIG_PARAMETERS=",
		"GIT_CONFIG_COUNT=",
	}
	env := make([]string, 0, len(os.Environ())+1)
	for _, entry := range os.Environ() {
		skip := false
		for _, prefix := range blockedPrefixes {
			if strings.HasPrefix(entry, prefix) {
				skip = true
				break
			}
		}
		if !skip {
			env = append(env, entry)
		}
	}
	return append(env, "GIT_TERMINAL_PROMPT=0")
}

// runHardenedGit invokes git with read-only safety overrides and a scrubbed environment.
func runHardenedGit(ctx context.Context, dir string, args ...string) (string, error) {
	gitBin, err := resolveTrustedGitBinary(dir)
	if err != nil {
		return "", err
	}
	fullArgs := make([]string, 0, len(hardenedGitPrefixArgs)+len(args))
	fullArgs = append(fullArgs, hardenedGitPrefixArgs...)
	fullArgs = append(fullArgs, args...)

	cmd := exec.CommandContext(ctx, gitBin, fullArgs...)
	cmd.Dir = dir
	cmd.Env = scrubbedGitEnv()
	out, err := cmd.Output()
	return string(out), err
}

// validateGitRef rejects empty refs, leading dashes, null bytes, and control characters to block flag injection.
func validateGitRef(ref string) error {
	if ref == "" {
		return errors.New("git ref cannot be empty")
	}
	if strings.HasPrefix(ref, "-") {
		return fmt.Errorf("invalid git ref %q: cannot start with '-'", ref)
	}
	for _, r := range ref {
		if r == 0 || unicode.IsControl(r) {
			return fmt.Errorf("invalid git ref %q: contains control character", ref)
		}
	}
	return nil
}

// isWindowsUnsafePath rejects UNC/network paths, drive-letter paths, colons, null bytes, and DOS device names.
func isWindowsUnsafePath(relPath string) bool {
	if relPath == "" || strings.ContainsRune(relPath, 0) {
		return true
	}
	if strings.HasPrefix(relPath, `\\`) || strings.HasPrefix(relPath, "//") {
		return true
	}
	if len(relPath) >= 2 && ((relPath[0] >= 'A' && relPath[0] <= 'Z') || (relPath[0] >= 'a' && relPath[0] <= 'z')) && relPath[1] == ':' {
		return true
	}
	if strings.ContainsRune(relPath, ':') {
		return true
	}
	normalized := strings.ReplaceAll(relPath, `\`, "/")
	for _, seg := range strings.Split(normalized, "/") {
		if seg == "" || seg == "." || seg == ".." {
			continue
		}
		upper := strings.ToUpper(seg)
		if dot := strings.IndexByte(upper, '.'); dot >= 0 {
			upper = upper[:dot]
		}
		if _, reserved := windowsReservedDeviceNames[upper]; reserved {
			return true
		}
	}
	return false
}

// shouldSkipCandidatePath reports whether relPath matches secret/credential, lockfile, minified, or binary exclusions.
func shouldSkipCandidatePath(relPath string) (string, bool) {
	norm := strings.ReplaceAll(strings.TrimSpace(relPath), `\`, "/")
	if norm == "" {
		return "empty_path", true
	}
	base := strings.ToLower(filepath.Base(norm))
	if base == ".env" || strings.HasPrefix(base, ".env.") {
		return "env_file", true
	}
	if _, ok := skippedExactNames[base]; ok {
		return "excluded_file", true
	}
	if strings.HasSuffix(base, ".min.js") || strings.HasSuffix(base, ".min.css") ||
		strings.HasSuffix(base, ".bundle.js") || strings.HasSuffix(base, ".chunk.js") {
		return "minified_bundle", true
	}
	ext := strings.ToLower(filepath.Ext(base))
	if _, ok := skippedExtensions[ext]; ok {
		return "excluded_extension", true
	}
	return "", false
}

// looksBinaryContent returns true when raw bytes contain NUL bytes or fail UTF-8 validation cleanly.
func looksBinaryContent(data []byte) bool {
	if bytes.IndexByte(data, 0) >= 0 {
		return true
	}
	return len(data) > 0 && !utf8.Valid(data)
}

// readContainedRegularFile reads a regular file safely contained inside repoRoot without following symlinks.
func readContainedRegularFile(repoRoot, relPath string, limit int64) (string, string, error) {
	if isWindowsUnsafePath(relPath) {
		return "", "unsafe_path", fmt.Errorf("unsafe relative path rejected: %q", relPath)
	}
	absPath, err := pathguard.ResolveExisting(repoRoot, relPath)
	if err != nil {
		return "", "path_escape", err
	}
	linfo, err := os.Lstat(absPath)
	if err != nil {
		return "", "stat_failed", err
	}
	if linfo.Mode()&os.ModeSymlink != 0 || !linfo.Mode().IsRegular() {
		return "", "non_regular_file", nil
	}
	if linfo.Size() > limit {
		return "", "exceeds_file_cap", nil
	}
	f, err := openReadOnlyNoFollow(absPath)
	if err != nil {
		return "", "open_failed", err
	}
	defer func() { _ = f.Close() }()

	finfo, err := f.Stat()
	if err != nil || !finfo.Mode().IsRegular() || !os.SameFile(linfo, finfo) {
		return "", "non_regular_file", nil
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return "", "read_failed", err
	}
	if int64(len(data)) > limit {
		return "", "exceeds_file_cap", nil
	}
	if looksBinaryContent(data) {
		return "", "binary_file", nil
	}
	return string(data), "", nil
}

// scrubSecretsFromText redacts matched secret patterns before code leaves the workstation.
func scrubSecretsFromText(text string) (string, int) {
	redactions := 0
	out := text
	for _, re := range secretPatterns {
		out = re.ReplaceAllStringFunc(out, func(string) string {
			redactions++
			return "[REDACTED_SECRET]"
		})
	}
	return out, redactions
}

// isLoopbackHost reports whether host resolves syntactically to a local loopback hostname/IP.
func isLoopbackHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// validateAPIBaseURL requires HTTPS for all remote endpoints and permits plaintext HTTP only for loopback targets.
func validateAPIBaseURL(rawURL string) (string, error) {
	trimmed := strings.TrimRight(strings.TrimSpace(rawURL), "/")
	if trimmed == "" {
		return "", errors.New("API URL cannot be empty")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("invalid API URL: %w", err)
	}
	if u.User != nil {
		return "", errors.New("API URL must not contain embedded credentials")
	}
	if u.Host == "" {
		return "", errors.New("API URL must include a host")
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return trimmed, nil
	case "http":
		if !isLoopbackHost(u.Hostname()) {
			return "", fmt.Errorf("refusing insecure http:// API URL %q for non-loopback host", u.Hostname())
		}
		return trimmed, nil
	default:
		return "", fmt.Errorf("unsupported API URL scheme %q", u.Scheme)
	}
}

// newHardenedHTTPClient constructs an HTTP client with optional custom CA loading and no cross-host redirects.
func newHardenedHTTPClient(caCertPath string, timeout time.Duration) (*http.Client, error) {
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	certFile := strings.TrimSpace(caCertPath)
	if certFile == "" {
		certFile = strings.TrimSpace(os.Getenv("SSL_CERT_FILE"))
	}
	if certFile != "" {
		cleanCertFile := filepath.Clean(certFile)
		// #nosec G703 -- explicit user-provided CLI CA cert or SSL_CERT_FILE verified as regular file
		info, statErr := os.Stat(cleanCertFile)
		if statErr != nil || !info.Mode().IsRegular() {
			return nil, fmt.Errorf("CA certificate %q must be an existing regular file", certFile)
		}
		pemBytes, readErr := os.ReadFile(cleanCertFile) // #nosec G703 -- explicit user-provided CLI CA cert or SSL_CERT_FILE
		if readErr != nil {
			return nil, fmt.Errorf("read CA certificate %q: %w", certFile, readErr)
		}
		if !pool.AppendCertsFromPEM(pemBytes) {
			return nil, fmt.Errorf("no valid PEM certificates found in %q", certFile)
		}
	}

	transport := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   15 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
			RootCAs:    pool,
		},
	}

	return &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) == 0 {
				return nil
			}
			origin := via[0].URL
			if !strings.EqualFold(req.URL.Scheme, origin.Scheme) || !strings.EqualFold(req.URL.Host, origin.Host) {
				return fmt.Errorf("blocked cross-host redirect from %s://%s to %s://%s", origin.Scheme, origin.Host, req.URL.Scheme, req.URL.Host)
			}
			if len(via) >= 5 {
				return errors.New("stopped after 5 redirects")
			}
			return nil
		},
	}, nil
}

// isBidiOrInvisibleRune matches Unicode bidi override/isolate and zero-width characters used in terminal spoofing.
func isBidiOrInvisibleRune(r rune) bool {
	switch {
	case r >= 0x202A && r <= 0x202E:
		return true
	case r >= 0x2066 && r <= 0x2069:
		return true
	case r >= 0x200B && r <= 0x200F:
		return true
	case r == 0xFEFF:
		return true
	case r >= 0x0080 && r <= 0x009F:
		return true
	default:
		return false
	}
}

// sanitizeTerminalText strips ANSI/CSI/OSC escape sequences, C0/C1 controls, and bidi override runes.
func sanitizeTerminalText(s string) string {
	cleaned := oscSeqPattern.ReplaceAllString(s, "")
	cleaned = csiSeqPattern.ReplaceAllString(cleaned, "")
	cleaned = escSeqPattern.ReplaceAllString(cleaned, "")

	var b strings.Builder
	b.Grow(len(cleaned))
	for _, r := range cleaned {
		if r == '\n' || r == '\t' {
			b.WriteRune(r)
			continue
		}
		if r == '\r' || r < 0x20 || r == 0x7F || isBidiOrInvisibleRune(r) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}
