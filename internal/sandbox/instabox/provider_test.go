package instabox_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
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
	"github.com/scandrix/backend/internal/sandbox/instabox"
	"github.com/scandrix/backend/pkg/models"
)

const preflightPassOut = "pos_ctrl rc=0 http=200\nipv4 rc=28 http=000\ndns_https rc=6 http=000\nipv6 rc=7 http=000\n"
const runtimePassOut = "UID=10001\nHAS_SUDO=0\nHAS_UNPACK=1\nTMP_EXEC=1\nULIMIT_F=262144\n"

func buildTestTarGz(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gzw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gzw)
	for name, content := range files {
		if err := tw.WriteHeader(&tar.Header{
			Name: name,
			Mode: 0o644,
			Size: int64(len(content)),
		}); err != nil {
			t.Fatalf("write tar header %s: %v", name, err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatalf("write tar body %s: %v", name, err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}
	if err := gzw.Close(); err != nil {
		t.Fatalf("close gzip: %v", err)
	}
	return buf.Bytes()
}

func TestInstaboxProvider_FullOperationFlowAndLockdown(t *testing.T) {
	t.Setenv("APP_ENV", "development")

	var mu sync.Mutex
	var createPolicy map[string]any
	var patchPolicy map[string]any
	var createMetadata map[string]any
	var idempCreate, idempDelete, confirmDelete string
	var opPolls int
	var sawPreFlight bool
	files := map[string]string{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer ibk_test_secret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/machines":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			idempCreate = r.Header.Get("Idempotency-Key")
			createPolicy, _ = body["networkPolicy"].(map[string]any)
			createMetadata, _ = body["metadata"].(map[string]any)
			mu.Unlock()
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":        "op_123",
				"machineId": "m_abcdefghijklmnopqrstuvwx22",
				"state":     "running",
			})

		case r.Method == http.MethodGet && r.URL.Path == "/v1/operations/op_123":
			mu.Lock()
			opPolls++
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":        "op_123",
				"machineId": "m_abcdefghijklmnopqrstuvwx22",
				"state":     "succeeded",
				"machine": map[string]any{
					"id":        "m_abcdefghijklmnopqrstuvwx22",
					"state":     "running",
					"guestUser": "user",
					"runtime":   map[string]any{"ready": true},
				},
			})

		case r.Method == http.MethodPatch && r.URL.Path == "/v1/machines/m_abcdefghijklmnopqrstuvwx22":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			patchPolicy, _ = body["networkPolicy"].(map[string]any)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "m_abcdefghijklmnopqrstuvwx22"})

		case r.Method == http.MethodPost && r.URL.Path == "/v1/machines/m_abcdefghijklmnopqrstuvwx22/exec":
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			cmdStr, _ := req["cmd"].(string)
			stdout := "ok"
			switch {
			case strings.Contains(cmdStr, "pos_ctrl"):
				mu.Lock()
				sawPreFlight = true
				mu.Unlock()
				stdout = preflightPassOut
			case strings.Contains(cmdStr, "echo hi"):
				stdout = "instabox-ok"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"stdout": stdout, "stderr": "", "exitCode": 0, "timedOut": false, "truncated": false})

		case r.Method == http.MethodPut && r.URL.Path == "/v1/machines/m_abcdefghijklmnopqrstuvwx22/files":
			p := r.URL.Query().Get("path")
			raw, _ := io.ReadAll(r.Body)
			mu.Lock()
			files[p] = string(raw)
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"path": p, "size": len(raw), "sha256": "deadbeef", "mode": "0644", "created": true})

		case r.Method == http.MethodGet && r.URL.Path == "/v1/machines/m_abcdefghijklmnopqrstuvwx22/files/content":
			p := r.URL.Query().Get("path")
			mu.Lock()
			content, exists := files[p]
			mu.Unlock()
			if !exists {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write([]byte(content))

		case r.Method == http.MethodDelete && r.URL.Path == "/v1/machines/m_abcdefghijklmnopqrstuvwx22":
			mu.Lock()
			idempDelete = r.Header.Get("Idempotency-Key")
			confirmDelete = r.Header.Get("X-Confirm-Delete")
			mu.Unlock()
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "op_del", "state": "succeeded"})

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	p := instabox.NewProvider(instabox.Config{
		BaseURL:    srv.URL + "/v1",
		APIKey:     "ibk_test_secret",
		HTTPClient: srv.Client(),
	})
	if !p.IsAvailable() {
		t.Fatal("expected provider to be available")
	}

	inst, err := p.CreateSandboxWithRepo(context.Background(), contracts.CreateSandboxParams{
		CloneURL: "https://github.com/acme/app.git",
		Branch:   "main",
		Platform: models.ProviderGitHub,
		PRNumber: 42,
	})
	if err != nil {
		t.Fatalf("CreateSandboxWithRepo failed: %v", err)
	}
	defer func() { _ = inst.Cleanup(context.Background()) }()

	if err := inst.WriteFile("pkg/test.txt", []byte("hello-instabox")); err != nil {
		t.Fatalf("WriteFile failed: %v", err)
	}
	if err := inst.WriteFile("../escape.txt", []byte("bad")); err == nil {
		t.Fatal("expected traversal path error on WriteFile")
	}
	got, err := inst.ReadFile("pkg/test.txt")
	if err != nil || string(got) != "hello-instabox" {
		t.Fatalf("ReadFile mismatch: err=%v data=%q", err, string(got))
	}
	res, err := inst.Run(context.Background(), "echo hi", map[string]string{"LD_PRELOAD": "/evil.so", "SAFE_FLAG": "1"}, 5*time.Second)
	if err != nil || res.Stdout != "instabox-ok" {
		t.Fatalf("Run mismatch: err=%v res=%+v", err, res)
	}
	_ = inst.Cleanup(context.Background())

	mu.Lock()
	defer mu.Unlock()
	if !sawPreFlight || opPolls == 0 || idempCreate == "" || idempDelete == "" || confirmDelete != "m_abcdefghijklmnopqrstuvwx22" {
		t.Fatalf("missing checks sawPreFlight=%v polls=%d headers=%q/%q/%q", sawPreFlight, opPolls, idempCreate, idempDelete, confirmDelete)
	}
	if createPolicy == nil || createPolicy["outbound"] != "restricted" || patchPolicy["outbound"] != "restricted" {
		t.Fatalf("expected restricted network policy + patch lockdown: create=%v patch=%v", createPolicy, patchPolicy)
	}
	if createMetadata["env"] != "development" || createMetadata["lease_id"] == "" {
		t.Fatalf("expected enforced metadata.env and lease_id, got %v", createMetadata)
	}
}

