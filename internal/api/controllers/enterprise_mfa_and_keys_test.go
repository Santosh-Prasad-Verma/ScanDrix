package controllers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/api/dtos"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/pkg/models"
)

type enforceMFAStubRepo struct {
	*oauthTestRepoStub
	ws     *models.Workspace
	mfa    *database.UserMFAState
	user   *database.UserRecord
	setMFA bool
}

func (r *enforceMFAStubRepo) GetWorkspaceByID(_ context.Context, id uuid.UUID) (*models.Workspace, error) {
	if r.ws != nil && r.ws.ID == id {
		cp := *r.ws
		return &cp, nil
	}
	return nil, nil
}

func (r *enforceMFAStubRepo) ListWorkspacesForUser(_ context.Context, _ string) ([]models.Workspace, error) {
	if r.ws != nil {
		return []models.Workspace{*r.ws}, nil
	}
	return nil, nil
}

func (r *enforceMFAStubRepo) SetWorkspaceEnforceMFA(_ context.Context, _ uuid.UUID, enforce bool) error {
	r.setMFA = enforce
	if r.ws != nil {
		r.ws.EnforceMFA = enforce
	}
	return nil
}

func (r *enforceMFAStubRepo) SetWorkspaceZeroRetention(_ context.Context, _ uuid.UUID, enabled bool) error {
	if r.ws != nil {
		r.ws.ZeroRetentionEnabled = enabled
	}
	return nil
}

func (r *enforceMFAStubRepo) GetUserMFAState(_ context.Context, _ uuid.UUID) (*database.UserMFAState, error) {
	return r.mfa, nil
}
func (r *enforceMFAStubRepo) SetPendingMFASetup(context.Context, uuid.UUID, string, []string) error {
	return nil
}
func (r *enforceMFAStubRepo) EnableUserMFA(context.Context, uuid.UUID) error { return nil }
func (r *enforceMFAStubRepo) UpdateMFABackupCodes(context.Context, uuid.UUID, []string) error {
	return nil
}
func (r *enforceMFAStubRepo) DisableUserMFA(context.Context, uuid.UUID) error { return nil }

func (r *enforceMFAStubRepo) GetUserByEmail(_ context.Context, email string) (*database.UserRecord, error) {
	if r.user != nil && strings.EqualFold(r.user.Email, email) {
		return r.user, nil
	}
	return nil, nil
}

func (r *enforceMFAStubRepo) GetUserByID(_ context.Context, id uuid.UUID) (*database.UserRecord, error) {
	if r.user != nil && r.user.UUID == id {
		return r.user, nil
	}
	return nil, nil
}

func TestWorkspaceEnforceMFA_BlocksUnenrolledLoginAndDisable(t *testing.T) {
	wsID := uuid.New()
	userID := uuid.New()
	pwHash, err := auth.HashPassword("StrongEnterprisePass123!")
	if err != nil {
		t.Fatalf("hash password: %v", err)
	}

	stub := &enforceMFAStubRepo{
		oauthTestRepoStub: &oauthTestRepoStub{},
		ws: &models.Workspace{
			ID:         wsID,
			Slug:       "mfa-org",
			Name:       "MFA Org",
			Status:     models.TenantStatusActive,
			EnforceMFA: true,
		},
		user: &database.UserRecord{
			UUID:           userID,
			OrganizationID: &wsID,
			Email:          "member@acme.dev",
			Password:       pwHash,
			Role:           string(models.RoleMember),
			Status:         "active",
		},
	}

	authSvc := auth.NewAuthenticator("mfa-enforce-test-secret-0123456789abcdef")
	ctrl := NewAuthController(authSvc, stub)
	attachTestRedis(t, ctrl)

	// 1. Login without TOTP enrolled must fail closed with 403 MFA_ENROLLMENT_REQUIRED.
	loginReq := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(`{"email":"member@acme.dev","password":"StrongEnterprisePass123!"}`))
	loginReq.RemoteAddr = "203.0.113.10:1234"
	loginRec := httptest.NewRecorder()
	ctrl.Routes().ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 Forbidden for unenrolled login when workspace enforce_mfa=true, got %d: %s", loginRec.Code, loginRec.Body.String())
	}
	if !strings.Contains(loginRec.Body.String(), "MFA_ENROLLMENT_REQUIRED") || strings.Contains(loginRec.Body.String(), "access_token") {
		t.Fatalf("expected MFA_ENROLLMENT_REQUIRED without tokens, got: %s", loginRec.Body.String())
	}

	// 2. Enrolled member cannot disable MFA while workspace enforce_mfa=true.
	secret, err := auth.GenerateTOTPSecret()
	if err != nil {
		t.Fatalf("totp secret: %v", err)
	}
	stub.mfa = &database.UserMFAState{Enabled: true, Secret: secret}

	tok, _, err := authSvc.GenerateTokenPairWithEmail(userID, wsID, models.RoleMember, "member@acme.dev")
	if err != nil {
		t.Fatalf("mint token: %v", err)
	}
	disReq := httptest.NewRequest(http.MethodPost, "/mfa/disable", strings.NewReader(`{"code":"123456","password":"StrongEnterprisePass123!"}`))
	disReq.Header.Set("Authorization", "Bearer "+tok)
	disRec := httptest.NewRecorder()
	ctrl.Routes().ServeHTTP(disRec, disReq)
	if disRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 Forbidden disabling MFA under enforce_mfa=true, got %d: %s", disRec.Code, disRec.Body.String())
	}
	if !strings.Contains(disRec.Body.String(), "MFA_ENFORCED_BY_WORKSPACE") {
		t.Fatalf("expected MFA_ENFORCED_BY_WORKSPACE, got: %s", disRec.Body.String())
	}
}

