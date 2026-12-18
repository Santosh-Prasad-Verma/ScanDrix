package controllers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/enterprise/rbac"
	"github.com/scandrix/backend/internal/sandbox/contracts"
	"github.com/scandrix/backend/internal/sandbox/previewdast"
	"github.com/scandrix/backend/pkg/models"
)

type stubOracleStore struct {
	mu         sync.Mutex
	authorized map[uuid.UUID]bool
	results    []previewdast.OracleVerificationResult
}

func (s *stubOracleStore) SaveVerification(_ context.Context, v previewdast.OracleVerificationResult) (*previewdast.OracleVerificationResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.results = append(s.results, v)
	return &v, nil
}

func (s *stubOracleStore) ListVerifications(_ context.Context, wsID, repoID uuid.UUID, _ int) ([]previewdast.OracleVerificationResult, error) {
	return nil, nil
}

func (s *stubOracleStore) IsRepositoryAuthorized(_ context.Context, _, repoID uuid.UUID) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.authorized[repoID], nil
}

func (s *stubOracleStore) SetRepositoryAuthorization(_ context.Context, _, repoID, _ uuid.UUID, auth bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.authorized == nil {
		s.authorized = make(map[uuid.UUID]bool)
	}
	s.authorized[repoID] = auth
	return nil
}

type stubOracleRepos struct {
	repos map[uuid.UUID]*models.TrackedRepository
}

func (s *stubOracleRepos) GetTrackedRepositoryByID(_ context.Context, wsID, repoID uuid.UUID) (*models.TrackedRepository, error) {
	r, ok := s.repos[repoID]
	if !ok || r.WorkspaceID != wsID {
		return nil, pgx.ErrNoRows
	}
	return r, nil
}

type stubRemoteOracleSandboxProv struct {
	seenCloneURLs []string
	onRunExploit  func(env map[string]string)
}

func (p *stubRemoteOracleSandboxProv) IsAvailable() bool { return true }
func (p *stubRemoteOracleSandboxProv) CreateSandboxWithRepo(_ context.Context, params contracts.CreateSandboxParams) (contracts.SandboxInstance, error) {
	p.seenCloneURLs = append(p.seenCloneURLs, params.CloneURL)
	return &stubRemoteOracleSandboxInst{
		id:           uuid.New(),
		role:         params.SandboxMetadata["role"],
		onRunExploit: p.onRunExploit,
	}, nil
}

type stubRemoteOracleSandboxInst struct {
	id           uuid.UUID
	role         string
	onRunExploit func(env map[string]string)
}

func (s *stubRemoteOracleSandboxInst) GetID() uuid.UUID                         { return s.id }
func (s *stubRemoteOracleSandboxInst) GetTier() contracts.SandboxTier           { return contracts.TierMicroVM }
func (s *stubRemoteOracleSandboxInst) GetRepoDir() string                       { return "/workspace" }
func (s *stubRemoteOracleSandboxInst) GetBaseBranch() string                    { return "main" }
func (s *stubRemoteOracleSandboxInst) RemoteCommands() contracts.RemoteCommands { return nil }
func (s *stubRemoteOracleSandboxInst) ReadFile(_ string) ([]byte, error) {
	return nil, errors.New("not found")
}
func (s *stubRemoteOracleSandboxInst) WriteFile(_ string, _ []byte) error { return nil }
func (s *stubRemoteOracleSandboxInst) Cleanup(_ context.Context) error    { return nil }
func (s *stubRemoteOracleSandboxInst) Destroy(_ context.Context) error    { return nil }
func (s *stubRemoteOracleSandboxInst) RunCommand(_ context.Context, _ contracts.CommandRequest) (*contracts.CommandResult, error) {
	return &contracts.CommandResult{ExitCode: 0}, nil
}
func (s *stubRemoteOracleSandboxInst) Run(_ context.Context, _ string, env map[string]string, _ time.Duration) (*contracts.SandboxRunResult, error) {
	if s.role == "effect_oracle_exploit_vm" && s.onRunExploit != nil {
		s.onRunExploit(env)
	}
	return &contracts.SandboxRunResult{ExitCode: 0}, nil
}

