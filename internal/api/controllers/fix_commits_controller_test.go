package controllers

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/enterprise/rbac"
	"github.com/scandrix/backend/internal/provenance/intoto"
	"github.com/scandrix/backend/internal/review/fixcommits"
	sandboxContracts "github.com/scandrix/backend/internal/sandbox/contracts"
	"github.com/scandrix/backend/internal/security/kms"
	"github.com/scandrix/backend/pkg/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubFixGitCommiter struct {
	commitSHA string
	revertSHA string
}

func (s *stubFixGitCommiter) CommitToBranch(_ context.Context, _, _, _, _, _ string) (string, error) {
	return s.commitSHA, nil
}
func (s *stubFixGitCommiter) CreateBranchAndCommit(_ context.Context, _, _, _, _, _, _ string) (string, error) {
	return s.commitSHA, nil
}
func (s *stubFixGitCommiter) RevertCommit(_ context.Context, _, _, _, _ string) (string, error) {
	return s.revertSHA, nil
}

type fakeFixSandboxProvider struct {
	available bool
	exitCode  int
	runCalls  int
}

func (f *fakeFixSandboxProvider) IsAvailable() bool { return f.available }
func (f *fakeFixSandboxProvider) CreateSandboxWithRepo(_ context.Context, _ sandboxContracts.CreateSandboxParams) (sandboxContracts.SandboxInstance, error) {
	return &fakeFixSandboxInstance{id: uuid.New(), p: f}, nil
}

type fakeFixSandboxInstance struct {
	id uuid.UUID
	p  *fakeFixSandboxProvider
}

func (s *fakeFixSandboxInstance) GetID() uuid.UUID                                { return s.id }
func (s *fakeFixSandboxInstance) GetTier() sandboxContracts.SandboxTier           { return sandboxContracts.TierMicroVM }
func (s *fakeFixSandboxInstance) GetRepoDir() string                              { return "/workspace/repo" }
func (s *fakeFixSandboxInstance) GetBaseBranch() string                           { return "main" }
func (s *fakeFixSandboxInstance) RemoteCommands() sandboxContracts.RemoteCommands { return nil }
func (s *fakeFixSandboxInstance) ReadFile(string) ([]byte, error)                 { return nil, nil }
func (s *fakeFixSandboxInstance) WriteFile(string, []byte) error                  { return nil }
func (s *fakeFixSandboxInstance) Cleanup(context.Context) error                   { return nil }
func (s *fakeFixSandboxInstance) Destroy(context.Context) error                   { return nil }
func (s *fakeFixSandboxInstance) Run(_ context.Context, _ string, _ map[string]string, _ time.Duration) (*sandboxContracts.SandboxRunResult, error) {
	s.p.runCalls++
	return &sandboxContracts.SandboxRunResult{ExitCode: s.p.exitCode}, nil
}
func (s *fakeFixSandboxInstance) RunCommand(_ context.Context, _ sandboxContracts.CommandRequest) (*sandboxContracts.CommandResult, error) {
	return &sandboxContracts.CommandResult{ExitCode: s.p.exitCode}, nil
}

