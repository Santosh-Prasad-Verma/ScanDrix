package enclave

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	sandbox "github.com/scandrix/backend/internal/sandbox/contracts"
	"github.com/scandrix/backend/pkg/models"
)

func TestValidateCloneRequest_AllowlistedHostsAndStrictSHA(t *testing.T) {
	validSHA := strings.Repeat("a", 40)

	t.Run("accepts github gitlab and bitbucket same-repo", func(t *testing.T) {
		cases := []CloneRequest{
			{
				Provider:      models.ProviderGitHub,
				RepoNamespace: "Acme-Org/widget",
				PRNumber:      42,
				HeadSHA:       strings.ToUpper(validSHA),
			},
			{
				Provider:      models.ProviderGitLab,
				RepoNamespace: "group/sub/service",
				PRNumber:      7,
				HeadSHA:       validSHA,
			},
			{
				Provider:      models.ProviderBitbucket,
				RepoNamespace: "team/repo",
				PRNumber:      9,
				SourceBranch:  "feat/safe-branch",
				HeadSHA:       validSHA,
			},
		}
		for _, tc := range cases {
			plan, err := ValidateCloneRequest(tc)
			if err != nil {
				t.Fatalf("expected valid request %+v, got error: %v", tc, err)
			}
			if plan.HeadSHA != validSHA {
				t.Fatalf("expected normalized lowercase SHA %q, got %q", validSHA, plan.HeadSHA)
			}
		}
	})

	t.Run("rejects unallowlisted hosts schemes bad SHAs and flag injection", func(t *testing.T) {
		badCases := []struct {
			name string
			req  CloneRequest
		}{
			{
				name: "self-managed gitlab host",
				req: CloneRequest{
					Provider:      models.ProviderGitLab,
					RepoNamespace: "acme/app",
					RepoURL:       "https://gitlab.internal.corp/acme/app.git",
					PRNumber:      1,
					HeadSHA:       validSHA,
				},
			},
			{
				name: "http scheme rejected",
				req: CloneRequest{
					Provider:      models.ProviderGitHub,
					RepoNamespace: "acme/app",
					RepoURL:       "http://github.com/acme/app.git",
					PRNumber:      1,
					HeadSHA:       validSHA,
				},
			},
			{
				name: "userinfo credentials in URL rejected",
				req: CloneRequest{
					Provider:      models.ProviderGitHub,
					RepoNamespace: "acme/app",
					RepoURL:       "https://token:secret@github.com/acme/app.git",
					PRNumber:      1,
					HeadSHA:       validSHA,
				},
			},
			{
				name: "mismatched RepoURL vs RepoNamespace",
				req: CloneRequest{
					Provider:      models.ProviderGitHub,
					RepoNamespace: "acme/app",
					RepoURL:       "https://github.com/evil/other.git",
					PRNumber:      1,
					HeadSHA:       validSHA,
				},
			},
			{
				name: "non-hex HeadSHA",
				req: CloneRequest{
					Provider:      models.ProviderGitHub,
					RepoNamespace: "acme/app",
					PRNumber:      1,
					HeadSHA:       "refs/heads/main",
				},
			},
			{
				name: "short HeadSHA",
				req: CloneRequest{
					Provider:      models.ProviderGitHub,
					RepoNamespace: "acme/app",
					PRNumber:      1,
					HeadSHA:       "deadbeef",
				},
			},
			{
				name: "namespace path traversal",
				req: CloneRequest{
					Provider:      models.ProviderGitHub,
					RepoNamespace: "acme/../etc/passwd",
					PRNumber:      1,
					HeadSHA:       validSHA,
				},
			},
			{
				name: "option injection in bitbucket source branch",
				req: CloneRequest{
					Provider:      models.ProviderBitbucket,
					RepoNamespace: "acme/app",
					PRNumber:      1,
					SourceBranch:  "--upload-pack=id",
					HeadSHA:       validSHA,
				},
			},
			{
				name: "zero PRNumber",
				req: CloneRequest{
					Provider:      models.ProviderGitHub,
					RepoNamespace: "acme/app",
					PRNumber:      0,
					HeadSHA:       validSHA,
				},
			},
		}
		for _, tc := range badCases {
			t.Run(tc.name, func(t *testing.T) {
				if _, err := ValidateCloneRequest(tc.req); err == nil {
					t.Fatalf("expected error for %s, got nil", tc.name)
				}
			})
		}
	})

	t.Run("bitbucket fork PR returns diff-only sentinel", func(t *testing.T) {
		_, err := ValidateCloneRequest(CloneRequest{
			Provider:      models.ProviderBitbucket,
			RepoNamespace: "acme/app",
			PRNumber:      5,
			SourceBranch:  "fork-branch",
			HeadSHA:       validSHA,
			IsFork:        true,
		})
		if !errors.Is(err, ErrBitbucketForkDiffOnly) {
			t.Fatalf("expected ErrBitbucketForkDiffOnly, got %v", err)
		}
	})
}

func runTestGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func setupBareHTTPRepo(t *testing.T, files map[string]string) (serverURL string, headSHA string, getAuth func() string, closeFn func()) {
	t.Helper()
	tmp := t.TempDir()
	work := filepath.Join(tmp, "work")
	bare := filepath.Join(tmp, "bare.git")

	runTestGit(t, "", "init", "--initial-branch=main", work)
	runTestGit(t, work, "config", "user.email", "test@scandrix.dev")
	runTestGit(t, work, "config", "user.name", "ScanDrix Test")
	for rel, content := range files {
		full := filepath.Join(work, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	runTestGit(t, work, "add", ".")
	runTestGit(t, work, "commit", "-m", "initial commit")
	headSHA = runTestGit(t, work, "rev-parse", "HEAD")

	runTestGit(t, "", "clone", "--bare", work, bare)
	// Publish PR ref refs/pull/42/head inside bare repo for smart-HTTP fetch (--depth=1).
	runTestGit(t, bare, "update-ref", "refs/pull/42/head", headSHA)

	execPath := runTestGit(t, "", "--exec-path")
	httpBackend := filepath.Join(execPath, "git-http-backend")
	if _, statErr := os.Stat(httpBackend); statErr != nil {
		t.Fatalf("git-http-backend missing at %s: %v", httpBackend, statErr)
	}

	var authMu sync.Mutex
	var capturedAuth string
	cgiHandler := &cgi.Handler{
		Path: httpBackend,
		Dir:  tmp,
		Env: []string{
			"GIT_PROJECT_ROOT=" + tmp,
			"GIT_HTTP_EXPORT_ALL=1",
		},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h := r.Header.Get("Authorization"); h != "" {
			authMu.Lock()
			capturedAuth = h
			authMu.Unlock()
		}
		cgiHandler.ServeHTTP(w, r)
	}))
	getAuth = func() string {
		authMu.Lock()
		defer authMu.Unlock()
		return capturedAuth
	}
	return srv.URL + "/bare.git", headSHA, getAuth, srv.Close
}

