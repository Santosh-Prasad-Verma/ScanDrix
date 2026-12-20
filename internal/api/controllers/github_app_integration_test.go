package controllers

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/auth/oauth"
	"github.com/scandrix/backend/internal/codeanalysis/graph"
	"github.com/scandrix/backend/internal/database"
	platformgithub "github.com/scandrix/backend/internal/platform/github"
	"github.com/scandrix/backend/pkg/models"
)

type stubGitHubAppRepo struct {
	mu             sync.Mutex
	connections    []models.IntegrationConnection
	tracked        []models.TrackedRepository
	upserted       []models.IntegrationConnection
	webhookSecrets map[string]string
}

func (s *stubGitHubAppRepo) ListIntegrationConnections(_ context.Context, wsID uuid.UUID) ([]models.IntegrationConnection, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []models.IntegrationConnection
	for _, c := range s.connections {
		if c.WorkspaceID == wsID {
			out = append(out, c)
		}
	}
	return out, nil
}

func (s *stubGitHubAppRepo) GetIntegrationConnection(_ context.Context, wsID uuid.UUID, provider models.SCMProvider) (*models.IntegrationConnection, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.connections {
		if c.WorkspaceID == wsID && c.Provider == provider {
			cp := c
			return &cp, nil
		}
	}
	return nil, nil
}

func (s *stubGitHubAppRepo) GetIntegrationConnectionByID(_ context.Context, wsID, id uuid.UUID) (*models.IntegrationConnection, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.connections {
		if c.WorkspaceID == wsID && c.ID == id {
			cp := c
			return &cp, nil
		}
	}
	return nil, nil
}

func (s *stubGitHubAppRepo) ListTrackedRepositories(_ context.Context, wsID uuid.UUID) ([]models.TrackedRepository, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []models.TrackedRepository
	for _, tr := range s.tracked {
		if tr.WorkspaceID == wsID {
			out = append(out, tr)
		}
	}
	return out, nil
}

func (s *stubGitHubAppRepo) UpsertGitHubAppInstallation(_ context.Context, wsID uuid.UUID, accountName string, installationID int64, repoCount int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	conn := models.IntegrationConnection{
		ID:             uuid.New(),
		WorkspaceID:    wsID,
		Provider:       models.ProviderGitHub,
		AccountName:    accountName,
		AuthType:       "app",
		InstallationID: installationID,
		IsConnected:    true,
		RepoCount:      repoCount,
		CreatedAt:      time.Now().UTC(),
		UpdatedAt:      time.Now().UTC(),
	}
	s.upserted = append(s.upserted, conn)
	for i := range s.connections {
		if s.connections[i].WorkspaceID == wsID && s.connections[i].Provider == models.ProviderGitHub {
			s.connections[i] = conn
			return nil
		}
	}
	s.connections = append(s.connections, conn)
	return nil
}

func (s *stubGitHubAppRepo) UpsertIntegrationConnectionWithSecret(context.Context, uuid.UUID, models.SCMProvider, string, string, string, bool, int) error {
	return nil
}

func (s *stubGitHubAppRepo) UpsertIntegrationConnection(context.Context, uuid.UUID, models.SCMProvider, string, string, bool, int) error {
	return nil
}

func (s *stubGitHubAppRepo) GetFindingByID(context.Context, uuid.UUID, uuid.UUID) (*models.CodeFinding, error) {
	return nil, nil
}

func (s *stubGitHubAppRepo) InsertFindingTicket(context.Context, uuid.UUID, uuid.UUID, string, string, string) error {
	return nil
}

func (s *stubGitHubAppRepo) GetTicketsForFinding(context.Context, uuid.UUID, uuid.UUID) ([]database.FindingTicketRecord, error) {
	return nil, nil
}

func (s *stubGitHubAppRepo) GetTicketsForReview(context.Context, uuid.UUID, uuid.UUID) ([]database.FindingTicketRecord, error) {
	return nil, nil
}

func (s *stubGitHubAppRepo) GetPMAutoTicketConfig(context.Context, uuid.UUID, uuid.UUID) (*database.PMAutoTicketConfig, error) {
	return nil, nil
}

func (s *stubGitHubAppRepo) SetPMAutoTicketConfig(context.Context, database.PMAutoTicketConfig) error {
	return nil
}