func TestFixCommitsController_ApplyAndRevertAndFailClosedGuards(t *testing.T) {
	wsID := uuid.New()

	// 1. Nil manager fails closed 503
	nilCtrl := NewFixCommitsController(nil)
	rNil := chi.NewRouter()
	rNil.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			next.ServeHTTP(w, req.WithContext(auth.WithWorkspaceContext(req.Context(), wsID)))
		})
	})
	rNil.Mount("/fixes", nilCtrl.Routes())
	reqNil := httptest.NewRequest(http.MethodPost, "/fixes/apply", bytes.NewReader([]byte(`{}`)))
	recNil := httptest.NewRecorder()
	rNil.ServeHTTP(recNil, reqNil)
	assert.Equal(t, http.StatusServiceUnavailable, recNil.Code)

	// 2. Real manager + attestor WITHOUT sandbox must reject spoofed client fields (422)
	_, priv, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	t.Setenv("PROVENANCE_SIGNING_KEY", base64.StdEncoding.EncodeToString(priv.Seed()))
	att, err := intoto.NewProvenanceAttestorStrictFromEnv("production")
	require.NoError(t, err)

	mgrNoSandbox := fixcommits.NewManager(
		fixcommits.NewMemFixCommitStore(),
		&stubFixGitCommiter{commitSHA: "sha_applied_1", revertSHA: "sha_reverted_2"},
		nil,
		att,
	)
	pe := rbac.NewPolicyEngine()
	ctrlNoSandbox := NewFixCommitsController(mgrNoSandbox).WithPolicyEngine(pe)
	withRole := func(role models.UserRole, c *FixCommitsController) chi.Router {
		rt := chi.NewRouter()
		rt.Use(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				ctx := auth.WithWorkspaceContext(req.Context(), wsID)
				ctx = auth.WithAccountContext(ctx, &models.AccountProfile{Role: role, Email: "eng@acme.dev"})
				next.ServeHTTP(w, req.WithContext(ctx))
			})
		})
		rt.Mount("/fixes", c.Routes())
		return rt
	}

	// Spoofing sandboxVerified=true & verifyInSandbox=false still invokes sandbox check and fails 422
	spoofedBody, _ := json.Marshal(map[string]any{
		"repositoryId":      "repo-1",
		"repoNamespace":     "acme/app",
		"pullNumber":        12,
		"mode":              "new_branch",
		"targetBranch":      "main",
		"filePath":          "pkg/safe.go",
		"replacementCode":   "package pkg\n",
		"sandboxVerified":   true,
		"sandboxExitCode":   0,
		"verifyInSandbox":   false,
		"protectedBranches": []string{},
	})
	recSpoof := httptest.NewRecorder()
	withRole(models.RoleAdmin, ctrlNoSandbox).ServeHTTP(recSpoof, httptest.NewRequest(http.MethodPost, "/fixes/apply", bytes.NewReader(spoofedBody)))
	assert.Equal(t, http.StatusUnprocessableEntity, recSpoof.Code)

	// 3. Manager WITH real sandbox rejects client protectedBranches=[] override on main when commit_to_pr
	sb := &fakeFixSandboxProvider{available: true, exitCode: 0}
	mgr := fixcommits.NewManager(
		fixcommits.NewMemFixCommitStore(),
		&stubFixGitCommiter{commitSHA: "sha_applied_1", revertSHA: "sha_reverted_2"},
		nil,
		att,
	).WithSandboxProvider(sb)
	ctrl := NewFixCommitsController(mgr).WithPolicyEngine(pe)
	r := withRole(models.RoleAdmin, ctrl)

	protectedBody, _ := json.Marshal(map[string]any{
		"repositoryId":      "repo-1",
		"repoNamespace":     "acme/app",
		"pullNumber":        12,
		"mode":              "commit_to_pr",
		"targetBranch":      "main",
		"filePath":          "pkg/safe.go",
		"replacementCode":   "package pkg\n",
		"protectedBranches": []string{},
	})
	recProt := httptest.NewRecorder()
	r.ServeHTTP(recProt, httptest.NewRequest(http.MethodPost, "/fixes/apply", bytes.NewReader(protectedBody)))
	assert.Equal(t, http.StatusUnprocessableEntity, recProt.Code)

	// 4. RoleMember can preview (dry_run) but is forbidden (403) from branch commit mutations
	rMember := withRole(models.RoleMember, ctrl)
	dryRunBody, _ := json.Marshal(map[string]any{
		"repositoryId":    "repo-1",
		"repoNamespace":   "acme/app",
		"pullNumber":      12,
		"mode":            "dry_run",
		"targetBranch":    "feature/x",
		"filePath":        "pkg/safe.go",
		"replacementCode": "package pkg\n",
	})
	recDry := httptest.NewRecorder()
	rMember.ServeHTTP(recDry, httptest.NewRequest(http.MethodPost, "/fixes/apply", bytes.NewReader(dryRunBody)))
	assert.Equal(t, http.StatusOK, recDry.Code)

	mutateBody, _ := json.Marshal(map[string]any{
		"repositoryId":    "repo-1",
		"repoNamespace":   "acme/app",
		"pullNumber":      12,
		"mode":            "new_branch",
		"targetBranch":    "main",
		"filePath":        "pkg/safe.go",
		"replacementCode": "package pkg\n",
	})
	recForbidden := httptest.NewRecorder()
	rMember.ServeHTTP(recForbidden, httptest.NewRequest(http.MethodPost, "/fixes/apply", bytes.NewReader(mutateBody)))
	assert.Equal(t, http.StatusForbidden, recForbidden.Code)

	// 5. Verified new_branch by RoleAdmin executes sandbox, returns 200 and attaches DSSE attestation
	validBody, _ := json.Marshal(map[string]any{
		"repositoryId":    "repo-1",
		"repoNamespace":   "acme/app",
		"pullNumber":      12,
		"mode":            "new_branch",
		"targetBranch":    "main",
		"filePath":        "pkg/safe.go",
		"replacementCode": "package pkg\nfunc Ok() bool { return true }\n",
	})
	recApply := httptest.NewRecorder()
	r.ServeHTTP(recApply, httptest.NewRequest(http.MethodPost, "/fixes/apply", bytes.NewReader(validBody)))
	require.Equal(t, http.StatusOK, recApply.Code, recApply.Body.String())
	assert.Equal(t, 1, sb.runCalls)

	var applied fixcommits.FixCommitRecord
	require.NoError(t, json.Unmarshal(recApply.Body.Bytes(), &applied))
	assert.Equal(t, fixcommits.StatusApplied, applied.Status)
	assert.Equal(t, "sha_applied_1", applied.CommitSHA)
	assert.True(t, applied.SandboxVerified)
	require.NotNil(t, applied.Attestation)

	// Member cannot revert applied fix
	recRevForbidden := httptest.NewRecorder()
	rMember.ServeHTTP(recRevForbidden, httptest.NewRequest(http.MethodPost, "/fixes/"+applied.ID.String()+"/revert", bytes.NewReader([]byte(`{"repoNamespace":"acme/app"}`))))
	assert.Equal(t, http.StatusForbidden, recRevForbidden.Code)

	// Admin revert returns 200
	recRev := httptest.NewRecorder()
	r.ServeHTTP(recRev, httptest.NewRequest(http.MethodPost, "/fixes/"+applied.ID.String()+"/revert", bytes.NewReader([]byte(`{"repoNamespace":"acme/app"}`))))
	require.Equal(t, http.StatusOK, recRev.Code, recRev.Body.String())
	var reverted fixcommits.FixCommitRecord
	require.NoError(t, json.Unmarshal(recRev.Body.Bytes(), &reverted))
	assert.Equal(t, fixcommits.StatusReverted, reverted.Status)
	assert.Equal(t, "sha_reverted_2", reverted.RevertCommitSHA)
}

