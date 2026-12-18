package e2b_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/scandrix/backend/internal/sandbox/contracts"
	"github.com/scandrix/backend/internal/sandbox/e2b"
	"github.com/scandrix/backend/pkg/models"
)

func TestE2BProvider_CreateSandboxWithRepo_OpaqueArchiveSkipsGitClone(t *testing.T) {
	var ranCommands []string
	var sawGitClone bool
	var exitCode2 bool

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/sandboxes":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"sandboxID":       "sbx-opaque-1",
				"domain":          "e2b.dev",
				"envdAccessToken": "tok-opaque",
			})
		case r.Method == http.MethodPost && r.URL.Path == "/process.Process/Start":
			_, args, _ := decodeTestConnectRequest(t, r.Body)
			cmdLine := strings.Join(args, " ")
			ranCommands = append(ranCommands, cmdLine)
			if strings.Contains(cmdLine, "git clone") || strings.Contains(cmdLine, "GIT_AUTH_HEADER") {
				sawGitClone = true
			}
			w.Header().Set("Content-Type", "application/connect+json")
			if strings.Contains(cmdLine, "pos_ctrl") {
				_, _ = w.Write(encodeTestConnectFrame(0x00, map[string]any{
					"event": map[string]any{
						"data": map[string]any{
							"stdout": base64.StdEncoding.EncodeToString([]byte("pos_ctrl rc=0 http=200\nipv4 rc=28 http=000\ndns_https rc=6 http=000\nipv6 rc=7 http=000\n")),
						},
					},
				}))
			}
			code := 0
			status := "exit status 0"
			if exitCode2 && strings.Contains(cmdLine, "scandrix-unpack") {
				code = 2
				status = "exit status 2"
			}
			_, _ = w.Write(encodeTestConnectFrame(0x00, map[string]any{
				"event": map[string]any{"end": map[string]any{"exited": true, "exitCode": code, "status": status}},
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

	sbx, err := provider.CreateSandboxWithRepo(context.Background(), contracts.CreateSandboxParams{
		Platform:      models.ProviderGitHub,
		PRNumber:      42,
		BaseBranch:    "main",
		OpaqueArchive: []byte{0x1f, 0x8b, 0x08, 0x00, 0x01, 0x02},
	})
	if err != nil {
		t.Fatalf("CreateSandboxWithRepo with OpaqueArchive failed: %v", err)
	}
	if sbx == nil {
		t.Fatal("expected non-nil sandbox instance")
	}
	if sawGitClone {
		t.Fatalf("security violation: VM ran git clone or received GIT_AUTH_HEADER during opaque extract: %v", ranCommands)
	}
	var sawUnpack bool
	for _, cmd := range ranCommands {
		if strings.Contains(cmd, "scandrix-unpack -dest") {
			sawUnpack = true
		}
	}
	if !sawUnpack {
		t.Fatalf("expected ExtractArchiveOpaque to invoke scandrix-unpack, commands=%v", ranCommands)
	}

	// Verify exit code 2 from scandrix-unpack cleans up VM and maps cleanly to ErrArchiveTooLarge.
	exitCode2 = true
	_, err = provider.CreateSandboxWithRepo(context.Background(), contracts.CreateSandboxParams{
		Platform:      models.ProviderGitHub,
		PRNumber:      43,
		BaseBranch:    "main",
		OpaqueArchive: []byte{0x1f, 0x8b, 0x08, 0x00},
	})
	if !errors.Is(err, contracts.ErrArchiveTooLarge) {
		t.Fatalf("expected ErrArchiveTooLarge on exit status 2, got %v", err)
	}
}
