package mcp_manager_test

import (
	"testing"

	"github.com/scandrix/backend/internal/mcp/manager/config"
)

func TestConfigDefaultsAndOverrides(t *testing.T) {
	// Clear higher-precedence env vars if inherited from developer shell / .env
	// so fallback keys under test are exercised deterministically.
	for _, k := range []string{
		"API_MCP_MANAGER_PORT",
		"API_MCP_MANAGER_ENCRYPTION_SECRET",
		"API_MCP_MANAGER_JWT_SECRET",
		"API_DOCS_ENABLED",
		"API_DOCS_BASIC_USER",
		"API_DOCS_BASIC_PASS",
		"SCANDRIX_SERVER_URL",
		"API_SCANDRIX_MCP_SERVER_URL",
	} {
		t.Setenv(k, "")
	}

	// Set custom environment variables
	t.Setenv("MCP_MANAGER_PORT", "4500")
	// AUDIT_REMEDIATION.md F-46: Load() no longer invents a DATABASE_URL. It
	// used to fall back to postgres://postgres:postgres@..., a superuser that
	// bypasses row-level security, so this test has to supply a real
	// least-privilege DSN of its own.
	t.Setenv("DATABASE_URL", "postgres://scandrix_runtime:test@127.0.0.1:5432/scandrix?sslmode=disable")
	testSecret := generateRandomTestKey()
	t.Setenv("MCP_MANAGER_SECRET", testSecret)
	t.Setenv("JWT_SECRET", generateRandomTestKey())
	t.Setenv("API_MCP_MANAGER_CORS_ORIGINS", "http://localhost:3000, https://app.scandrix.io")
	t.Setenv("API_DOCS_ENABLED", "true")
	t.Setenv("MCP_DOCS_USER", "secureuser")
	t.Setenv("MCP_DOCS_PASSWORD", "securepass")
	t.Setenv("SCANDRIX_MCP_SERVER_URL", "https://custom-mcp.scandrix.io")

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("failed loading config: %v", err)
	}

	if cfg.Port != 4500 {
		t.Errorf("expected port 4500, got %d", cfg.Port)
	}
	if cfg.EncryptionSecret != testSecret {
		t.Errorf("expected custom encryption secret, got %s", cfg.EncryptionSecret)
	}
	if len(cfg.CORSOrigins) != 2 || cfg.CORSOrigins[0] != "http://localhost:3000" {
		t.Errorf("CORS origins not parsed properly: %v", cfg.CORSOrigins)
	}
	if !cfg.DocsEnabled || cfg.DocsUser != "secureuser" || cfg.DocsPass != "securepass" {
		t.Errorf("docs auth configuration mismatch: enabled=%v user=%s", cfg.DocsEnabled, cfg.DocsUser)
	}
	if cfg.ServerBaseURL != "https://custom-mcp.scandrix.io" {
		t.Errorf("expected serverBaseURL https://custom-mcp.scandrix.io, got %s", cfg.ServerBaseURL)
	}
}