func TestKMSController_BindingRotateAndAttestationVerify(t *testing.T) {
	wsID := uuid.New()
	store := kms.NewMemKMSBindingStore()
	fallback, err := kms.NewLocalMemoryKMS("platform-master")
	require.NoError(t, err)
	router := kms.NewTenantKMSRouter(store, fallback, nil)

	_, priv, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	t.Setenv("PROVENANCE_SIGNING_KEY", base64.StdEncoding.EncodeToString(priv.Seed()))
	att, err := intoto.NewProvenanceAttestorStrictFromEnv("production")
	require.NoError(t, err)

	ctrl := NewKMSController(store, router).WithAttestor(att)
	r := chi.NewRouter()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			next.ServeHTTP(w, req.WithContext(auth.WithWorkspaceContext(req.Context(), wsID)))
		})
	})
	r.Mount("/kms", ctrl.Routes())
	r.Post("/attestations/verify", ctrl.HandleVerifyAttestation)

	// Unsupported provider rejected 400
	badReq := httptest.NewRequest(http.MethodPut, "/kms/binding", bytes.NewReader([]byte(`{"provider":"bogus","keyUri":"k1","active":true}`)))
	badRec := httptest.NewRecorder()
	r.ServeHTTP(badRec, badReq)
	assert.Equal(t, http.StatusBadRequest, badRec.Code)

	// Valid AWS CMEK binding saved & rotated
	putReq := httptest.NewRequest(http.MethodPut, "/kms/binding", bytes.NewReader([]byte(`{"provider":"aws_kms","keyUri":"arn:aws:kms:us-east-1:123:key/k","region":"us-east-1","active":true}`)))
	putRec := httptest.NewRecorder()
	r.ServeHTTP(putRec, putReq)
	require.Equal(t, http.StatusOK, putRec.Code, putRec.Body.String())

	rotRec := httptest.NewRecorder()
	r.ServeHTTP(rotRec, httptest.NewRequest(http.MethodPost, "/kms/rotate", nil))
	require.Equal(t, http.StatusOK, rotRec.Code)
	var rotated kms.TenantKMSBinding
	require.NoError(t, json.Unmarshal(rotRec.Body.Bytes(), &rotated))
	assert.Equal(t, 2, rotated.KeyVersion)

	// Verify DSSE attestation envelope via API
	env, err := att.AttestAndSign(intoto.ReviewAttestationPredicate{
		WorkspaceID:       wsID,
		RepoNamespace:     "acme/api",
		CommitSHA:         "deadbeef",
		PullRequestNumber: 5,
		Decision:          intoto.DecisionApproved,
		AttestedAt:        time.Now().UTC(),
	})
	require.NoError(t, err)
	envBytes, _ := json.Marshal(env)
	verRec := httptest.NewRecorder()
	r.ServeHTTP(verRec, httptest.NewRequest(http.MethodPost, "/attestations/verify", bytes.NewReader(envBytes)))
	require.Equal(t, http.StatusOK, verRec.Code, verRec.Body.String())
}
