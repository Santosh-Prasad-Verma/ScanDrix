package controllers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/auth/sso"
	"github.com/scandrix/backend/internal/billing/razorpay"
	"github.com/scandrix/backend/internal/codeanalysis/graph"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/enterprise/license"
	"github.com/scandrix/backend/internal/platform/domain/types"
	"github.com/scandrix/backend/pkg/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func reqWithProfile(method, target, body string, wsID, userID uuid.UUID, role models.UserRole, email string) *http.Request {
	var r *http.Request
	if body == "" {
		r = httptest.NewRequest(method, target, nil)
	} else {
		r = httptest.NewRequest(method, target, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
	}
	ctx := context.WithValue(r.Context(), auth.WorkspaceContextKey, wsID)
	ctx = context.WithValue(ctx, auth.AccountContextKey, &models.AccountProfile{
		ID:          userID,
		WorkspaceID: wsID,
		Email:       email,
		Role:        role,
	})
	return r.WithContext(ctx)
}

// --- Team Controller route & method coverage ---

type completenessTeamRepo struct {
	teams   []models.Team
	members map[uuid.UUID][]models.TeamMember
}

func (r *completenessTeamRepo) CreateTeam(_ context.Context, wsID uuid.UUID, name, desc string) (*models.Team, error) {
	t := models.Team{ID: uuid.New(), WorkspaceID: wsID, Name: name, Description: desc, CreatedAt: time.Now().UTC()}
	r.teams = append(r.teams, t)
	return &t, nil
}
func (r *completenessTeamRepo) UpdateTeam(_ context.Context, wsID, teamID uuid.UUID, name, desc string) (*models.Team, error) {
	for i := range r.teams {
		if r.teams[i].ID == teamID && r.teams[i].WorkspaceID == wsID {
			r.teams[i].Name = name
			r.teams[i].Description = desc
			return &r.teams[i], nil
		}
	}
	return nil, pgx.ErrNoRows
}
func (r *completenessTeamRepo) DeleteTeam(_ context.Context, wsID, teamID uuid.UUID) error {
	for i := range r.teams {
		if r.teams[i].ID == teamID && r.teams[i].WorkspaceID == wsID {
			r.teams = append(r.teams[:i], r.teams[i+1:]...)
			return nil
		}
	}
	return pgx.ErrNoRows
}
func (r *completenessTeamRepo) ListTeams(_ context.Context, wsID uuid.UUID) ([]models.Team, error) {
	var out []models.Team
	for _, t := range r.teams {
		if t.WorkspaceID == wsID {
			out = append(out, t)
		}
	}
	return out, nil
}
func (r *completenessTeamRepo) ListTeamMembers(_ context.Context, _ uuid.UUID, teamID uuid.UUID) ([]models.TeamMember, error) {
	return r.members[teamID], nil
}
func (r *completenessTeamRepo) GetUserByEmail(context.Context, string) (*database.UserRecord, error) {
	return nil, pgx.ErrNoRows
}
func (r *completenessTeamRepo) AddTeamMember(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, string, string) error {
	return nil
}
func (r *completenessTeamRepo) RemoveTeamMember(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) error {
	return nil
}
func (r *completenessTeamRepo) ListAPIKeys(context.Context, uuid.UUID) ([]*models.TeamCLIKey, error) {
	return nil, nil
}
func (r *completenessTeamRepo) SaveAPIKey(context.Context, uuid.UUID, uuid.UUID, string, string, string, *time.Time) error {
	return nil
}
func (r *completenessTeamRepo) RevokeAPIKey(context.Context, uuid.UUID, uuid.UUID) error {
	return nil
}

