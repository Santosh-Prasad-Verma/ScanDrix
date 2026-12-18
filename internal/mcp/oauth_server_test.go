package mcp

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/pkg/models"
)

func TestFilterAllowedMCPScopes_ZeroScopeFailClosed(t *testing.T) {
	if got := filterAllowedMCPScopes([]string{"unknown:admin", "superuser"}); len(got) != 0 {
		t.Fatalf("expected zero valid scopes for unknown scopes, got %v", got)
	}
	want := []string{"triage:read", "verify:read"}
	if got := filterAllowedMCPScopes([]string{"triage:read", "evil:write", "verify:read", "triage:read"}); !reflect.DeepEqual(got, want) {
		t.Fatalf("expected %v, got %v", want, got)
	}
}

func TestHTTPServer_EnforcesJWTScopesWithoutHeaderAndServesDiscovery(t *testing.T) {
	t.Setenv("SCANDRIX_MCP_SERVER_ENABLED", "true")
	authSvc := auth.NewAuthenticator("test-jwt-secret-key-at-least-32-chars")
	handler := NewHTTPServer(NewServer(), authSvc)

	tok, err := authSvc.GenerateTokenWithScopes(uuid.New(), uuid.New(), models.RoleOwner, "user@example.com", []string{"triage:read"})
	if err != nil {
		t.Fatalf("GenerateTokenWithScopes failed: %v", err)
	}

	// Read-only triage:read JWT cannot invoke write tool drixy_generate_artifacts even if X-MCP-Scopes is omitted.
	reqWrite := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader([]byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"drixy_generate_artifacts","arguments":{"diff":""}}}`)))
	reqWrite.Header.Set("Authorization", "Bearer "+tok)
	reqWrite.Header.Set("Content-Type", "application/json")
	recWrite := httptest.NewRecorder()
	handler.ServeHTTP(recWrite, reqWrite)
	if recWrite.Code != http.StatusForbidden {
		t.Fatalf("expected 403 Forbidden for write tool with triage:read JWT, got %d body=%s", recWrite.Code, recWrite.Body.String())
	}

	// Allowed scope succeeds cleanly.
	reqRead := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader([]byte(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"list_triage_prs","arguments":{}}}`)))
	reqRead.Header.Set("Authorization", "Bearer "+tok)
	reqRead.Header.Set("Content-Type", "application/json")
	recRead := httptest.NewRecorder()
	handler.ServeHTTP(recRead, reqRead)
	if recRead.Code != http.StatusOK {
		t.Fatalf("expected 200 OK for list_triage_prs with triage:read JWT, got %d body=%s", recRead.Code, recRead.Body.String())
	}

	// RFC 8414 metadata discovery
	oauthSrv := NewOAuthServer(nil, authSvc, "https://api.scandrix.dev")
	discReq := httptest.NewRequest(http.MethodGet, "/.well-known/oauth-authorization-server", nil)
	discRec := httptest.NewRecorder()
	oauthSrv.HandleAuthorizationServerMetadata(discRec, discReq)
	if discRec.Code != http.StatusOK || !bytes.Contains(discRec.Body.Bytes(), []byte(`"S256"`)) {
		t.Fatalf("expected valid RFC 8414 metadata, got %d %s", discRec.Code, discRec.Body.String())
	}
}
