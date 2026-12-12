package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/review/artifacts"
	"github.com/scandrix/backend/internal/review/gates"
	"github.com/scandrix/backend/pkg/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMCP_OAuthScopesAndArtifactGateTools(t *testing.T) {
	handler, authSvc := newAuthenticatedMCPHandler(t)
	wsID := uuid.New()

	callTool := func(role models.UserRole, scopeHeader, name string, args map[string]any) *httptest.ResponseRecorder {
		paramsBytes, _ := json.Marshal(map[string]any{
			"name":      name,
			"arguments": args,
		})
		bodyBytes, _ := json.Marshal(JSONRPCRequest{
			JSONRPC: "2.0",
			ID:      1,
			Method:  "tools/call",
			Params:  paramsBytes,
		})
		req := authedRequestForWorkspace(t, http.MethodPost, "/mcp", bytes.NewReader(bodyBytes), authSvc, wsID, role)
		if scopeHeader != "" {
			req.Header.Set("X-MCP-Scopes", scopeHeader)
		}
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		return rr
	}

	// 1. Viewer (mcp:read only) calling mcp:write tool drixy_generate_artifacts -> 403 Forbidden
	rrForbiddenRole := callTool(models.RoleViewer, "", "drixy_generate_artifacts", map[string]any{
		"diff": "--- a/x.go\n+++ b/x.go\n@@ -1 +1 @@\n+func Hello() {}\n",
	})
	assert.Equal(t, http.StatusForbidden, rrForbiddenRole.Code)

	// 2. Owner with narrow explicit OAuth header X-MCP-Scopes: mcp:read -> 403 Forbidden on write tool
	rrForbiddenScope := callTool(models.RoleOwner, "mcp:read", "drixy_generate_artifacts", map[string]any{
		"diff": "--- a/x.go\n+++ b/x.go\n@@ -1 +1 @@\n+func Hello() {}\n",
	})
	assert.Equal(t, http.StatusForbidden, rrForbiddenScope.Code)

	// 3. Viewer / mcp:read CAN call drixy_gate_status -> 200 OK
	rrGate := callTool(models.RoleViewer, "mcp:read", "drixy_gate_status", map[string]any{
		"criticalCount": 1,
		"mode":          "enforce",
	})
	require.Equal(t, http.StatusOK, rrGate.Code, rrGate.Body.String())
	assert.Contains(t, rrGate.Body.String(), `"overallStatus":"fail"`)

	// 4. Member with mcp:write succeeds on drixy_generate_artifacts -> 200 OK with sequenceDiagram & docstringAnalysis
	rrArt := callTool(models.RoleMember, "mcp:write", "drixy_generate_artifacts", map[string]any{
		"diff": "diff --git a/pkg/service.go b/pkg/service.go\n--- a/pkg/service.go\n+++ b/pkg/service.go\n@@ -1,2 +1,4 @@\n package pkg\n+func ProcessOrder() bool {\n+\treturn true\n+}\n",
	})
	require.Equal(t, http.StatusOK, rrArt.Code, rrArt.Body.String())
	assert.Contains(t, rrArt.Body.String(), "sequenceDiagram")
	assert.Contains(t, rrArt.Body.String(), "ProcessOrder")
}

func TestMCP_LiveGateAndArtifactDBQueries(t *testing.T) {
	t.Setenv("SCANDRIX_MCP_SERVER_ENABLED", "true")
	srv := NewServer()
	gateStore := gates.NewMemGateStore()
	artStore := artifacts.NewMemArtifactStore()
	srv.WithLiveStores(gateStore, artStore)

	wsID := uuid.New()
	require.NoError(t, gateStore.SaveGateEvaluations(context.Background(), wsID, []gates.GateCheckResult{
		{
			ID:          uuid.New(),
			WorkspaceID: wsID,
			RepoID:      "repo-9",
			PullNumber:  44,
			HeadSHA:     "sha44",
			GateName:    "severity_threshold",
			Mode:        gates.ModeEnforce,
			Status:      gates.StatusPass,
			Reason:      "persisted gate clean",
			EvaluatedAt: time.Now().UTC(),
		},
	}))
	_, err := artStore.SaveArtifact(context.Background(), artifacts.ReviewArtifact{
		WorkspaceID:  wsID,
		RepositoryID: "repo-9",
		PullNumber:   44,
		Kind:         artifacts.KindSequenceDiagram,
		Content:      "sequenceDiagram\nA->>B: persisted\n",
	})
	require.NoError(t, err)

	handler, authSvc := newAuthenticatedMCPHandler(t)
	_ = handler
	// Mount srv explicitly with stores
	t.Setenv("SCANDRIX_MCP_SERVER_ENABLED", "true")
	liveHandler := NewHTTPServer(srv, authSvc)

	callLive := func(name string) *httptest.ResponseRecorder {
		paramsBytes, _ := json.Marshal(map[string]any{
			"name": name,
			"arguments": map[string]any{
				"repositoryId": "repo-9",
				"pullNumber":   44,
			},
		})
		bodyBytes, _ := json.Marshal(JSONRPCRequest{
			JSONRPC: "2.0",
			ID:      99,
			Method:  "tools/call",
			Params:  paramsBytes,
		})
		req := authedRequestForWorkspace(t, http.MethodPost, "/mcp", bytes.NewReader(bodyBytes), authSvc, wsID, models.RoleAdmin)
		rr := httptest.NewRecorder()
		liveHandler.ServeHTTP(rr, req)
		return rr
	}

	rrG := callLive("drixy_gate_status")
	require.Equal(t, http.StatusOK, rrG.Code)
	assert.Contains(t, rrG.Body.String(), "persisted gate clean")
	assert.Contains(t, rrG.Body.String(), `"source":"database"`)

	rrA := callLive("drixy_generate_artifacts")
	require.Equal(t, http.StatusOK, rrA.Code)
	assert.Contains(t, rrA.Body.String(), "persisted")
	assert.Contains(t, rrA.Body.String(), `"source":"database"`)
}