func TestExecutor_RealGitShellFreeClone_VerifiesSHA_StripsDotGit_AndEnforcesCaps(t *testing.T) {
	srvURL, headSHA, getAuth, closeSrv := setupBareHTTPRepo(t, map[string]string{
		"main.go":     "package main\nfunc main() { println(\"hi\") }\n",
		"sub/lib.txt": "hello enclave\n",
	})
	defer closeSrv()

	execRunner := NewExecutor(ExecutorConfig{allowLoopback: true})
	diffPatch := `diff --git a/sub/lib.txt b/sub/lib.txt
index e69de29..3b18e51 100644
--- a/sub/lib.txt
+++ b/sub/lib.txt
@@ -1 +1 @@
-hello enclave
+hello patched enclave
`
	res, err := execRunner.Clone(context.Background(), CloneRequest{
		Provider:      models.ProviderGitHub,
		RepoNamespace: "acme/widget",
		RepoURL:       srvURL,
		PRNumber:      42,
		HeadSHA:       headSHA,
		AuthToken:     "ghs_test_secret_token",
		UnifiedDiff:   diffPatch,
	})
	if err != nil {
		t.Fatalf("Executor.Clone failed: %v", err)
	}
	if res.Status != "ok" {
		t.Fatalf("expected status ok, got %q (skip=%q)", res.Status, res.SkipReason)
	}
	if res.ResolvedSHA != headSHA {
		t.Fatalf("expected ResolvedSHA %q, got %q", headSHA, res.ResolvedSHA)
	}
	seenAuth := getAuth()
	if seenAuth == "" || !strings.Contains(seenAuth, "Basic ") {
		t.Fatalf("expected git fetch to pass Basic Auth header via GIT_CONFIG env, got %q", seenAuth)
	}

	// Verify archive contains source + applied patch and ZERO .git entries.
	gr, err := gzip.NewReader(bytes.NewReader(res.ArchiveTarGz))
	if err != nil {
		t.Fatalf("gzip reader: %v", err)
	}
	defer gr.Close()
	tr := tar.NewReader(gr)
	seen := map[string]string{}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("tar next: %v", err)
		}
		if hdr.Name == ".git" || strings.HasPrefix(hdr.Name, ".git/") || strings.Contains(hdr.Name, "/.git/") {
			t.Fatalf("security violation: archive leaked .git entry %q", hdr.Name)
		}
		if hdr.Typeflag == tar.TypeReg {
			b, _ := io.ReadAll(tr)
			seen[hdr.Name] = string(b)
		}
	}
	if !strings.Contains(seen["sub/lib.txt"], "hello patched enclave") {
		t.Fatalf("expected applied diff in archived sub/lib.txt, got %q", seen["sub/lib.txt"])
	}

	t.Run("rejects TOCTOU HeadSHA mismatch", func(t *testing.T) {
		wrongSHA := strings.Repeat("0", 40)
		_, err := execRunner.Clone(context.Background(), CloneRequest{
			Provider:      models.ProviderGitHub,
			RepoNamespace: "acme/widget",
			RepoURL:       srvURL,
			PRNumber:      42,
			HeadSHA:       wrongSHA,
			AuthToken:     "ghs_test_secret_token",
		})
		if !errors.Is(err, ErrCommitSHAMismatch) {
			t.Fatalf("expected ErrCommitSHAMismatch, got %v", err)
		}
	})

	t.Run("returns skipped cleanly when archive exceeds MaxArchiveBytes", func(t *testing.T) {
		tinyCapExec := NewExecutor(ExecutorConfig{
			allowLoopback:   true,
			MaxArchiveBytes: 16,
		})
		skipRes, err := tinyCapExec.Clone(context.Background(), CloneRequest{
			Provider:      models.ProviderGitHub,
			RepoNamespace: "acme/widget",
			RepoURL:       srvURL,
			PRNumber:      42,
			HeadSHA:       headSHA,
		})
		if err != nil {
			t.Fatalf("expected clean skip rather than error, got %v", err)
		}
		if skipRes.Status != "skipped" || skipRes.SkipReason == "" {
			t.Fatalf("expected status=skipped with reason, got %+v", skipRes)
		}
	})

	t.Run("returns skipped cleanly when file count exceeds MaxFiles", func(t *testing.T) {
		tinyFilesExec := NewExecutor(ExecutorConfig{
			allowLoopback: true,
			MaxFiles:      1,
		})
		skipRes, err := tinyFilesExec.Clone(context.Background(), CloneRequest{
			Provider:      models.ProviderGitHub,
			RepoNamespace: "acme/widget",
			RepoURL:       srvURL,
			PRNumber:      42,
			HeadSHA:       headSHA,
		})
		if err != nil {
			t.Fatalf("expected clean skip on MaxFiles, got %v", err)
		}
		if skipRes.Status != "skipped" {
			t.Fatalf("expected status=skipped, got %+v", skipRes)
		}
	})

	t.Run("returns skipped cleanly on Bitbucket fork PR without hitting git", func(t *testing.T) {
		skipRes, err := execRunner.Clone(context.Background(), CloneRequest{
			Provider:      models.ProviderBitbucket,
			RepoNamespace: "acme/widget",
			RepoURL:       srvURL,
			PRNumber:      42,
			SourceBranch:  "fork-feat",
			HeadSHA:       headSHA,
			IsFork:        true,
		})
		if err != nil {
			t.Fatalf("expected clean skip for Bitbucket fork, got %v", err)
		}
		if skipRes.Status != "skipped" || skipRes.SkipReason != "bitbucket_cloud_fork_diff_only" {
			t.Fatalf("unexpected Bitbucket fork result: %+v", skipRes)
		}
	})
}

