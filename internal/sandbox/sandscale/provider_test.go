package sandscale_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/scandrix/backend/internal/sandbox/contracts"
	"github.com/scandrix/backend/internal/sandbox/e2b"
	"github.com/scandrix/backend/internal/sandbox/sandscale"
	"github.com/scandrix/backend/pkg/models"
)

const preflightPassOut = "pos_ctrl rc=0 http=200\nipv4 rc=28 http=000\ndns_https rc=6 http=000\nipv6 rc=7 http=000\n"
const runtimePassOut = "UID=10001\nHAS_SUDO=0\nHAS_UNPACK=1\nTMP_EXEC=1\nULIMIT_F=262144\n"

func TestSandscaleProvider_CreatePollExecFilesAndDelete(t *testing.T) {
	t.Setenv("APP_ENV", "development")

	var mu sync.Mutex
	var statusPolls int
	var deleted bool
	var usedImageField string
	var createdMeta map[string]any
	files := map[string]string{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer nia_test_secret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/sandbox/instances":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			usedImageField, _ = body["image"].(string)
			createdMeta, _ = body["metadata"].(map[string]any)
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "sbx_123", "status": "starting"})

		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/sandbox/instances/sbx_123":
			mu.Lock()
			statusPolls++
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "sbx_123", "status": "running", "network": "none"})

		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/sandbox/instances/sbx_123/exec":
			var req struct {
				Command []string `json:"command"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			cmdLine := strings.Join(req.Command, " ")
			stdout := "ok"
			if strings.Contains(cmdLine, "echo hi") {
				stdout = "sandscale-ok"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"run_id": "run_1", "exit_code": 0, "stdout": stdout, "stderr": "", "duration_ms": 12})

		case r.Method == http.MethodPut && r.URL.Path == "/api/v1/sandbox/instances/sbx_123/files":
			var req struct {
				Path    string `json:"path"`
				Content string `json:"content"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			files[req.Path] = req.Content
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})

		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/sandbox/instances/sbx_123/files":
			p := r.URL.Query().Get("path")
			mu.Lock()
			b64, exists := files[p]
			mu.Unlock()
			if !exists {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			raw, _ := base64.StdEncoding.DecodeString(b64)
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(raw)

		case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/sandbox/instances/sbx_123":
			mu.Lock()
			deleted = true
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	p := sandscale.NewProvider(sandscale.Config{
		BaseURL:    srv.URL + "/api/v1/sandbox",
		APIKey:     "nia_test_secret",
		TemplateID: "ghcr.io/scandrix/sandbox@sha256:abcdef0123456789",
		HTTPClient: srv.Client(),
	})
	inst, err := p.CreateSandboxWithRepo(context.Background(), contracts.CreateSandboxParams{
		CloneURL: "https://github.com/acme/repo.git",
		Branch:   "main",
		Platform: models.ProviderGitHub,
		PRNumber: 9,
	})
	if err != nil {
		t.Fatalf("CreateSandboxWithRepo failed: %v", err)
	}
	defer func() { _ = inst.Cleanup(context.Background()) }()

	if err := inst.WriteFile("dir/a.txt", []byte("sandscale-file")); err != nil {
		t.Fatalf("WriteFile failed: %v", err)
	}
	if err := inst.WriteFile("../evil.txt", []byte("x")); err == nil {
		t.Fatal("expected path traversal rejection")
	}
	got, err := inst.ReadFile("dir/a.txt")
	if err != nil || string(got) != "sandscale-file" {
		t.Fatalf("ReadFile mismatch: err=%v data=%q", err, string(got))
	}
	res, err := inst.Run(context.Background(), "echo hi", map[string]string{"AWS_SECRET_ACCESS_KEY": "bad", "SAFE": "1"}, 5*time.Second)
	if err != nil || res.Stdout != "sandscale-ok" {
		t.Fatalf("Run mismatch: err=%v res=%+v", err, res)
	}
	_ = inst.Cleanup(context.Background())

	mu.Lock()
	defer mu.Unlock()
	if statusPolls == 0 || !deleted || usedImageField != "ghcr.io/scandrix/sandbox@sha256:abcdef0123456789" {
		t.Fatalf("polls=%d deleted=%v image=%q", statusPolls, deleted, usedImageField)
	}
	if createdMeta["env"] != "development" || createdMeta["lease_id"] == "" {
		t.Fatalf("expected enforced metadata.env and lease_id, got %v", createdMeta)
	}
}