func TestTeamController_LegacyGetByIDFirstCreatedPutDelete(t *testing.T) {
	wsID := uuid.New()
	adminID := uuid.New()
	tOld := uuid.New()
	tNew := uuid.New()
	repo := &completenessTeamRepo{
		teams: []models.Team{
			{ID: tNew, WorkspaceID: wsID, Name: "NewTeam", CreatedAt: time.Now().UTC()},
			{ID: tOld, WorkspaceID: wsID, Name: "OldTeam", CreatedAt: time.Now().UTC().Add(-48 * time.Hour)},
		},
		members: map[uuid.UUID][]models.TeamMember{},
	}
	ctrl := NewTeamController(repo)
	router := ctrl.Routes()

	// first-created picks earliest CreatedAt
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, reqWithProfile(http.MethodGet, "/first-created", "", wsID, adminID, models.RoleAdmin, "a@acme.io"))
	require.Equal(t, http.StatusOK, rec.Code)
	var firstResp map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &firstResp))
	assert.Equal(t, tOld.String(), firstResp["id"])

	// get-by-id finds requested team
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, reqWithProfile(http.MethodGet, "/get-by-id?id="+tNew.String(), "", wsID, adminID, models.RoleAdmin, "a@acme.io"))
	require.Equal(t, http.StatusOK, rec.Code)
	var byIDResp map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &byIDResp))
	assert.Equal(t, "NewTeam", byIDResp["name"])

	// PUT / updates team using body id
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, reqWithProfile(http.MethodPut, "/", `{"id":"`+tNew.String()+`","name":"RenamedTeam"}`, wsID, adminID, models.RoleAdmin, "a@acme.io"))
	require.Equal(t, http.StatusOK, rec.Code)

	// DELETE / removes team using query id
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, reqWithProfile(http.MethodDelete, "/?id="+tNew.String(), "", wsID, adminID, models.RoleAdmin, "a@acme.io"))
	require.Equal(t, http.StatusNoContent, rec.Code)
	assert.Len(t, repo.teams, 1)
}

// --- Parameters POST method & body parsing ---

type completenessParamRepo struct {
	deletedRepoID string
	deletedDirID  string
}

func (r *completenessParamRepo) ListWorkspacesForUser(context.Context, string) ([]models.Workspace, error) {
	return nil, nil
}
func (r *completenessParamRepo) GetWorkspaceParameters(context.Context, uuid.UUID) ([]byte, []byte, error) {
	return nil, nil, nil
}
func (r *completenessParamRepo) UpdateWorkspaceReviewParameters(context.Context, uuid.UUID, []byte) error {
	return nil
}
func (r *completenessParamRepo) UpdateWorkspaceOrgParameters(context.Context, uuid.UUID, []byte) error {
	return nil
}
func (r *completenessParamRepo) DeleteScopedCodeReviewConfig(_ context.Context, _ uuid.UUID, repoID, dirID string) error {
	r.deletedRepoID = repoID
	r.deletedDirID = dirID
	return nil
}

func TestParametersController_PostAliasesAndJSONBody(t *testing.T) {
	wsID := uuid.New()
	adminID := uuid.New()
	repo := &completenessParamRepo{}
	ctrl := NewParametersController(repo)
	router := ctrl.Routes()

	rec := httptest.NewRecorder()
	body := `{"teamId":"team-1","repositoryId":"repo-123","folderId":"src/api"}`
	router.ServeHTTP(rec, reqWithProfile(http.MethodPost, "/delete-repository-code-review-parameter", body, wsID, adminID, models.RoleAdmin, "a@acme.io"))
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "repo-123", repo.deletedRepoID)
	assert.Equal(t, "src/api", repo.deletedDirID)

	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, reqWithProfile(http.MethodPost, "/centralized-config-sync", `{"teamId":"team-1"}`, wsID, adminID, models.RoleAdmin, "a@acme.io"))
	require.Equal(t, http.StatusOK, rec.Code)

	rec = httptest.NewRecorder()
	initBody := `{"teamId":"team-1","repository":{"id":"repo-central","name":"org/config"},"syncOption":"pr"}`
	router.ServeHTTP(rec, reqWithProfile(http.MethodPost, "/centralized-config-init", initBody, wsID, adminID, models.RoleAdmin, "a@acme.io"))
	require.Equal(t, http.StatusOK, rec.Code)
}

// --- OrganizationParameters Fixed Egress IP & Author Filters ---