func (s *stubGitHubAppRepo) TrackRepository(_ context.Context, wsID uuid.UUID, provider models.SCMProvider, externalID, namespacePath, defaultBranch string) (*models.TrackedRepository, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tr := models.TrackedRepository{
		ID:            uuid.New(),
		WorkspaceID:   wsID,
		Provider:      provider,
		ExternalID:    externalID,
		NamespacePath: namespacePath,
		DefaultBranch: defaultBranch,
		IsActive:      true,
	}
	s.tracked = append(s.tracked, tr)
	return &tr, nil
}

func (s *stubGitHubAppRepo) UpdateIntegrationRepoCount(context.Context, uuid.UUID, int) error {
	return nil
}

func (s *stubGitHubAppRepo) DeleteIntegrationConnection(context.Context, uuid.UUID, models.SCMProvider) error {
	return nil
}

func (s *stubGitHubAppRepo) UntrackAllRepositories(context.Context, uuid.UUID, models.SCMProvider) error {
	return nil
}

func (s *stubGitHubAppRepo) SetWebhookSecretForRepo(_ context.Context, wsID uuid.UUID, provider, namespacePath, secretPlain string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.webhookSecrets == nil {
		s.webhookSecrets = make(map[string]string)
	}
	s.webhookSecrets[wsID.String()+":"+provider+":"+namespacePath] = secretPlain
	return nil
}

func (s *stubGitHubAppRepo) InsertAuditLog(context.Context, uuid.UUID, string, string, string, string, string, string, []byte) error {
	return nil
}

func (s *stubGitHubAppRepo) GetASTNodesByRepository(context.Context, uuid.UUID, uuid.UUID) ([]graph.ASTNode, error) {
	return nil, nil
}

type rewriteHostTransport struct {
	target *url.URL
	inner  http.RoundTripper
}

func (rt *rewriteHostTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.URL.Scheme = rt.target.Scheme
	clone.URL.Host = rt.target.Host
	return rt.inner.RoundTrip(clone)
}

func testRSAKeyPEM(t *testing.T) []byte {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate RSA key: %v", err)
	}
	return pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(key),
	})
}

