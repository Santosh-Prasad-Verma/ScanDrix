package main

import (
	"bytes"
	"context"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestValidateAPIBaseURL(t *testing.T) {
	valid := []string{
		"https://api.scandrix.dev/",
		"http://localhost:8080",
		"http://127.0.0.1:9000/",
		"http://[::1]:8080",
	}
	for _, raw := range valid {
		got, err := validateAPIBaseURL(raw)
		if err != nil {
			t.Fatalf("expected %q to be valid, got err: %v", raw, err)
		}
		if strings.HasSuffix(got, "/") {
			t.Fatalf("expected trailing slash trimmed for %q, got %q", raw, got)
		}
	}

	invalid := []string{
		"",
		"http://api.scandrix.dev",
		"http://example.com:8080",
		"https://user:pass@api.scandrix.dev",
		"ftp://api.scandrix.dev",
		"https://",
	}
	for _, raw := range invalid {
		if _, err := validateAPIBaseURL(raw); err == nil {
			t.Fatalf("expected %q to fail validation", raw)
		}
	}
}

func TestIsWindowsUnsafePath(t *testing.T) {
	unsafe := []string{
		"",
		`\\server\share\file.go`,
		`//server/share/file.go`,
		`\\?\C:\Windows\System32`,
		`C:\repo\main.go`,
		`CON`,
		`src/nul.txt`,
		`logs/COM1.log`,
		"bad\x00file.go",
	}
	for _, p := range unsafe {
		if !isWindowsUnsafePath(p) {
			t.Fatalf("expected %q to be flagged as unsafe", p)
		}
	}

	safe := []string{
		"src/main.go",
		"internal/con_helper.go",
		"cmd/scandrix/security.go",
	}
	for _, p := range safe {
		if isWindowsUnsafePath(p) {
			t.Fatalf("expected %q to be safe", p)
		}
	}
}

func TestShouldSkipCandidatePathAndScrubSecrets(t *testing.T) {
	skips := []string{
		".env",
		".env.production",
		"certs/server.pem",
		"keys/id_rsa",
		"package-lock.json",
		"web/app.min.js",
		"assets/logo.png",
	}
	for _, p := range skips {
		if _, skip := shouldSkipCandidatePath(p); !skip {
			t.Fatalf("expected %q to be skipped", p)
		}
	}

	if _, skip := shouldSkipCandidatePath("shaders/effect.glsl"); skip {
		t.Fatal("expected shader file to remain allowed")
	}

	fakeAWS := "AKIA" + "IOSFODNN7EXAMPLE"
	fakeGitHub := "ghp_" + strings.Repeat("aB12", 9)
	fakeAnthropic := "sk-ant-" + strings.Repeat("xY90", 6)
	fakeURI := "postgres://" + "dbuser:supersecretpass" + "@db.example.com:5432/app"
	fakeAssign := `api_key = "` + strings.Repeat("secretValue9", 2) + `"`
	sample := fmt.Sprintf("a=%s\nb=%s\nc=%s\nd=%s\n%s\n", fakeAWS, fakeGitHub, fakeAnthropic, fakeURI, fakeAssign)

	redacted, count := scrubSecretsFromText(sample)
	if count < 5 {
		t.Fatalf("expected >= 5 secret redactions, got %d", count)
	}
	for _, secret := range []string{fakeAWS, fakeGitHub, fakeAnthropic, "supersecretpass", "secretValue9"} {
		if strings.Contains(redacted, secret) {
			t.Fatalf("secret %q leaked after redaction: %s", secret, redacted)
		}
	}
}

func TestReadContainedRegularFile_RejectsSymlinkAndCaps(t *testing.T) {
	repoDir := t.TempDir()
	outsideDir := t.TempDir()

	outsideFile := filepath.Join(outsideDir, "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("outside-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(repoDir, "leak.txt")
	if err := os.Symlink(outsideFile, linkPath); err != nil {
		t.Skipf("symlinks unsupported in test environment: %v", err)
	}

	if _, reason, err := readContainedRegularFile(repoDir, "leak.txt", maxFileBytes); err == nil && reason == "" {
		t.Fatal("expected symlink escape outside repo to be rejected")
	}

	largePath := filepath.Join(repoDir, "large.txt")
	if err := os.WriteFile(largePath, bytes.Repeat([]byte("a"), 256), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, reason, err := readContainedRegularFile(repoDir, "large.txt", 100); err != nil || reason != "exceeds_file_cap" {
		t.Fatalf("expected exceeds_file_cap, got reason=%q err=%v", reason, err)
	}

	okPath := filepath.Join(repoDir, "clean.go")
	if err := os.WriteFile(okPath, []byte("package clean\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	content, reason, err := readContainedRegularFile(repoDir, "clean.go", maxFileBytes)
	if err != nil || reason != "" || content != "package clean\n" {
		t.Fatalf("expected clean read, got content=%q reason=%q err=%v", content, reason, err)
	}
}

func TestValidateGitRef(t *testing.T) {
	for _, bad := range []string{"", "--upload-pack=evil", "-c", "main\x00"} {
		if err := validateGitRef(bad); err == nil {
			t.Fatalf("expected validateGitRef(%q) to fail", bad)
		}
	}
	for _, good := range []string{"origin/main", "HEAD~1", "refs/heads/feature-1"} {
		if err := validateGitRef(good); err != nil {
			t.Fatalf("expected validateGitRef(%q) to succeed, got %v", good, err)
		}
	}
}

func TestBuildGitReviewRequest_HardenedGitAndSafetyFilter(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary unavailable")
	}

	repoDir := t.TempDir()
	outsideDir := t.TempDir()
	pwnMarker := filepath.Join(outsideDir, "fsmonitor_ran")
	outsideSecret := filepath.Join(outsideDir, "host_secret.txt")
	if err := os.WriteFile(outsideSecret, []byte("host-secret"), 0o600); err != nil {
		t.Fatal(err)
	}

	runTestGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repoDir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}

	runTestGit("init")
	runTestGit("config", "user.email", "test@scandrix.dev")
	runTestGit("config", "user.name", "ScanDrix Test")

	baseFile := filepath.Join(repoDir, "app.go")
	if err := os.WriteFile(baseFile, []byte("package main\nfunc a() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runTestGit("add", "app.go")
	runTestGit("commit", "-m", "initial")

	// Malicious repo-local fsmonitor & diff.external configured after initial commit to verify runtime hardening
	runTestGit("config", "core.fsmonitor", fmt.Sprintf("touch %q", pwnMarker))
	runTestGit("config", "diff.external", fmt.Sprintf("touch %q", pwnMarker))

	// Modify tracked file and create untracked files (.env, symlink escape, and regular Go file with secret)
	if err := os.WriteFile(baseFile, []byte("package main\nfunc a() { _ = 1 }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, ".env"), []byte("STRIPE_KEY=sk_test_1234567890abcdef1234\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Symlink(outsideSecret, filepath.Join(repoDir, "sym.go"))
	fakeToken := "ghp_" + strings.Repeat("Z9x8", 8)
	if err := os.WriteFile(filepath.Join(repoDir, "handler.go"), []byte("package main\nconst t = \""+fakeToken+"\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("SCANDRIX_TOKEN", "should_not_leak_to_git")
	req, err := buildGitReviewRequestInDir(context.Background(), repoDir, "uncommitted", "")
	if err != nil {
		t.Fatalf("buildGitReviewRequestInDir failed: %v", err)
	}

	if _, statErr := os.Stat(pwnMarker); !os.IsNotExist(statErr) {
		t.Fatal("malicious repo git config executed during review collection")
	}

	paths := map[string]string{}
	for _, f := range req.Files {
		paths[f.Path] = f.Diff
	}
	if _, ok := paths[".env"]; ok {
		t.Fatal("expected .env to be excluded")
	}
	if _, ok := paths["sym.go"]; ok {
		t.Fatal("expected escaping symlink to be excluded")
	}
	handlerDiff, ok := paths["handler.go"]
	if !ok {
		t.Fatalf("expected handler.go to be collected, got paths: %v", paths)
	}
	if strings.Contains(handlerDiff, fakeToken) {
		t.Fatal("expected secret token inside untracked diff to be scrubbed")
	}
	if !strings.Contains(handlerDiff, "[REDACTED_SECRET]") {
		t.Fatal("expected redaction marker inside handler.go diff")
	}
	if _, ok := paths["app.go"]; !ok {
		t.Fatal("expected modified tracked app.go to be collected")
	}
}

func TestHardenedHTTPClient_BlocksCrossHostRedirectAndLoadsCA(t *testing.T) {
	otherSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer otherSrv.Close()

	originSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, otherSrv.URL+"/steal", http.StatusFound)
	}))
	defer originSrv.Close()

	client, err := newHardenedHTTPClient("", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Get(originSrv.URL); err == nil || !strings.Contains(err.Error(), "blocked cross-host redirect") {
		t.Fatalf("expected blocked cross-host redirect error, got %v", err)
	}

	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	defer tlsSrv.Close()

	caPath := filepath.Join(t.TempDir(), "ca.pem")
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: tlsSrv.Certificate().Raw})
	if err := os.WriteFile(caPath, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}

	tlsClient, err := newHardenedHTTPClient(caPath, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := tlsClient.Get(tlsSrv.URL)
	if err != nil {
		t.Fatalf("expected custom CA TLS request to succeed, got %v", err)
	}
	_ = resp.Body.Close()
}

func TestSanitizeTerminalText(t *testing.T) {
	dirty := "\x1b[31mCRITICAL\x1b[0m \x1b]8;;https://evil.example\x07click\x1b]8;;\x07\u202Etxt.go\r\nok\tline\nnext"
	clean := sanitizeTerminalText(dirty)
	if strings.ContainsAny(clean, "\x1b\x07\r") || strings.ContainsRune(clean, '\u202E') {
		t.Fatalf("escape or bidi characters survived sanitization: %q", clean)
	}
	if !strings.Contains(clean, "CRITICAL clicktxt.go\nok\tline\nnext") {
		t.Fatalf("unexpected sanitized output: %q", clean)
	}
}
