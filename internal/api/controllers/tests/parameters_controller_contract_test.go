package controllers_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/api/controllers"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/pkg/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type contractParamRepo struct {
	reviewParams []byte
	repos        []database.TrackedCodeReviewConfig
}

func (r *contractParamRepo) ListWorkspacesForUser(context.Context, string) ([]models.Workspace, error) {
	return nil, nil
}

func (r *contractParamRepo) GetWorkspaceParameters(context.Context, uuid.UUID) ([]byte, []byte, error) {
	return r.reviewParams, []byte("{}"), nil
}

func (r *contractParamRepo) UpdateWorkspaceReviewParameters(_ context.Context, _ uuid.UUID, reviewParams []byte) error {
	r.reviewParams = reviewParams
	return nil
}

func (r *contractParamRepo) UpdateWorkspaceOrgParameters(context.Context, uuid.UUID, []byte) error {
	return nil
}

func (r *contractParamRepo) ListTrackedCodeReviewConfigs(context.Context, uuid.UUID) ([]database.TrackedCodeReviewConfig, error) {
	return r.repos, nil
}

func (r *contractParamRepo) PatchScopedCodeReviewConfig(
	_ context.Context,
	_ uuid.UUID,
	repositoryID string,
	directoryID string,
	_ []string,
	patchRaw []byte,
	inheritFields []string,
) ([]byte, error) {
	// Emulate database repository patch + inherit behavior in unit tests.
	base := map[string]any{}
	if len(r.reviewParams) > 2 {
		_ = json.Unmarshal(r.reviewParams, &base)
	}
	if repositoryID == "" || repositoryID == "global" {
		var patch map[string]any
		_ = json.Unmarshal(patchRaw, &patch)
		for k, v := range patch {
			base[k] = v
		}
		for _, k := range inheritFields {
			delete(base, k)
		}
		out, _ := json.Marshal(base)
		r.reviewParams = out
		return out, nil
	}
	if directoryID == "" {
		for i := range r.repos {
			if r.repos[i].RepositoryID.String() == repositoryID {
				repoMap := map[string]any{}
				if len(r.repos[i].CodeReviewConfigRaw) > 2 {
					_ = json.Unmarshal(r.repos[i].CodeReviewConfigRaw, &repoMap)
				}
				var patch map[string]any
				_ = json.Unmarshal(patchRaw, &patch)
				for k, v := range patch {
					repoMap[k] = v
				}
				for _, k := range inheritFields {
					delete(repoMap, k)
				}
				out, _ := json.Marshal(repoMap)
				r.repos[i].CodeReviewConfigRaw = out
				return out, nil
			}
		}
	}
	return patchRaw, nil
}

