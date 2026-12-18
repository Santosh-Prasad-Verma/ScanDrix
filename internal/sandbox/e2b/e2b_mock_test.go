package e2b_test

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/scandrix/backend/internal/sandbox/contracts"
	"github.com/scandrix/backend/internal/sandbox/e2b"
	"github.com/scandrix/backend/pkg/models"
)

func encodeTestConnectFrame(flags byte, payload any) []byte {
	b, _ := json.Marshal(payload)
	out := make([]byte, 5+len(b))
	out[0] = flags
	binary.BigEndian.PutUint32(out[1:5], uint32(len(b)))
	copy(out[5:], b)
	return out
}

func decodeTestConnectRequest(t *testing.T, body io.Reader) (cmd string, args []string, cwd string) {
	t.Helper()
	raw, err := io.ReadAll(body)
	if err != nil {
		t.Fatalf("read ConnectRPC request: %v", err)
	}
	if len(raw) < 5 {
		t.Fatalf("ConnectRPC frame too short: %d", len(raw))
	}
	ln := int(binary.BigEndian.Uint32(raw[1:5]))
	var req struct {
		Process struct {
			Cmd  string   `json:"cmd"`
			Args []string `json:"args"`
			Cwd  string   `json:"cwd"`
		} `json:"process"`
	}
	if err := json.Unmarshal(raw[5:5+ln], &req); err != nil {
		t.Fatalf("unmarshal ConnectRPC request: %v", err)
	}
	return req.Process.Cmd, req.Process.Args, req.Process.Cwd
}