func TestGitHubAppLinkInstallationOwnershipAndPersistence(t *testing.T) {
	allowedInstallations := []map[string]any{
		{"id": 99887766},
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/login/oauth/access_token":
			_ = json.NewEncoder(w).Encode(map[string]string{
				"access_token": "ghu_verified_user_token",
			})
		case "/user/installations":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"total_count":   len(allowedInstallations),
				"installations": allowedInstallations,
			})
		case "/app/installations/99887766":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":      99887766,
				"account": map[string]string{"login": "acme-org"},
			})
		case "/app/installations/99887766/access_tokens":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"token":      "ghs_inst_short_lived_token",
				"expires_at": time.Now().Add(45 * time.Minute).UTC().Format(time.RFC3339),
			})
		case "/installation/repositories":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"total_count": 3,
				"repositories": []map[string]any{
					{
						"id":             101,
						"name":           "core",
						"full_name":      "acme-org/core",
						"default_branch": "main",
						"html_url":       "https://github.com/acme-org/core",
						"language":       "Go",
						"private":        true,
						"owner":          map[string]string{"login": "acme-org"},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	targetURL, _ := url.Parse(srv.URL)
	proxyClient := &http.Client{
		Transport: &rewriteHostTransport{target: targetURL, inner: srv.Client().Transport},
	}

	rotator, err := platformgithub.NewAppTokenRotator("5958003", testRSAKeyPEM(t))
	if err != nil {
		t.Fatalf("NewAppTokenRotator: %v", err)
	}
	rotator.SetHTTPClient(proxyClient)

	oauthSvc := oauth.NewOAuthService(
		oauth.ProviderConfig{
			ClientID:     "app-client-id",
			ClientSecret: "app-client-secret",
			TokenURL:     srv.URL + "/login/oauth/access_token",
		},
		oauth.ProviderConfig{},
	)
	oauthSvc.SetHTTPClient(srv.Client())

	repo := &stubGitHubAppRepo{}
	ctrl := NewGitHubController(repo)
	ctrl.githubAPIBase = srv.URL
	ctrl.httpClient = srv.Client()
	ctrl.SetAppIntegrationDeps(oauthSvc, rotator, "app-client-id", "app-client-secret")

	wsID := uuid.New()
	router := ctrl.Routes()

	// 1. Rejects installation_id not owned by the GitHub user (F-IDOR).
	unownedBody, _ := json.Marshal(map[string]any{
		"installation_id": 12345678,
		"code":            "oauth-code",
		"setup_action":    "install",
	})
	req := httptest.NewRequest(http.MethodPost, "/installation", bytes.NewReader(unownedBody))
	req = req.WithContext(auth.WithWorkspaceContext(req.Context(), wsID))
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 Forbidden for unowned installation_id, got %d: %s", rec.Code, rec.Body.String())
	}

	// 2. Accepts owned installation_id and persists connection.
	ownedBody, _ := json.Marshal(map[string]any{
		"installation_id": 99887766,
		"code":            "oauth-code",
		"setup_action":    "install",
	})
	req = httptest.NewRequest(http.MethodPost, "/installation", bytes.NewReader(ownedBody))
	req = req.WithContext(auth.WithWorkspaceContext(req.Context(), wsID))
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK linking owned installation, got %d: %s", rec.Code, rec.Body.String())
	}
	if len(repo.upserted) != 1 || repo.upserted[0].AccountName != "acme-org" || repo.upserted[0].InstallationID != 99887766 || repo.upserted[0].RepoCount != 3 {
		t.Fatalf("unexpected persisted installation: %+v", repo.upserted)
	}

	// 3. CodeManagementController lists repos using /installation/repositories with the minted token.
	codeCtrl := NewCodeManagementController(repo)
	codeCtrl.SetTokenRotator(rotator)
	codeCtrl.httpClient = proxyClient

	repoReq := httptest.NewRequest(http.MethodGet, "/repositories/org?provider=github", nil)
	repoReq = repoReq.WithContext(auth.WithWorkspaceContext(repoReq.Context(), wsID))
	repoRec := httptest.NewRecorder()
	codeCtrl.Routes().ServeHTTP(repoRec, repoReq)
	if repoRec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK listing installation repos, got %d: %s", repoRec.Code, repoRec.Body.String())
	}
	var reposPayload struct {
		Data []WebRepositoryItem `json:"data"`
	}
	if err := json.Unmarshal(repoRec.Body.Bytes(), &reposPayload); err != nil {
		t.Fatalf("decode repos payload: %v", err)
	}
	if len(reposPayload.Data) != 1 || reposPayload.Data[0].FullName != "acme-org/core" {
		t.Fatalf("unexpected installation repositories: %+v", reposPayload.Data)
	}
}