func TestSandscaleProvider_PreFlightKillSwitchRuntimeAndOrphanList(t *testing.T) {
	t.Run("opaque archive triggers pre-flight before upload and uses network=none", func(t *testing.T) {
		t.Setenv("APP_ENV", "development")

		var sawNetworkNone, sawPreFlight, sawHardening bool
		var uploadedProjectBytes int
		var sawStaticTemplate string

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/api/v1/sandbox/instances":
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				sawNetworkNone = body["network"] == "none"
				sawStaticTemplate, _ = body["template_id"].(string)
				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(map[string]any{"id": "sbx_op", "status": "running"})

			case r.Method == http.MethodPost && r.URL.Path == "/api/v1/sandbox/instances/sbx_op/exec":
				var req struct {
					Command []string `json:"command"`
				}
				_ = json.NewDecoder(r.Body).Decode(&req)
				cmdLine := strings.Join(req.Command, " ")
				stdout := ""
				switch {
				case strings.Contains(cmdLine, "pos_ctrl"):
					sawPreFlight = true
					stdout = preflightPassOut
				case strings.Contains(cmdLine, "UID_NOW"):
					sawHardening = true
					stdout = runtimePassOut
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"run_id": "r1", "exit_code": 0, "stdout": stdout})

			case r.Method == http.MethodPost && r.URL.Path == "/api/v1/sandbox/instances/sbx_op/project":
				raw, _ := io.ReadAll(r.Body)
				uploadedProjectBytes = len(raw)
				_ = json.NewEncoder(w).Encode(map[string]any{"dir": "/workspace/repo", "files": 1, "bytes": len(raw)})

			case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/sandbox/instances/sbx_op":
				w.WriteHeader(http.StatusNoContent)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		p := sandscale.NewProvider(sandscale.Config{
			BaseURL:                srv.URL,
			APIKey:                 "nia_dev",
			TemplateStaticID:       "vm-a-static",
			RequireHardenedRuntime: true,
			HTTPClient:             srv.Client(),
		})
		sampleArchive := []byte{0x1f, 0x8b, 0x08, 0x00, 0x01, 0x02}
		inst, err := p.CreateSandboxWithRepo(context.Background(), contracts.CreateSandboxParams{
			Branch:          "main",
			Platform:        models.ProviderGitHub,
			OpaqueArchive:   sampleArchive,
			SandboxMetadata: map[string]string{"task_type": "static-analysis"},
		})
		if err != nil {
			t.Fatalf("CreateSandboxWithRepo failed: %v", err)
		}
		_ = inst.Cleanup(context.Background())

		if !sawNetworkNone || !sawPreFlight || !sawHardening || uploadedProjectBytes != len(sampleArchive) || sawStaticTemplate != "vm-a-static" {
			t.Fatalf("expected network=none (%v), preflight (%v), hardening (%v), archive (%d), template=%q",
				sawNetworkNone, sawPreFlight, sawHardening, uploadedProjectBytes, sawStaticTemplate)
		}
	})

	t.Run("pre-flight infra failure retries once and trips global_paused", func(t *testing.T) {
		t.Setenv("APP_ENV", "development")
		var mu sync.Mutex
		var creates, deletes int

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/api/v1/sandbox/instances":
				mu.Lock()
				creates++
				id := "sbx_fail_" + string(rune('0'+creates))
				mu.Unlock()
				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "status": "running"})
			case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/exec"):
				_ = json.NewEncoder(w).Encode(map[string]any{"run_id": "r1", "exit_code": 127, "stderr": "curl: not found"})
			case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/api/v1/sandbox/instances/"):
				mu.Lock()
				deletes++
				mu.Unlock()
				w.WriteHeader(http.StatusNoContent)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		ks := e2b.NewKillSwitchController(nil, "development")
		p := sandscale.NewProvider(sandscale.Config{BaseURL: srv.URL, APIKey: "nia_1", KillSwitch: ks, HTTPClient: srv.Client()})
		_, err := p.CreateSandboxWithRepo(context.Background(), contracts.CreateSandboxParams{
			Branch:        "main",
			Platform:      models.ProviderGitHub,
			OpaqueArchive: []byte{0x1f, 0x8b},
		})
		if !errors.Is(err, contracts.ErrPreFlightInfraFailure) {
			t.Fatalf("expected ErrPreFlightInfraFailure, got %v", err)
		}
		paused, _, _ := ks.IsGlobalPaused(context.Background())
		if !paused || creates != 2 || deletes != 2 {
			t.Fatalf("expected global_paused=true creates=2 deletes=2, got paused=%v creates=%d deletes=%d", paused, creates, deletes)
		}
	})

	t.Run("ListRemoteSandboxes isolates by env and HTTP guard blocks disallowed endpoints", func(t *testing.T) {
		t.Setenv("APP_ENV", "development")

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/sandbox/instances":
				if r.URL.Query().Get("cursor") == "" {
					_ = json.NewEncoder(w).Encode(map[string]any{
						"data": []map[string]any{
							{"id": "sbx_staging", "status": "suspended", "metadata": map[string]string{"env": "staging"}},
							{"id": "sbx_terminated", "status": "terminated", "metadata": map[string]string{"env": "staging"}},
							{"id": "sbx_prod", "status": "running", "metadata": map[string]string{"env": "production"}},
						},
						"next_cursor": "p2",
						"has_more":    true,
					})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data":        []map[string]any{{"id": "sbx_staging_2", "status": "running", "labels": map[string]string{"env": "staging"}}},
					"next_cursor": "",
					"has_more":    false,
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		p := sandscale.NewProvider(sandscale.Config{BaseURL: srv.URL, APIKey: "nia_1", HTTPClient: srv.Client()})
		got, err := p.ListRemoteSandboxes(context.Background(), "staging")
		if err != nil || len(got) != 2 || got[0].ExternalID != "sbx_staging" || got[0].State != "paused" || got[1].ExternalID != "sbx_staging_2" {
			t.Fatalf("unexpected ListRemoteSandboxes result: err=%v list=%+v", err, got)
		}
	})
}

