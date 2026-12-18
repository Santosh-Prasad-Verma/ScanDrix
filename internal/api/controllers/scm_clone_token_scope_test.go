package controllers

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/sandbox/e2b"
	"github.com/scandrix/backend/pkg/models"
)

type scmCloneTokenRepoStub struct {
	*stubGitHubAppRepo
	ws             *models.Workspace
	glBbEnabled    bool
	sandboxPaused  bool
	pausedReason   string
	repoTokens     map[uuid.UUID]string
	repoScopes     map[uuid.UUID]string
	auditActions   []string
	upsertCalls    int
	revokeAllCount int64
}

func (s *scmCloneTokenRepoStub) GetWorkspaceByID(_ context.Context, id uuid.UUID) (*models.Workspace, error) {
	if s.ws != nil && s.ws.ID == id {
		cp := *s.ws
		cp.GLBBSandboxEnabled = s.glBbEnabled
		cp.SandboxPaused = s.sandboxPaused
		cp.SandboxPausedReason = s.pausedReason
		return &cp, nil
	}
	return nil, nil
}

func (s *scmCloneTokenRepoStub) ListWorkspacesForUser(_ context.Context, _ string) ([]models.Workspace, error) {
	if s.ws != nil {
		return []models.Workspace{*s.ws}, nil
	}
	return nil, nil
}

func (s *scmCloneTokenRepoStub) SetWorkspaceEnforceMFA(_ context.Context, _ uuid.UUID, enforce bool) error {
	if s.ws != nil {
		s.ws.EnforceMFA = enforce
	}
	return nil
}

func (s *scmCloneTokenRepoStub) SetWorkspaceZeroRetention(_ context.Context, _ uuid.UUID, enabled bool) error {
	if s.ws != nil {
		s.ws.ZeroRetentionEnabled = enabled
	}
	return nil
}

func (s *scmCloneTokenRepoStub) UpdateWorkspaceSandboxPolicy(
	_ context.Context,
	wsID uuid.UUID,
	glBbEnabled *bool,
	sandboxPaused *bool,
	pausedReason *string,
) (*database.WorkspaceSandboxPolicy, error) {
	if glBbEnabled != nil {
		s.glBbEnabled = *glBbEnabled
	}
	if sandboxPaused != nil {
		s.sandboxPaused = *sandboxPaused
	}
	if pausedReason != nil {
		s.pausedReason = *pausedReason
	}
	return &database.WorkspaceSandboxPolicy{
		WorkspaceID:         wsID,
		GLBBSandboxEnabled:  s.glBbEnabled,
		SandboxPaused:       s.sandboxPaused,
		SandboxPausedReason: s.pausedReason,
	}, nil
}

func (s *scmCloneTokenRepoStub) GetWorkspaceSandboxPolicy(_ context.Context, wsID uuid.UUID) (*database.WorkspaceSandboxPolicy, error) {
	return &database.WorkspaceSandboxPolicy{
		WorkspaceID:         wsID,
		GLBBSandboxEnabled:  s.glBbEnabled,
		SandboxPaused:       s.sandboxPaused,
		SandboxPausedReason: s.pausedReason,
	}, nil
}

func (s *scmCloneTokenRepoStub) ListRepoCloneTokenStatuses(_ context.Context, wsID uuid.UUID) ([]database.RepoCloneTokenStatus, error) {
	out := make([]database.RepoCloneTokenStatus, 0)
	for _, tr := range s.tracked {
		if tr.WorkspaceID != wsID {
			continue
		}
		prov := strings.ToLower(string(tr.Provider))
		if prov != "gitlab" && prov != "bitbucket" {
			continue
		}
		tok := s.repoTokens[tr.ID]
		out = append(out, database.RepoCloneTokenStatus{
			RepositoryID:  tr.ID,
			Provider:      tr.Provider,
			NamespacePath: tr.NamespacePath,
			Configured:    tok != "",
			Scopes:        s.repoScopes[tr.ID],
		})
	}
	return out, nil
}