func TestE2BProviderWithMockServer(t *testing.T) {
	var createdSandboxID string
	var deletedSandboxID string
	var sawNetworkDenyOut bool
	var sawEnvdToken bool
	var sawAPIKeyOnEnvd bool

	// Create mock E2B API + envd server
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/sandboxes" {
			if r.Header.Get("X-API-Key") != "e2b_valid_key" {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error": "unauthorized"}`))
				return
			}
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)

			if body["templateID"] != "scandrix-sandbox" {
				t.Errorf("expected templateID scandrix-sandbox, got %v", body["templateID"])
			}
			if body["autoPause"] != false || body["secure"] != true || body["allow_internet_access"] != false {
				t.Errorf("expected hardened top-level flags (autoPause=false, secure=true, allow_internet_access=false), got %+v", body)
			}
			if timeoutVal, ok := body["timeout"].(float64); !ok || timeoutVal <= 0 || timeoutVal > float64(e2b.MaxHardenedTimeoutSec) {
				t.Errorf("expected bounded timeout <= %d, got %v", e2b.MaxHardenedTimeoutSec, body["timeout"])
			}
			metaMap, ok := body["metadata"].(map[string]any)
			if !ok {
				t.Errorf("expected metadata map to be set, got %v", body["metadata"])
			} else {
				envVal, _ := metaMap["env"].(string)
				leaseVal, _ := metaMap["lease_id"].(string)
				if strings.TrimSpace(envVal) == "" || strings.TrimSpace(leaseVal) == "" {
					t.Errorf("expected metadata.env and metadata.lease_id to be populated, got %v", body["metadata"])
				}
			}
			if netMap, ok := body["network"].(map[string]any); ok {
				if netMap["allowPublicTraffic"] != false || netMap["exposeLocalhostPorts"] != false {
					t.Errorf("expected network.allowPublicTraffic=false & exposeLocalhostPorts=false, got %+v", netMap)
				}
				if denyOut, ok := netMap["denyOut"].([]any); ok && len(denyOut) == 1 && denyOut[0] == "0.0.0.0/0" {
					sawNetworkDenyOut = true
				}
			}

			createdSandboxID = "sbx-998877"
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"sandboxID":          createdSandboxID,
				"domain":             "e2b.dev",
				"envdAccessToken":    "token-test-secret",
				"trafficAccessToken": "traffic-test-secret",
				"envdVersion":        "0.12.1",
			})
			return
		}

		if r.Method == http.MethodPost && r.URL.Path == "/process.Process/Start" {
			if r.Header.Get("X-Access-Token") == "token-test-secret" {
				sawEnvdToken = true
			}
			if r.Header.Get("X-API-Key") != "" {
				sawAPIKeyOnEnvd = true
			}
			cmd, args, _ := decodeTestConnectRequest(t, r.Body)
			if cmd != "/bin/bash" || len(args) != 2 || args[0] != "-c" {
				t.Errorf("unexpected process spec cmd=%q args=%v", cmd, args)
			}
			stdout := "e2b remote output"
			if strings.Contains(args[1], "pos_ctrl") {
				stdout = "pos_ctrl rc=0 http=200\nipv4 rc=28 http=000\ndns_https rc=6 http=000\nipv6 rc=7 http=000\n"
			}

			w.Header().Set("Content-Type", "application/connect+json")
			_, _ = w.Write(encodeTestConnectFrame(0x00, map[string]any{
				"event": map[string]any{
					"data": map[string]any{
						"stdout": base64.StdEncoding.EncodeToString([]byte(stdout)),
					},
				},
			}))
			_, _ = w.Write(encodeTestConnectFrame(0x00, map[string]any{
				"event": map[string]any{
					"end": map[string]any{
						"exited": true,
						"status": "exit status 0",
					},
				},
			}))
			_, _ = w.Write(encodeTestConnectFrame(0x02, map[string]any{}))
			return
		}

		if r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/sandboxes/") {
			if r.Header.Get("X-API-Key") != "e2b_valid_key" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			deletedSandboxID = strings.TrimPrefix(r.URL.Path, "/sandboxes/")
			w.WriteHeader(http.StatusNoContent)
			return
		}

		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	ctx := context.Background()
	provider := e2b.NewE2BProvider(e2b.Config{
		APIKey:     "e2b_valid_key",
		Endpoint:   server.URL,
		TemplateID: "scandrix-sandbox",
		HTTPClient: server.Client(),
	})

	if !provider.IsAvailable() {
		t.Fatal("expected provider with key to be available")
	}

	inst, err := provider.CreateSandboxWithRepo(ctx, contracts.CreateSandboxParams{
		CloneURL:   "https://github.com/example/repo.git",
		Branch:     "main",
		Platform:   models.ProviderGitHub,
		AuthToken:  "ghp_dummy123",
		BaseBranch: "main",
	})
	if err != nil {
		t.Fatalf("CreateSandboxWithRepo failed: %v", err)
	}

	if createdSandboxID != "sbx-998877" {
		t.Errorf("expected sandboxID sbx-998877 to be created, got %s", createdSandboxID)
	}
	if !sawNetworkDenyOut {
		t.Errorf("expected POST /sandboxes to include network.denyOut egress rules")
	}

	if inst.GetTier() != contracts.TierMicroVM {
		t.Errorf("expected TierMicroVM, got %s", inst.GetTier())
	}

	if microVM, ok := inst.(*e2b.MicroVMSandbox); !ok || microVM.TrafficAccessToken() != "traffic-test-secret" {
		t.Errorf("expected TrafficAccessToken to be retained on MicroVMSandbox, got %v", inst)
	}

	// Test remote command execution
	res, err := inst.Run(ctx, "echo 'hello from e2b'", nil, 5*time.Second)
	if err != nil {
		t.Fatalf("Run command failed: %v", err)
	}
	if res.ExitCode != 0 || res.Stdout != "e2b remote output" {
		t.Errorf("unexpected run result: %+v", res)
	}
	if !sawEnvdToken {
		t.Errorf("expected X-Access-Token on envd ConnectRPC request")
	}
	if sawAPIKeyOnEnvd {
		t.Errorf("expected control-plane X-API-Key not to be sent to envd")
	}

	// Test cleanup
	err = inst.Cleanup(ctx)
	if err != nil {
		t.Fatalf("cleanup failed: %v", err)
	}
	if deletedSandboxID != "sbx-998877" {
		t.Errorf("expected sandbox %s to be deleted via DELETE /sandboxes/{id}, got %s", createdSandboxID, deletedSandboxID)
	}
}