func TestInstaboxProvider_PreFlightKillSwitchAndRuntimeHardening(t *testing.T) {
	t.Run("kill switch already paused blocks provisioning immediately", func(t *testing.T) {
		t.Setenv("APP_ENV", "development")
		ks := e2b.NewKillSwitchController(nil, "development")
		_ = ks.SetGlobalPaused(context.Background(), true, "maintenance")

		p := instabox.NewProvider(instabox.Config{APIKey: "ibk_1", KillSwitch: ks})
		_, err := p.CreateSandboxWithRepo(context.Background(), contracts.CreateSandboxParams{
			Branch:        "main",
			Platform:      models.ProviderGitHub,
			OpaqueArchive: []byte{0x1f, 0x8b, 0x08, 0x00, 0x01},
		})
		if !errors.Is(err, contracts.ErrSandboxPaused) {
			t.Fatalf("expected ErrSandboxPaused, got %v", err)
		}
	})

	t.Run("pre-flight egress leak retries once and trips global_paused", func(t *testing.T) {
		t.Setenv("APP_ENV", "development")
		var mu sync.Mutex
		var creates, deletes int

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/v1/machines":
				mu.Lock()
				creates++
				id := "m_leak_" + string(rune('0'+creates))
				mu.Unlock()
				w.WriteHeader(http.StatusAccepted)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id":        "op_1",
					"machineId": id,
					"state":     "succeeded",
					"machine":   map[string]any{"id": id, "state": "running", "runtime": map[string]any{"ready": true}},
				})
			case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/exec"):
				_ = json.NewEncoder(w).Encode(map[string]any{
					"stdout":   "pos_ctrl rc=0 http=200\nipv4 rc=0 http=200\ndns_https rc=6 http=000\nipv6 rc=7 http=000\n",
					"exitCode": 0,
				})
			case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/v1/machines/"):
				mu.Lock()
				deletes++
				mu.Unlock()
				w.WriteHeader(http.StatusAccepted)
				_ = json.NewEncoder(w).Encode(map[string]any{"id": "op_del", "state": "succeeded"})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		ks := e2b.NewKillSwitchController(nil, "development")
		p := instabox.NewProvider(instabox.Config{BaseURL: srv.URL, APIKey: "ibk_1", KillSwitch: ks, HTTPClient: srv.Client()})
		_, err := p.CreateSandboxWithRepo(context.Background(), contracts.CreateSandboxParams{
			Branch:        "main",
			Platform:      models.ProviderGitHub,
			OpaqueArchive: []byte{0x1f, 0x8b, 0x08, 0x00},
		})
		if !errors.Is(err, contracts.ErrPreFlightEgressLeak) {
			t.Fatalf("expected ErrPreFlightEgressLeak, got %v", err)
		}
		paused, _, _ := ks.IsGlobalPaused(context.Background())
		if !paused {
			t.Fatal("expected KillSwitch global_paused to trip after retry leak")
		}
		mu.Lock()
		defer mu.Unlock()
		if creates != 2 || deletes != 2 {
			t.Fatalf("expected 1 retry (2 creates, 2 deletes), got creates=%d deletes=%d", creates, deletes)
		}
	})

	t.Run("runtime hardening rejects root sudo templates and separates VM-A/VM-B", func(t *testing.T) {
		t.Setenv("APP_ENV", "development")
		var sawTemplates []string
		hasSudo := true

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/v1/machines":
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				tid, _ := body["templateId"].(string)
				sawTemplates = append(sawTemplates, tid)
				w.WriteHeader(http.StatusAccepted)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id": "op_1", "machineId": "m_rt1", "state": "succeeded",
					"machine": map[string]any{"id": "m_rt1", "state": "running", "runtime": map[string]any{"ready": true}},
				})
			case r.Method == http.MethodPost && r.URL.Path == "/v1/machines/m_rt1/exec":
				var req map[string]any
				_ = json.NewDecoder(r.Body).Decode(&req)
				cmd, _ := req["cmd"].(string)
				stdout := ""
				switch {
				case strings.Contains(cmd, "pos_ctrl"):
					stdout = preflightPassOut
				case strings.Contains(cmd, "UID_NOW"):
					if hasSudo {
						stdout = "UID=0\nHAS_SUDO=1\nHAS_UNPACK=0\nTMP_EXEC=0\nULIMIT_F=unlimited\n"
					} else {
						stdout = runtimePassOut
					}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"stdout": stdout, "exitCode": 0})
			case r.Method == http.MethodPut && r.URL.Path == "/v1/machines/m_rt1/files":
				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(map[string]any{"path": "/tmp/scandrix-repo.tar.gz", "created": true})
			case r.Method == http.MethodDelete && r.URL.Path == "/v1/machines/m_rt1":
				w.WriteHeader(http.StatusAccepted)
				_ = json.NewEncoder(w).Encode(map[string]any{"id": "op_del", "state": "succeeded"})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		p := instabox.NewProvider(instabox.Config{
			BaseURL:                srv.URL,
			APIKey:                 "ibk_1",
			TemplateID:             "base-tmpl",
			TemplateStaticID:       "vm-a-static",
			TemplateTestID:         "vm-b-test",
			RequireHardenedRuntime: true,
			HTTPClient:             srv.Client(),
		})
		tarGz := buildTestTarGz(t, map[string]string{"main.go": "package main\n"})
		_, err := p.CreateSandboxWithRepo(context.Background(), contracts.CreateSandboxParams{
			Branch:          "main",
			Platform:        models.ProviderGitHub,
			OpaqueArchive:   tarGz,
			SandboxMetadata: map[string]string{"task_type": "static-analysis"},
		})
		if !errors.Is(err, contracts.ErrRuntimeHardeningFailed) {
			t.Fatalf("expected ErrRuntimeHardeningFailed for root/sudo VM, got %v", err)
		}

		hasSudo = false
		inst, err := p.CreateSandboxWithRepo(context.Background(), contracts.CreateSandboxParams{
			Branch:          "main",
			Platform:        models.ProviderGitHub,
			OpaqueArchive:   tarGz,
			SandboxMetadata: map[string]string{"task_type": "test-runner"},
		})
		if err != nil {
			t.Fatalf("expected compliant hardened VM to pass, got %v", err)
		}
		_ = inst.Cleanup(context.Background())

		if len(sawTemplates) < 3 || sawTemplates[0] != "vm-a-static" || sawTemplates[len(sawTemplates)-1] != "vm-b-test" {
			t.Fatalf("expected static-analysis -> vm-a-static and test-runner -> vm-b-test, got %v", sawTemplates)
		}
	})

	t.Run("ListRemoteSandboxes paginates by env metadata and HTTP guard blocks unsafe calls", func(t *testing.T) {
		t.Setenv("APP_ENV", "development")

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/v1/machines":
				if r.URL.Query().Get("cursor") == "" {
					_ = json.NewEncoder(w).Encode(map[string]any{
						"machines":   []map[string]any{{"id": "m_1", "state": "suspended", "createdAt": "2026-12-18T10:00:00Z", "metadata": map[string]string{"env": "staging"}}},
						"nextCursor": "c2",
					})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"machines":   []map[string]any{{"id": "m_2", "state": "running", "createdAt": "2026-12-18T10:05:00Z", "metadata": map[string]string{"env": "staging"}}},
					"nextCursor": nil,
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		p := instabox.NewProvider(instabox.Config{BaseURL: srv.URL, APIKey: "ibk_1", HTTPClient: srv.Client()})
		list, err := p.ListRemoteSandboxes(context.Background(), "staging")
		if err != nil || len(list) != 2 || list[0].State != "paused" || list[1].State != "running" {
			t.Fatalf("unexpected ListRemoteSandboxes result: err=%v list=%+v", err, list)
		}

		// Verify route/redirect blocking directly via hardened client
		guardClient, err := contracts.NewHardenedControlHTTPClientWithGuard("instabox", srv.URL, srv.Client(), 5*time.Second, nil)
		if err != nil {
			t.Fatalf("guard client error: %v", err)
		}
		badReq, _ := http.NewRequest(http.MethodGet, srv.URL+"/v1/machines/%2e%2e/secrets", nil)
		if _, err := guardClient.Do(badReq); err == nil {
			t.Fatal("expected HTTP hygiene guard to block %2e%2e traversal")
		}
	})
}