func TestHTTPHandlerAndClient_AuthAndOpaquePassThrough(t *testing.T) {
	srvURL, headSHA, _, closeGit := setupBareHTTPRepo(t, map[string]string{
		"app.py": "print('ok')\n",
	})
	defer closeGit()

	const secret = "super-enclave-shared-secret"
	handler := NewHTTPHandler(NewExecutor(ExecutorConfig{allowLoopback: true}), secret)
	enclaveSrv := httptest.NewServer(handler)
	defer enclaveSrv.Close()

	t.Run("rejects unauthorized and unconfigured handler requests", func(t *testing.T) {
		req, _ := http.NewRequest(http.MethodPost, enclaveSrv.URL+"/v1/clone", strings.NewReader(`{}`))
		resp, err := enclaveSrv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("expected 401 without Bearer secret, got %d", resp.StatusCode)
		}

		reqBad, _ := http.NewRequest(http.MethodPost, enclaveSrv.URL+"/v1/clone", strings.NewReader(`{}`))
		reqBad.Header.Set("Authorization", "Bearer wrong")
		respBad, _ := enclaveSrv.Client().Do(reqBad)
		_ = respBad.Body.Close()
		if respBad.StatusCode != http.StatusUnauthorized {
			t.Fatalf("expected 401 with wrong Bearer secret, got %d", respBad.StatusCode)
		}

		unconf := httptest.NewServer(NewHTTPHandler(NewExecutor(ExecutorConfig{}), ""))
		defer unconf.Close()
		respUnconf, _ := unconf.Client().Post(unconf.URL+"/v1/clone", "application/json", strings.NewReader(`{}`))
		_ = respUnconf.Body.Close()
		if respUnconf.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("expected 503 when sharedSecret unset, got %d", respUnconf.StatusCode)
		}
	})

	t.Run("authenticated handler streams opaque gzip bytes cleanly", func(t *testing.T) {
		body := `{"provider":"github","repo_namespace":"acme/widget","repo_url":"` + srvURL + `","pr_number":42,"head_sha":"` + headSHA + `"}`
		req, _ := http.NewRequest(http.MethodPost, enclaveSrv.URL+"/v1/clone", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+secret)
		req.Header.Set("Content-Type", "application/json")
		resp, err := enclaveSrv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("expected 200 OK, got %d", resp.StatusCode)
		}
		if resp.Header.Get(headerResolvedSHA) != headSHA {
			t.Fatalf("expected header SHA %q, got %q", headSHA, resp.Header.Get(headerResolvedSHA))
		}
		gzBytes, _ := io.ReadAll(resp.Body)
		if len(gzBytes) == 0 {
			t.Fatal("expected non-empty gzip payload")
		}
	})

	t.Run("client FetchOpaqueArchive validates requests handles skipped and enforces 16MiB stream cap", func(t *testing.T) {
		mockSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer "+secret {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			switch r.Header.Get("X-Test-Mode") {
			case "oversize":
				w.Header().Set("Content-Type", "application/gzip")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(bytes.Repeat([]byte("A"), int(sandbox.MaxLaunchArchiveBytes)+512))
			case "skipped":
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"status":"skipped","skip_reason":"repo_too_large"}`))
			default:
				w.Header().Set("Content-Type", "application/gzip")
				w.Header().Set(headerResolvedSHA, headSHA)
				w.Header().Set(headerFileCount, "3")
				_, _ = w.Write([]byte{0x1f, 0x8b, 0x08, 0x00})
			}
		}))
		defer mockSrv.Close()

		client := NewClient(mockSrv.URL, secret, mockSrv.Client())

		// Local Bitbucket fork short-circuits to skipped without calling HTTP.
		forkRes, err := client.FetchOpaqueArchive(context.Background(), CloneRequest{
			Provider:      models.ProviderBitbucket,
			RepoNamespace: "acme/widget",
			PRNumber:      4,
			SourceBranch:  "feat/x",
			HeadSHA:       headSHA,
			IsFork:        true,
		})
		if err != nil || forkRes.Status != "skipped" {
			t.Fatalf("expected skipped Bitbucket fork, got res=%+v err=%v", forkRes, err)
		}

		// Local host allowlist guard rejects self-hosted URL before HTTP call.
		if _, err := client.FetchOpaqueArchive(context.Background(), CloneRequest{
			Provider:      models.ProviderGitHub,
			RepoNamespace: "acme/widget",
			RepoURL:       "https://ghe.internal.local/acme/widget.git",
			PRNumber:      4,
			HeadSHA:       headSHA,
		}); err == nil {
			t.Fatal("expected unallowlisted RepoURL to fail closed on Client")
		}

		// Normal opaque bytes returned untouched.
		okRes, err := client.FetchOpaqueArchive(context.Background(), CloneRequest{
			Provider:      models.ProviderGitHub,
			RepoNamespace: "acme/widget",
			PRNumber:      42,
			HeadSHA:       headSHA,
		})
		if err != nil || okRes.Status != "ok" || len(okRes.ArchiveTarGz) != 4 {
			t.Fatalf("expected ok 4-byte opaque payload, got res=%+v err=%v", okRes, err)
		}

		// Oversized stream from enclave degrades cleanly to skipped without allocating > 16 MiB + 1.
		rt := &headerInjectTransport{base: mockSrv.Client().Transport, hdrKey: "X-Test-Mode", hdrVal: "oversize"}
		oversizeClient := NewClient(mockSrv.URL, secret, &http.Client{Transport: rt})
		bigRes, err := oversizeClient.FetchOpaqueArchive(context.Background(), CloneRequest{
			Provider:      models.ProviderGitHub,
			RepoNamespace: "acme/widget",
			PRNumber:      42,
			HeadSHA:       headSHA,
		})
		if err != nil || bigRes.Status != "skipped" {
			t.Fatalf("expected oversize archive to degrade to skipped, got res=%+v err=%v", bigRes, err)
		}
	})
}

type headerInjectTransport struct {
	base           http.RoundTripper
	hdrKey, hdrVal string
}

func (h *headerInjectTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	clone := r.Clone(r.Context())
	clone.Header.Set(h.hdrKey, h.hdrVal)
	return h.base.RoundTrip(clone)
}
