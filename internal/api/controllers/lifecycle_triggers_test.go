package controllers

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/auth/mailer"
	"github.com/scandrix/backend/internal/codeanalysis/graph"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/pkg/models"
)

type stubSSOTriggerRepo struct {
	existing *models.SSOConfig
	owner    string
	wsName   string
}

func (r *stubSSOTriggerRepo) GetSSOConfig(_ context.Context, _ uuid.UUID) (*models.SSOConfig, error) {
	return r.existing, nil
}

func (r *stubSSOTriggerRepo) UpsertSSOConfig(_ context.Context, cfg models.SSOConfig) (models.SSOConfig, bool, error) {
	cfg.ID = uuid.New()
	return cfg, false, nil
}

func (r *stubSSOTriggerRepo) GetWorkspaceByID(_ context.Context, id uuid.UUID) (*models.Workspace, error) {
	return &models.Workspace{ID: id, Name: r.wsName}, nil
}

func (r *stubSSOTriggerRepo) GetWorkspaceOwner(_ context.Context, _ uuid.UUID) (string, string, error) {
	return r.owner, "Workspace Owner", nil
}

type stubTeamTriggerRepo struct {
	userRecord *database.UserRecord
	wsName     string
}

func (r *stubTeamTriggerRepo) CreateTeam(context.Context, uuid.UUID, string, string) (*models.Team, error) {
	return nil, nil
}
func (r *stubTeamTriggerRepo) ListTeams(context.Context, uuid.UUID) ([]models.Team, error) {
	return nil, nil
}
func (r *stubTeamTriggerRepo) ListTeamMembers(context.Context, uuid.UUID, uuid.UUID) ([]models.TeamMember, error) {
	return nil, nil
}
func (r *stubTeamTriggerRepo) GetUserByEmail(context.Context, string) (*database.UserRecord, error) {
	return r.userRecord, nil
}
func (r *stubTeamTriggerRepo) GetUserByID(context.Context, uuid.UUID) (*database.UserRecord, error) {
	return r.userRecord, nil
}
func (r *stubTeamTriggerRepo) AddTeamMember(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, string, string) error {
	return nil
}
func (r *stubTeamTriggerRepo) RemoveTeamMember(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) error {
	return nil
}
func (r *stubTeamTriggerRepo) UpdateTeamMemberRole(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, string) error {
	return nil
}
func (r *stubTeamTriggerRepo) ListAPIKeys(context.Context, uuid.UUID) ([]*models.TeamCLIKey, error) {
	return nil, nil
}
func (r *stubTeamTriggerRepo) SaveAPIKey(context.Context, uuid.UUID, uuid.UUID, string, string, string, *time.Time) error {
	return nil
}
func (r *stubTeamTriggerRepo) RevokeAPIKey(context.Context, uuid.UUID, uuid.UUID) error { return nil }
func (r *stubTeamTriggerRepo) GetWorkspaceByID(_ context.Context, id uuid.UUID) (*models.Workspace, error) {
	return &models.Workspace{ID: id, Name: r.wsName}, nil
}

type stubCodeDisconnectRepo struct {
	conn   *models.IntegrationConnection
	owner  string
	wsName string
}

