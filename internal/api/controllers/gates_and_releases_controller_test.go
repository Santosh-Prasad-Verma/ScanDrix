package controllers

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/review/gates"
	"github.com/scandrix/backend/internal/review/releasenotes"
	"github.com/scandrix/backend/pkg/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubGatePolicyRepo struct {
	wsID   uuid.UUID
	orgRaw []byte
}

func (s *stubGatePolicyRepo) GetWorkspaceParameters(_ context.Context, _ uuid.UUID) ([]byte, []byte, error) {
	if len(s.orgRaw) == 0 {
		return []byte("{}"), []byte("{}"), nil
	}
	return []byte("{}"), s.orgRaw, nil
}

func (s *stubGatePolicyRepo) UpdateWorkspaceOrgParameters(_ context.Context, wsID uuid.UUID, orgParams []byte) error {
	s.wsID = wsID
	s.orgRaw = append([]byte(nil), orgParams...)
	return nil
}

func TestGatesAndReleasesController_FailClosedAndTenantScoped(t *testing.T) {
	wsID := uuid.New()
	gateStore := gates.NewMemGateStore()
	require.NoError(t, gateStore.SaveGateEvaluations(context.Background(), wsID, []gates.GateCheckResult{
		{RepoID: "repo-1", PullNumber: 12, HeadSHA: "abc", GateName: "severity_threshold", Mode: gates.ModeEnforce, Status: gates.StatusPass, Reason: "0 critical"},
	}))
	relStore := releasenotes.NewMemReleaseNotesStore()
	ctrl := NewGatesAndReleasesController(gateStore, relStore, releasenotes.NewGenerator(relStore, nil))

	ctx := auth.WithWorkspaceContext(context.Background(), wsID)

	// 1. Query gate evaluations
	reqG := httptest.NewRequest(http.MethodGet, "/evaluations?repositoryId=repo-1&pullNumber=12", nil).WithContext(ctx)
	rrG := httptest.NewRecorder()
	ctrl.GateRoutes().ServeHTTP(rrG, reqG)
	require.Equal(t, http.StatusOK, rrG.Code)
	var gateResp struct {
		Evaluations []gates.GateCheckResult `json:"evaluations"`
	}
	require.NoError(t, json.Unmarshal(rrG.Body.Bytes(), &gateResp))
	require.Len(t, gateResp.Evaluations, 1)

	// 2. Cross-tenant query returns 0 evaluations
	otherCtx := auth.WithWorkspaceContext(context.Background(), uuid.New())
	reqOther := httptest.NewRequest(http.MethodGet, "/evaluations?repositoryId=repo-1&pullNumber=12", nil).WithContext(otherCtx)
	rrOther := httptest.NewRecorder()
	ctrl.GateRoutes().ServeHTTP(rrOther, reqOther)
	require.Equal(t, http.StatusOK, rrOther.Code)
	var otherResp struct {
		Evaluations []gates.GateCheckResult `json:"evaluations"`
	}
	require.NoError(t, json.Unmarshal(rrOther.Body.Bytes(), &otherResp))
	assert.Empty(t, otherResp.Evaluations)

	// 3. Generate release notes
	body := []byte(`{"repositoryId":"repo-1","tagFrom":"v1.0.0","tagTo":"v1.1.0","commits":[{"sha":"1234567","subject":"feat: add gates (#12)","author":"alice"}]}`)
	reqRel := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body)).WithContext(ctx)
	rrRel := httptest.NewRecorder()
	ctrl.ReleaseNoteRoutes().ServeHTTP(rrRel, reqRel)
	require.Equal(t, http.StatusCreated, rrRel.Code)
	var note releasenotes.ReleaseNoteRecord
	require.NoError(t, json.Unmarshal(rrRel.Body.Bytes(), &note))
	assert.Equal(t, "v1.1.0", note.TagTo)
	assert.Contains(t, note.MarkdownBody, "feat: add gates")

	// 3. Policy GET/PUT RBAC + persistence
	policyRepo := &stubGatePolicyRepo{}
	ctrl.WithPolicyStore(policyRepo)
	rPol := chi.NewRouter()
	rPol.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			ctx := auth.WithWorkspaceContext(req.Context(), wsID)
			if role := req.Header.Get("X-Role"); role != "" {
				ctx = auth.WithAccountContext(ctx, &models.AccountProfile{Role: models.UserRole(role)})
			}
			next.ServeHTTP(w, req.WithContext(ctx))
		})
	})
	rPol.Mount("/gates", ctrl.GateRoutes())

	putMember := httptest.NewRequest(http.MethodPut, "/gates/policy", bytes.NewReader([]byte(`{"enabled":true,"mode":"enforce"}`)))
	putMember.Header.Set("X-Role", string(models.RoleMember))
	rrMem := httptest.NewRecorder()
	rPol.ServeHTTP(rrMem, putMember)
	assert.Equal(t, http.StatusForbidden, rrMem.Code)

	putAdmin := httptest.NewRequest(http.MethodPut, "/gates/policy", bytes.NewReader([]byte(`{"enabled":true,"mode":"enforce","requireLinkedTicket":true}`)))
	putAdmin.Header.Set("X-Role", string(models.RoleAdmin))
	rrAdm := httptest.NewRecorder()
	rPol.ServeHTTP(rrAdm, putAdmin)
	require.Equal(t, http.StatusOK, rrAdm.Code)

	rrGet := httptest.NewRecorder()
	rPol.ServeHTTP(rrGet, httptest.NewRequest(http.MethodGet, "/gates/policy", nil))
	require.Equal(t, http.StatusOK, rrGet.Code)
	assert.Contains(t, rrGet.Body.String(), `"enforce"`)
	assert.Contains(t, rrGet.Body.String(), `"requireLinkedTicket":true`)
}