type completenessOrgParamRepo struct {
	params         map[string]*models.OrganizationParameter
	fixedEgressSet bool
	prefEnabled    bool
	prefUpdatedAt  *time.Time
	lastConnID     string
	lastIgnored    []string
	lastAllowed    []string
	lic            *models.OrganizationLicense
}

func (r *completenessOrgParamRepo) ListWorkspacesForUser(context.Context, string) ([]models.Workspace, error) {
	return nil, nil
}
func (r *completenessOrgParamRepo) GetOrganizationParameter(_ context.Context, _ uuid.UUID, key string) (*models.OrganizationParameter, error) {
	return r.params[key], nil
}
func (r *completenessOrgParamRepo) SetOrganizationParameter(_ context.Context, wsID uuid.UUID, key string, val []byte, desc string) error {
	if r.params == nil {
		r.params = map[string]*models.OrganizationParameter{}
	}
	r.params[key] = &models.OrganizationParameter{ID: uuid.New(), WorkspaceID: wsID, ConfigKey: key, ConfigValue: val, Description: desc, UpdatedAt: time.Now().UTC()}
	return nil
}
func (r *completenessOrgParamRepo) DeleteOrganizationParameter(_ context.Context, _ uuid.UUID, key string) error {
	delete(r.params, key)
	return nil
}
func (r *completenessOrgParamRepo) ListOrganizationParameters(context.Context, uuid.UUID) ([]models.OrganizationParameter, error) {
	return nil, nil
}
func (r *completenessOrgParamRepo) GetFixedEgressIPPreference(context.Context, uuid.UUID) (bool, *time.Time, error) {
	return r.prefEnabled, r.prefUpdatedAt, nil
}
func (r *completenessOrgParamRepo) SetFixedEgressIPPreference(_ context.Context, _ uuid.UUID, enabled bool) (*time.Time, error) {
	now := time.Now().UTC()
	r.fixedEgressSet = true
	r.prefEnabled = enabled
	r.prefUpdatedAt = &now
	return &now, nil
}
func (r *completenessOrgParamRepo) UpdateAuthorFilters(_ context.Context, _ uuid.UUID, connID string, ignored, allowed []string) error {
	r.lastConnID = connID
	r.lastIgnored = ignored
	r.lastAllowed = allowed
	return nil
}
func (r *completenessOrgParamRepo) GetActiveLicense(context.Context, uuid.UUID) (*models.OrganizationLicense, error) {
	return r.lic, nil
}

