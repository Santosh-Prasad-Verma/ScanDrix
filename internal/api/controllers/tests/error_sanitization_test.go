package controllers_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/api/controllers"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/enterprise/rbac"
	"github.com/scandrix/backend/internal/rules/drixy/application/usecases"
	"github.com/scandrix/backend/internal/rules/drixy/domain/contracts"
	"github.com/scandrix/backend/internal/rules/drixy/domain/entities"
	"github.com/scandrix/backend/pkg/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type failingRuleLikeSvc struct{ err error }

func (f failingRuleLikeSvc) SetFeedback(_ context.Context, _, _ string, _ entities.RuleFeedbackType, _ string) (*entities.RuleLikeEntity, error) {
	return nil, f.err
}
func (f failingRuleLikeSvc) CountByRule(_ context.Context, _, _ string) (int, error) {
	return 0, f.err
}
func (f failingRuleLikeSvc) TopByLanguage(_ context.Context, _ string, _ int) ([]map[string]any, error) {
	return nil, f.err
}
func (f failingRuleLikeSvc) GetAllRulesWithFeedback(_ context.Context, _, _ string) ([]contracts.RuleFeedbackSummary, error) {
	return nil, f.err
}
func (f failingRuleLikeSvc) RemoveFeedback(_ context.Context, _, _, _ string) (bool, error) {
	return false, f.err
}

type failingAssignmentStore struct{ err error }

func (f failingAssignmentStore) SaveAssignment(_ context.Context, _ *rbac.UserRepositoryAssignment) error {
	return f.err
}
func (f failingAssignmentStore) GetAssignment(_ context.Context, _, _ uuid.UUID) (*rbac.UserRepositoryAssignment, error) {
	return nil, f.err
}
func (f failingAssignmentStore) DeleteAssignment(_ context.Context, _, _ uuid.UUID) error {
	return f.err
}

type failingOrgParamsRepo struct{ err error }

func (f failingOrgParamsRepo) ListWorkspacesForUser(_ context.Context, _ string) ([]models.Workspace, error) {
	return nil, f.err
}
func (f failingOrgParamsRepo) GetOrganizationParameter(_ context.Context, _ uuid.UUID, _ string) (*models.OrganizationParameter, error) {
	return nil, f.err
}
func (f failingOrgParamsRepo) SetOrganizationParameter(_ context.Context, _ uuid.UUID, _ string, _ []byte, _ string) error {
	return f.err
}
func (f failingOrgParamsRepo) DeleteOrganizationParameter(_ context.Context, _ uuid.UUID, _ string) error {
	return f.err
}
func (f failingOrgParamsRepo) ListOrganizationParameters(_ context.Context, _ uuid.UUID) ([]models.OrganizationParameter, error) {
	return nil, f.err
}

func assertSanitizedJSONError(t *testing.T, rec *httptest.ResponseRecorder, forbiddenSubstrings ...string) {
	t.Helper()
	var parsed map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &parsed), "error response must be valid JSON, got %q", rec.Body.String())
	errText, _ := parsed["error"].(string)
	require.NotEmpty(t, errText)
	for _, s := range forbiddenSubstrings {
		assert.NotContains(t, errText, s, "controller leaked internal error detail %q in body %q", s, rec.Body.String())
	}
}

func TestControllers_SanitizeInternalErrorsAndValidJSON(t *testing.T) {
	wsID := uuid.New()
	userID := uuid.New()
	rawDBErr := errors.New(`pq: relation "internal_secret_tokens" does not exist: "injected_quote"`)

	authCtx := func(role models.UserRole) context.Context {
		ctx := auth.WithWorkspaceContext(context.Background(), wsID)
		return auth.WithAccountContext(ctx, &models.AccountProfile{
			ID:          userID,
			WorkspaceID: wsID,
			Email:       "admin@scandrix.dev",
			Role:        role,
		})
	}

	t.Run("RuleLikeController does not break JSON or leak SQL errors", func(t *testing.T) {
		ctrl := controllers.NewRuleLikeController(
			usecases.NewSetRuleLikeUseCase(failingRuleLikeSvc{err: rawDBErr}),
			usecases.NewRemoveRuleLikeUseCase(failingRuleLikeSvc{err: rawDBErr}),
		)
		r := ctrl.Routes()
		req := httptest.NewRequest(http.MethodPost, "/rule-1/feedback", bytes.NewBufferString(`{"feedback":"LIKE"}`)).WithContext(authCtx(models.RoleMember))
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusInternalServerError, rec.Code)
		assertSanitizedJSONError(t, rec, "pq:", "internal_secret_tokens", "injected_quote")
	})

	t.Run("PermissionsController does not leak internal store errors", func(t *testing.T) {
		ctrl := controllers.NewPermissionsController(failingAssignmentStore{err: rawDBErr})
		r := ctrl.Routes()
		req := httptest.NewRequest(http.MethodGet, "/users/"+userID.String()+"/repositories", nil).WithContext(authCtx(models.RoleAdmin))
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusInternalServerError, rec.Code)
		assertSanitizedJSONError(t, rec, "pq:", "internal_secret_tokens", "injected_quote")
	})

	t.Run("OrganizationParametersController does not leak DB errors", func(t *testing.T) {
		ctrl := controllers.NewOrganizationParametersController(failingOrgParamsRepo{err: rawDBErr})
		r := ctrl.Routes()
		req := httptest.NewRequest(http.MethodGet, "/find-by-key?key=custom_key", nil).WithContext(authCtx(models.RoleAdmin))
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusInternalServerError, rec.Code)
		assertSanitizedJSONError(t, rec, "pq:", "internal_secret_tokens", "injected_quote")
	})

	t.Run("DrixyRulesController does not leak raw JSON parse internals", func(t *testing.T) {
		ctrl := controllers.NewDrixyRulesController(controllers.DrixyRulesUseCases{})
		r := ctrl.Routes()
		req := httptest.NewRequest(http.MethodPost, "/create-or-update", bytes.NewBufferString(`{not-json`)).WithContext(authCtx(models.RoleAdmin))
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusBadRequest, rec.Code)
		assertSanitizedJSONError(t, rec, "invalid character", "looking for beginning")
	})
}
