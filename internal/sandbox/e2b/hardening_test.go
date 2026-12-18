package e2b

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

	sandbox "github.com/scandrix/backend/internal/sandbox/contracts"
)

func connectFrame(flags byte, payload any) []byte {
	b, _ := json.Marshal(payload)
	out := make([]byte, 5+len(b))
	out[0] = flags
	binary.BigEndian.PutUint32(out[1:5], uint32(len(b)))
	copy(out[5:], b)
	return out
}

func decodeConnectCmd(r *http.Request) string {
	raw, err := io.ReadAll(r.Body)
	if err != nil || len(raw) < 5 {
		return ""
	}
	ln := int(binary.BigEndian.Uint32(raw[1:5]))
	if 5+ln > len(raw) {
		return ""
	}
	var req struct {
		Process struct {
			Args []string `json:"args"`
		} `json:"process"`
	}
	if err := json.Unmarshal(raw[5:5+ln], &req); err != nil || len(req.Process.Args) < 2 {
		return ""
	}
	return req.Process.Args[1]
}

func TestMicroVMSandbox_BlocksProdBypassWithAllowUnsandboxedEnv(t *testing.T) {
	for _, envVal := range []string{"production", "staging"} {
		t.Run(envVal, func(t *testing.T) {
			t.Setenv("ENVIRONMENT", envVal)
			t.Setenv("APP_ENV", envVal)
			t.Setenv("ALLOW_UNSANDBOXED_COMMAND_EXECUTION", "true")

			sb := NewMicroVMSandbox("", "", 5*time.Minute)
			_, err := sb.Run(context.Background(), "echo hello", nil, 5*time.Second)
			if err == nil {
				t.Fatalf("expected Run without APIKey to fail closed in %s even when ALLOW_UNSANDBOXED_COMMAND_EXECUTION=true", envVal)
			}
		})
	}
}

func TestSetupProxy_UsesConfigFileNotCmdlinePassword(t *testing.T) {
	var recordedCmds []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recordedCmds = append(recordedCmds, decodeConnectCmd(r))
		w.Header().Set("Content-Type", "application/connect+json")
		_, _ = w.Write(connectFrame(0x00, map[string]any{
			"event": map[string]any{
				"end": map[string]any{"exited": true, "status": "exit status 0"},
			},
		}))
		_, _ = w.Write(connectFrame(0x02, map[string]any{}))
	}))
	defer srv.Close()

	sb := NewMicroVMSandbox("test-key", srv.URL, 5*time.Minute)
	sb.envdAccessToken = "test-envd-token"
	err := sb.setupProxy(context.Background(), Config{
		ProxyHost:     "proxy.internal",
		ProxyPort:     "8388",
		ProxyPassword: "super-secret-password",
		ProxyMethod:   "aes-256-gcm",
	})
	if err != nil {
		t.Fatalf("setupProxy failed: %v", err)
	}
	if len(recordedCmds) != 1 {
		t.Fatalf("expected 1 command invocation, got %d", len(recordedCmds))
	}
	cmd := recordedCmds[0]
	for _, want := range []string{"umask 077", "mktemp /tmp/ss-XXXXXX.json", "chmod 600", `sslocal -c "$CFG_FILE" -d`, `trap 'rm -f "$CFG_FILE"' EXIT`} {
		if !strings.Contains(cmd, want) {
			t.Errorf("setupProxy command missing %q: %s", want, cmd)
		}
	}
	if strings.Contains(cmd, "ss-local") || strings.Contains(cmd, " -k ") {
		t.Errorf("setupProxy command must invoke sslocal -c and never expose -k secret on cmdline: %s", cmd)
	}

	// Reject out-of-range or injected ports.
	for _, badPort := range []string{"0", "65536", "8388;id", "abc"} {
		if err := sb.setupProxy(context.Background(), Config{
			ProxyHost:     "proxy.internal",
			ProxyPort:     badPort,
			ProxyPassword: "pw",
		}); err == nil {
			t.Errorf("expected setupProxy to reject invalid port %q", badPort)
		}
	}
}

func TestCloneRepository_FailsClosedOnPatchError(t *testing.T) {
	call := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		call++
		w.Header().Set("Content-Type", "application/connect+json")
		endEvent := map[string]any{"exited": true, "status": "exit status 0"}
		if call == 2 {
			endEvent = map[string]any{
				"exited":   true,
				"exitCode": 1,
				"status":   "exit status 1",
				"error":    "corrupt patch",
			}
		}
		_, _ = w.Write(connectFrame(0x00, map[string]any{
			"event": map[string]any{"end": endEvent},
		}))
		_, _ = w.Write(connectFrame(0x02, map[string]any{}))
	}))
	defer srv.Close()

	sb := NewMicroVMSandbox("test-key", srv.URL, 5*time.Minute)
	sb.envdAccessToken = "test-envd-token"
	err := sb.cloneRepository(context.Background(), sandbox.CreateSandboxParams{
		CloneURL:    "https://github.com/acme/repo.git",
		Branch:      "main",
		UnifiedDiff: "diff --git a/x b/x\n",
	})
	if err == nil || call != 2 {
		t.Fatalf("expected cloneRepository to fail closed after patch step (call=%d): err=%v", call, err)
	}
}

func TestParseConnectProcessStream_HandlesExitStderrAndErrors(t *testing.T) {
	raw := append(
		connectFrame(0x00, map[string]any{
			"event": map[string]any{
				"data": map[string]any{
					"stdout": base64.StdEncoding.EncodeToString([]byte("out-1\n")),
					"stderr": base64.StdEncoding.EncodeToString([]byte("err-1\n")),
				},
			},
		}),
		connectFrame(0x00, map[string]any{
			"event": map[string]any{
				"end": map[string]any{"exited": true, "exitCode": 7, "status": "exit status 7"},
			},
		})...,
	)
	raw = append(raw, connectFrame(0x02, map[string]any{})...)

	res, err := parseConnectProcessStream(raw, time.Now())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.ExitCode != 7 || res.Stdout != "out-1\n" || res.Stderr != "err-1\n" {
		t.Fatalf("unexpected parsed result: %+v", res)
	}

	errStream := connectFrame(0x02, map[string]any{
		"error": map[string]any{
			"code":    "deadline_exceeded",
			"message": "command timed out",
		},
	})
	resTO, errTO := parseConnectProcessStream(errStream, time.Now())
	if errTO == nil || resTO == nil || !resTO.TimedOut {
		t.Fatalf("expected TimedOut=true and error on deadline_exceeded trailer, got res=%+v err=%v", resTO, errTO)
	}
}

func TestResolveEnvdStartURL(t *testing.T) {
	gotProd := resolveEnvdStartURL("https://api.e2b.dev", "e2b.dev", "sbx-123")
	wantProd := "https://49983-sbx-123.e2b.dev/process.Process/Start"
	if gotProd != wantProd {
		t.Fatalf("prod envd URL = %q, want %q", gotProd, wantProd)
	}

	gotLoop := resolveEnvdStartURL("http://127.0.0.1:54321", "e2b.dev", "sbx-123")
	wantLoop := "http://127.0.0.1:54321/process.Process/Start"
	if gotLoop != wantLoop {
		t.Fatalf("loopback envd URL = %q, want %q", gotLoop, wantLoop)
	}
}