func (s *scmCloneTokenRepoStub) UpsertRepoReadOnlyCloneToken(_ context.Context, _ uuid.UUID, repoID uuid.UUID, _ models.SCMProvider, scopes, tokenPlain string) error {
	s.upsertCalls++
	if s.repoTokens == nil {
		s.repoTokens = make(map[uuid.UUID]string)
	}
	if s.repoScopes == nil {
		s.repoScopes = make(map[uuid.UUID]string)
	}
	s.repoTokens[repoID] = tokenPlain
	s.repoScopes[repoID] = scopes
	return nil
}

func (s *scmCloneTokenRepoStub) RevokeRepoReadOnlyCloneToken(_ context.Context, _ uuid.UUID, repoID uuid.UUID) error {
	delete(s.repoTokens, repoID)
	delete(s.repoScopes, repoID)
	return nil
}

func (s *scmCloneTokenRepoStub) RevokeAllGLBBRepoCloneTokens(_ context.Context, wsID uuid.UUID) (int64, error) {
	var cnt int64
	for _, tr := range s.tracked {
		if tr.WorkspaceID != wsID {
			continue
		}
		if s.repoTokens[tr.ID] != "" {
			cnt++
			delete(s.repoTokens, tr.ID)
			delete(s.repoScopes, tr.ID)
		}
	}
	s.revokeAllCount += cnt
	return cnt, nil
}

func (s *scmCloneTokenRepoStub) InsertAuditLog(_ context.Context, _ uuid.UUID, _, _, _, action, _, _ string, _ []byte) error {
	s.auditActions = append(s.auditActions, action)
	return nil
}

func newMockGLBBTokenServer(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHdr := r.Header.Get("Authorization")
		token := strings.TrimPrefix(authHdr, "Bearer ")
		w.Header().Set("Content-Type", "application/json")

		switch {
		case strings.HasPrefix(r.URL.Path, "/api/v4/personal_access_tokens/self"):
			switch token {
			case "glpat-write-bad":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"name": "bad-write", "revoked": false, "active": true,
					"scopes": []string{"api", "write_repository"},
				})
			case "glpat-multi-bad", "glpat-ro-good":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"name": "ro-project-bot", "revoked": false, "active": true,
					"scopes": []string{"read_repository"},
				})
			default:
				w.WriteHeader(http.StatusUnauthorized)
			}
		case strings.HasPrefix(r.URL.Path, "/api/v4/projects"):
			if token == "glpat-multi-bad" {
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{"path_with_namespace": "acme/repo-one"},
					{"path_with_namespace": "acme/repo-two"},
				})
				return
			}
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"path_with_namespace": "acme/payments"},
			})
		case strings.HasPrefix(r.URL.Path, "/api/v4/user"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": 4242, "username": "project_4242_bot",
			})
		case strings.HasPrefix(r.URL.Path, "/2.0/user/permissions/repositories"):
			switch token {
			case "bb-admin-bad":
				w.Header().Set("X-OAuth-Scopes", "repository:write,account")
				_ = json.NewEncoder(w).Encode(map[string]any{"values": []any{}})
			case "bb-write-perm":
				w.Header().Set("X-OAuth-Scopes", "repository:read")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"values": []map[string]any{{
						"permission": "write",
						"repository": map[string]any{"full_name": "acme/core-lib"},
					}},
				})
			case "bb-multi-repo":
				w.Header().Set("X-OAuth-Scopes", "repository:read")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"values": []map[string]any{
						{"permission": "read", "repository": map[string]any{"full_name": "acme/core-lib"}},
						{"permission": "read", "repository": map[string]any{"full_name": "acme/other"}},
					},
				})
			case "bb-ro-good":
				w.Header().Set("X-OAuth-Scopes", "repository:read")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"values": []map[string]any{{
						"permission": "read",
						"repository": map[string]any{"full_name": "acme/core-lib"},
					}},
				})
			default:
				w.WriteHeader(http.StatusUnauthorized)
			}
		case strings.HasPrefix(r.URL.Path, "/2.0/user"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"username": "acme-ro-bot", "uuid": "{bb-uid-1}",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
}

