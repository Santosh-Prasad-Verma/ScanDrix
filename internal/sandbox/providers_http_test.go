package sandbox_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/scandrix/backend/internal/sandbox"
	"github.com/scandrix/backend/internal/sandbox/contracts"
	"github.com/scandrix/backend/internal/sandbox/e2b"
	"github.com/scandrix/backend/internal/sandbox/failover"
	"github.com/scandrix/backend/internal/sandbox/instabox"
	"github.com/scandrix/backend/internal/sandbox/sandscale"
	"github.com/scandrix/backend/internal/sandbox/vercel"
	"github.com/scandrix/backend/pkg/models"
)

func TestFactoryOrderedFailoverChain(t *testing.T) {
	t.Setenv("APP_ENV", "development")

	p := sandbox.NewSandboxProvider(sandbox.FactoryConfig{
		ProviderType: sandbox.ProviderAuto,
		E2B:          e2b.Config{APIKey: "k-e2b-1"},
		E2BFallback:  e2b.Config{APIKey: "k-e2b-2"},
		Vercel:       vercel.Config{Token: "k-vc", Enabled: true, AccountSlug: "scan-drix"},
		Instabox:     instabox.Config{APIKey: "ibk_test"},
		Sandscale:    sandscale.Config{APIKey: "nia_test"},
	})

	fp, ok := p.(*failover.FailoverProvider)
	if !ok {
		t.Fatalf("expected *failover.FailoverProvider, got %T", p)
	}
	want := []string{"e2b-primary", "e2b-fallback", "vercel", "instabox", "sandscale"}
	got := fp.SlotOrder()
	if len(got) != len(want) {
		t.Fatalf("expected %d slots %v, got %d %v", len(want), want, len(got), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("slot[%d]: want %q, got %q", i, want[i], got[i])
		}
	}
}

func TestFactoryExplicitInstaboxAndSandscale(t *testing.T) {
	t.Setenv("APP_ENV", "development")

	pIb := sandbox.NewSandboxProvider(sandbox.FactoryConfig{
		ProviderType: sandbox.ProviderType("instabox"),
		Instabox:     instabox.Config{APIKey: "ibk_test"},
	})
	if !pIb.IsAvailable() {
		t.Fatal("expected explicit instabox provider available in dev")
	}

	pSc := sandbox.NewSandboxProvider(sandbox.FactoryConfig{
		ProviderType: sandbox.ProviderType("sandscale"),
		Sandscale:    sandscale.Config{APIKey: "nia_test"},
	})
	if !pSc.IsAvailable() {
		t.Fatal("expected explicit sandscale provider available in dev")
	}

	pIbMissing := sandbox.NewSandboxProvider(sandbox.FactoryConfig{
		ProviderType: sandbox.ProviderType("instabox"),
	})
	if _, err := pIbMissing.CreateSandboxWithRepo(context.Background(), sandbox.CreateSandboxParams{}); !errors.Is(err, sandbox.ErrSandboxUnavailable) {
		t.Fatalf("expected ErrSandboxUnavailable when instabox key unset, got %v", err)
	}

	pScMissing := sandbox.NewSandboxProvider(sandbox.FactoryConfig{
		ProviderType: sandbox.ProviderType("sandscale"),
	})
	if _, err := pScMissing.CreateSandboxWithRepo(context.Background(), sandbox.CreateSandboxParams{}); !errors.Is(err, sandbox.ErrSandboxUnavailable) {
		t.Fatalf("expected ErrSandboxUnavailable when sandscale key unset, got %v", err)
	}
}