func TestInstaboxProvider_ProductionValidationAndProbeTemplates(t *testing.T) {
	t.Run("ValidateProductionConfig rejects stock templates and root guest", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			cfg  instabox.Config
			ok   bool
		}{
			{"missing_template", instabox.Config{APIKey: "ibk_1"}, false},
			{"stock_agent_browser", instabox.Config{APIKey: "ibk_1", TemplateID: "agent-browser"}, false},
			{"split_with_stock_test", instabox.Config{APIKey: "ibk_1", TemplateStaticID: "custom-a", TemplateTestID: "ci"}, false},
			{"root_guest", instabox.Config{APIKey: "ibk_1", TemplateID: "custom-v1", GuestUser: "root"}, false},
			{"custom_split_valid", instabox.Config{APIKey: "ibk_1", TemplateStaticID: "custom-a", TemplateTestID: "custom-b", GuestUser: "scandrix"}, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				err := instabox.NewProvider(tc.cfg).ValidateProductionConfig()
				if tc.ok && err != nil {
					t.Fatalf("expected valid config, got %v", err)
				}
				if !tc.ok && err == nil {
					t.Fatalf("expected error for %s, got nil", tc.name)
				}
			})
		}
	})

	t.Run("ProbeTemplates verifies distinct templates and deletes VMs", func(t *testing.T) {
		t.Setenv("APP_ENV", "development")
		var mu sync.Mutex
		var created, deleted int
		var sawTemplates []string

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/v1/machines":
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				mu.Lock()
				created++
				if tmpl, ok := body["templateId"].(string); ok {
					sawTemplates = append(sawTemplates, tmpl)
				}
				mu.Unlock()
				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id": "m_probe_1", "state": "running", "guestUser": "scandrix", "runtime": map[string]any{"ready": true},
				})
			case r.Method == http.MethodPost && r.URL.Path == "/v1/machines/m_probe_1/exec":
				var req struct {
					Cmd string `json:"cmd"`
				}
				_ = json.NewDecoder(r.Body).Decode(&req)
				out := preflightPassOut
				if strings.Contains(req.Cmd, "UID_NOW") {
					out = runtimePassOut
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"exitCode": 0, "stdout": out})
			case r.Method == http.MethodDelete && r.URL.Path == "/v1/machines/m_probe_1":
				mu.Lock()
				deleted++
				mu.Unlock()
				w.WriteHeader(http.StatusNoContent)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		p := instabox.NewProvider(instabox.Config{
			BaseURL:          srv.URL,
			APIKey:           "ibk_1",
			TemplateStaticID: "custom-static-v1",
			TemplateTestID:   "custom-test-v1",
			TemplateID:       "custom-static-v1",
			HTTPClient:       srv.Client(),
		})
		if err := p.ProbeTemplates(context.Background(), true); err != nil {
			t.Fatalf("ProbeTemplates failed: %v", err)
		}
		if created != 2 || deleted != 2 || len(sawTemplates) != 2 || sawTemplates[0] != "custom-static-v1" || sawTemplates[1] != "custom-test-v1" {
			t.Fatalf("unexpected probe lifecycle: created=%d deleted=%d templates=%v", created, deleted, sawTemplates)
		}
	})
}
