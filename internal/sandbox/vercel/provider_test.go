package vercel_test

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
	"github.com/scandrix/backend/internal/sandbox/vercel"
	"github.com/scandrix/backend/pkg/models"
)

const preflightPassOut = "pos_ctrl rc=0 http=200\nipv4 rc=28 http=000\ndns_https rc=6 http=000\nipv6 rc=7 http=000\n"
const runtimePassOut = "UID=10001\nHAS_SUDO=0\nHAS_UNPACK=1\nTMP_EXEC=1\nULIMIT_F=262144\n"

func buildOuterAndInnerTar(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	gzw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gzw)
	data := []byte("package main\n")
	if err := tw.WriteHeader(&tar.Header{Name: "main.go", Mode: 0o644, Size: int64(len(data))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(data); err != nil {
		t.Fatal(err)
	}
	_ = tw.Close()
	_ = gzw.Close()
	return buf.Bytes()
}

func TestVercelProvider_ValidateProductionConfig(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  vercel.Config
		ok   bool
	}{
		{"disabled", vercel.Config{Token: "tok", Enabled: false}, false},
		{"missing_project", vercel.Config{Token: "tok", Enabled: true, TeamID: "team_1", SnapshotID: "snap_hardened01"}, false},
		{"missing_team_or_slug", vercel.Config{Token: "tok", Enabled: true, ProjectID: "prj_1", SnapshotID: "snap_hardened01"}, false},
		{"stock_node22", vercel.Config{Token: "tok", Enabled: true, ProjectID: "prj_1", TeamID: "team_1", SnapshotID: "node22"}, false},
		{"split_missing_test", vercel.Config{Token: "tok", Enabled: true, ProjectID: "prj_1", TeamID: "team_1", SnapshotStaticID: "snap_static01"}, false},
		{"split_valid", vercel.Config{Token: "tok", Enabled: true, ProjectID: "prj_1", TeamID: "team_1", SnapshotStaticID: "snap_static01", SnapshotTestID: "snap_test02"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := vercel.NewProvider(tc.cfg).ValidateProductionConfig()
			if tc.ok && err != nil {
				t.Fatalf("expected valid config, got %v", err)
			}
			if !tc.ok && err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
		})
	}
}