func TestIntegrationConnectionsDoesNotLeakEnvTokenAndReportsAppFields(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "ghp_operator_token_must_never_leak")

	repo := &stubGitHubAppRepo{}
	ctrl := NewIntegrationController(repo)
	wsID := uuid.New()

	// Empty workspace must return [] rather than reading operator GITHUB_TOKEN.
	req := httptest.NewRequest(http.MethodGet, "/connections", nil)
	req = req.WithContext(auth.WithWorkspaceContext(req.Context(), wsID))
	rec := httptest.NewRecorder()
	ctrl.Routes().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d", rec.Code)
	}
	var emptyResp struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &emptyResp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if len(emptyResp.Data) != 0 {
		t.Fatalf("expected zero connections without DB record even when GITHUB_TOKEN is set, got %+v", emptyResp.Data)
	}

	// check-connection-platform must report false when empty.
	chkReq := httptest.NewRequest(http.MethodGet, "/check-connection-platform?platform=GITHUB", nil)
	chkReq = chkReq.WithContext(auth.WithWorkspaceContext(chkReq.Context(), wsID))
	chkRec := httptest.NewRecorder()
	ctrl.Routes().ServeHTTP(chkRec, chkReq)
	var chkResp struct {
		Data struct {
			HasConnection bool `json:"hasConnection"`
		} `json:"data"`
	}
	_ = json.Unmarshal(chkRec.Body.Bytes(), &chkResp)
	if chkResp.Data.HasConnection {
		t.Fatal("expected hasConnection=false for empty workspace")
	}

	// Stored GitHub App connection reports id, organizationName, authType=app, installationId.
	_ = repo.UpsertGitHubAppInstallation(context.Background(), wsID, "acme-org", 99887766, 7)
	req = httptest.NewRequest(http.MethodGet, "/connections", nil)
	req = req.WithContext(auth.WithWorkspaceContext(req.Context(), wsID))
	rec = httptest.NewRecorder()
	ctrl.Routes().ServeHTTP(rec, req)
	var popResp struct {
		Data []struct {
			ID               string            `json:"id"`
			PlatformName     string            `json:"platformName"`
			OrganizationName string            `json:"organizationName"`
			HasConnection    bool              `json:"hasConnection"`
			Config           map[string]string `json:"config"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &popResp); err != nil {
		t.Fatalf("unmarshal populated connections: %v", err)
	}
	if len(popResp.Data) != 1 {
		t.Fatalf("expected 1 connection, got %d", len(popResp.Data))
	}
	c := popResp.Data[0]
	if c.ID == "" || c.OrganizationName != "acme-org" || c.Config["authType"] != "app" || c.Config["installationId"] != "99887766" {
		t.Fatalf("unexpected connection DTO: %+v", c)
	}
}

func TestOAuthHandoffSessionEndpointSingleUse(t *testing.T) {
	store := oauth.NewStateStore(0)
	code, err := store.StoreHandoffSession(oauth.OAuthHandoffSession{
		AccessToken:  "access-jwt-123",
		RefreshToken: "refresh-tok-456",
		UserID:       uuid.New().String(),
		WorkspaceID:  uuid.New().String(),
		Email:        "dev@scandrix.dev",
		DisplayName:  "Dev User",
		Role:         "owner",
		RedirectPath: "/setup/connecting-git-tool",
	})
	if err != nil {
		t.Fatalf("StoreHandoffSession: %v", err)
	}

	ctrl := NewAuthController(auth.NewAuthenticator("test-secret-key-32-bytes-minimum!!"), nil)
	ctrl.SetOAuthStateStore(store)
	router := ctrl.Routes()

	body, _ := json.Marshal(map[string]string{"code": code})
	req := httptest.NewRequest(http.MethodPost, "/oauth/session", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK on first handoff exchange, got %d: %s", rec.Code, rec.Body.String())
	}
	var payload struct {
		AccessToken  string `json:"accessToken"`
		RefreshToken string `json:"refreshToken"`
		RedirectURL  string `json:"redirectUrl"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode session response: %v", err)
	}
	if payload.AccessToken != "access-jwt-123" || payload.RefreshToken != "refresh-tok-456" || payload.RedirectURL != "/setup/connecting-git-tool" {
		t.Fatalf("unexpected handoff payload: %+v", payload)
	}

	// Replay attempt must fail closed.
	replayReq := httptest.NewRequest(http.MethodPost, "/oauth/session", bytes.NewReader(body))
	replayRec := httptest.NewRecorder()
	router.ServeHTTP(replayRec, replayReq)
	if replayRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on handoff code replay, got %d", replayRec.Code)
	}
}