func TestParametersController_FormattedCodeReviewAndDefaultsContract(t *testing.T) {
	wsID := uuid.New()
	repoID := uuid.New()
	repo := &contractParamRepo{
		reviewParams: []byte(`{"automatedReviewActive":false,"reviewMode":"heavy"}`),
		repos: []database.TrackedCodeReviewConfig{
			{
				RepositoryID:        repoID,
				NamespacePath:       "acme/api",
				IsActive:            true,
				IsTracked:           true,
				CodeReviewConfigRaw: []byte(`{"automatedReviewActive":true,"runOnDraft":true}`),
				DirectoryScopes: []database.CodeReviewDirectoryScope{
					{ID: "dir-backend", Paths: []string{"backend/"}},
				},
				DirectoryConfigsRaw: []byte(`{"dir-backend":{"runOnDraft":false}}`),
			},
		},
	}

	ctrl := controllers.NewParametersController(repo)
	routes := ctrl.Routes()

	// 1. Default code review parameters must contain full v2PromptOverrides & CustomMessageConfig shape.
	defReq := httptest.NewRequest(http.MethodGet, "/default-code-review-parameter", nil)
	defRec := httptest.NewRecorder()
	routes.ServeHTTP(defRec, defReq)
	require.Equal(t, http.StatusOK, defRec.Code)

	var defResp struct {
		StatusCode int            `json:"statusCode"`
		Data       map[string]any `json:"data"`
	}
	require.NoError(t, json.Unmarshal(defRec.Body.Bytes(), &defResp))
	v2Prompts, ok := defResp.Data["v2PromptOverrides"].(map[string]any)
	require.True(t, ok, "expected v2PromptOverrides object in defaults")
	genPrompts, ok := v2Prompts["generation"].(map[string]any)
	require.True(t, ok, "expected generation section in v2PromptOverrides")
	_, hasMain := genPrompts["main"]
	assert.True(t, hasMain, "expected generation.main default")

	customMsgs, ok := defResp.Data["customMessages"].(map[string]any)
	require.True(t, ok, "expected customMessages object in defaults")
	_, hasStart := customMsgs["startReviewMessage"]
	_, hasGlobalSettings := customMsgs["globalSettings"]
	assert.True(t, hasStart)
	assert.True(t, hasGlobalSettings)

	// 2. Formatted global code review config must wrap properties with { value, level } and include repositories + directories.
	getReq := httptest.NewRequest(http.MethodGet, "/code-review-parameter", nil)
	getReq = getReq.WithContext(auth.WithWorkspaceContext(getReq.Context(), wsID))
	getRec := httptest.NewRecorder()
	routes.ServeHTTP(getRec, getReq)
	require.Equal(t, http.StatusOK, getRec.Code)

	var getResp struct {
		StatusCode int `json:"statusCode"`
		Data       struct {
			ConfigKey   string `json:"configKey"`
			ConfigValue struct {
				ID           string                 `json:"id"`
				Name         string                 `json:"name"`
				IsSelected   bool                   `json:"isSelected"`
				Configs      map[string]any         `json:"configs"`
				Repositories []map[string]any       `json:"repositories"`
			} `json:"configValue"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(getRec.Body.Bytes(), &getResp))
	assert.Equal(t, "global", getResp.Data.ConfigValue.ID)
	assert.True(t, getResp.Data.ConfigValue.IsSelected)
	assert.Equal(t, true, getResp.Data.ConfigValue.Configs["showToggleCodeReviewVersion"])

	autoProp, ok := getResp.Data.ConfigValue.Configs["automatedReviewActive"].(map[string]any)
	require.True(t, ok, "automatedReviewActive must be a formatted property object")
	assert.Equal(t, false, autoProp["value"])
	assert.Equal(t, "global", autoProp["level"])
	assert.Equal(t, true, autoProp["overriddenValue"])
	assert.Equal(t, "default", autoProp["overriddenLevel"])

	reviewOpts, ok := getResp.Data.ConfigValue.Configs["reviewOptions"].(map[string]any)
	require.True(t, ok, "reviewOptions must be an object of formatted leaf entries")
	secOpt, ok := reviewOpts["security"].(map[string]any)
	require.True(t, ok, "reviewOptions.security must carry { value, level }")
	assert.Equal(t, true, secOpt["value"])
	assert.Equal(t, "default", secOpt["level"])

	require.Len(t, getResp.Data.ConfigValue.Repositories, 1)
	repoEntry := getResp.Data.ConfigValue.Repositories[0]
	assert.Equal(t, repoID.String(), repoEntry["id"])
	assert.Equal(t, true, repoEntry["isSelected"])
	repoCfgs := repoEntry["configs"].(map[string]any)
	repoAuto := repoCfgs["automatedReviewActive"].(map[string]any)
	assert.Equal(t, true, repoAuto["value"])
	assert.Equal(t, "repository", repoAuto["level"])
	assert.Equal(t, false, repoAuto["overriddenValue"])
	assert.Equal(t, "global", repoAuto["overriddenLevel"])

	dirs, ok := repoEntry["directories"].([]any)
	require.True(t, ok)
	require.Len(t, dirs, 1)
	dirEntry := dirs[0].(map[string]any)
	dirCfgs := dirEntry["configs"].(map[string]any)
	dirDraft := dirCfgs["runOnDraft"].(map[string]any)
	assert.Equal(t, false, dirDraft["value"])
	assert.Equal(t, "directory", dirDraft["level"])
	assert.Equal(t, true, dirDraft["overriddenValue"])
	assert.Equal(t, "repository", dirDraft["overriddenLevel"])

	// 3. Partial patch & inheritFields preserve unrelated settings and remove reverted keys.
	patchBody := []byte(`{"configValue":{"runOnDraft":true},"inheritFields":["reviewMode"]}`)
	patchReq := httptest.NewRequest(http.MethodPost, "/create-or-update-code-review", bytes.NewReader(patchBody))
	patchReq = patchReq.WithContext(auth.WithWorkspaceContext(patchReq.Context(), wsID))
	patchRec := httptest.NewRecorder()
	routes.ServeHTTP(patchRec, patchReq)
	require.Equal(t, http.StatusOK, patchRec.Code)

	var persisted map[string]any
	require.NoError(t, json.Unmarshal(repo.reviewParams, &persisted))
	assert.Equal(t, false, persisted["automatedReviewActive"], "sibling setting must be preserved")
	assert.Equal(t, true, persisted["runOnDraft"])
	_, stillHasReviewMode := persisted["reviewMode"]
	assert.False(t, stillHasReviewMode, "inheritFields should remove reverted override")

	// 4. find-by-key?key=language_config returns string, not wrapped object.
	langReq := httptest.NewRequest(http.MethodGet, "/find-by-key?key=language_config", nil)
	langReq = langReq.WithContext(auth.WithWorkspaceContext(langReq.Context(), wsID))
	langRec := httptest.NewRecorder()
	routes.ServeHTTP(langRec, langReq)
	require.Equal(t, http.StatusOK, langRec.Code)

	var langResp struct {
		StatusCode int `json:"statusCode"`
		Data       struct {
			ConfigValue any `json:"configValue"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(langRec.Body.Bytes(), &langResp))
	assert.Equal(t, "en-US", langResp.Data.ConfigValue)

	// 5. find-by-key?key=code_review_config returns unformatted AutomationCodeReviewConfigType with repositories.
	crReq := httptest.NewRequest(http.MethodGet, "/find-by-key?key=code_review_config", nil)
	crReq = crReq.WithContext(auth.WithWorkspaceContext(crReq.Context(), wsID))
	crRec := httptest.NewRecorder()
	routes.ServeHTTP(crRec, crReq)
	require.Equal(t, http.StatusOK, crRec.Code)

	var crResp struct {
		StatusCode int `json:"statusCode"`
		Data       struct {
			ConfigValue struct {
				ID           string           `json:"id"`
				Repositories []map[string]any `json:"repositories"`
			} `json:"configValue"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(crRec.Body.Bytes(), &crResp))
	assert.Equal(t, "global", crResp.Data.ConfigValue.ID)
	require.Len(t, crResp.Data.ConfigValue.Repositories, 1)
}