func TestOrganizationSecurityPolicy_OwnerOnlyToggle(t *testing.T) {
	wsID := uuid.New()
	stub := &enforceMFAStubRepo{
		ws: &models.Workspace{ID: wsID, Name: "Policy WS", Status: models.TenantStatusActive},
	}
	orgCtrl := NewOrganizationController(stub)
	routes := orgCtrl.Routes()

	asRole := func(role models.UserRole, method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		ctx := auth.WithWorkspaceContext(req.Context(), wsID)
		ctx = auth.WithAccountContext(ctx, &models.AccountProfile{
			ID:          uuid.New(),
			WorkspaceID: wsID,
			Email:       "user@acme.dev",
			Role:        role,
		})
		rec := httptest.NewRecorder()
		routes.ServeHTTP(rec, req.WithContext(ctx))
		return rec
	}

	// Non-owner cannot toggle security-policy.
	if rec := asRole(models.RoleAdmin, http.MethodPut, "/security-policy", `{"enforceMfa":true}`); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for Admin PUT /security-policy, got %d: %s", rec.Code, rec.Body.String())
	}

	// Owner can enable enforceMfa & zeroRetentionEnabled.
	rec := asRole(models.RoleOwner, http.MethodPut, "/security-policy", `{"enforceMfa":true,"zeroRetentionEnabled":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK for Owner PUT /security-policy, got %d: %s", rec.Code, rec.Body.String())
	}
	if !stub.ws.EnforceMFA || !stub.ws.ZeroRetentionEnabled {
		t.Fatalf("expected workspace flags updated, got EnforceMFA=%v ZDR=%v", stub.ws.EnforceMFA, stub.ws.ZeroRetentionEnabled)
	}
}

func TestLivePG16_TeamCLIKeysAndWorkspaceSecurityPolicy(t *testing.T) {
	dsn := os.Getenv("SCANDRIX_E2E_RUNTIME_DSN")
	if dsn == "" {
		t.Skip("set SCANDRIX_E2E_RUNTIME_DSN to exercise live PG16 TeamCLIKey & workspace policy")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	client, err := database.NewClient(ctx, dsn)
	if err != nil {
		t.Fatalf("connect runtime PG: %v", err)
	}
	defer client.Close()
	repo := database.NewRepository(client)

	wsA := uuid.New()
	wsB := uuid.New()
	defer func() {
		_ = client.ExecAsSystem(context.Background(), func(tx pgx.Tx) error {
			_, _ = tx.Exec(context.Background(), `DELETE FROM public.workspaces WHERE id IN ($1, $2)`, wsA, wsB)
			return nil
		})
	}()

	if err := client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		for _, ws := range []uuid.UUID{wsA, wsB} {
			if _, err := tx.Exec(ctx, `INSERT INTO public.workspaces (id, slug, name) VALUES ($1, $2, $2)`, ws, "cli-"+ws.String()[:8]); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed workspaces: %v", err)
	}

	// Verify workspace enforce_mfa + zero_retention_enabled persistence under RLS.
	if err := repo.SetWorkspaceEnforceMFA(ctx, wsA, true); err != nil {
		t.Fatalf("SetWorkspaceEnforceMFA: %v", err)
	}
	if err := repo.SetWorkspaceZeroRetention(ctx, wsA, true); err != nil {
		t.Fatalf("SetWorkspaceZeroRetention: %v", err)
	}
	gotWS, err := repo.GetWorkspaceByID(ctx, wsA)
	if err != nil || !gotWS.EnforceMFA || !gotWS.ZeroRetentionEnabled {
		t.Fatalf("GetWorkspaceByID mismatch: err=%v ws=%+v", err, gotWS)
	}

	// Exercise self-serve TeamCLIKey CRUD controller against live PG16 under FORCE RLS.
	keysCtrl := NewAPIKeysController(repo)
	router := keysCtrl.Routes()

	doReq := func(ws uuid.UUID, role models.UserRole, method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		rctx := auth.WithWorkspaceContext(req.Context(), ws)
		rctx = auth.WithAccountContext(rctx, &models.AccountProfile{
			ID:          uuid.New(),
			WorkspaceID: ws,
			Email:       "admin@acme.dev",
			Role:        role,
		})
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req.WithContext(rctx))
		return rec
	}

	// Member cannot create key.
	if rec := doReq(wsA, models.RoleMember, http.MethodPost, "/", `{"name":"CI Runner"}`); rec.Code != http.StatusForbidden {
		t.Fatalf("Member POST /api-keys expected 403, got %d", rec.Code)
	}

	// Admin creates key -> plain_key returned once.
	createRec := doReq(wsA, models.RoleAdmin, http.MethodPost, "/", `{"name":"CI Runner","config":{"scopes":["review:read"]}}`)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("Admin POST /api-keys expected 201, got %d: %s", createRec.Code, createRec.Body.String())
	}
	var created dtos.APIKeyResponse
	if err := json.Unmarshal(createRec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created key: %v", err)
	}
	if !strings.HasPrefix(created.PlainKey, "scandrix_") || created.KeyPrefix == "" {
		t.Fatalf("expected scandrix_ plain_key once, got %+v", created)
	}

	// List returns metadata only (no plain_key, no keyHash) and wsB sees 0 keys.
	listARec := doReq(wsA, models.RoleMember, http.MethodGet, "/", "")
	if listARec.Code != http.StatusOK || strings.Contains(listARec.Body.String(), created.PlainKey) || !strings.Contains(listARec.Body.String(), created.KeyPrefix) {
		t.Fatalf("unexpected wsA GET /api-keys (%d): %s", listARec.Code, listARec.Body.String())
	}
	listBRec := doReq(wsB, models.RoleOwner, http.MethodGet, "/", "")
	if listBRec.Code != http.StatusOK || strings.Contains(listBRec.Body.String(), created.ID.String()) {
		t.Fatalf("tenant isolation failure in wsB GET /api-keys: %s", listBRec.Body.String())
	}

	// Cross-tenant revoke denied (404); owning Admin revoke succeeds.
	if crossDel := doReq(wsB, models.RoleOwner, http.MethodDelete, "/"+created.ID.String(), ""); crossDel.Code != http.StatusNotFound {
		t.Fatalf("cross-tenant DELETE expected 404, got %d: %s", crossDel.Code, crossDel.Body.String())
	}
	if delRec := doReq(wsA, models.RoleAdmin, http.MethodDelete, "/"+created.ID.String(), ""); delRec.Code != http.StatusOK {
		t.Fatalf("owner/admin DELETE expected 200, got %d: %s", delRec.Code, delRec.Body.String())
	}
}

type stubAPIKeyValidationStore struct {
	createErr error
}

func (s *stubAPIKeyValidationStore) CreateTeamCLIKey(context.Context, uuid.UUID, *uuid.UUID, string, string, string, []byte, *time.Time) (*models.TeamCLIKey, error) {
	return nil, s.createErr
}
func (s *stubAPIKeyValidationStore) ListTeamCLIKeys(context.Context, uuid.UUID) ([]*models.TeamCLIKey, error) {
	return nil, nil
}
func (s *stubAPIKeyValidationStore) RevokeTeamCLIKey(context.Context, uuid.UUID, uuid.UUID) error {
	return nil
}

func TestAPIKeysController_ValidationAndCrossTenantTeam(t *testing.T) {
	ctrl := NewAPIKeysController(&stubAPIKeyValidationStore{createErr: database.ErrTeamNotFoundInWorkspace})
	router := ctrl.Routes()
	wsID := uuid.New()
	post := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		rctx := auth.WithWorkspaceContext(req.Context(), wsID)
		rctx = auth.WithAccountContext(rctx, &models.AccountProfile{
			ID:          uuid.New(),
			WorkspaceID: wsID,
			Email:       "admin@acme.dev",
			Role:        models.RoleAdmin,
		})
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req.WithContext(rctx))
		return rec
	}

	farFuture := time.Now().UTC().Add(400 * 24 * time.Hour).Format(time.RFC3339)
	for _, tc := range []struct {
		name string
		body string
	}{
		{"unknown config key", `{"name":"CI","config":{"extra":true}}`},
		{"invalid scope", `{"name":"CI","config":{"scopes":["BAD SCOPE!"]}}`},
		{"expiry over 365d", `{"name":"CI","expires_at":"` + farFuture + `"}`},
		{"cross-tenant team_id", `{"name":"CI","team_id":"` + uuid.NewString() + `"}`},
	} {
		rec := post(tc.body)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: expected 400, got %d (%s)", tc.name, rec.Code, rec.Body.String())
		}
	}
}
