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
	"github.com/scandrix/backend/internal/security/kms"
	"github.com/scandrix/backend/pkg/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type memOrgParamsRepo struct {
	params    map[string]*models.OrganizationParameter
	setErr    error
	deleteErr error
}

func (m *memOrgParamsRepo) ListWorkspacesForUser(context.Context, string) ([]models.Workspace, error) {
	return nil, nil
}
func (m *memOrgParamsRepo) GetOrganizationParameter(_ context.Context, _ uuid.UUID, key string) (*models.OrganizationParameter, error) {
	return m.params[key], nil
}
func (m *memOrgParamsRepo) SetOrganizationParameter(_ context.Context, wsID uuid.UUID, key string, val []byte, desc string) error {
	if m.setErr != nil {
		return m.setErr
	}
	m.params[key] = &models.OrganizationParameter{
		ID:          uuid.New(),
		WorkspaceID: wsID,
		ConfigKey:   key,
		ConfigValue: append([]byte(nil), val...),
		Description: desc,
	}
	return nil
}
func (m *memOrgParamsRepo) DeleteOrganizationParameter(_ context.Context, _ uuid.UUID, key string) error {
	if m.deleteErr != nil {
		return m.deleteErr
	}
	delete(m.params, key)
	return nil
}
func (m *memOrgParamsRepo) ListOrganizationParameters(context.Context, uuid.UUID) ([]models.OrganizationParameter, error) {
	return nil, nil
}

func TestOrganizationParametersController_TenantCMKRevocationFailsClosed(t *testing.T) {
	t.Setenv("SCANDRIX_ENCRYPTION_KEY", "test-controller-platform-fallback-32b!")
	ctx := context.Background()
	wsID := uuid.New()

	store := kms.NewMemKMSBindingStore()
	fallback, err := kms.NewFallbackMasterKeyFromEnv("test")
	require.NoError(t, err)
	tenantProv, err := kms.NewLocalMemoryKMS("arn:aws:kms:us-east-1:999:key/org-param")
	require.NoError(t, err)

	_, err = store.UpsertBinding(ctx, kms.TenantKMSBinding{
		WorkspaceID: wsID,
		Provider:    "aws_kms",
		KeyURI:      "arn:aws:kms:us-east-1:999:key/org-param",
		Active:      true,
	})
	require.NoError(t, err)

	router := kms.NewTenantKMSRouter(store, fallback, func(kms.TenantKMSBinding) (kms.MasterKeyProvider, error) {
		return tenantProv, nil
	})
	defer router.Stop()

	repo := &memOrgParamsRepo{params: make(map[string]*models.OrganizationParameter)}
	ctrl := controllers.NewOrganizationParametersController(repo).WithKMSRouter(router)
	routes := ctrl.Routes()

	withWS := func(req *http.Request) *http.Request {
		return req.WithContext(auth.WithWorkspaceContext(req.Context(), wsID))
	}

	// 1. Save BYOK config -> encrypted under tenant CMK envelope with AAD
	payload := `{
		"key": "byok_config",
		"configValue": {
			"version": 2,
			"credentials": [
				{"id": "cred-1", "provider": "openai", "apiKey": "sk-live-secret-tenant-cmek-key-42"}
			],
			"models": [
				{"id": "m-1", "credentialId": "cred-1", "model": "gpt-4o"}
			],
			"routing": {"defaultModelId": "m-1"}
		}
	}`
	saveReq := withWS(httptest.NewRequest(http.MethodPost, "/create-or-update", bytes.NewReader([]byte(payload))))
	saveRec := httptest.NewRecorder()
	routes.ServeHTTP(saveRec, saveReq)
	require.Equal(t, http.StatusOK, saveRec.Code, saveRec.Body.String())

	stored := repo.params[models.OrgParamKeyBYOKConfig]
	require.NotNil(t, stored)
	var storedDoc struct {
		Credentials []struct {
			APIKey string `json:"apiKey"`
		} `json:"credentials"`
	}
	require.NoError(t, json.Unmarshal(stored.ConfigValue, &storedDoc))
	require.Len(t, storedDoc.Credentials, 1)
	assert.True(t, kms.IsTenantKMSEnvelope(storedDoc.Credentials[0].APIKey), "stored BYOK secret must use tenant_kms_v1 envelope")

	// 2. Fetch config while active -> returns masked secret (not envelope ciphertext)
	findReq := withWS(httptest.NewRequest(http.MethodGet, "/find-by-key?key=byok_config", nil))
	findRec := httptest.NewRecorder()
	routes.ServeHTTP(findRec, findReq)
	require.Equal(t, http.StatusOK, findRec.Code, findRec.Body.String())
	assert.NotContains(t, findRec.Body.String(), "sk-live-secret-tenant-cmek-key-42")
	assert.Contains(t, findRec.Body.String(), "sk...-42")

	// 3. Revoke workspace CMK binding -> credential decryption in test-connection / list-models MUST fail closed
	_, err = store.UpsertBinding(ctx, kms.TenantKMSBinding{
		WorkspaceID: wsID,
		Provider:    "aws_kms",
		KeyURI:      "arn:aws:kms:us-east-1:999:key/org-param",
		KeyVersion:  2,
		Active:      false,
	})
	require.NoError(t, err)

	listReq := withWS(httptest.NewRequest(http.MethodPost, "/list-models?provider=openai&credentialId=cred-1", bytes.NewReader([]byte(`{}`))))
	listRec := httptest.NewRecorder()
	routes.ServeHTTP(listRec, listReq)
	require.Equal(t, http.StatusInternalServerError, listRec.Code, listRec.Body.String())
	assert.Contains(t, listRec.Body.String(), "failed to decrypt stored credential")

	// And find-by-key masks safely without leaking ciphertext or plaintext when CMK is revoked
	findRevokedReq := withWS(httptest.NewRequest(http.MethodGet, "/find-by-key?key=byok_config", nil))
	findRevokedRec := httptest.NewRecorder()
	routes.ServeHTTP(findRevokedRec, findRevokedReq)
	require.Equal(t, http.StatusOK, findRevokedRec.Code)
	assert.NotContains(t, findRevokedRec.Body.String(), "sk-live-secret-tenant-cmek-key-42")
	assert.NotContains(t, findRevokedRec.Body.String(), "tenant_kms_v1")
}