func TestSCMCloneToken_ScopeChecksPerRepoTokensAndKillSwitch(t *testing.T) {
	wsID := uuid.New()
	glRepoID := uuid.New()
	bbRepoID := uuid.New()

	scmSrv := newMockGLBBTokenServer(t)
	defer scmSrv.Close()

	mr := miniredis.RunT(t)
	redisClient := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer redisClient.Close()
	ks := e2b.NewKillSwitchController(redisClient, "production")

	repoStub := &scmCloneTokenRepoStub{
		stubGitHubAppRepo: &stubGitHubAppRepo{
			tracked: []models.TrackedRepository{
				{ID: glRepoID, WorkspaceID: wsID, Provider: models.ProviderGitLab, NamespacePath: "acme/payments", IsActive: true},
				{ID: bbRepoID, WorkspaceID: wsID, Provider: models.ProviderBitbucket, NamespacePath: "acme/core-lib", IsActive: true},
			},
		},
		ws: &models.Workspace{ID: wsID, Name: "P008 WS", Status: models.TenantStatusActive},
	}

	intCtrl := NewIntegrationController(repoStub)
	intCtrl.SetKillSwitchController(ks)
	intCtrl.SetTokenValidator(NewTestSCMCloneTokenValidator(scmSrv.Client(), scmSrv.URL, scmSrv.URL))
	intRoutes := intCtrl.Routes()

	cmCtrl := NewCodeManagementController(repoStub)
	cmCtrl.SetTokenValidator(NewTestSCMCloneTokenValidator(scmSrv.Client(), scmSrv.URL, scmSrv.URL))
	cmRoutes := cmCtrl.Routes()

	orgCtrl := NewOrganizationController(repoStub).WithKillSwitch(ks)
	orgRoutes := orgCtrl.Routes()

	reqAs := func(routes http.Handler, role models.UserRole, method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
		ctx := auth.WithWorkspaceContext(req.Context(), wsID)
		ctx = auth.WithAccountContext(ctx, &models.AccountProfile{
			ID: uuid.New(), WorkspaceID: wsID, Email: "owner@acme.dev", Role: role,
		})
		rec := httptest.NewRecorder()
		routes.ServeHTTP(rec, req.WithContext(ctx))
		return rec
	}

	t.Run("handleConnectSCM rejects self-hosted GitLab host before calling upstream", func(t *testing.T) {
		defaultCtrl := NewIntegrationController(repoStub)
		rec := reqAs(defaultCtrl.Routes(), models.RoleAdmin, http.MethodPost, "/connect", `{
			"provider":"gitlab","base_url":"https://gitlab.selfhosted.internal","access_token":"glpat-any"
		}`)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "DISALLOWED_SCM_HOST") {
			t.Fatalf("expected 400 DISALLOWED_SCM_HOST, got %d: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("rejects GitLab write PAT and multi-repo PAT across /connect, /auth-integration, and /repo-clone-tokens", func(t *testing.T) {
		for _, tok := range []string{"glpat-write-bad", "glpat-multi-bad"} {
			rec1 := reqAs(intRoutes, models.RoleAdmin, http.MethodPost, "/connect", `{"provider":"gitlab","access_token":"`+tok+`"}`)
			if rec1.Code != http.StatusBadRequest || !strings.Contains(rec1.Body.String(), "UNSAFE_TOKEN_SCOPE") {
				t.Fatalf("/connect expected 400 UNSAFE_TOKEN_SCOPE for %s, got %d: %s", tok, rec1.Code, rec1.Body.String())
			}
			rec2 := reqAs(cmRoutes, models.RoleAdmin, http.MethodPost, "/auth-integration", `{"integrationType":"GITLAB","token":"`+tok+`","orgName":"acme"}`)
			if rec2.Code != http.StatusBadRequest || !strings.Contains(rec2.Body.String(), "UNSAFE_TOKEN_SCOPE") {
				t.Fatalf("/auth-integration expected 400 UNSAFE_TOKEN_SCOPE for %s, got %d: %s", tok, rec2.Code, rec2.Body.String())
			}
			rec3 := reqAs(intRoutes, models.RoleAdmin, http.MethodPut, "/repo-clone-tokens/"+glRepoID.String(), `{"access_token":"`+tok+`"}`)
			if rec3.Code != http.StatusBadRequest || !strings.Contains(rec3.Body.String(), "UNSAFE_TOKEN_SCOPE") {
				t.Fatalf("PUT /repo-clone-tokens expected 400 UNSAFE_TOKEN_SCOPE for %s, got %d: %s", tok, rec3.Code, rec3.Body.String())
			}
		}
		if repoStub.upsertCalls != 0 {
			t.Fatalf("expected 0 repo token upserts on rejected PATs, got %d", repoStub.upsertCalls)
		}
	})

	t.Run("rejects Bitbucket write/admin/multi-repo tokens and accepts single-repo read tokens", func(t *testing.T) {
		for _, badTok := range []string{"bb-admin-bad", "bb-write-perm", "bb-multi-repo"} {
			rec := reqAs(intRoutes, models.RoleAdmin, http.MethodPut, "/repo-clone-tokens/"+bbRepoID.String(), `{"access_token":"`+badTok+`"}`)
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "UNSAFE_TOKEN_SCOPE") {
				t.Fatalf("expected 400 UNSAFE_TOKEN_SCOPE for Bitbucket %s, got %d: %s", badTok, rec.Code, rec.Body.String())
			}
		}

		if rec := reqAs(intRoutes, models.RoleAdmin, http.MethodPut, "/repo-clone-tokens/"+glRepoID.String(), `{"access_token":"glpat-ro-good"}`); rec.Code != http.StatusOK {
			t.Fatalf("expected 200 OK saving single-repo GL token, got %d: %s", rec.Code, rec.Body.String())
		}
		if rec := reqAs(intRoutes, models.RoleAdmin, http.MethodPost, "/repo-clone-tokens/"+bbRepoID.String()+"/rotate", `{"access_token":"bb-ro-good"}`); rec.Code != http.StatusOK {
			t.Fatalf("expected 200 OK rotating single-repo BB token, got %d: %s", rec.Code, rec.Body.String())
		}

		listRec := reqAs(intRoutes, models.RoleAdmin, http.MethodGet, "/repo-clone-tokens", "")
		if listRec.Code != http.StatusOK || !strings.Contains(listRec.Body.String(), `"configured":true`) {
			t.Fatalf("expected configured tokens in GET /repo-clone-tokens, got %d: %s", listRec.Code, listRec.Body.String())
		}
		if strings.Contains(listRec.Body.String(), "glpat-ro-good") || strings.Contains(listRec.Body.String(), "bb-ro-good") {
			t.Fatal("security violation: plaintext repo clone token appeared in list response")
		}
	})

	t.Run("security-policy toggles glBbSandboxEnabled and sandboxPaused cleanly, and gl-bb-kill-switch revokes all + pauses Redis", func(t *testing.T) {
		enableRec := reqAs(orgRoutes, models.RoleOwner, http.MethodPatch, "/security-policy", `{"glBbSandboxEnabled":true}`)
		if enableRec.Code != http.StatusOK || !repoStub.glBbEnabled {
			t.Fatalf("expected glBbSandboxEnabled=true, got %d (%v): %s", enableRec.Code, repoStub.glBbEnabled, enableRec.Body.String())
		}

		ksRec := reqAs(intRoutes, models.RoleAdmin, http.MethodPost, "/gl-bb-kill-switch", `{"pauseSandboxes":true,"revokeAllTokens":true,"reason":"incident-42"}`)
		if ksRec.Code != http.StatusOK {
			t.Fatalf("expected 200 from gl-bb-kill-switch, got %d: %s", ksRec.Code, ksRec.Body.String())
		}
		if len(repoStub.repoTokens) != 0 || repoStub.revokeAllCount != 2 || repoStub.glBbEnabled || !repoStub.sandboxPaused {
			t.Fatalf("expected all GL/BB tokens purged and workspace paused, got tokens=%d revoked=%d glBb=%v paused=%v",
				len(repoStub.repoTokens), repoStub.revokeAllCount, repoStub.glBbEnabled, repoStub.sandboxPaused)
		}
		paused, reason, err := ks.IsWorkspacePaused(context.Background(), wsID.String())
		if err != nil || !paused || reason != "incident-42" {
			t.Fatalf("expected Redis KillSwitch workspace paused with reason 'incident-42', got paused=%v reason=%q err=%v", paused, reason, err)
		}
	})
}