func TestOrganizationParameters_FixedEgressIPAndAuthorFilters(t *testing.T) {
	t.Setenv("SCANDRIX_EGRESS_IP", "203.0.113.42")
	wsID := uuid.New()
	ownerID := uuid.New()
	repo := &completenessOrgParamRepo{
		lic: &models.OrganizationLicense{WorkspaceID: wsID, PlanTier: "TEAM"},
	}
	ctrl := NewOrganizationParametersController(repo)

	rec := httptest.NewRecorder()
	ctrl.ReadRoutes().ServeHTTP(rec, reqWithProfile(http.MethodGet, "/fixed-egress-ip", "", wsID, ownerID, models.RoleOwner, "o@acme.io"))
	require.Equal(t, http.StatusOK, rec.Code)
	var getEnv struct {
		Data map[string]any `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &getEnv))
	assert.Equal(t, true, getEnv.Data["available"])
	assert.Equal(t, true, getEnv.Data["allowedByPlan"])
	assert.Equal(t, "203.0.113.42", getEnv.Data["fixedIp"])

	rec = httptest.NewRecorder()
	ctrl.Routes().ServeHTTP(rec, reqWithProfile(http.MethodPut, "/fixed-egress-ip", `{"enabled":false}`, wsID, ownerID, models.RoleOwner, "o@acme.io"))
	require.Equal(t, http.StatusOK, rec.Code)
	assert.True(t, repo.fixedEgressSet)
	assert.False(t, repo.prefEnabled)

	rec = httptest.NewRecorder()
	ctrl.Routes().ServeHTTP(rec, reqWithProfile(http.MethodPost, "/author-filters", `{"connectionId":"conn-9","ignoredUsers":["bot-1"],"allowedUsers":["alice"]}`, wsID, ownerID, models.RoleOwner, "o@acme.io"))
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "conn-9", repo.lastConnID)
	assert.Equal(t, []string{"bot-1"}, repo.lastIgnored)
	assert.Equal(t, []string{"alice"}, repo.lastAllowed)
}

// --- SSOConfig Test & Domain Verification Routes ---

func TestSSOConfigController_TestAndDomainVerificationTenantScoped(t *testing.T) {
	wsA := uuid.New()
	wsB := uuid.New()
	userID := uuid.New()

	samlH := sso.NewSAMLHandler()
	workbench := sso.NewSSOTestSessionWorkbench(samlH, nil)
	verifier := sso.NewDomainVerifierService(nil, false)
	authCtrl := &AuthController{
		samlHandler:    samlH,
		testWorkbench:  workbench,
		domainVerifier: verifier,
		appBaseURL:     "https://app.scandrix.test",
	}
	ctrl := NewSSOConfigController(authCtrl, &fakeSSORepo{})
	router := ctrl.Routes()

	// Start SSO test session
	startReq := `{"protocol":"saml","providerConfig":{"entryPoint":"https://idp.example.com/sso","idpIssuer":"https://idp.example.com","cert":"-----BEGIN CERTIFICATE-----\nMII=\n-----END CERTIFICATE-----"},"domains":["acme.io"]}`
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, reqWithProfile(http.MethodPost, "/test/start", startReq, wsA, userID, models.RoleOwner, "o@acme.io"))
	require.Equal(t, http.StatusOK, rec.Code)
	var startEnv struct {
		Data struct {
			SessionID   string `json:"sessionId"`
			RedirectURL string `json:"redirectUrl"`
			Fingerprint string `json:"configFingerprint"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &startEnv))
	require.NotEmpty(t, startEnv.Data.SessionID)
	assert.Contains(t, startEnv.Data.RedirectURL, "SAMLRequest=")

	// Same workspace can read result; another workspace is denied
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, reqWithProfile(http.MethodGet, "/test/result?sessionId="+startEnv.Data.SessionID, "", wsA, userID, models.RoleOwner, "o@acme.io"))
	require.Equal(t, http.StatusOK, rec.Code)

	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, reqWithProfile(http.MethodGet, "/test/result?sessionId="+startEnv.Data.SessionID, "", wsB, userID, models.RoleOwner, "o@other.io"))
	assert.Equal(t, http.StatusNotFound, rec.Code)

	// Request & confirm domain verification
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, reqWithProfile(http.MethodPost, "/domain-verification/request", `{"domain":"acme.io","contactEmail":"admin@acme.io","organizationName":"Acme"}`, wsA, userID, models.RoleOwner, "o@acme.io"))
	require.Equal(t, http.StatusOK, rec.Code)

	domainStatus, err := verifier.GetDomainStatus(context.Background(), wsA, "acme.io")
	require.NoError(t, err)
	require.NotEmpty(t, domainStatus.Token)

	// Confirm domain verification with issued token
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, reqWithProfile(http.MethodPost, "/domain-verification/confirm", `{"token":"`+domainStatus.Token+`"}`, wsA, userID, models.RoleOwner, "o@acme.io"))
	require.Equal(t, http.StatusOK, rec.Code)

	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, reqWithProfile(http.MethodPost, "/domain-verification/status", `{"domains":["acme.io"]}`, wsA, userID, models.RoleOwner, "o@acme.io"))
	require.Equal(t, http.StatusOK, rec.Code)
	var statusEnv struct {
		Data []struct {
			Domain   string `json:"domain"`
			Verified bool   `json:"verified"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &statusEnv))
	require.Len(t, statusEnv.Data, 1)
	assert.True(t, statusEnv.Data[0].Verified)
}

// --- Integration connection settings, access, clone & GitHub installation auth ---

type completenessIntegRepo struct {
	conn         models.IntegrationConnection
	allowedUsers []string
	cloned       bool
}

func (r *completenessIntegRepo) ListIntegrationConnections(context.Context, uuid.UUID) ([]models.IntegrationConnection, error) {
	return []models.IntegrationConnection{r.conn}, nil
}
func (r *completenessIntegRepo) UpsertIntegrationConnectionWithSecret(context.Context, uuid.UUID, models.SCMProvider, string, string, string, bool, int) error {
	return nil
}
func (r *completenessIntegRepo) UpsertIntegrationConnection(context.Context, uuid.UUID, models.SCMProvider, string, string, bool, int) error {
	return nil
}
func (r *completenessIntegRepo) GetFindingByID(context.Context, uuid.UUID, uuid.UUID) (*models.CodeFinding, error) {
	return nil, nil
}
func (r *completenessIntegRepo) InsertFindingTicket(context.Context, uuid.UUID, uuid.UUID, string, string, string) error {
	return nil
}
func (r *completenessIntegRepo) GetTicketsForFinding(context.Context, uuid.UUID, uuid.UUID) ([]database.FindingTicketRecord, error) {
	return nil, nil
}
func (r *completenessIntegRepo) GetTicketsForReview(context.Context, uuid.UUID, uuid.UUID) ([]database.FindingTicketRecord, error) {
	return nil, nil
}
func (r *completenessIntegRepo) GetPMAutoTicketConfig(context.Context, uuid.UUID, uuid.UUID) (*database.PMAutoTicketConfig, error) {
	return nil, nil
}
func (r *completenessIntegRepo) SetPMAutoTicketConfig(context.Context, database.PMAutoTicketConfig) error {
	return nil
}
func (r *completenessIntegRepo) ListTrackedRepositories(context.Context, uuid.UUID) ([]models.TrackedRepository, error) {
	return nil, nil
}
func (r *completenessIntegRepo) UpdateIntegrationConnectionSettings(_ context.Context, _ uuid.UUID, _ uuid.UUID, name *string, _ *bool) (*models.IntegrationConnection, error) {
	if name != nil {
		r.conn.AccountName = *name
	}
	return &r.conn, nil
}
func (r *completenessIntegRepo) GetIntegrationConnectionAccess(context.Context, uuid.UUID, uuid.UUID) ([]string, error) {
	return r.allowedUsers, nil
}
func (r *completenessIntegRepo) SetIntegrationConnectionAccess(_ context.Context, _ uuid.UUID, _ uuid.UUID, userIDs []string) ([]string, error) {
	r.allowedUsers = userIDs
	return userIDs, nil
}
func (r *completenessIntegRepo) CloneIntegrationToTeam(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, string, string) error {
	r.cloned = true
	return nil
}

func TestIntegrationAndGitHubInstallationAuth(t *testing.T) {
	wsID := uuid.New()
	adminID := uuid.New()
	connID := uuid.New()
	repo := &completenessIntegRepo{
		conn: models.IntegrationConnection{ID: connID, WorkspaceID: wsID, Provider: models.ProviderGitHub, AccountName: "acme-org", IsConnected: true},
	}
	ctrl := NewIntegrationController(repo)
	r := ctrl.Routes()

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, reqWithProfile(http.MethodPatch, "/connections/"+connID.String(), `{"name":"acme-renamed","reviewEnabled":false}`, wsID, adminID, models.RoleAdmin, "a@acme.io"))
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "acme-renamed", repo.conn.AccountName)

	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, reqWithProfile(http.MethodPut, "/connections/"+connID.String()+"/access", `{"userIds":["u1","u2"]}`, wsID, adminID, models.RoleAdmin, "a@acme.io"))
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, []string{"u1", "u2"}, repo.allowedUsers)

	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, reqWithProfile(http.MethodPost, "/clone-integration", `{"teamId":"`+uuid.New().String()+`","teamIdClone":"`+uuid.New().String()+`","integrationData":{"platform":"GITHUB","category":"CODE_MANAGEMENT"}}`, wsID, adminID, models.RoleAdmin, "a@acme.io"))
	require.Equal(t, http.StatusOK, rec.Code)
	assert.True(t, repo.cloned)

	// GitHub installation authorization returns 503 if unconfigured, or real OAuth URL if clientID configured
	t.Setenv("GITHUB_APP_CLIENT_ID", "")
	t.Setenv("GITHUB_CLIENT_ID", "")
	ghCtrl := NewGitHubController(nil)
	rec = httptest.NewRecorder()
	ghCtrl.Routes().ServeHTTP(rec, reqWithProfile(http.MethodGet, "/installation-authorization?installationId=42&newConnection=true", "", wsID, adminID, models.RoleAdmin, "a@acme.io"))
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)

	ghCtrl.SetAppIntegrationDeps(nil, nil, "gh_client_123", "secret")
	rec = httptest.NewRecorder()
	ghCtrl.Routes().ServeHTTP(rec, reqWithProfile(http.MethodGet, "/installation-authorization?installationId=42&newConnection=true", "", wsID, adminID, models.RoleAdmin, "a@acme.io"))
	require.Equal(t, http.StatusOK, rec.Code)
	var ghResp struct {
		Data struct {
			URL string `json:"url"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &ghResp))
	assert.Contains(t, ghResp.Data.URL, "github.com/login/oauth/authorize")
	assert.Contains(t, ghResp.Data.URL, "client_id=gh_client_123")
}