func (r *stubCodeDisconnectRepo) ListTrackedRepositories(context.Context, uuid.UUID) ([]models.TrackedRepository, error) {
	return nil, nil
}
func (r *stubCodeDisconnectRepo) GetIntegrationConnection(context.Context, uuid.UUID, models.SCMProvider) (*models.IntegrationConnection, error) {
	return r.conn, nil
}
func (r *stubCodeDisconnectRepo) GetIntegrationConnectionByID(context.Context, uuid.UUID, uuid.UUID) (*models.IntegrationConnection, error) {
	return r.conn, nil
}
func (r *stubCodeDisconnectRepo) TrackRepository(context.Context, uuid.UUID, models.SCMProvider, string, string, string) (*models.TrackedRepository, error) {
	return nil, nil
}
func (r *stubCodeDisconnectRepo) UpdateIntegrationRepoCount(context.Context, uuid.UUID, int) error {
	return nil
}
func (r *stubCodeDisconnectRepo) UpsertIntegrationConnection(context.Context, uuid.UUID, models.SCMProvider, string, string, bool, int) error {
	return nil
}
func (r *stubCodeDisconnectRepo) DeleteIntegrationConnection(context.Context, uuid.UUID, models.SCMProvider) error {
	return nil
}
func (r *stubCodeDisconnectRepo) UntrackAllRepositories(context.Context, uuid.UUID, models.SCMProvider) error {
	return nil
}
func (r *stubCodeDisconnectRepo) SetWebhookSecretForRepo(context.Context, uuid.UUID, string, string, string) error {
	return nil
}
func (r *stubCodeDisconnectRepo) InsertAuditLog(context.Context, uuid.UUID, string, string, string, string, string, string, []byte) error {
	return nil
}
func (r *stubCodeDisconnectRepo) GetASTNodesByRepository(context.Context, uuid.UUID, uuid.UUID) ([]graph.ASTNode, error) {
	return nil, nil
}
func (r *stubCodeDisconnectRepo) GetWorkspaceByID(_ context.Context, id uuid.UUID) (*models.Workspace, error) {
	return &models.Workspace{ID: id, Name: r.wsName}, nil
}
func (r *stubCodeDisconnectRepo) GetWorkspaceOwner(_ context.Context, _ uuid.UUID) (string, string, error) {
	return r.owner, "Workspace Owner", nil
}

type stubOrgDeleteRepo struct {
	wsName string
	owner  string
}

func (r *stubOrgDeleteRepo) GetWorkspaceByID(_ context.Context, id uuid.UUID) (*models.Workspace, error) {
	return &models.Workspace{ID: id, Name: r.wsName}, nil
}
func (r *stubOrgDeleteRepo) ListWorkspacesForUser(context.Context, string) ([]models.Workspace, error) {
	return nil, nil
}
func (r *stubOrgDeleteRepo) DeleteWorkspace(context.Context, uuid.UUID, uuid.UUID) error {
	return nil
}
func (r *stubOrgDeleteRepo) GetWorkspaceOwner(_ context.Context, _ uuid.UUID) (string, string, error) {
	return r.owner, "Workspace Owner", nil
}

func withAuthCtx(req *http.Request, wsID, actorID uuid.UUID, actorEmail string) *http.Request {
	ctx := context.WithValue(req.Context(), auth.WorkspaceContextKey, wsID)
	ctx = context.WithValue(ctx, auth.AccountContextKey, &models.AccountProfile{
		ID:          actorID,
		WorkspaceID: wsID,
		Email:       actorEmail,
		Role:        models.RoleOwner,
	})
	return req.WithContext(ctx)
}

