package controllers_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/api/controllers"
	"github.com/scandrix/backend/internal/api/dtos"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/pkg/models"
)

func TestIntegrationControllerPMAndSCMRoutes(t *testing.T) {
	ctrl := controllers.NewIntegrationController(nil)
	wsID := uuid.New()
	repoID := uuid.New()

	router := ctrl.Routes()

	// 1. Test List Integrations (nil repo fallback)
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	ctx := context.WithValue(req.Context(), auth.WorkspaceContextKey, wsID)
	req = req.WithContext(ctx)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK for list integrations, got: %d", rec.Code)
	}

	// 2. Test Connect PM Integration (Jira)
	connectBody, _ := json.Marshal(dtos.ConnectPMRequest{
		Platform: "jira",
		BaseURL:  "https://acme.atlassian.net",
		APIToken: "jira_token_123",
		Email:    "dev@acme.com",
	})
	req = httptest.NewRequest(http.MethodPost, "/pm/connect", bytes.NewReader(connectBody))
	req = req.WithContext(ctx)

	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	// Since repo is nil, handler fails safely with 500
	if rec.Code != http.StatusInternalServerError && rec.Code != http.StatusCreated {
		t.Fatalf("unexpected code for connect pm: %d", rec.Code)
	}

	// 3. Test Auto Ticket Config Get
	req = httptest.NewRequest(http.MethodGet, "/pm/auto-ticket?repo_id="+repoID.String(), nil)
	req = req.WithContext(ctx)

	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK for get auto ticket config, got: %d", rec.Code)
	}
}

type mockPMRepo struct {
	conns    map[models.SCMProvider]models.IntegrationConnection
	params   map[string][]byte
	autoCfg  *database.PMAutoTicketConfig
}

func newMockPMRepo() *mockPMRepo {
	return &mockPMRepo{
		conns:  make(map[models.SCMProvider]models.IntegrationConnection),
		params: make(map[string][]byte),
	}
}

func (m *mockPMRepo) ListIntegrationConnections(_ context.Context, wsID uuid.UUID) ([]models.IntegrationConnection, error) {
	var out []models.IntegrationConnection
	for _, c := range m.conns {
		if c.WorkspaceID == wsID {
			out = append(out, c)
		}
	}
	return out, nil
}
func (m *mockPMRepo) UpsertIntegrationConnectionWithSecret(ctx context.Context, wsID uuid.UUID, provider models.SCMProvider, accountName, tokenPlain, _ string, isConnected bool, repoCount int) error {
	return m.UpsertIntegrationConnection(ctx, wsID, provider, accountName, tokenPlain, isConnected, repoCount)
}
func (m *mockPMRepo) UpsertIntegrationConnection(_ context.Context, wsID uuid.UUID, provider models.SCMProvider, accountName, tokenPlain string, isConnected bool, repoCount int) error {
	m.conns[provider] = models.IntegrationConnection{
		ID:             uuid.New(),
		WorkspaceID:    wsID,
		Provider:       provider,
		AccountName:    accountName,
		AccessTokenEnc: tokenPlain,
		IsConnected:    isConnected,
		RepoCount:      repoCount,
	}
	return nil
}
func (m *mockPMRepo) DeleteIntegrationConnection(_ context.Context, wsID uuid.UUID, provider models.SCMProvider) error {
	if c, ok := m.conns[provider]; ok && c.WorkspaceID == wsID {
		delete(m.conns, provider)
	}
	return nil
}
func (m *mockPMRepo) GetFindingByID(context.Context, uuid.UUID, uuid.UUID) (*models.CodeFinding, error) {
	return nil, nil
}
func (m *mockPMRepo) InsertFindingTicket(context.Context, uuid.UUID, uuid.UUID, string, string, string) error {
	return nil
}
func (m *mockPMRepo) GetTicketsForFinding(context.Context, uuid.UUID, uuid.UUID) ([]database.FindingTicketRecord, error) {
	return nil, nil
}
func (m *mockPMRepo) GetTicketsForReview(context.Context, uuid.UUID, uuid.UUID) ([]database.FindingTicketRecord, error) {
	return nil, nil
}
func (m *mockPMRepo) GetPMAutoTicketConfig(_ context.Context, _, _ uuid.UUID) (*database.PMAutoTicketConfig, error) {
	return m.autoCfg, nil
}
func (m *mockPMRepo) SetPMAutoTicketConfig(_ context.Context, cfg database.PMAutoTicketConfig) error {
	m.autoCfg = &cfg
	return nil
}
func (m *mockPMRepo) ListTrackedRepositories(context.Context, uuid.UUID) ([]models.TrackedRepository, error) {
	return nil, nil
}
func (m *mockPMRepo) GetOrganizationParameter(_ context.Context, wsID uuid.UUID, key string) (*models.OrganizationParameter, error) {
	raw, ok := m.params[wsID.String()+":"+key]
	if !ok {
		return nil, nil
	}
	return &models.OrganizationParameter{WorkspaceID: wsID, ConfigKey: key, ConfigValue: raw}, nil
}
func (m *mockPMRepo) SetOrganizationParameter(_ context.Context, wsID uuid.UUID, key string, val []byte, _ string) error {
	m.params[wsID.String()+":"+key] = append([]byte(nil), val...)
	return nil
}