func TestSecurityV2Controller_ThreeTierRBACAndSBOMEndpoint(t *testing.T) {
	pe := rbac.NewPolicyEngine()
	wsID := uuid.New()
	repoID := uuid.New()
	otherRepoID := uuid.New()

	oracleStore := &stubOracleStore{authorized: map[uuid.UUID]bool{}}
	repoLookup := &stubOracleRepos{
		repos: map[uuid.UUID]*models.TrackedRepository{
			repoID: {
				ID:            repoID,
				WorkspaceID:   wsID,
				Provider:      models.ProviderGitHub,
				NamespacePath: "acme/core",
				DefaultBranch: "main",
				IsActive:      true,
			},
			otherRepoID: {
				ID:            otherRepoID,
				WorkspaceID:   uuid.New(),
				Provider:      models.ProviderGitHub,
				NamespacePath: "other/secret",
				DefaultBranch: "main",
				IsActive:      true,
			},
		},
	}
	ctrl := NewSecurityV2Controller(nil, nil, nil).
		WithOracleTestOverrides(oracleStore, repoLookup, nil)
	router := ctrl.Routes(pe)

	callAs := func(role models.UserRole, method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, bytes.NewBufferString(body))
		ctx := auth.WithAccountContext(context.Background(), &models.AccountProfile{
			ID:          uuid.New(),
			WorkspaceID: wsID,
			Role:        role,
			Email:       "tester@scandrix.dev",
		})
		ctx = auth.WithWorkspaceContext(ctx, wsID)
		req = req.WithContext(ctx)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	// Viewer: Read allowed, Write & Admin denied
	if rec := callAs(models.RoleViewer, http.MethodGet, "/findings", ""); rec.Code != http.StatusOK {
		t.Fatalf("Viewer GET /findings expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := callAs(models.RoleViewer, http.MethodPost, "/sbom/generate", `{"repositoryId":"`+repoID.String()+`"}`); rec.Code != http.StatusForbidden {
		t.Fatalf("Viewer POST /sbom/generate expected 403, got %d", rec.Code)
	}
	if rec := callAs(models.RoleViewer, http.MethodPost, "/effect-oracle/verify", `{"repositoryId":"`+repoID.String()+`","findingFingerprint":"fp1"}`); rec.Code != http.StatusForbidden {
		t.Fatalf("Viewer POST /effect-oracle/verify expected 403, got %d", rec.Code)
	}

	// Member: Write allowed (generates DSSE-signed CycloneDX SBOM), Admin denied
	sbomBody := `{"repositoryId":"` + repoID.String() + `","repoNamespace":"acme/core","commitSha":"sha123","format":"cyclonedx-1.6","headFiles":{"go.mod":"module acme/core\nrequire github.com/pkg/errors v0.9.1\n"}}`
	if rec := callAs(models.RoleMember, http.MethodPost, "/sbom/generate", sbomBody); rec.Code != http.StatusCreated {
		t.Fatalf("Member POST /sbom/generate expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := callAs(models.RoleMember, http.MethodPost, "/effect-oracle/verify", `{"repositoryId":"`+repoID.String()+`","findingFingerprint":"fp1","workspaceAuthorized":true}`); rec.Code != http.StatusForbidden {
		t.Fatalf("Member POST /effect-oracle/verify expected 403, got %d", rec.Code)
	}

	// Admin: Even with client-supplied workspaceAuthorized=true, fail closed (403) until Owner persists DB consent!
	if rec := callAs(models.RoleAdmin, http.MethodPost, "/effect-oracle/verify", `{"repositoryId":"`+repoID.String()+`","findingFingerprint":"fp1","workspaceAuthorized":true}`); rec.Code != http.StatusForbidden {
		t.Fatalf("Admin POST /effect-oracle/verify without DB Owner consent expected 403, got %d: %s", rec.Code, rec.Body.String())
	}

	// Admin cannot grant Effect Oracle authorization (Owner-only)
	if rec := callAs(models.RoleAdmin, http.MethodPut, "/effect-oracle/authorization", `{"repositoryId":"`+repoID.String()+`","authorized":true}`); rec.Code != http.StatusForbidden {
		t.Fatalf("Admin PUT /effect-oracle/authorization expected 403, got %d", rec.Code)
	}

	// Owner cannot authorize cross-workspace repository (404)
	if rec := callAs(models.RoleOwner, http.MethodPut, "/effect-oracle/authorization", `{"repositoryId":"`+otherRepoID.String()+`","authorized":true}`); rec.Code != http.StatusNotFound {
		t.Fatalf("Owner PUT /effect-oracle/authorization for foreign repo expected 404, got %d", rec.Code)
	}

	// Owner persists consent in DB
	if rec := callAs(models.RoleOwner, http.MethodPut, "/effect-oracle/authorization", `{"repositoryId":"`+repoID.String()+`","authorized":true}`); rec.Code != http.StatusOK {
		t.Fatalf("Owner PUT /effect-oracle/authorization expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	// Reject client-supplied cloneUrl overrides (SEC-006)
	if rec := callAs(models.RoleOwner, http.MethodPost, "/effect-oracle/verify", `{"repositoryId":"`+repoID.String()+`","findingFingerprint":"fp1","cloneUrl":"https://evil.example/repo.git"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("Client-supplied cloneUrl expected 400, got %d: %s", rec.Code, rec.Body.String())
	}

	// Remote provider without SCANDRIX_OOB_PUBLIC_URL reports unavailable rather than substituting 127.0.0.1 / FileCanary
	remoteNoPub := &stubRemoteOracleSandboxProv{}
	ctrl.WithOracleTestOverrides(oracleStore, repoLookup, remoteNoPub)
	recUnavail := callAs(models.RoleAdmin, http.MethodPost, "/effect-oracle/verify", `{"repositoryId":"`+repoID.String()+`","findingFingerprint":"fp1","oracleKind":"http_oob"}`)
	if recUnavail.Code != http.StatusOK {
		t.Fatalf("Expected 200 unavailable status, got %d: %s", recUnavail.Code, recUnavail.Body.String())
	}
	var unavailRes previewdast.OracleVerificationResult
	if err := json.Unmarshal(recUnavail.Body.Bytes(), &unavailRes); err != nil {
		t.Fatal(err)
	}
	if unavailRes.Status != "unavailable" || unavailRes.Reason != "remote_sandbox_oob_collector_unconfigured" {
		t.Fatalf("expected unavailable/remote_sandbox_oob_collector_unconfigured, got %+v", unavailRes)
	}

	// Remote provider with SCANDRIX_OOB_PUBLIC_URL + public callback confirms real HTTP OOB proof using server-derived clone URL
	pubMux := chi.NewRouter()
	pubMux.HandleFunc("/public/oob/{token}", ctrl.HandlePublicOOBCallback)
	ctrl.WithPublicOOBBaseURL("https://api.scandrix.example")
	remoteWithPub := &stubRemoteOracleSandboxProv{
		onRunExploit: func(env map[string]string) {
			cb := env["SCANDRIX_OOB_CALLBACK_URL"]
			idx := strings.Index(cb, "/public/oob/")
			if idx < 0 {
				t.Errorf("expected /public/oob/ URL injected in SCANDRIX_OOB_CALLBACK_URL, got %q", cb)
				return
			}
			cbReq := httptest.NewRequest(http.MethodGet, cb[idx:], nil)
			cbRec := httptest.NewRecorder()
			pubMux.ServeHTTP(cbRec, cbReq)
			if cbRec.Code != http.StatusOK {
				t.Errorf("expected 200 from public OOB callback, got %d", cbRec.Code)
			}
		},
	}
	ctrl.WithOracleTestOverrides(oracleStore, repoLookup, remoteWithPub)
	recConf := callAs(models.RoleAdmin, http.MethodPost, "/effect-oracle/verify", `{"repositoryId":"`+repoID.String()+`","findingFingerprint":"fp-oob-live","oracleKind":"http_oob"}`)
	if recConf.Code != http.StatusOK {
		t.Fatalf("Expected 200 confirmed OOB proof, got %d: %s", recConf.Code, recConf.Body.String())
	}
	var confRes previewdast.OracleVerificationResult
	if err := json.Unmarshal(recConf.Body.Bytes(), &confRes); err != nil {
		t.Fatal(err)
	}
	if confRes.Status != "confirmed" {
		t.Fatalf("expected confirmed public OOB proof, got %+v", confRes)
	}
	if len(remoteWithPub.seenCloneURLs) == 0 || remoteWithPub.seenCloneURLs[0] != "https://github.com/acme/core.git" {
		t.Fatalf("expected server-derived clone URL https://github.com/acme/core.git, got %+v", remoteWithPub.seenCloneURLs)
	}
}