func TestFactoryFiveTierFailoverExecution(t *testing.T) {
	t.Setenv("APP_ENV", "development")

	downSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":"rate limit"}`))
	}))
	defer downSrv.Close()

	sandscaleSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/sandbox/instances":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "sbx_tier5", "status": "running"})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/sandbox/instances/sbx_tier5/project":
			_ = json.NewEncoder(w).Encode(map[string]any{"dir": "/workspace/repo", "files": 1})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/sandbox/instances/sbx_op":
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/sandbox/instances/sbx_tier5/exec":
			var req struct {
				Command []string `json:"command"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			cmdLine := strings.Join(req.Command, " ")
			stdout := "tier5-alive"
			if strings.Contains(cmdLine, "pos_ctrl") {
				stdout = "pos_ctrl rc=0 http=200\nipv4 rc=28 http=000\ndns_https rc=6 http=000\nipv6 rc=7 http=000\n"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"run_id": "r1", "exit_code": 0, "stdout": stdout})
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/sandbox/instances/sbx_tier5":
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer sandscaleSrv.Close()

	p := sandbox.NewSandboxProvider(sandbox.FactoryConfig{
		ProviderType: sandbox.ProviderAuto,
		E2B:          e2b.Config{APIKey: "e2b-1", Endpoint: downSrv.URL, HTTPClient: downSrv.Client()},
		E2BFallback:  e2b.Config{APIKey: "e2b-2", Endpoint: downSrv.URL, HTTPClient: downSrv.Client()},
		Vercel:       vercel.Config{Token: "vc-1", Enabled: true, BaseURL: downSrv.URL, HTTPClient: downSrv.Client()},
		Instabox:     instabox.Config{APIKey: "ibk-1", BaseURL: downSrv.URL, HTTPClient: downSrv.Client()},
		Sandscale:    sandscale.Config{APIKey: "nia-1", BaseURL: sandscaleSrv.URL, HTTPClient: sandscaleSrv.Client()},
	})

	inst, err := p.CreateSandboxWithRepo(context.Background(), contracts.CreateSandboxParams{
		Branch:        "main",
		Platform:      models.ProviderGitHub,
		OpaqueArchive: []byte{0x1f, 0x8b, 0x08, 0x00, 0x01, 0x02},
	})
	if err != nil {
		t.Fatalf("expected 5-tier failover to reach Tier 5 sandscale, got err: %v", err)
	}
	defer func() { _ = inst.Cleanup(context.Background()) }()

	res, err := inst.Run(context.Background(), "echo ok", nil, 5*time.Second)
	if err != nil || res.Stdout != "tier5-alive" {
		t.Fatalf("expected tier5 command output, err=%v res=%+v", err, res)
	}
}

func TestCloudSandboxProvidersHTTPProtocols(t *testing.T) {
	ctx := context.Background()
	cloneParams := contracts.CreateSandboxParams{
		CloneURL: "https://github.com/acme/repo.git",
		Branch:   "main",
		Platform: models.ProviderGitHub,
	}

	t.Run("vercel_wire_protocol", func(t *testing.T) {
		t.Setenv("APP_ENV", "development")
		var mu sync.Mutex
		var stopped, deleted, lockedDown bool
		var sawGzipUpload bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer vc-tok" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/v3/sandboxes":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"sandbox": map[string]any{"id": "sbx-vc-1", "name": "scandrix-development-1"},
					"session": map[string]any{"id": "sess-1", "cwd": "/vercel/sandbox", "status": "running"},
				})
			case r.Method == http.MethodPost && r.URL.Path == "/v2/sandboxes/sessions/sess-1/network-policy":
				mu.Lock()
				lockedDown = true
				mu.Unlock()
				_, _ = w.Write([]byte(`{}`))
			case r.Method == http.MethodPost && r.URL.Path == "/v2/sandboxes/sessions/sess-1/cmd":
				var body struct {
					Args []string `json:"args"`
				}
				_ = json.NewDecoder(r.Body).Decode(&body)
				cmdID := "cmd-1"
				if len(body.Args) > 1 && strings.Contains(body.Args[1], "pos_ctrl") {
					cmdID = "cmd-pf"
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"command": map[string]any{"id": cmdID, "exitCode": 0}})
			case r.Method == http.MethodGet && r.URL.Path == "/v2/sandboxes/sessions/sess-1/cmd/cmd-pf/logs":
				_, _ = w.Write([]byte("{\"stream\":\"stdout\",\"data\":\"pos_ctrl rc=0 http=200\\nipv4 rc=28 http=000\\ndns_https rc=6 http=000\\nipv6 rc=7 http=000\\n\"}\n"))
			case r.Method == http.MethodGet && r.URL.Path == "/v2/sandboxes/sessions/sess-1/cmd/cmd-1/logs":
				_, _ = w.Write([]byte(`{"stream":"stdout","data":"vercel-ok"}` + "\n"))
			case r.Method == http.MethodPost && r.URL.Path == "/v2/sandboxes/sessions/sess-1/fs/write":
				mu.Lock()
				sawGzipUpload = r.Header.Get("Content-Type") == "application/gzip"
				mu.Unlock()
				_, _ = w.Write([]byte(`{}`))
			case r.Method == http.MethodPost && r.URL.Path == "/v2/sandboxes/sessions/sess-1/fs/read":
				w.Header().Set("Content-Type", "application/octet-stream")
				_, _ = w.Write([]byte("vc-file-content"))
			case r.Method == http.MethodPost && r.URL.Path == "/v2/sandboxes/sessions/sess-1/stop":
				mu.Lock()
				stopped = true
				mu.Unlock()
				_, _ = w.Write([]byte(`{}`))
			case r.Method == http.MethodDelete && r.URL.Path == "/v2/sandboxes/scandrix-development-1":
				mu.Lock()
				deleted = true
				mu.Unlock()
				_, _ = w.Write([]byte(`{}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		p := vercel.NewProvider(vercel.Config{Token: "vc-tok", Enabled: true, BaseURL: srv.URL, AccountSlug: "scan-drix", HTTPClient: srv.Client()})
		inst, err := p.CreateSandboxWithRepo(ctx, cloneParams)
		if err != nil {
			t.Fatalf("vercel create failed: %v", err)
		}
		if err := inst.WriteFile("a.txt", []byte("vc-file-content")); err != nil {
			t.Fatalf("vercel WriteFile failed: %v", err)
		}
		got, err := inst.ReadFile("a.txt")
		if err != nil || string(got) != "vc-file-content" {
			t.Fatalf("vercel ReadFile mismatch: err=%v data=%q", err, string(got))
		}
		res, err := inst.Run(ctx, "echo hi", nil, 5*time.Second)
		if err != nil || res.Stdout != "vercel-ok" {
			t.Fatalf("vercel Run mismatch: err=%v res=%+v", err, res)
		}
		_ = inst.Cleanup(ctx)
		mu.Lock()
		defer mu.Unlock()
		if !stopped || !deleted || !lockedDown || !sawGzipUpload {
			t.Fatalf("expected stopped=%v deleted=%v lockedDown=%v sawGzipUpload=%v", stopped, deleted, lockedDown, sawGzipUpload)
		}
	})
}