func TestHandleSaveRepositories_AutoCreatesGitHubPATWebhooks(t *testing.T) {
	wsID := uuid.New()
	var createdPayloads []platformgithub.CreateGitHubHookRequest
	var listCalls int

	ghServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/existing/hooks":
			listCalls++
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode([]platformgithub.GitHubHook{{
				ID:     101,
				Active: true,
				Config: platformgithub.GitHubHookConfig{URL: "https://webhooks.scandrix.dev/webhooks/github"},
			}})
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/existing/hooks":
			t.Fatal("expected existing active hook not to be recreated")
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/app/hooks":
			listCalls++
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode([]platformgithub.GitHubHook{})
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/app/hooks":
			var reqBody platformgithub.CreateGitHubHookRequest
			if err := json.NewDecoder(r.Body).Decode(&reqBody); err != nil {
				t.Fatalf("decode hook req: %v", err)
			}
			createdPayloads = append(createdPayloads, reqBody)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(platformgithub.GitHubHook{
				ID:     202,
				Active: true,
				Config: reqBody.Config,
			})
		default:
			t.Fatalf("unexpected GitHub hook API request: %s %s", r.Method, r.URL.Path)
		}
	}))
	defer ghServer.Close()

	repo := &stubGitHubAppRepo{
		connections: []models.IntegrationConnection{{
			ID:             uuid.New(),
			WorkspaceID:    wsID,
			Provider:       models.ProviderGitHub,
			AccountName:    "acme",
			AuthType:       "token",
			AccessTokenEnc: "ghp_pat_test_secret",
			IsConnected:    true,
		}},
	}
	ctrl := NewCodeManagementController(repo)
	ctrl.SetGitHubAPIBase(ghServer.URL)
	ctrl.SetWebhookBaseURL("https://webhooks.scandrix.dev")

	payload := `{"repositories":[{"id":"1","full_name":"acme/existing","default_branch":"main","http_url":"https://github.com/acme/existing"},{"id":"2","full_name":"acme/app","default_branch":"main","http_url":"https://github.com/acme/app"}]}`
	req := httptest.NewRequest(http.MethodPost, "/repositories", strings.NewReader(payload))
	req = req.WithContext(auth.WithWorkspaceContext(req.Context(), wsID))
	rec := httptest.NewRecorder()
	ctrl.Routes().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Data struct {
			Success  bool `json:"success"`
			Count    int  `json:"count"`
			Webhooks struct {
				Status   string `json:"status"`
				Target   string `json:"targetUrl"`
				Created  int    `json:"created"`
				Existing int    `json:"existing"`
				Skipped  int    `json:"skipped"`
				Failed   int    `json:"failed"`
			} `json:"webhooks"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode save repos response: %v", err)
	}
	if !resp.Data.Success || resp.Data.Count != 2 || listCalls != 2 {
		t.Fatalf("unexpected save response=%+v listCalls=%d", resp.Data, listCalls)
	}
	if resp.Data.Webhooks.Status != "synced" || resp.Data.Webhooks.Created != 1 || resp.Data.Webhooks.Existing != 1 || resp.Data.Webhooks.Failed != 0 {
		t.Fatalf("unexpected webhook sync summary: %+v", resp.Data.Webhooks)
	}
	if len(createdPayloads) != 1 {
		t.Fatalf("expected 1 CreateHook call, got %d", len(createdPayloads))
	}
	hookReq := createdPayloads[0]
	savedSecret := repo.webhookSecrets[wsID.String()+":github:acme/app"]
	if hookReq.Config.URL != "https://webhooks.scandrix.dev/webhooks/github" || hookReq.Config.ContentType != "json" || hookReq.Config.Secret == "" || hookReq.Config.Secret != savedSecret {
		t.Fatalf("unexpected CreateHook config: %+v (savedSecret len=%d)", hookReq.Config, len(savedSecret))
	}

	// Non-public loopback webhook base URL must skip registering rather than sending localhost to GitHub.
	ctrlLocal := NewCodeManagementController(repo)
	ctrlLocal.SetGitHubAPIBase(ghServer.URL)
	ctrlLocal.SetWebhookBaseURL("http://localhost:8081/webhooks/github")
	localReq := httptest.NewRequest(http.MethodPost, "/repositories", strings.NewReader(`{"repositories":[{"id":"3","full_name":"acme/local","default_branch":"main","http_url":"https://github.com/acme/local"}]}`))
	localReq = localReq.WithContext(auth.WithWorkspaceContext(localReq.Context(), wsID))
	localRec := httptest.NewRecorder()
	ctrlLocal.Routes().ServeHTTP(localRec, localReq)
	var localResp struct {
		Data struct {
			Webhooks struct {
				Status  string `json:"status"`
				Skipped int    `json:"skipped"`
			} `json:"webhooks"`
		} `json:"data"`
	}
	_ = json.Unmarshal(localRec.Body.Bytes(), &localResp)
	if localResp.Data.Webhooks.Status != "skipped_no_public_url" || localResp.Data.Webhooks.Skipped != 1 {
		t.Fatalf("expected localhost webhook URL to fail closed as skipped_no_public_url, got %+v", localResp.Data.Webhooks)
	}
}

type oauthLinkRepo struct {
	AuthRepository
	user         *database.UserRecord
	workspace    *models.Workspace
	linkedConns  []models.SCMProvider
	linkedTokens []string
	linkedWsIDs  []uuid.UUID
	t            *testing.T
}

func (r *oauthLinkRepo) GetUserByEmail(_ context.Context, email string) (*database.UserRecord, error) {
	r.t.Fatalf("unexpected GetUserByEmail(%q) during workspace link flow", email)
	return nil, nil
}
func (r *oauthLinkRepo) CreateWorkspaceWithUser(_ context.Context, _ *models.Workspace, email, _, _, _ string) (*database.UserRecord, error) {
	r.t.Fatalf("unexpected CreateWorkspaceWithUser(%q) during workspace link flow", email)
	return nil, nil
}
func (r *oauthLinkRepo) GetUserByID(_ context.Context, id uuid.UUID) (*database.UserRecord, error) {
	if r.user != nil && r.user.UUID == id {
		cp := *r.user
		return &cp, nil
	}
	return nil, nil
}
func (r *oauthLinkRepo) GetWorkspaceByID(_ context.Context, id uuid.UUID) (*models.Workspace, error) {
	if r.workspace != nil && r.workspace.ID == id {
		cp := *r.workspace
		return &cp, nil
	}
	return nil, nil
}
func (r *oauthLinkRepo) TouchAccountActivity(context.Context, uuid.UUID, string) error { return nil }
func (r *oauthLinkRepo) CreateRefreshToken(context.Context, uuid.UUID, string, time.Time) error {
	return nil
}
func (r *oauthLinkRepo) UpsertIntegrationConnection(_ context.Context, wsID uuid.UUID, provider models.SCMProvider, _ string, tokenPlain string, _ bool, _ int) error {
	r.linkedWsIDs = append(r.linkedWsIDs, wsID)
	r.linkedConns = append(r.linkedConns, provider)
	r.linkedTokens = append(r.linkedTokens, tokenPlain)
	return nil
}

func TestOAuthWorkspaceLinking_AttachesToExistingWorkspaceEvenWhenEmailDiffers(t *testing.T) {
	glServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{
				"access_token": "gl_oauth_tok_abc",
				"token_type":   "Bearer",
			})
		case "/api/v4/user":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":           42,
				"username":     "corp-dev",
				"name":         "Corp Dev",
				"email":        "corp-dev@company.com", // Deliberately differs from Gmail login
				"confirmed_at": "2026-01-01T00:00:00Z",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer glServer.Close()

	wsID := uuid.New()
	userID := uuid.New()
	repo := &oauthLinkRepo{
		t: t,
		user: &database.UserRecord{
			UUID:           userID,
			Email:          "founder@gmail.com",
			Role:           "owner",
			Status:         "active",
			OrganizationID: &wsID,
		},
		workspace: &models.Workspace{
			ID:     wsID,
			Slug:   "founder-ws",
			Name:   "Founder Workspace",
			Status: models.TenantStatusActive,
		},
	}

	authSvc := auth.NewAuthenticator("test-jwt-secret-key-at-least-32-bytes")
	bearer, _, err := authSvc.GenerateTokenPairWithEmail(userID, wsID, models.RoleOwner, "founder@gmail.com")
	if err != nil {
		t.Fatalf("mint jwt: %v", err)
	}

	oauthSvc := oauth.NewOAuthService(
		oauth.ProviderConfig{},
		oauth.ProviderConfig{
			ClientID:     "gl-client-id",
			ClientSecret: "gl-client-secret",
			RedirectURI:  "https://api.scandrix.dev/api/v1/auth/oauth/gitlab/callback",
			AuthURL:      glServer.URL + "/oauth/authorize",
			TokenURL:     glServer.URL + "/oauth/token",
			UserURL:      glServer.URL + "/api/v4/user",
		},
	)
	oauthSvc.SetHTTPClient(glServer.Client())

	store := oauth.NewStateStore(0)
	ctrl := NewAuthController(authSvc, repo)
	ctrl.SetOAuthService(oauthSvc)
	ctrl.SetOAuthStateStore(store)
	router := ctrl.Routes()

	// 1. Google cannot be linked as an SCM integration.
	googleIntentReq := httptest.NewRequest(http.MethodPost, "/oauth/google/link-intent", strings.NewReader(`{}`))
	googleIntentReq.Header.Set("Authorization", "Bearer "+bearer)
	googleIntentRec := httptest.NewRecorder()
	router.ServeHTTP(googleIntentRec, googleIntentReq)
	if googleIntentRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for google link-intent, got %d", googleIntentRec.Code)
	}

	// 2. Mint authenticated link ticket for GitLab on the Gmail workspace.
	intentReq := httptest.NewRequest(http.MethodPost, "/oauth/gitlab/link-intent", strings.NewReader(`{"origin":"https://app.scandrix.dev","redirect_uri":"/setup/choosing-repositories"}`))
	intentReq.Header.Set("Authorization", "Bearer "+bearer)
	intentRec := httptest.NewRecorder()
	router.ServeHTTP(intentRec, intentReq)
	if intentRec.Code != http.StatusOK {
		t.Fatalf("expected 200 from link-intent, got %d: %s", intentRec.Code, intentRec.Body.String())
	}
	var intentResp struct {
		Ticket string `json:"ticket"`
	}
	if err := json.Unmarshal(intentRec.Body.Bytes(), &intentResp); err != nil || intentResp.Ticket == "" {
		t.Fatalf("expected non-empty link ticket, err=%v body=%s", err, intentRec.Body.String())
	}

	// 3. Exchange link_ticket in /oauth/gitlab/authorize -> capture state & browser binding cookie.
	authReq := httptest.NewRequest(http.MethodGet, "/oauth/gitlab/authorize?link_ticket="+url.QueryEscape(intentResp.Ticket), nil)
	authRec := httptest.NewRecorder()
	router.ServeHTTP(authRec, authReq)
	if authRec.Code != http.StatusFound {
		t.Fatalf("expected 302 from authorize with link_ticket, got %d: %s", authRec.Code, authRec.Body.String())
	}
	loc, _ := url.Parse(authRec.Header().Get("Location"))
	state := loc.Query().Get("state")
	if state == "" {
		t.Fatal("expected state param on authorize redirect")
	}
	var stateCookie *http.Cookie
	for _, c := range authRec.Result().Cookies() {
		if c.Name == "scandrix_oauth_state" {
			stateCookie = c
		}
	}
	if stateCookie == nil {
		t.Fatal("expected scandrix_oauth_state cookie")
	}

	// Replaying link_ticket must fail closed with 403.
	replayAuthReq := httptest.NewRequest(http.MethodGet, "/oauth/gitlab/authorize?link_ticket="+url.QueryEscape(intentResp.Ticket), nil)
	replayAuthRec := httptest.NewRecorder()
	router.ServeHTTP(replayAuthRec, replayAuthReq)
	if replayAuthRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on replayed link_ticket, got %d", replayAuthRec.Code)
	}

	// 4. Complete callback -> must bind GitLab onto Gmail wsID and issue handoff preserving founder@gmail.com.
	cbReq := httptest.NewRequest(http.MethodGet, "/oauth/gitlab/callback?code=gl_code_1&state="+url.QueryEscape(state), nil)
	cbReq.AddCookie(stateCookie)
	cbRec := httptest.NewRecorder()
	router.ServeHTTP(cbRec, cbReq)
	if cbRec.Code != http.StatusFound {
		t.Fatalf("expected 302 from callback, got %d: %s", cbRec.Code, cbRec.Body.String())
	}
	if len(repo.linkedWsIDs) != 1 || repo.linkedWsIDs[0] != wsID || repo.linkedConns[0] != models.ProviderGitLab || repo.linkedTokens[0] != "gl_oauth_tok_abc" {
		t.Fatalf("expected GitLab connection linked to existing Gmail wsID=%s, got ws=%v conns=%v", wsID, repo.linkedWsIDs, repo.linkedConns)
	}

	cbLoc, _ := url.Parse(cbRec.Header().Get("Location"))
	handoffCode := cbLoc.Query().Get("code")
	sess, ok := store.ConsumeHandoffSession(handoffCode)
	if !ok || sess == nil || sess.WorkspaceID != wsID.String() || sess.UserID != userID.String() || sess.Email != "founder@gmail.com" || sess.RedirectPath != "/setup/choosing-repositories" {
		t.Fatalf("expected handoff session to preserve original Gmail workspace/user, got %+v (ok=%v)", sess, ok)
	}
}

func TestHandleLinkInstallation_RequiresAuthorizationMetadataAndValidatesOAuthState(t *testing.T) {
	t.Setenv("APP_BASE_URL", "")
	t.Setenv("NEXTAUTH_URL", "")

	repo := &stubGitHubAppRepo{}
	oauthSvc := oauth.NewOAuthService(
		oauth.ProviderConfig{ClientID: "app-client-id", ClientSecret: "app-client-secret"},
		oauth.ProviderConfig{},
	)
	rotator, err := platformgithub.NewAppTokenRotator("999", testRSAKeyPEM(t))
	if err != nil {
		t.Fatalf("new rotator: %v", err)
	}

	ctrl := NewGitHubController(repo)
	ctrl.SetAppIntegrationDeps(oauthSvc, rotator, "app-client-id", "app-client-secret")
	wsID := uuid.New()
	otherWsID := uuid.New()
	router := ctrl.Routes()

	// 1. /installation-authorization derives safe redirect_uri from redirectOrigin when APP_BASE_URL is blank.
	authReq := httptest.NewRequest(http.MethodGet, "/installation-authorization?installationId=42&redirectOrigin="+url.QueryEscape("https://app.scandrix.example"), nil)
	authReq = authReq.WithContext(auth.WithWorkspaceContext(authReq.Context(), wsID))
	authRec := httptest.NewRecorder()
	router.ServeHTTP(authRec, authReq)
	if authRec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK from installation-authorization, got %d: %s", authRec.Code, authRec.Body.String())
	}
	var authResp struct {
		Data struct {
			URL string `json:"url"`
		} `json:"data"`
	}
	if err := json.Unmarshal(authRec.Body.Bytes(), &authResp); err != nil {
		t.Fatalf("decode auth response: %v", err)
	}
	if !strings.Contains(authResp.Data.URL, url.QueryEscape("https://app.scandrix.example/api/auth/callback/github/installation")) {
		t.Fatalf("expected redirect_uri using redirectOrigin, got %s", authResp.Data.URL)
	}

	// 2. Missing OAuth code returns structured GITHUB_AUTH_CODE_REQUIRED + requiresAuthorization=true for unlinked install.
	missingCodeBody, _ := json.Marshal(map[string]any{
		"installation_id": 99887766,
		"setup_action":    "install",
	})
	req := httptest.NewRequest(http.MethodPost, "/installation", bytes.NewReader(missingCodeBody))
	req = req.WithContext(auth.WithWorkspaceContext(req.Context(), wsID))
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when code is missing for new installation, got %d: %s", rec.Code, rec.Body.String())
	}
	var errPayload map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &errPayload); err != nil {
		t.Fatalf("decode error payload: %v", err)
	}
	if errPayload["code"] != "GITHUB_AUTH_CODE_REQUIRED" || errPayload["requiresAuthorization"] != true {
		t.Fatalf("expected structured GITHUB_AUTH_CODE_REQUIRED metadata, got %+v", errPayload)
	}

	// 3. Mismatched oauth_state workspace fails closed with 403.
	parsedAuthURL, _ := url.Parse(authResp.Data.URL)
	_ = parsedAuthURL
	if err := validateInstallationOAuthState("not-base64!!!", wsID, 99887766); err == nil {
		t.Fatal("expected invalid base64 state error")
	}
	wrongStateReqBody, _ := json.Marshal(map[string]any{
		"installation_id": 99887766,
		"code":            "oauth-code",
		"oauth_state":     "eyJ3b3Jrc3BhY2VJZCI6IjAwMDAwMDAwLTAwMDAtMDAwMC0wMDAwLTAwMDAwMDAwMDAwMSIsImluc3RhbGxhdGlvbklkIjoiOTk4ODc3NjYifQ",
	})
	stateReq := httptest.NewRequest(http.MethodPost, "/installation", bytes.NewReader(wrongStateReqBody))
	stateReq = stateReq.WithContext(auth.WithWorkspaceContext(stateReq.Context(), otherWsID))
	stateRec := httptest.NewRecorder()
	router.ServeHTTP(stateRec, stateReq)
	if stateRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on workspace mismatch oauth_state, got %d: %s", stateRec.Code, stateRec.Body.String())
	}
}