// --- User invitation token RBAC & token lookup ---

type completenessUserRepo struct {
	token string
}

func (r *completenessUserRepo) GetUserByID(context.Context, uuid.UUID) (*database.UserRecord, error) {
	return nil, nil
}
func (r *completenessUserRepo) GetUserByEmail(context.Context, string) (*database.UserRecord, error) {
	return nil, nil
}
func (r *completenessUserRepo) UpdateUserStatus(context.Context, uuid.UUID, string) error { return nil }
func (r *completenessUserRepo) UpdateUserPassword(context.Context, string, string) error {
	return nil
}
func (r *completenessUserRepo) GetOrCreateInvitationTokenForUser(context.Context, uuid.UUID, uuid.UUID, string) (string, error) {
	return r.token, nil
}

func TestUserController_InvitationTokenRBAC(t *testing.T) {
	wsID := uuid.New()
	ownerID := uuid.New()
	memberID := uuid.New()
	targetID := uuid.New()
	authSvc := auth.NewAuthenticator("test-jwt-secret-key-123456789012")
	ctrl := NewUserController(NewAuthController(authSvc, nil), &completenessUserRepo{token: "inv-tok-abc"})
	router := ctrl.Routes()

	memberTok, _, err := authSvc.GenerateTokenPairWithEmail(memberID, wsID, models.RoleMember, "m@acme.io")
	require.NoError(t, err)
	ownerTok, _, err := authSvc.GenerateTokenPairWithEmail(ownerID, wsID, models.RoleOwner, "o@acme.io")
	require.NoError(t, err)

	// Member cannot retrieve invite tokens
	memberReq := httptest.NewRequest(http.MethodGet, "/"+targetID.String()+"/invitation-token", nil)
	memberReq.Header.Set("Authorization", "Bearer "+memberTok)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, memberReq)
	assert.Equal(t, http.StatusForbidden, rec.Code)

	// Owner succeeds
	ownerReq := httptest.NewRequest(http.MethodGet, "/"+targetID.String()+"/invitation-token", nil)
	ownerReq.Header.Set("Authorization", "Bearer "+ownerTok)
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, ownerReq)
	require.Equal(t, http.StatusOK, rec.Code)
	var env struct {
		Data struct {
			Token string `json:"token"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env))
	assert.Equal(t, "inv-tok-abc", env.Data.Token)
}

// --- License removable-seats & prune-seats shape ---

func TestLicenseController_PruneSeatsShape(t *testing.T) {
	wsID := uuid.New()
	ownerID := uuid.New()
	repo := newOnboardingCodeMgmtStub()
	// Verify license controller returns PruneSeatsResult shape on removable-seats
	licCtrl := NewLicenseController(nil)
	_ = repo
	rec := httptest.NewRecorder()
	licCtrl.Routes().ServeHTTP(rec, reqWithProfile(http.MethodGet, "/removable-seats?teamId="+uuid.New().String(), "", wsID, ownerID, models.RoleOwner, "o@acme.io"))
	require.Equal(t, http.StatusOK, rec.Code)
	var out map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	assert.Equal(t, "ok", out["status"])
	_, hasCandidates := out["candidates"]
	assert.True(t, hasCandidates)
}

// --- CodeManagement org members, repo selection, finish onboarding ---

type completenessCodeRepo struct {
	onboardingCodeMgmtStub
	markedFinished bool
	selectionCfg   map[string]any
	authors        []string
}

func (r *completenessCodeRepo) SetWebhookSecretForRepo(context.Context, uuid.UUID, string, string, string) error {
	return nil
}
func (r *completenessCodeRepo) InsertAuditLog(context.Context, uuid.UUID, string, string, string, string, string, string, []byte) error {
	return nil
}
func (r *completenessCodeRepo) GetASTNodesByRepository(context.Context, uuid.UUID, uuid.UUID) ([]graph.ASTNode, error) {
	return nil, nil
}
func (r *completenessCodeRepo) UpdateIntegrationRepoCount(context.Context, uuid.UUID, int) error {
	return nil
}
func (r *completenessCodeRepo) UpsertIntegrationConnection(context.Context, uuid.UUID, models.SCMProvider, string, string, bool, int) error {
	return nil
}
func (r *completenessCodeRepo) DeleteIntegrationConnection(context.Context, uuid.UUID, models.SCMProvider) error {
	return nil
}
func (r *completenessCodeRepo) UntrackAllRepositories(context.Context, uuid.UUID, models.SCMProvider) error {
	return nil
}
func (r *completenessCodeRepo) MarkOnboardingFinished(context.Context, uuid.UUID, string) error {
	r.markedFinished = true
	return nil
}
func (r *completenessCodeRepo) GetRepositorySelectionConfig(context.Context, uuid.UUID) (map[string]any, error) {
	return r.selectionCfg, nil
}
func (r *completenessCodeRepo) SetRepositorySelectionConfig(_ context.Context, _ uuid.UUID, mode string, includeForks bool, syncStatus map[string]any) (map[string]any, error) {
	r.selectionCfg = map[string]any{"mode": mode, "includeForksAndMirrors": includeForks, "sync": syncStatus}
	return r.selectionCfg, nil
}
func (r *completenessCodeRepo) ListWorkspacePRAuthors(context.Context, uuid.UUID) ([]string, error) {
	return r.authors, nil
}

func TestCodeManagementController_OnboardingMembersSelectionFinish(t *testing.T) {
	wsID := uuid.New()
	ownerID := uuid.New()
	repoID := uuid.New()
	repo := &completenessCodeRepo{
		authors: []string{"alice", "bob"},
	}
	repo.tracked = []models.TrackedRepository{{ID: repoID, WorkspaceID: wsID, Provider: models.ProviderGitHub, NamespacePath: "acme/app", IsActive: true}}
	ctrl := NewCodeManagementController(repo)
	triggeredPR := 0
	ctrl.SetReviewTrigger(func(_ context.Context, _ uuid.UUID, _ uuid.UUID, _ string, pullNumber int, _ string) (uuid.UUID, error) {
		triggeredPR = pullNumber
		return uuid.New(), nil
	})
	router := ctrl.Routes()

	// organization-members falls back cleanly to workspace PR authors
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, reqWithProfile(http.MethodGet, "/organization-members?teamId=t1", "", wsID, ownerID, models.RoleOwner, "o@acme.io"))
	require.Equal(t, http.StatusOK, rec.Code)
	var memEnv struct {
		Data struct {
			Status  string           `json:"status"`
			Members []map[string]any `json:"members"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &memEnv))
	assert.Equal(t, "ok", memEnv.Data.Status)
	assert.Len(t, memEnv.Data.Members, 2)

	// PUT repository-selection & GET preview
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, reqWithProfile(http.MethodPut, "/repository-selection", `{"teamId":"t1","mode":"all","includeForksAndMirrors":true}`, wsID, ownerID, models.RoleOwner, "o@acme.io"))
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "all", repo.selectionCfg["mode"])

	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, reqWithProfile(http.MethodGet, "/repository-selection/preview?teamId=t1&includeForksAndMirrors=true", "", wsID, ownerID, models.RoleOwner, "o@acme.io"))
	require.Equal(t, http.StatusOK, rec.Code)

	// finish-onboarding triggers optional sample PR review
	rec = httptest.NewRecorder()
	finishBody := `{"teamId":"t1","reviewPR":true,"repositoryId":"` + repoID.String() + `","repositoryName":"acme/app","pullNumber":77}`
	router.ServeHTTP(rec, reqWithProfile(http.MethodPost, "/finish-onboarding", finishBody, wsID, ownerID, models.RoleOwner, "o@acme.io"))
	require.Equal(t, http.StatusOK, rec.Code)
	assert.True(t, repo.markedFinished)
	assert.Equal(t, 77, triggeredPR)
}

