package sandbox_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/scandrix/backend/internal/sandbox"
	"github.com/scandrix/backend/internal/sandbox/contracts"
	"github.com/scandrix/backend/internal/sandbox/e2b"
	"github.com/scandrix/backend/internal/sandbox/failover"
	"github.com/scandrix/backend/internal/sandbox/vercel"
	"github.com/scandrix/backend/pkg/models"
)

func TestFactoryOrderedFailoverChain(t *testing.T) {
	p := sandbox.NewSandboxProvider(sandbox.FactoryConfig{
		ProviderType: sandbox.ProviderAuto,
		E2B:          e2b.Config{APIKey: "k-e2b-1"},
		E2BFallback:  e2b.Config{APIKey: "k-e2b-2"},
		Vercel:       vercel.Config{Token: "k-vc", Enabled: true, AccountSlug: "scan-drix"},
	})

	fp, ok := p.(*failover.FailoverProvider)
	if !ok {
		t.Fatalf("expected *failover.FailoverProvider, got %T", p)
	}
	want := []string{"e2b-primary", "e2b-fallback", "vercel"}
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

func TestCloudSandboxProvidersHTTPProtocols(t *testing.T) {
	ctx := context.Background()
	cloneParams := contracts.CreateSandboxParams{
		CloneURL: "https://github.com/acme/repo.git",
		Branch:   "main",
		Platform: models.ProviderGitHub,
	}

	t.Run("vercel_wire_protocol", func(t *testing.T) {
		var mu sync.Mutex
		var stopped bool
		var sawGzipUpload bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer vc-tok" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/v3/sandboxes":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"sandbox": map[string]any{"id": "sbx-vc-1"},
					"session": map[string]any{"id": "sess-1", "cwd": "/vercel/sandbox", "status": "running"},
				})
			case r.Method == http.MethodPost && r.URL.Path == "/v2/sandboxes/sessions/sess-1/cmd":
				_ = json.NewEncoder(w).Encode(map[string]any{"command": map[string]any{"id": "cmd-1", "exitCode": 0}})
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
		if !stopped || !sawGzipUpload {
			t.Fatalf("expected stopped=%v and sawGzipUpload=%v", stopped, sawGzipUpload)
		}
	})
}
