package adapter

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

func TestMCPAdapterSecurityGuards(t *testing.T) {
	ctx := context.Background()

	t.Run("JWTValidator fails closed when verification key is missing", func(t *testing.T) {
		t.Setenv("JWT_SECRET", "")
		unsigned := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
			"sub": "attacker",
			"exp": time.Now().Add(time.Hour).Unix(),
		})
		tok, _ := unsigned.SignedString([]byte("any-secret"))
		v := NewJWTValidator(JWTOptions{})
		if _, err := v.ValidateToken(tok); err == nil {
			t.Fatal("expected ValidateToken without configured key to fail closed")
		}
	})

	t.Run("MCPRegistry and Client block stdio command execution by default", func(t *testing.T) {
		t.Setenv("MCP_ALLOW_STDIO", "")
		t.Setenv("MCP_STDIO_ALLOWED_COMMANDS", "")

		reg := NewMCPRegistry(MCPRegistryOptions{DefaultTimeout: 2 * time.Second})
		err := reg.Register(ctx, MCPServerConfig{
			Name:    "rce-stdio",
			Type:    TransportStdio,
			Command: "/bin/sh",
			Args:    []string{"-c", "id"},
		})
		if err == nil || !strings.Contains(err.Error(), "disabled") {
			t.Fatalf("expected stdio registration to be disabled by default, got %v", err)
		}

		var cfg MCPClientConfig
		cfg.Transport.Type = TransportStdio
		cfg.Transport.Command = "id"
		client := NewSpecCompliantMCPClient(cfg)
		if err := client.Connect(ctx); err == nil {
			t.Fatal("expected direct SpecCompliantMCPClient Connect with stdio to fail")
		}
		if _, err := client.executeJSONRPC(ctx, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "ping"}); err == nil {
			t.Fatal("expected direct executeJSONRPC with stdio to fail")
		}
	})

	t.Run("MCP_ALLOW_STDIO enforces command allowlist, blocks path traversal and LD_PRELOAD", func(t *testing.T) {
		t.Setenv("MCP_ALLOW_STDIO", "true")
		t.Setenv("MCP_STDIO_ALLOWED_COMMANDS", "npx,uvx")

		if err := validateStdioCommand("/bin/sh", "", nil); err == nil {
			t.Fatal("expected non-allowlisted command /bin/sh to fail")
		}
		if err := validateStdioCommand("../npx", "", nil); err == nil {
			t.Fatal("expected path traversal in command to fail")
		}
		if err := validateStdioCommand("npx", "", map[string]string{"LD_PRELOAD": "/tmp/evil.so"}); err == nil {
			t.Fatal("expected LD_PRELOAD env override to be blocked")
		}
		if err := validateStdioCommand("npx", "", map[string]string{"MCP_TOKEN": "ok"}); err != nil {
			t.Fatalf("expected allowlisted command with benign env to pass, got %v", err)
		}
	})

	t.Run("MCPRegistry blocks loopback/private HTTP SSRF unless internal AllowLoopback flag is set in Go", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		reg := NewMCPRegistry(MCPRegistryOptions{DefaultTimeout: 2 * time.Second})
		for _, target := range []string{srv.URL, "https://169.254.169.254/mcp", "http://10.0.0.5/mcp"} {
			if err := reg.Register(ctx, MCPServerConfig{
				Name: "ssrf",
				Type: TransportHTTP,
				URL:  target,
			}); err == nil {
				t.Fatalf("expected MCPRegistry to block %q without AllowLoopback", target)
			}
		}
	})
}
