package e2b_test

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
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
			if _, hasMeta := body["metadata"]; hasMeta {
				t.Errorf("expected metadata to be omitted when nil, got %v", body["metadata"])
			}
			if netMap, ok := body["network"].(map[string]any); ok {
				if denyOut, ok := netMap["denyOut"].([]any); ok && len(denyOut) >= 6 {
					sawNetworkDenyOut = true
				}
			}

			createdSandboxID = "sbx-998877"
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"sandboxID":       createdSandboxID,
				"domain":          "e2b.dev",
				"envdAccessToken": "token-test-secret",
				"envdVersion":     "0.12.1",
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

			w.Header().Set("Content-Type", "application/connect+json")
			_, _ = w.Write(encodeTestConnectFrame(0x00, map[string]any{
				"event": map[string]any{
					"data": map[string]any{
						"stdout": base64.StdEncoding.EncodeToString([]byte("e2b remote output")),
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