func TestSandscaleProvider_ProductionValidationAndProbeTemplates(t *testing.T) {
	const digest = "ghcr.io/scandrix/scandrix-sandbox@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

	t.Run("ValidateProductionConfig rejects builtins and non-digest tags", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			cfg  sandscale.Config
			ok   bool
		}{
			{"missing_template", sandscale.Config{APIKey: "nia_1"}, false},
			{"builtin_go", sandscale.Config{APIKey: "nia_1", TemplateID: "builtin:go"}, false},
			{"mutable_tag", sandscale.Config{APIKey: "nia_1", TemplateID: "ghcr.io/scandrix/scandrix-sandbox:latest"}, false},
			{"short_digest", sandscale.Config{APIKey: "nia_1", TemplateID: "ghcr.io/scandrix/scandrix-sandbox@sha256:deadbeef"}, false},
			{"split_with_builtin_test", sandscale.Config{APIKey: "nia_1", TemplateStaticID: digest, TemplateTestID: "builtin:base"}, false},
			{"digest_and_custom_id_valid", sandscale.Config{APIKey: "nia_1", TemplateStaticID: digest, TemplateTestID: "tpl_custom_test_v1"}, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				err := sandscale.NewProvider(tc.cfg).ValidateProductionConfig()
				if tc.ok && err != nil {
					t.Fatalf("expected valid config, got %v", err)
				}
				if !tc.ok && err == nil {
					t.Fatalf("expected error for %s, got nil", tc.name)
				}
			})
		}
	})

	t.Run("ProbeTemplates checks offline preflight and hardening then deletes VMs", func(t *testing.T) {
		t.Setenv("APP_ENV", "development")
		var mu sync.Mutex
		var created, deleted int
		var sawImages, sawTemplates []string

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/api/v1/sandbox/instances":
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				if body["network"] != "none" {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				mu.Lock()
				created++
				if img, ok := body["image"].(string); ok {
					sawImages = append(sawImages, img)
				}
				if tmpl, ok := body["template_id"].(string); ok {
					sawTemplates = append(sawTemplates, tmpl)
				}
				mu.Unlock()
				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(map[string]any{"id": "sbx_probe_1", "status": "running"})
			case r.Method == http.MethodPost && r.URL.Path == "/api/v1/sandbox/instances/sbx_probe_1/exec":
				var req struct {
					Command []string `json:"command"`
				}
				_ = json.NewDecoder(r.Body).Decode(&req)
				cmdLine := strings.Join(req.Command, " ")
				out := preflightPassOut
				if strings.Contains(cmdLine, "UID_NOW") {
					out = runtimePassOut
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"run_id": "r1", "exit_code": 0, "stdout": out})
			case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/sandbox/instances/sbx_probe_1":
				mu.Lock()
				deleted++
				mu.Unlock()
				w.WriteHeader(http.StatusNoContent)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		p := sandscale.NewProvider(sandscale.Config{
			BaseURL:          srv.URL,
			APIKey:           "nia_1",
			TemplateStaticID: digest,
			TemplateTestID:   "tpl_custom_test_v1",
			HTTPClient:       srv.Client(),
		})
		if err := p.ProbeTemplates(context.Background(), true); err != nil {
			t.Fatalf("ProbeTemplates failed: %v", err)
		}
		if created != 2 || deleted != 2 || len(sawImages) != 1 || sawImages[0] != digest || len(sawTemplates) != 1 || sawTemplates[0] != "tpl_custom_test_v1" {
			t.Fatalf("unexpected probe lifecycle: created=%d deleted=%d imgs=%v tmpls=%v", created, deleted, sawImages, sawTemplates)
		}
	})
}