func TestLifecycleControllerEmailTriggers(t *testing.T) {
	wsID := uuid.New()
	actorID := uuid.New()

	t.Run("SSO status transition sends sso_status_changed email", func(t *testing.T) {
		noop := mailer.NewNoopSender()
		repo := &stubSSOTriggerRepo{
			existing: &models.SSOConfig{WorkspaceID: wsID, Protocol: models.SSOProtocolOIDC, Active: false},
			owner:    "sec-owner@acme.dev",
			wsName:   "Acme Security",
		}
		ctrl := NewSSOConfigController(nil, repo).WithMailer(noop, "https://app.scandrix.dev")
		body, _ := json.Marshal(map[string]any{
			"protocol": "OIDC",
			"active":   true,
			"domains":  []string{"acme.dev"},
			"providerConfig": map[string]any{
				"idpIssuer":    "https://idp.acme.dev",
				"clientId":     "client-1",
				"authorizeUrl": "https://idp.acme.dev/auth",
				"tokenUrl":     "https://idp.acme.dev/token",
			},
		})
		req := withAuthCtx(httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body)), wsID, actorID, "admin@acme.dev")
		rr := httptest.NewRecorder()
		ctrl.handleCreateOrUpdateSSOConfig(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200 OK, got %d: %s", rr.Code, rr.Body.String())
		}
		if noop.LastLifecycleAction != "sso_status_changed" || noop.LastRecipient != "sec-owner@acme.dev" {
			t.Fatalf("unexpected SSO email trigger: action=%q recipient=%q", noop.LastLifecycleAction, noop.LastRecipient)
		}
	})

	t.Run("Team role update & member removal send role_or_membership_changed email", func(t *testing.T) {
		noop := mailer.NewNoopSender()
		targetID := uuid.New()
		teamID := uuid.New()
		repo := &stubTeamTriggerRepo{
			userRecord: &database.UserRecord{UUID: targetID, Email: "dev@acme.dev"},
			wsName:     "Acme Eng",
		}
		ctrl := NewTeamController(repo).WithMailer(noop, "https://app.scandrix.dev")

		rctx := chi.NewRouteContext()
		rctx.URLParams.Add("id", teamID.String())
		rctx.URLParams.Add("userId", targetID.String())

		patchReq := withAuthCtx(
			httptest.NewRequest(http.MethodPatch, "/", bytes.NewBufferString(`{"role":"admin"}`)),
			wsID, actorID, "owner@acme.dev",
		)
		patchReq = patchReq.WithContext(context.WithValue(patchReq.Context(), chi.RouteCtxKey, rctx))
		rr := httptest.NewRecorder()
		ctrl.handleUpdateTeamMemberRole(rr, patchReq)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200 on role update, got %d: %s", rr.Code, rr.Body.String())
		}
		if noop.LastLifecycleAction != "role_or_membership_changed" || noop.LastRecipient != "dev@acme.dev" {
			t.Fatalf("unexpected role email trigger: action=%q recipient=%q", noop.LastLifecycleAction, noop.LastRecipient)
		}

		noop2 := mailer.NewNoopSender()
		ctrl.WithMailer(noop2, "https://app.scandrix.dev")
		delReq := withAuthCtx(
			httptest.NewRequest(http.MethodDelete, "/", nil),
			wsID, actorID, "owner@acme.dev",
		)
		delReq = delReq.WithContext(context.WithValue(delReq.Context(), chi.RouteCtxKey, rctx))
		delRR := httptest.NewRecorder()
		ctrl.handleRemoveTeamMember(delRR, delReq)
		if delRR.Code != http.StatusNoContent {
			t.Fatalf("expected 204 on remove member, got %d: %s", delRR.Code, delRR.Body.String())
		}
		if noop2.LastLifecycleAction != "role_or_membership_changed" || noop2.LastRecipient != "dev@acme.dev" {
			t.Fatalf("unexpected removal email trigger: action=%q recipient=%q", noop2.LastLifecycleAction, noop2.LastRecipient)
		}
	})

	t.Run("Integration disconnect sends integration_disconnected email", func(t *testing.T) {
		noop := mailer.NewNoopSender()
		connID := uuid.New()
		repo := &stubCodeDisconnectRepo{
			conn:   &models.IntegrationConnection{ID: connID, Provider: models.ProviderGitHub},
			owner:  "ops@acme.dev",
			wsName: "Acme Ops",
		}
		ctrl := NewCodeManagementController(repo)
		ctrl.SetMailer(noop, "https://app.scandrix.dev")

		req := withAuthCtx(httptest.NewRequest(http.MethodDelete, "/integrations?connectionId="+connID.String(), nil), wsID, actorID, "ops@acme.dev")
		rr := httptest.NewRecorder()
		ctrl.handleDeleteIntegration(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200 on disconnect, got %d: %s", rr.Code, rr.Body.String())
		}
		if noop.LastLifecycleAction != "integration_disconnected" || noop.LastRecipient != "ops@acme.dev" {
			t.Fatalf("unexpected disconnect email trigger: action=%q recipient=%q", noop.LastLifecycleAction, noop.LastRecipient)
		}
	})

	t.Run("Workspace delete sends workspace_deleted email", func(t *testing.T) {
		noop := mailer.NewNoopSender()
		repo := &stubOrgDeleteRepo{wsName: "Acme Staging", owner: "founder@acme.dev"}
		ctrl := NewOrganizationController(repo).WithMailer(noop)

		req := withAuthCtx(
			httptest.NewRequest(http.MethodDelete, "/", bytes.NewBufferString(`{"confirmName":"Acme Staging"}`)),
			wsID, actorID, "founder@acme.dev",
		)
		rr := httptest.NewRecorder()
		ctrl.handleDeleteOrganization(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200 on workspace delete, got %d: %s", rr.Code, rr.Body.String())
		}
		if noop.LastLifecycleAction != "workspace_deleted" || noop.LastRecipient != "founder@acme.dev" {
			t.Fatalf("unexpected workspace delete email trigger: action=%q recipient=%q", noop.LastLifecycleAction, noop.LastRecipient)
		}
	})
}