// --- BusinessLogic & CustomAgents helpers ---

func TestCustomAgentsAndBusinessLogicHelpers(t *testing.T) {
	assert.True(t, matchesAgentScope("internal/api/handler.go", []string{"internal/**"}, []string{"*_test.go"}))
	assert.False(t, matchesAgentScope("internal/api/handler_test.go", []string{"internal/**"}, []string{"*_test.go"}))

	ctx, inc := buildBoundedPRContext([]*types.PullRequestFile{
		{Filename: "a.go", Status: "modified", Additions: 2, Deletions: 1, Patch: "@@ -1 +1 @@\n+x"},
	}, 1000)
	assert.Len(t, inc, 1)
	assert.Contains(t, ctx, "a.go")

	repo, pr, err := parsePullRequestURL("https://gitlab.com/acme/backend/-/merge_requests/42")
	require.NoError(t, err)
	assert.Equal(t, "acme/backend", repo)
	assert.Equal(t, 42, pr)
}

// --- Razorpay Credit Checkout & Cockpit Access fail-closed ---

func TestBillingCreditCheckout_RazorpayHTTP(t *testing.T) {
	wsID := uuid.New()
	rzpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/payment_links", r.URL.Path)
		_ = json.NewEncoder(w).Encode(razorpay.PaymentLinkResponse{
			ID:       "plink_123",
			OrderID:  "order_123",
			Amount:   2500,
			Currency: "USD",
			Status:   "created",
			ShortURL: "https://rzp.io/i/plink_123",
		})
	}))
	defer rzpServer.Close()

	svc := razorpay.NewBillingService(nil, nil, nil, "https://app.scandrix.test", "rzp_test", "secret_test", "wh_test")
	client := razorpay.NewRazorpayClient("rzp_test", "secret_test")
	client.SetBaseURL(rzpServer.URL)
	svc.SetClient(client)

	ctrl := NewBillingController(svc, nil, nil, "wh_test")
	rec := httptest.NewRecorder()
	ctrl.ProtectedRoutes().ServeHTTP(rec, reqWithProfile(http.MethodPost, "/credits/checkout", `{"teamId":"t1","creditUsd":25}`, wsID, uuid.New(), models.RoleOwner, "o@acme.io"))
	require.Equal(t, http.StatusOK, rec.Code)

	var resp razorpay.CreditCheckoutResult
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, "https://rzp.io/i/plink_123", resp.URL)
	assert.Equal(t, 25.0, resp.CreditUsd)
}

func TestCockpitController_AccessEntitlementFailClosed(t *testing.T) {
	wsID := uuid.New()
	userID := uuid.New()
	resolver := license.NewResolver(nil, nil) // resolves Community (no DORA)
	ctrl := NewCockpitController(nil).WithEntitlements(resolver)

	rec := httptest.NewRecorder()
	ctrl.Routes().ServeHTTP(rec, reqWithProfile(http.MethodGet, "/access", "", wsID, userID, models.RoleOwner, "o@acme.io"))
	require.Equal(t, http.StatusOK, rec.Code)
	var out map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	assert.Equal(t, false, out["allowed"])
}

var _ = errors.New
var _ = bytes.NewBuffer