func TestIntegrationController_PMConnectionsLifecycleAndSSRF(t *testing.T) {
	repo := newMockPMRepo()
	ctrl := controllers.NewIntegrationController(repo)
	router := ctrl.Routes()
	wsID := uuid.New()
	ctx := auth.WithWorkspaceContext(context.Background(), wsID)

	// 1. SSRF base_url must be blocked
	ssrfBody, _ := json.Marshal(dtos.ConnectPMRequest{
		Platform: "jira",
		BaseURL:  "http://127.0.0.1:8080",
		Email:    "dev@acme.com",
		APIToken: "jira-secret-token",
	})
	req := httptest.NewRequest(http.MethodPost, "/pm/connect", bytes.NewReader(ssrfBody)).WithContext(ctx)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for SSRF base_url, got %d: %s", rec.Code, rec.Body.String())
	}

	// 2. Connect Notion and Jira (metadata persisted, api_token never returned on GET /pm/connections)
	for _, payload := range []dtos.ConnectPMRequest{
		{Platform: "jira", BaseURL: "https://acme.atlassian.net", Email: "secops@acme.com", APIToken: "super-secret-jira-token"},
		{Platform: "notion", APIToken: "secret_notion_token_999"},
		{Platform: "azure_boards", Organization: "acme-eng", APIToken: "azdo-pat-888"},
	} {
		b, _ := json.Marshal(payload)
		cReq := httptest.NewRequest(http.MethodPost, "/pm/connect", bytes.NewReader(b)).WithContext(ctx)
		cRec := httptest.NewRecorder()
		router.ServeHTTP(cRec, cReq)
		if cRec.Code != http.StatusCreated {
			t.Fatalf("expected 201 for %s, got %d: %s", payload.Platform, cRec.Code, cRec.Body.String())
		}
	}

	listReq := httptest.NewRequest(http.MethodGet, "/pm/connections", nil).WithContext(ctx)
	listRec := httptest.NewRecorder()
	router.ServeHTTP(listRec, listReq)
	if listRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on GET /pm/connections, got %d: %s", listRec.Code, listRec.Body.String())
	}
	bodyStr := listRec.Body.String()
	if strings.Contains(bodyStr, "super-secret-jira-token") || strings.Contains(bodyStr, "secret_notion_token_999") || strings.Contains(bodyStr, "azdo-pat-888") {
		t.Fatalf("PM API tokens must never appear in GET /pm/connections response: %s", bodyStr)
	}
	if !strings.Contains(bodyStr, "https://acme.atlassian.net") || !strings.Contains(bodyStr, "secops@acme.com") || !strings.Contains(bodyStr, `"platform":"azureboards"`) || !strings.Contains(bodyStr, `"platform":"notion"`) {
		t.Fatalf("expected persisted metadata & normalized platforms, got: %s", bodyStr)
	}

	// 3. Disconnect Notion
	delReq := httptest.NewRequest(http.MethodDelete, "/pm/notion", nil).WithContext(ctx)
	delRec := httptest.NewRecorder()
	router.ServeHTTP(delRec, delReq)
	if delRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on DELETE /pm/notion, got %d: %s", delRec.Code, delRec.Body.String())
	}
	if _, stillExists := repo.conns[models.SCMProvider("notion")]; stillExists {
		t.Fatalf("expected notion connection deleted from repository")
	}
}