func TestOrganizationParametersController_RejectsUnknownSettingsChecksDeleteErrAndJSON404(t *testing.T) {
	t.Setenv("KMS_MASTER_KEY", "test-controller-master-key-32bytes!")
	wsID := uuid.New()
	repo := &memOrgParamsRepo{params: make(map[string]*models.OrganizationParameter)}
	ctrl := controllers.NewOrganizationParametersController(repo)
	routes := ctrl.Routes()
	withWS := func(req *http.Request) *http.Request {
		return req.WithContext(auth.WithWorkspaceContext(req.Context(), wsID))
	}

	// 1. Unknown setting key must be rejected instead of storing unencrypted secrets
	badSettingsPayload := `{
		"key": "byok_config",
		"configValue": {
			"version": 2,
			"credentials": [
				{"id": "c1", "provider": "openai", "apiKey": "sk-test-12345678", "settings": {"headers": {"Authorization": "Bearer secret"}}}
			],
			"models": [{"id": "m1", "credentialId": "c1", "model": "gpt-4o"}],
			"routing": {"defaultModelId": "m1"}
		}
	}`
	badReq := withWS(httptest.NewRequest(http.MethodPost, "/create-or-update", bytes.NewReader([]byte(badSettingsPayload))))
	badRec := httptest.NewRecorder()
	routes.ServeHTTP(badRec, badReq)
	require.Equal(t, http.StatusBadRequest, badRec.Code, badRec.Body.String())
	assert.Contains(t, badRec.Body.String(), "Unsupported setting key")

	// 2. Save valid config then verify delete error propagates as HTTP 500
	okPayload := `{
		"key": "byok_config",
		"configValue": {
			"version": 2,
			"credentials": [{"id": "c1", "provider": "openai", "apiKey": "sk-test-12345678"}],
			"models": [{"id": "m1", "credentialId": "c1", "model": "gpt-4o"}],
			"routing": {"defaultModelId": "m1"}
		}
	}`
	saveReq := withWS(httptest.NewRequest(http.MethodPost, "/create-or-update", bytes.NewReader([]byte(okPayload))))
	saveRec := httptest.NewRecorder()
	routes.ServeHTTP(saveRec, saveReq)
	require.Equal(t, http.StatusOK, saveRec.Code, saveRec.Body.String())

	repo.deleteErr = errors.New("db write unavailable")
	delReq := withWS(httptest.NewRequest(http.MethodDelete, "/delete-byok-config", nil))
	delRec := httptest.NewRecorder()
	routes.ServeHTTP(delRec, delReq)
	require.Equal(t, http.StatusInternalServerError, delRec.Code, delRec.Body.String())

	// 3. Unknown key 404 returns application/json (not text/plain)
	notFoundReq := withWS(httptest.NewRequest(http.MethodGet, "/find-by-key?key=does_not_exist", nil))
	notFoundRec := httptest.NewRecorder()
	routes.ServeHTTP(notFoundRec, notFoundReq)
	require.Equal(t, http.StatusNotFound, notFoundRec.Code)
	assert.Contains(t, notFoundRec.Header().Get("Content-Type"), "application/json")
}