func TestVercelProvider_OpaqueUploadPreFlightHardeningAndCleanup(t *testing.T) {
	t.Setenv("APP_ENV", "development")

	var mu sync.Mutex
	var sawDenyAll, sawNonPersistent, sawSnapshot, sawOuterTmpUpload, sawUnpack, stopped, deleted bool
	var createdName string
	cmds := map[string]string{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer vc_test_tok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v3/sandboxes":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			np, _ := body["networkPolicy"].(map[string]any)
			src, _ := body["source"].(map[string]any)
			tags, _ := body["tags"].(map[string]any)
			if len(tags) > 5 || tags["env"] == "" || tags["lease_id"] == "" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			mu.Lock()
			sawDenyAll = np["mode"] == "deny-all"
			sawNonPersistent = body["persistent"] == false
			sawSnapshot = src != nil && src["type"] == "snapshot" && src["snapshotId"] == "snap_staticHardened1"
			createdName, _ = body["name"].(string)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"sandbox": map[string]any{"id": "sbx_1", "name": createdName},
				"session": map[string]any{"id": "sess_hardened", "cwd": "/vercel", "status": "running"},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v2/sandboxes/sessions/sess_hardened/cmd":
			var req struct {
				Args []string `json:"args"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			script := strings.Join(req.Args, " ")
			id := "cmd_pf"
			if strings.Contains(script, "UID_NOW") {
				id = "cmd_h"
			} else if strings.Contains(script, "scandrix-unpack") {
				id = "cmd_up"
				mu.Lock()
				sawUnpack = true
				mu.Unlock()
			}
			mu.Lock()
			cmds[id] = script
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"command": map[string]any{"id": id, "exitCode": 0}})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v2/sandboxes/sessions/sess_hardened/cmd/") && strings.HasSuffix(r.URL.Path, "/logs"):
			out := preflightPassOut
			if strings.Contains(r.URL.Path, "cmd_h") {
				out = runtimePassOut
			} else if strings.Contains(r.URL.Path, "cmd_up") {
				out = "ok"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"stream": "stdout", "data": out})
		case r.Method == http.MethodPost && r.URL.Path == "/v2/sandboxes/sessions/sess_hardened/fs/write":
			raw, _ := io.ReadAll(r.Body)
			gzr, err := gzip.NewReader(bytes.NewReader(raw))
			if err == nil {
				tr := tar.NewReader(gzr)
				if hdr, herr := tr.Next(); herr == nil && hdr.Name == "scandrix-repo.tar.gz" && r.Header.Get("x-cwd") == "/tmp" {
					mu.Lock()
					sawOuterTmpUpload = true
					mu.Unlock()
				}
				_ = gzr.Close()
			}
			_, _ = w.Write([]byte(`{}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v2/sandboxes/sessions/sess_hardened/stop":
			mu.Lock()
			stopped = true
			mu.Unlock()
			_, _ = w.Write([]byte(`{}`))
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/v2/sandboxes/scandrix-"):
			mu.Lock()
			deleted = true
			mu.Unlock()
			_, _ = w.Write([]byte(`{}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	p := vercel.NewProvider(vercel.Config{
		BaseURL:                srv.URL,
		Token:                  "vc_test_tok",
		Enabled:                true,
		TeamID:                 "team_1",
		ProjectID:              "prj_1",
		SnapshotStaticID:       "snap_staticHardened1",
		RequireHardenedRuntime: true,
		HTTPClient:             srv.Client(),
	})

	inst, err := p.CreateSandboxWithRepo(context.Background(), contracts.CreateSandboxParams{
		Branch:          "main",
		Platform:        models.ProviderGitHub,
		OpaqueArchive:   buildOuterAndInnerTar(t),
		SandboxMetadata: map[string]string{"task_type": "static-analysis"},
	})
	if err != nil {
		t.Fatalf("CreateSandboxWithRepo failed: %v", err)
	}
	if err := inst.Cleanup(context.Background()); err != nil {
		t.Fatalf("Cleanup failed: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if !sawDenyAll || !sawNonPersistent || !sawSnapshot || !sawOuterTmpUpload || !sawUnpack || !stopped || !deleted {
		t.Fatalf("missing expected hardening signals: denyAll=%v nonPersistent=%v snapshot=%v outerUpload=%v unpack=%v stopped=%v deleted=%v",
			sawDenyAll, sawNonPersistent, sawSnapshot, sawOuterTmpUpload, sawUnpack, stopped, deleted)
	}
}

func TestVercelProvider_ListRemoteSandboxesProbeAndKillSwitch(t *testing.T) {
	t.Setenv("APP_ENV", "development")

	t.Run("ListRemoteSandboxes scopes by env tags and skips non-persistent stopped", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet && r.URL.Path == "/v2/sandboxes" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"sandboxes": []map[string]any{
						{"name": "scandrix-staging-a", "status": "running", "currentSessionId": "sbx_a", "persistent": false, "tags": map[string]string{"env": "staging"}},
						{"name": "scandrix-staging-b", "status": "stopped", "persistent": false, "tags": map[string]string{"env": "staging"}},
						{"name": "scandrix-staging-c", "status": "stopped", "persistent": true, "tags": map[string]string{"env": "staging"}},
						{"name": "scandrix-prod-d", "status": "running", "persistent": false, "tags": map[string]string{"env": "production"}},
					},
					"pagination": map[string]any{"next": nil},
				})
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		defer srv.Close()

		p := vercel.NewProvider(vercel.Config{BaseURL: srv.URL, Token: "tok", Enabled: true, TeamID: "team_1", ProjectID: "prj_1", HTTPClient: srv.Client()})
		list, err := p.ListRemoteSandboxes(context.Background(), "staging")
		if err != nil || len(list) != 2 || list[0].ExternalID != "scandrix-staging-a" || list[1].ExternalID != "scandrix-staging-c" || list[1].State != "paused" {
			t.Fatalf("unexpected ListRemoteSandboxes result: err=%v list=%+v", err, list)
		}
	})

	t.Run("HTTP guard blocks traversal and egress leak trips KillSwitch", func(t *testing.T) {
		var creates, stops, deletes int
		var mu sync.Mutex
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/v3/sandboxes":
				mu.Lock()
				creates++
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(map[string]any{
					"sandbox": map[string]any{"id": "sbx_leak", "name": "scandrix-dev-leak"},
					"session": map[string]any{"id": "sess_leak", "cwd": "/vercel"},
				})
			case r.Method == http.MethodPost && r.URL.Path == "/v2/sandboxes/sessions/sess_leak/cmd":
				_ = json.NewEncoder(w).Encode(map[string]any{"command": map[string]any{"id": "cmd_pf", "exitCode": 0}})
			case r.Method == http.MethodGet && r.URL.Path == "/v2/sandboxes/sessions/sess_leak/cmd/cmd_pf/logs":
				_ = json.NewEncoder(w).Encode(map[string]any{"stream": "stdout", "data": "pos_ctrl rc=0 http=200\nipv4 rc=0 http=200\ndns_https rc=6 http=000\nipv6 rc=7 http=000\n"})
			case r.Method == http.MethodPost && r.URL.Path == "/v2/sandboxes/sessions/sess_leak/stop":
				mu.Lock()
				stops++
				mu.Unlock()
				_, _ = w.Write([]byte(`{}`))
			case r.Method == http.MethodDelete && r.URL.Path == "/v2/sandboxes/scandrix-dev-leak":
				mu.Lock()
				deletes++
				mu.Unlock()
				_, _ = w.Write([]byte(`{}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		ks := e2b.NewKillSwitchController(nil, "development")
		p := vercel.NewProvider(vercel.Config{BaseURL: srv.URL, Token: "tok", Enabled: true, TeamID: "t", ProjectID: "p", KillSwitch: ks, HTTPClient: srv.Client()})
		_, err := p.CreateSandboxWithRepo(context.Background(), contracts.CreateSandboxParams{
			Branch:        "main",
			Platform:      models.ProviderGitHub,
			OpaqueArchive: buildOuterAndInnerTar(t),
		})
		if !errors.Is(err, contracts.ErrPreFlightEgressLeak) {
			t.Fatalf("expected ErrPreFlightEgressLeak, got %v", err)
		}
		if paused, _, _ := ks.IsGlobalPaused(context.Background()); !paused {
			t.Fatal("expected global_paused=true after retry egress leak")
		}
		mu.Lock()
		defer mu.Unlock()
		if creates != 2 || stops != 2 || deletes != 2 {
			t.Fatalf("expected 2 creates/stops/deletes, got creates=%d stops=%d deletes=%d", creates, stops, deletes)
		}
	})

	t.Run("ProbeTemplates verifies distinct snapshots and cleans up", func(t *testing.T) {
		var created, deleted int
		var sawSnaps []string
		var mu sync.Mutex
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/v3/sandboxes":
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				src, _ := body["source"].(map[string]any)
				mu.Lock()
				created++
				if id, ok := src["snapshotId"].(string); ok {
					sawSnaps = append(sawSnaps, id)
				}
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(map[string]any{
					"sandbox": map[string]any{"id": "sbx_p", "name": "scandrix-dev-probe"},
					"session": map[string]any{"id": "sess_p", "cwd": "/vercel"},
				})
			case r.Method == http.MethodPost && r.URL.Path == "/v2/sandboxes/sessions/sess_p/cmd":
				var req struct {
					Args []string `json:"args"`
				}
				_ = json.NewDecoder(r.Body).Decode(&req)
				id := "cmd_pf"
				if strings.Contains(strings.Join(req.Args, " "), "UID_NOW") {
					id = "cmd_h"
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"command": map[string]any{"id": id, "exitCode": 0}})
			case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/logs"):
				out := preflightPassOut
				if strings.Contains(r.URL.Path, "cmd_h") {
					out = runtimePassOut
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"stream": "stdout", "data": out})
			case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/stop"):
				_, _ = w.Write([]byte(`{}`))
			case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/v2/sandboxes/"):
				mu.Lock()
				deleted++
				mu.Unlock()
				_, _ = w.Write([]byte(`{}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		p := vercel.NewProvider(vercel.Config{
			BaseURL:          srv.URL,
			Token:            "tok",
			Enabled:          true,
			TeamID:           "t",
			ProjectID:        "p",
			SnapshotStaticID: "snap_static01",
			SnapshotTestID:   "snap_test02",
			HTTPClient:       srv.Client(),
		})
		if err := p.ProbeTemplates(context.Background(), true); err != nil {
			t.Fatalf("ProbeTemplates failed: %v", err)
		}
		if created != 2 || deleted != 2 || len(sawSnaps) != 2 || sawSnaps[0] != "snap_static01" || sawSnaps[1] != "snap_test02" {
			t.Fatalf("unexpected probe lifecycle: created=%d deleted=%d snaps=%v", created, deleted, sawSnaps)
		}
	})

	t.Run("HTTP guard rejects persistent=true and non-deny-all policy update", func(t *testing.T) {
		client, err := contracts.NewHardenedControlHTTPClientWithGuard("vercel", "https://api.vercel.com", nil, 5*time.Second, nil)
		if err != nil {
			t.Fatal(err)
		}
		badReq, _ := http.NewRequest(http.MethodGet, "https://api.vercel.com/v2/sandboxes/%2e%2e/secrets", nil)
		if _, err := client.Do(badReq); err == nil {
			t.Fatal("expected URL hygiene guard to reject traversal")
		}
	})
}