func TestE2B_CaptureAndRestoreSnapshotBlockedByPolicyGuard(t *testing.T) {
	var pauseCalls, resumeCalls int

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/sandboxes":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"sandboxID":       "sbx-pause-1",
				"domain":          "e2b.dev",
				"envdAccessToken": "tok-initial",
			})
		case r.Method == http.MethodPost && r.URL.Path == "/process.Process/Start":
			_, args, _ := decodeTestConnectRequest(t, r.Body)
			w.Header().Set("Content-Type", "application/connect+json")
			if len(args) >= 2 && strings.Contains(args[1], "pos_ctrl") {
				_, _ = w.Write(encodeTestConnectFrame(0x00, map[string]any{
					"event": map[string]any{
						"data": map[string]any{
							"stdout": base64.StdEncoding.EncodeToString([]byte("pos_ctrl rc=0 http=200\nipv4 rc=28 http=000\ndns_https rc=6 http=000\nipv6 rc=7 http=000\n")),
						},
					},
				}))
			}
			_, _ = w.Write(encodeTestConnectFrame(0x00, map[string]any{
				"event": map[string]any{"end": map[string]any{"exited": true, "status": "exit status 0"}},
			}))
			_, _ = w.Write(encodeTestConnectFrame(0x02, map[string]any{}))
		case r.Method == http.MethodPost && r.URL.Path == "/sandboxes/sbx-pause-1/pause":
			pauseCalls++
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && r.URL.Path == "/sandboxes/sbx-pause-1/resume":
			resumeCalls++
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	// Unprovisioned local mock returns ErrSnapshotUnsupported
	localSbx := e2b.NewMicroVMSandbox("", "", 5*time.Minute)
	if _, err := localSbx.CaptureSnapshot(context.Background()); !errors.Is(err, contracts.ErrSnapshotUnsupported) {
		t.Fatalf("expected ErrSnapshotUnsupported on unprovisioned sandbox, got %v", err)
	}
	if err := localSbx.RestoreSnapshot(context.Background(), "sbx-1"); !errors.Is(err, contracts.ErrSnapshotUnsupported) {
		t.Fatalf("expected ErrSnapshotUnsupported on unprovisioned RestoreSnapshot, got %v", err)
	}

	provider := e2b.NewE2BProvider(e2b.Config{
		APIKey:     "e2b_valid_key",
		Endpoint:   server.URL,
		TemplateID: "scandrix-sandbox",
		HTTPClient: server.Client(),
	})
	inst, err := provider.CreateSandboxWithRepo(context.Background(), contracts.CreateSandboxParams{
		CloneURL:   "https://github.com/example/repo.git",
		Branch:     "main",
		Platform:   models.ProviderGitHub,
		BaseBranch: "main",
	})
	if err != nil {
		t.Fatalf("CreateSandboxWithRepo: %v", err)
	}

	capSbx, ok := inst.(contracts.SnapshotCapableSandbox)
	if !ok {
		t.Fatal("expected E2B sandbox instance to implement SnapshotCapableSandbox")
	}

	if _, err := capSbx.CaptureSnapshot(context.Background()); !errors.Is(err, e2b.ErrPolicyViolation) {
		t.Fatalf("expected ErrPolicyViolation blocking CaptureSnapshot (/pause), got %v", err)
	}
	if err := capSbx.RestoreSnapshot(context.Background(), "sbx-pause-1"); !errors.Is(err, e2b.ErrPolicyViolation) {
		t.Fatalf("expected ErrPolicyViolation blocking RestoreSnapshot (/resume), got %v", err)
	}
	if pauseCalls != 0 || resumeCalls != 0 {
		t.Fatalf("expected zero HTTP requests on blocked pause/resume endpoints, got pause=%d resume=%d", pauseCalls, resumeCalls)
	}
}

func TestE2B_DenyAllEgressPolicy(t *testing.T) {
	var capturedDenyOut []any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/sandboxes":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if netMap, ok := body["network"].(map[string]any); ok {
				if d, ok := netMap["denyOut"].([]any); ok {
					capturedDenyOut = d
				}
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"sandboxID":       "sbx-deny-all",
				"domain":          "e2b.dev",
				"envdAccessToken": "tok",
			})
		case r.Method == http.MethodPost && r.URL.Path == "/process.Process/Start":
			_, args, _ := decodeTestConnectRequest(t, r.Body)
			w.Header().Set("Content-Type", "application/connect+json")
			if len(args) >= 2 && strings.Contains(args[1], "pos_ctrl") {
				_, _ = w.Write(encodeTestConnectFrame(0x00, map[string]any{
					"event": map[string]any{
						"data": map[string]any{
							"stdout": base64.StdEncoding.EncodeToString([]byte("pos_ctrl rc=0 http=200\nipv4 rc=28 http=000\ndns_https rc=6 http=000\nipv6 rc=7 http=000\n")),
						},
					},
				}))
			}
			_, _ = w.Write(encodeTestConnectFrame(0x00, map[string]any{
				"event": map[string]any{"end": map[string]any{"exited": true, "status": "exit status 0"}},
			}))
			_, _ = w.Write(encodeTestConnectFrame(0x02, map[string]any{}))
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer server.Close()

	provider := e2b.NewE2BProvider(e2b.Config{
		APIKey:     "e2b_valid_key",
		Endpoint:   server.URL,
		TemplateID: "scandrix-sandbox",
		HTTPClient: server.Client(),
	})
	_, err := provider.CreateSandboxWithRepo(context.Background(), contracts.CreateSandboxParams{
		CloneURL:        "https://github.com/example/repo.git",
		Branch:          "main",
		Platform:        models.ProviderGitHub,
		BaseBranch:      "main",
		SandboxMetadata: map[string]string{"egress_policy": "deny_all"},
	})
	if err != nil {
		t.Fatalf("CreateSandboxWithRepo: %v", err)
	}
	if len(capturedDenyOut) != 1 || capturedDenyOut[0] != "0.0.0.0/0" {
		t.Fatalf("expected denyOut=[0.0.0.0/0] for egress_policy=deny_all, got %v", capturedDenyOut)
	}
}
