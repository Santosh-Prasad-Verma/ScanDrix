// Copyright (c) ScanDrix Authors. All rights reserved.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).

package controllers_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/api/controllers"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/llm/byok"
	orgparamusecases "github.com/scandrix/backend/internal/organization/application/usecases/organizationparameters"
	"github.com/scandrix/backend/pkg/models"
)

type mockOrgParamRepo struct {
	params         map[string]*models.OrganizationParameter
	workspaces     []models.Workspace
	trialSyncCalls int
}

func (m *mockOrgParamRepo) SyncWorkspaceTrialBYOK(_ context.Context, _ uuid.UUID) error {
	m.trialSyncCalls++
	return nil
}

func newMockOrgParamRepo(wsID uuid.UUID) *mockOrgParamRepo {
	return &mockOrgParamRepo{
		params: make(map[string]*models.OrganizationParameter),
		workspaces: []models.Workspace{
			{ID: wsID, Name: "Acme Corp"},
		},
	}
}

func (m *mockOrgParamRepo) ListWorkspacesForUser(ctx context.Context, email string) ([]models.Workspace, error) {
	return m.workspaces, nil
}

func (m *mockOrgParamRepo) GetOrganizationParameter(ctx context.Context, wsID uuid.UUID, key string) (*models.OrganizationParameter, error) {
	if p, ok := m.params[key]; ok {
		return p, nil
	}
	return nil, nil
}

func (m *mockOrgParamRepo) SetOrganizationParameter(ctx context.Context, wsID uuid.UUID, key string, val []byte, desc string) error {
	m.params[key] = &models.OrganizationParameter{
		ID:          uuid.New(),
		WorkspaceID: wsID,
		ConfigKey:   key,
		ConfigValue: val,
		Description: desc,
		IsActive:    true,
		CreatedAt:   time.Now().UTC(),
		UpdatedAt:   time.Now().UTC(),
	}
	return nil
}

func (m *mockOrgParamRepo) DeleteOrganizationParameter(ctx context.Context, wsID uuid.UUID, key string) error {
	delete(m.params, key)
	return nil
}

func (m *mockOrgParamRepo) ListOrganizationParameters(ctx context.Context, wsID uuid.UUID) ([]models.OrganizationParameter, error) {
	var list []models.OrganizationParameter
	for _, p := range m.params {
		list = append(list, *p)
	}
	return list, nil
}

func TestOrgParams_FindByKey_DefaultsAndMasking(t *testing.T) {
	wsID := uuid.New()
	repo := newMockOrgParamRepo(wsID)
	ctrl := controllers.NewOrganizationParametersController(repo)
	routes := ctrl.Routes()

	// 1. Missing key -> 400
	req := httptest.NewRequest(http.MethodGet, "/find-by-key", nil)
	w := httptest.NewRecorder()
	routes.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for missing key, got %d", w.Code)
	}

	// 2. Query empty byok_config -> returns default template
	req = httptest.NewRequest(http.MethodGet, "/find-by-key?key=byok_config", nil)
	req = req.WithContext(auth.WithWorkspaceContext(req.Context(), wsID))
	w = httptest.NewRecorder()
	routes.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 for byok_config, got %d", w.Code)
	}

	var resp struct {
		StatusCode int `json:"statusCode"`
		Data       struct {
			ConfigKey   string          `json:"configKey"`
			ConfigValue json.RawMessage `json:"configValue"`
		} `json:"data"`
	}
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("failed decoding response: %v", err)
	}
	if resp.Data.ConfigKey != "byok_config" {
		t.Fatalf("expected configKey byok_config, got %s", resp.Data.ConfigKey)
	}

	// 3. Seed real BYOK config with plaintext secret in DB and verify it is masked
	secretKey := "sk-ant-api03-verylongsecretkeyhere-AA"
	rawConfig := fmt.Sprintf(`{
		"version": 2,
		"credentials": [
			{"id": "cred-1", "provider": "anthropic", "apiKey": "%s"}
		],
		"models": [
			{"id": "model-1", "credentialId": "cred-1", "model": "claude-3-7-sonnet"}
		],
		"routing": {"defaultModelId": "model-1"}
	}`, secretKey)

	_ = repo.SetOrganizationParameter(context.Background(), wsID, "byok_config", []byte(rawConfig), "Production BYOK")

	req = httptest.NewRequest(http.MethodGet, "/find-by-key?key=byok_config", nil)
	req = req.WithContext(auth.WithWorkspaceContext(req.Context(), wsID))
	w = httptest.NewRecorder()
	routes.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}

	bodyStr := w.Body.String()
	if bytes.Contains(w.Body.Bytes(), []byte(secretKey)) {
		t.Fatalf("CRITICAL SECURITY LEAK: Plaintext API key was returned in response: %s", bodyStr)
	}
	if !bytes.Contains(w.Body.Bytes(), []byte("sk...-AA")) {
		t.Fatalf("Expected masked key format sk...-AA, got response: %s", bodyStr)
	}
}

func TestOrgParams_CreateOrUpdate_ReferentialIntegrity(t *testing.T) {
	wsID := uuid.New()
	repo := newMockOrgParamRepo(wsID)
	ctrl := controllers.NewOrganizationParametersController(repo)
	routes := ctrl.Routes()

	// Guarantee encryption key is unset first to verify fail-closed secret handling,
	// then set a test key for happy-path persistence.
	for _, envVar := range []string{"SCANDRIX_ENCRYPTION_KEY", "BYOK_ENCRYPTION_KEY", "KMS_MASTER_KEY", "ALLOW_INSECURE_DEV_KEYS"} {
		t.Setenv(envVar, "")
	}

	// 1. Submit BYOKConfig with a dangling credential reference -> must reject with 400
	invalidPayload := map[string]any{
		"key": "byok_config",
		"configValue": map[string]any{
			"version": 2,
			"credentials": []map[string]any{
				{"id": "cred-valid", "provider": "openai", "apiKey": "sk-real-key-12345"},
			},
			"models": []map[string]any{
				{"id": "model-1", "credentialId": "cred-ghost-missing", "model": "gpt-4o"},
			},
			"routing": map[string]any{
				"defaultModelId": "model-1",
			},
		},
	}
	b, _ := json.Marshal(invalidPayload)
	req := httptest.NewRequest(http.MethodPost, "/create-or-update", bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(auth.WithWorkspaceContext(req.Context(), wsID))
	w := httptest.NewRecorder()
	routes.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 Bad Request for dangling credential reference, got %d: %s", w.Code, w.Body.String())
	}

	// 2. Submit valid BYOKConfig -> must succeed and encrypt key in repo
	validPayload := map[string]any{
		"key": "byok_config",
		"configValue": map[string]any{
			"version": 2,
			"credentials": []map[string]any{
				{"id": "cred-1", "provider": "openai", "apiKey": "sk-proj-supersecret123"},
			},
			"models": []map[string]any{
				{"id": "model-1", "credentialId": "cred-1", "model": "gpt-4o"},
			},
			"routing": map[string]any{
				"defaultModelId": "model-1",
			},
		},
	}
	// 2. Without configured master key, storing secret credentials must fail closed (503) rather than storing plaintext
	bValid, _ := json.Marshal(validPayload)
	reqFailClosed := httptest.NewRequest(http.MethodPost, "/create-or-update", bytes.NewReader(bValid))
	reqFailClosed.Header.Set("Content-Type", "application/json")
	reqFailClosed = reqFailClosed.WithContext(auth.WithWorkspaceContext(reqFailClosed.Context(), wsID))
	wFailClosed := httptest.NewRecorder()
	routes.ServeHTTP(wFailClosed, reqFailClosed)
	if wFailClosed.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 Service Unavailable without encryption key, got %d: %s", wFailClosed.Code, wFailClosed.Body.String())
	}

	// 3. With encryption key configured, submit valid BYOKConfig -> must succeed and encrypt key in repo
	t.Setenv("SCANDRIX_ENCRYPTION_KEY", "test-byok-encryption-key-32-bytes!!")
	reqValid := httptest.NewRequest(http.MethodPost, "/create-or-update", bytes.NewReader(bValid))
	reqValid.Header.Set("Content-Type", "application/json")
	reqValid = reqValid.WithContext(auth.WithWorkspaceContext(reqValid.Context(), wsID))
	wValid := httptest.NewRecorder()
	routes.ServeHTTP(wValid, reqValid)

	if wValid.Code != http.StatusOK {
		t.Fatalf("expected 200 OK for valid config, got %d: %s", wValid.Code, wValid.Body.String())
	}

	stored, _ := repo.GetOrganizationParameter(context.Background(), wsID, "byok_config")
	if stored == nil {
		t.Fatalf("Expected byok_config to be saved in repository")
	}

	var storedCfg byok.BYOKConfig
	_ = json.Unmarshal(stored.ConfigValue, &storedCfg)
	if storedCfg.Credentials[0].APIKey == "sk-proj-supersecret123" {
		t.Fatalf("Expected stored API key to be encrypted, but found plaintext in DB")
	}
}

func TestOrgParams_DeleteBYOK_ReferentialIntegrityGuard(t *testing.T) {
	wsID := uuid.New()
	repo := newMockOrgParamRepo(wsID)
	ctrl := controllers.NewOrganizationParametersController(repo)
	routes := ctrl.Routes()

	// Seed multi-model config where model-1 is default routing
	cfg := byok.BYOKConfig{
		Version: 2,
		Credentials: []byok.BYOKCredential{
			{ID: "c1", Provider: "openai", APIKey: "enc-key"},
		},
		Models: []byok.BYOKModelConfig{
			{ID: "model-1", CredentialID: "c1", Model: "gpt-4o"},
			{ID: "model-2", CredentialID: "c1", Model: "gpt-4o-mini"},
		},
		Routing: byok.BYOKRouting{
			DefaultModelID: "model-1",
		},
	}
	cfgBytes, _ := json.Marshal(cfg)
	_ = repo.SetOrganizationParameter(context.Background(), wsID, "byok_config", cfgBytes, "")

	// 1. Attempt to delete model-1 which is referenced by DefaultModelID -> must fail 400
	delReq := httptest.NewRequest(http.MethodDelete, "/delete-byok-config?modelId=model-1", nil)
	delReq = delReq.WithContext(auth.WithWorkspaceContext(delReq.Context(), wsID))
	wDel := httptest.NewRecorder()
	routes.ServeHTTP(wDel, delReq)

	if wDel.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 Bad Request when deleting routed model, got %d: %s", wDel.Code, wDel.Body.String())
	}

	// 2. Delete model-2 which is unreferenced -> must succeed
	delReq2 := httptest.NewRequest(http.MethodDelete, "/delete-byok-config?modelId=model-2", nil)
	delReq2 = delReq2.WithContext(auth.WithWorkspaceContext(delReq2.Context(), wsID))
	wDel2 := httptest.NewRecorder()
	routes.ServeHTTP(wDel2, delReq2)

	if wDel2.Code != http.StatusOK {
		t.Fatalf("expected 200 OK when deleting unreferenced model, got %d: %s", wDel2.Code, wDel2.Body.String())
	}

	// 3. Now delete model-1 (now the last remaining model) -> triggers full BYOK teardown
	delReq3 := httptest.NewRequest(http.MethodDelete, "/delete-byok-config?modelId=model-1", nil)
	delReq3 = delReq3.WithContext(auth.WithWorkspaceContext(delReq3.Context(), wsID))
	wDel3 := httptest.NewRecorder()
	routes.ServeHTTP(wDel3, delReq3)

	if wDel3.Code != http.StatusOK {
		t.Fatalf("expected 200 OK when tearing down last model, got %d: %s", wDel3.Code, wDel3.Body.String())
	}

	// Verify param was deleted from DB
	param, _ := repo.GetOrganizationParameter(context.Background(), wsID, "byok_config")
	if param != nil {
		t.Fatalf("Expected byok_config parameter to be completely deleted after last model removal")
	}
}

func TestOrgParams_TestBYOK_Validation(t *testing.T) {
	wsID := uuid.New()
	ctrl := controllers.NewOrganizationParametersController(nil)
	routes := ctrl.Routes()

	// 1. Unknown provider -> 400
	reqBody := map[string]any{
		"provider": "non_existent_provider_xyz",
		"model":    "unknown-model",
	}
	b, _ := json.Marshal(reqBody)
	req := httptest.NewRequest(http.MethodPost, "/test-byok", bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	routes.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for unknown provider, got %d", w.Code)
	}

	// 2. With no probe wired the endpoint must refuse rather than report a
	//    fabricated success.
	reqValidBody := map[string]any{
		"provider": "openai", "model": "gpt-4o", "temperature": 0.3,
	}
	bValid, _ := json.Marshal(reqValidBody)
	reqValid := httptest.NewRequest(http.MethodPost, "/test-byok", bytes.NewReader(bValid))
	reqValid.Header.Set("Content-Type", "application/json")
	wValid := httptest.NewRecorder()
	routes.ServeHTTP(wValid, reqValid)

	if wValid.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when no probe is wired, got %d: %s", wValid.Code, wValid.Body.String())
	}
	_ = wsID
}

// stubRoundTripper answers provider requests without opening a socket, so the
// probe path is exercised end to end while the SSRF guard still runs for real.
type stubRoundTripper struct {
	status int
}

func (s stubRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: s.status,
		Body:       io.NopCloser(strings.NewReader(`{"error":"upstream"}`)),
		Header:     make(http.Header),
		Request:    r,
	}, nil
}

// TestOrgParams_TestBYOK_PerformsRealProbe asserts the endpoint reflects an
// actual provider response. It previously answered success with a fixed 85 ms
// latency without ever using the API key, so an invalid credential looked valid.
func TestOrgParams_TestBYOK_PerformsRealProbe(t *testing.T) {
	cases := []struct {
		name           string
		providerStatus int
		wantStatus     int
		wantOK         bool
		wantCode       string
	}{
		{"provider accepts the key", http.StatusOK, http.StatusOK, true, "ok"},
		{"provider rejects the key", http.StatusUnauthorized, http.StatusBadRequest, false, "auth"},
		{"model not found", http.StatusNotFound, http.StatusBadRequest, false, "not_found"},
		{"rate limited", http.StatusTooManyRequests, http.StatusBadRequest, false, "rate_limit"},
		{"provider is down", http.StatusBadGateway, http.StatusBadGateway, false, "server_error"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			uc := orgparamusecases.NewTestBYOKModelUseCase().WithHTTPClient(
				&http.Client{Transport: stubRoundTripper{status: tc.providerStatus}})

			ctrl := controllers.NewOrganizationParametersController(nil).
				WithUseCases(nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, uc)
			routes := ctrl.Routes()

			body, _ := json.Marshal(map[string]any{
				"provider": "openai",
				"apiKey":   "sk-test-not-a-real-key",
				// A public-looking host that does not resolve, so the SSRF guard
				// allows it and the stub transport answers.
				"baseURL": "https://provider.invalid/v1",
				"model":   "gpt-4o",
			})
			req := httptest.NewRequest(http.MethodPost, "/test-byok", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			routes.ServeHTTP(rec, req)

			if rec.Code != tc.wantStatus {
				t.Fatalf("expected %d, got %d: %s", tc.wantStatus, rec.Code, rec.Body.String())
			}

			var res struct {
				Data struct {
					OK         bool   `json:"ok"`
					Code       string `json:"code"`
					HTTPStatus int    `json:"httpStatus"`
				} `json:"data"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
				t.Fatalf("failed decoding: %v", err)
			}
			if res.Data.OK != tc.wantOK {
				t.Fatalf("expected ok=%v, got %v", tc.wantOK, res.Data.OK)
			}
			if res.Data.Code != tc.wantCode {
				t.Fatalf("expected code=%q, got %q", tc.wantCode, res.Data.Code)
			}
			if res.Data.HTTPStatus != tc.providerStatus {
				t.Fatalf("expected the real provider status %d, got %d",
					tc.providerStatus, res.Data.HTTPStatus)
			}
		})
	}
}

// TestOrgParams_TestBYOK_RejectsPrivateEndpoints asserts the SSRF guard is
// enforced through the endpoint: a base URL pointing at the loopback interface
// must be refused rather than probed.
func TestOrgParams_TestBYOK_RejectsPrivateEndpoints(t *testing.T) {
	uc := orgparamusecases.NewTestBYOKModelUseCase().WithHTTPClient(
		&http.Client{Transport: stubRoundTripper{status: http.StatusOK}})

	ctrl := controllers.NewOrganizationParametersController(nil).
		WithUseCases(nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, uc)
	routes := ctrl.Routes()

	for _, base := range []string{
		"http://127.0.0.1:8080",
		"http://localhost:9090",
		"http://169.254.169.254/latest/meta-data",
	} {
		body, _ := json.Marshal(map[string]any{
			"provider": "openai", "apiKey": "sk-x", "baseURL": base, "model": "gpt-4o",
		})
		req := httptest.NewRequest(http.MethodPost, "/test-byok", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		routes.ServeHTTP(rec, req)

		if rec.Code != http.StatusBadRequest {
			t.Fatalf("base %s: expected 400, got %d: %s", base, rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), `"ok":true`) {
			t.Fatalf("base %s: a blocked endpoint must never report success", base)
		}
	}
}

func TestOrgParams_CreateOrUpdate_Enforces64KBPayloadLimit(t *testing.T) {
	wsID := uuid.New()
	repo := newMockOrgParamRepo(wsID)
	ctrl := controllers.NewOrganizationParametersController(repo)
	routes := ctrl.Routes()

	oversized := map[string]any{
		"key": models.OrgParamKeyTimezoneConfig,
		"configValue": map[string]any{
			"timezone": "UTC",
			"blob":     strings.Repeat("x", models.MaxOrganizationParameterPayloadBytes+1024),
		},
	}
	body, _ := json.Marshal(oversized)
	req := httptest.NewRequest(http.MethodPost, "/create-or-update", bytes.NewReader(body))
	req = req.WithContext(auth.WithWorkspaceContext(req.Context(), wsID))
	rec := httptest.NewRecorder()
	routes.ServeHTTP(rec, req)

	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for >64KB configValue, got %d: %s", rec.Code, rec.Body.String())
	}

	valid := map[string]any{
		"key":         models.OrgParamKeyTimezoneConfig,
		"configValue": map[string]any{"timezone": "Asia/Kolkata"},
	}
	okBody, _ := json.Marshal(valid)
	okReq := httptest.NewRequest(http.MethodPost, "/create-or-update", bytes.NewReader(okBody))
	okReq = okReq.WithContext(auth.WithWorkspaceContext(okReq.Context(), wsID))
	okRec := httptest.NewRecorder()
	routes.ServeHTTP(okRec, okReq)

	if okRec.Code != http.StatusOK {
		t.Fatalf("expected 200 for bounded configValue, got %d: %s", okRec.Code, okRec.Body.String())
	}
}

func TestOrgParams_CockpitMetricsVisibility_RoundTripAndPayloadCap(t *testing.T) {
	wsID := uuid.New()
	repo := newMockOrgParamRepo(wsID)
	ctrl := controllers.NewOrganizationParametersController(repo)
	routes := ctrl.Routes()

	// Save filters through /create-or-update as scandrix-dashboard does
	saveBody, _ := json.Marshal(map[string]any{
		"key": models.OrgParamKeyCockpitMetricsVisibility,
		"configValue": map[string]any{
			"botPatterns":          []string{"dependabot[bot]"},
			"excludedAuthors":      []string{"ci@example.com"},
			"targetCycleTimeHours": 12,
		},
	})
	saveReq := httptest.NewRequest(http.MethodPost, "/create-or-update", bytes.NewReader(saveBody))
	saveReq = saveReq.WithContext(auth.WithWorkspaceContext(saveReq.Context(), wsID))
	saveRec := httptest.NewRecorder()
	routes.ServeHTTP(saveRec, saveReq)
	if saveRec.Code != http.StatusOK {
		t.Fatalf("expected 200 saving cockpit filters, got %d: %s", saveRec.Code, saveRec.Body.String())
	}

	getReq := httptest.NewRequest(http.MethodGet, "/cockpit-metrics-visibility", nil)
	getReq = getReq.WithContext(auth.WithWorkspaceContext(getReq.Context(), wsID))
	getRec := httptest.NewRecorder()
	routes.ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusOK {
		t.Fatalf("expected 200 getting cockpit visibility, got %d: %s", getRec.Code, getRec.Body.String())
	}

	var parsed struct {
		Data struct {
			ShowMetrics bool                             `json:"showMetrics"`
			ConfigValue models.OrganizationCockpitConfig `json:"configValue"`
			Tabs        models.CockpitVisibilityTabs     `json:"tabs"`
			Summary     models.CockpitVisibilitySummary  `json:"summary"`
			Details     models.CockpitVisibilityDetails  `json:"details"`
		} `json:"data"`
	}
	if err := json.Unmarshal(getRec.Body.Bytes(), &parsed); err != nil {
		t.Fatalf("decode failed: %v", err)
	}
	if !parsed.Data.ShowMetrics || len(parsed.Data.ConfigValue.BotPatterns) != 1 || parsed.Data.ConfigValue.BotPatterns[0] != "dependabot[bot]" {
		t.Fatalf("unexpected cockpit config response: %+v", parsed.Data)
	}
	if !parsed.Data.Tabs.ScanDrixReview || !parsed.Data.Summary.DeployFrequency || !parsed.Data.Details.LeadTimeBreakdown {
		t.Fatalf("expected structured dashboard visibility fields, got tabs=%+v summary=%+v details=%+v", parsed.Data.Tabs, parsed.Data.Summary, parsed.Data.Details)
	}

	// Update structured visibility sections from dashboard settings payload and verify persistence.
	sectionBody, _ := json.Marshal(map[string]any{
		"teamId": wsID.String(),
		"config": map[string]any{
			"tabs": map[string]any{
				"scandrixReview": false,
				"productivity":   true,
				"intent":         false,
			},
			"summary": map[string]any{
				"deployFrequency":  false,
				"prCycleTime":      true,
				"drixySuggestions": false,
				"bugRatio":         true,
				"prSize":           false,
			},
			"details": map[string]any{
				"leadTimeBreakdown":    false,
				"prCycleTime":          true,
				"prsOpenedVsClosed":    false,
				"prsMergedByDeveloper": true,
				"teamActivity":         false,
			},
		},
	})
	updateReq := httptest.NewRequest(http.MethodPost, "/cockpit-metrics-visibility", bytes.NewReader(sectionBody))
	updateReq = updateReq.WithContext(auth.WithWorkspaceContext(updateReq.Context(), wsID))
	updateRec := httptest.NewRecorder()
	routes.ServeHTTP(updateRec, updateReq)
	if updateRec.Code != http.StatusOK {
		t.Fatalf("expected 200 saving dashboard visibility sections, got %d: %s", updateRec.Code, updateRec.Body.String())
	}

	getReq2 := httptest.NewRequest(http.MethodGet, "/cockpit-metrics-visibility", nil)
	getReq2 = getReq2.WithContext(auth.WithWorkspaceContext(getReq2.Context(), wsID))
	getRec2 := httptest.NewRecorder()
	routes.ServeHTTP(getRec2, getReq2)
	if getRec2.Code != http.StatusOK {
		t.Fatalf("expected 200 reloading cockpit visibility, got %d: %s", getRec2.Code, getRec2.Body.String())
	}
	var reloaded struct {
		Data struct {
			Tabs    models.CockpitVisibilityTabs    `json:"tabs"`
			Summary models.CockpitVisibilitySummary `json:"summary"`
			Details models.CockpitVisibilityDetails `json:"details"`
		} `json:"data"`
	}
	if err := json.Unmarshal(getRec2.Body.Bytes(), &reloaded); err != nil {
		t.Fatalf("decode reloaded sections failed: %v", err)
	}
	if reloaded.Data.Tabs.ScanDrixReview || !reloaded.Data.Tabs.Productivity || reloaded.Data.Tabs.Intent {
		t.Fatalf("unexpected reloaded tabs: %+v", reloaded.Data.Tabs)
	}
	if reloaded.Data.Summary.DeployFrequency || !reloaded.Data.Summary.PRCycleTime || reloaded.Data.Summary.PRSize {
		t.Fatalf("unexpected reloaded summary: %+v", reloaded.Data.Summary)
	}
	if reloaded.Data.Details.LeadTimeBreakdown || !reloaded.Data.Details.PRCycleTime || reloaded.Data.Details.TeamActivity {
		t.Fatalf("unexpected reloaded details: %+v", reloaded.Data.Details)
	}

	// Reject >64 KB payload on /cockpit-metrics-visibility as well
	tooBig, _ := json.Marshal(map[string]any{
		"botPatterns": []string{strings.Repeat("b", models.MaxOrganizationParameterPayloadBytes+512)},
	})
	bigReq := httptest.NewRequest(http.MethodPost, "/cockpit-metrics-visibility", bytes.NewReader(tooBig))
	bigReq = bigReq.WithContext(auth.WithWorkspaceContext(bigReq.Context(), wsID))
	bigRec := httptest.NewRecorder()
	routes.ServeHTTP(bigRec, bigReq)
	if bigRec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 on oversized /cockpit-metrics-visibility, got %d: %s", bigRec.Code, bigRec.Body.String())
	}
}

type orgParamRoundTripFunc func(*http.Request) (*http.Response, error)

func (f orgParamRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestOrgParams_ListProviders_ReturnsStructuredProviders(t *testing.T) {
	wsID := uuid.New()
	ctrl := controllers.NewOrganizationParametersController(newMockOrgParamRepo(wsID))
	routes := ctrl.Routes()

	req := httptest.NewRequest(http.MethodGet, "/list-providers", nil)
	rec := httptest.NewRecorder()
	routes.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for /list-providers, got %d: %s", rec.Code, rec.Body.String())
	}

	var parsed struct {
		StatusCode int `json:"statusCode"`
		Data       struct {
			Providers []struct {
				ID              string `json:"id"`
				Name            string `json:"name"`
				AcceptsBaseURL  bool   `json:"acceptsBaseUrl"`
				ListsModelsLive bool   `json:"listsModelsLive"`
				AutoListModels  bool   `json:"autoListModels"`
			} `json:"providers"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &parsed); err != nil {
		t.Fatalf("decode /list-providers failed: %v", err)
	}
	if len(parsed.Data.Providers) == 0 {
		t.Fatal("expected non-empty data.providers from /list-providers")
	}

	var sawOpenAI bool
	for _, p := range parsed.Data.Providers {
		if p.ID == "openai" {
			sawOpenAI = true
			if !p.AcceptsBaseURL || !p.ListsModelsLive {
				t.Fatalf("expected openai acceptsBaseUrl and listsModelsLive, got %+v", p)
			}
		}
	}
	if !sawOpenAI {
		t.Fatalf("expected openai provider in /list-providers response: %+v", parsed.Data.Providers)
	}
}

func TestOrgParams_ListModels_LiveAndFailClosed(t *testing.T) {
	wsID := uuid.New()
	repo := newMockOrgParamRepo(wsID)

	ctrl := controllers.NewOrganizationParametersController(repo).WithHTTPClient(&http.Client{
		Transport: orgParamRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.Header.Get("Authorization") == "Bearer sk-bad-key" {
				return &http.Response{
					StatusCode: http.StatusUnauthorized,
					Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"invalid api key"}}`)),
					Header:     make(http.Header),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Body: io.NopCloser(strings.NewReader(`{
					"data": [
						{"id": "gpt-4o"},
						{"id": "o3-mini"}
					]
				}`)),
				Header: make(http.Header),
			}, nil
		}),
	})
	routes := ctrl.Routes()

	// 1. Live POST listing succeeds with real upstream data wrapped in data.models
	goodBody := []byte(`{"provider":"openai","apiKey":"sk-live-good"}`)
	req := httptest.NewRequest(http.MethodPost, "/list-models", bytes.NewReader(goodBody))
	req = req.WithContext(auth.WithWorkspaceContext(req.Context(), wsID))
	rec := httptest.NewRecorder()
	routes.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on live POST /list-models, got %d: %s", rec.Code, rec.Body.String())
	}
	var okResp struct {
		Data struct {
			Models []struct {
				ID       string `json:"id"`
				Name     string `json:"name"`
				Provider string `json:"provider"`
			} `json:"models"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &okResp); err != nil {
		t.Fatalf("decode /list-models failed: %v", err)
	}
	if len(okResp.Data.Models) != 2 || okResp.Data.Models[0].ID != "gpt-4o" {
		t.Fatalf("unexpected live /list-models payload: %+v", okResp.Data.Models)
	}

	// 2. Bad API key fails closed (400), never substitutes fallback models
	badBody := []byte(`{"provider":"openai","apiKey":"sk-bad-key"}`)
	badReq := httptest.NewRequest(http.MethodPost, "/list-models", bytes.NewReader(badBody))
	badReq = badReq.WithContext(auth.WithWorkspaceContext(badReq.Context(), wsID))
	badRec := httptest.NewRecorder()
	routes.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on rejected API key, got %d: %s", badRec.Code, badRec.Body.String())
	}

	// 3. Keyless POST for live-HTTP provider fails closed (400)
	emptyBody := []byte(`{"provider":"openai"}`)
	emptyReq := httptest.NewRequest(http.MethodPost, "/list-models", bytes.NewReader(emptyBody))
	emptyReq = emptyReq.WithContext(auth.WithWorkspaceContext(emptyReq.Context(), wsID))
	emptyRec := httptest.NewRecorder()
	routes.ServeHTTP(emptyRec, emptyReq)
	if emptyRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on keyless POST /list-models for openai, got %d: %s", emptyRec.Code, emptyRec.Body.String())
	}

	// 4. Static provider GET works without external HTTP
	staticReq := httptest.NewRequest(http.MethodGet, "/list-models?provider=vertex", nil)
	staticRec := httptest.NewRecorder()
	routes.ServeHTTP(staticRec, staticReq)
	if staticRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on static GET /list-models?provider=vertex, got %d: %s", staticRec.Code, staticRec.Body.String())
	}
	var staticResp struct {
		Data struct {
			Models []struct {
				ID string `json:"id"`
			} `json:"models"`
		} `json:"data"`
	}
	if err := json.Unmarshal(staticRec.Body.Bytes(), &staticResp); err != nil {
		t.Fatalf("decode static /list-models failed: %v", err)
	}
	if len(staticResp.Data.Models) == 0 {
		t.Fatal("expected static catalog models for vertex")
	}
}

func TestOrgParams_ModelCapabilities_TypedFields(t *testing.T) {
	ctrl := controllers.NewOrganizationParametersController(nil)
	routes := ctrl.Routes()

	req := httptest.NewRequest(http.MethodGet, "/model-capabilities?provider=openai&model=o3-mini", nil)
	rec := httptest.NewRecorder()
	routes.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for /model-capabilities, got %d: %s", rec.Code, rec.Body.String())
	}

	var parsed struct {
		Data struct {
			Temperature struct {
				Kind string `json:"kind"`
			} `json:"temperature"`
			SupportsReasoning bool     `json:"supportsReasoning"`
			ReasoningOptions  []string `json:"reasoningOptions"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &parsed); err != nil {
		t.Fatalf("decode /model-capabilities failed: %v", err)
	}
	if parsed.Data.Temperature.Kind != "unsupported" {
		t.Fatalf("expected temperature kind unsupported for o3-mini, got %+v", parsed.Data.Temperature)
	}
	if !parsed.Data.SupportsReasoning || len(parsed.Data.ReasoningOptions) == 0 {
		t.Fatalf("expected reasoning capabilities for o3-mini, got %+v", parsed.Data)
	}
}

func TestOrgParams_BYOKProviders_ReturnsRegistryCatalog(t *testing.T) {
	wsID := uuid.New()
	ctrl := controllers.NewOrganizationParametersController(newMockOrgParamRepo(wsID))
	routes := ctrl.Routes()

	req := httptest.NewRequest(http.MethodGet, "/byok/providers", nil)
	req = req.WithContext(auth.WithWorkspaceContext(req.Context(), wsID))
	rec := httptest.NewRecorder()
	routes.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for /byok/providers, got %d: %s", rec.Code, rec.Body.String())
	}

	var parsed struct {
		StatusCode int `json:"statusCode"`
		Data       struct {
			Providers []struct {
				ID             string   `json:"id"`
				Label          string   `json:"label"`
				Aliases        []string `json:"aliases"`
				AutoListModels bool     `json:"autoListModels"`
				Doc            string   `json:"doc"`
			} `json:"providers"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &parsed); err != nil {
		t.Fatalf("decode /byok/providers failed: %v", err)
	}
	if len(parsed.Data.Providers) == 0 {
		t.Fatal("expected non-empty registry providers from /byok/providers on fresh workspace")
	}

	seen := map[string]bool{}
	var openaiAliases []string
	for _, p := range parsed.Data.Providers {
		seen[p.ID] = true
		if p.ID == "openai" {
			openaiAliases = p.Aliases
		}
	}
	for _, expected := range []string{"openai", "anthropic", "google_gemini", "open_router", "google_vertex"} {
		if !seen[expected] {
			t.Errorf("expected provider %q in /byok/providers response, got %+v", expected, parsed.Data.Providers)
		}
	}
	var hasCompat bool
	for _, a := range openaiAliases {
		if a == "openai_compatible" {
			hasCompat = true
		}
	}
	if !hasCompat {
		t.Errorf("expected openai_compatible alias on openai provider, got %v", openaiAliases)
	}
}

func TestOrgParams_LLMConfigStatus_ReportsMistralManagedChainAndFallbacks(t *testing.T) {
	t.Setenv("TRIAL_PRIMARY_MODEL", "")
	t.Setenv("API_LLM_PROVIDER", "")
	t.Setenv("AI_PROVIDER_DEFAULT", "")
	t.Setenv("SCANDRIX_DEFAULT_PROVIDER", "")
	t.Setenv("MISTRAL_API_KEY", "mistral-test-key")
	t.Setenv("API_MISTRAL_API_KEY", "")
	t.Setenv("GROQ_API_KEY", "groq-test-key")
	t.Setenv("OPENROUTER_API_KEY", "sk-or-v1-test")
	t.Setenv("OPENAI_BASE_URL", "https://openrouter.ai/api/v1")
	t.Setenv("API_LLM_PROVIDER_MODEL", "nvidia/nemotron-3-ultra-550b-a55b:free")

	wsID := uuid.New()
	ctrl := controllers.NewOrganizationParametersController(newMockOrgParamRepo(wsID))
	routes := ctrl.Routes()

	req := httptest.NewRequest(http.MethodGet, "/llm-config/status", nil)
	req = req.WithContext(auth.WithWorkspaceContext(req.Context(), wsID))
	rec := httptest.NewRecorder()
	routes.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for /llm-config/status, got %d: %s", rec.Code, rec.Body.String())
	}

	var parsed struct {
		StatusCode int `json:"statusCode"`
		Data       struct {
			Source string `json:"source"`
			Env    struct {
				Configured     bool     `json:"configured"`
				Model          string   `json:"model"`
				ProviderID     string   `json:"providerId"`
				ProviderSource string   `json:"providerSource"`
				BaseURL        string   `json:"baseUrl"`
				FallbackModels []string `json:"fallbackModels"`
			} `json:"env"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &parsed); err != nil {
		t.Fatalf("decode /llm-config/status failed: %v", err)
	}
	if parsed.Data.Source != "env" || !parsed.Data.Env.Configured {
		t.Fatalf("expected env source and configured=true, got %+v", parsed.Data)
	}
	if parsed.Data.Env.ProviderID != "mistral" || parsed.Data.Env.ProviderSource != "managed_chain" {
		t.Fatalf("expected mistral/managed_chain, got %+v", parsed.Data.Env)
	}
	if parsed.Data.Env.BaseURL != "https://api.mistral.ai/v1" {
		t.Fatalf("expected mistral endpoint, got %q", parsed.Data.Env.BaseURL)
	}
	if len(parsed.Data.Env.FallbackModels) == 0 {
		t.Fatalf("expected non-empty fallbackModels, got %+v", parsed.Data.Env)
	}
}

func TestOrgParams_BYOKHardening_KeepOnBlank_EndpointBinding_SaveSSRF_AndMasking(t *testing.T) {
	t.Setenv("SCANDRIX_ENCRYPTION_KEY", "test-byok-encryption-key-32-bytes!!")
	wsID := uuid.New()
	repo := newMockOrgParamRepo(wsID)
	ctrl := controllers.NewOrganizationParametersController(repo)
	routes := ctrl.Routes()

	// 1. Save-time SSRF guard must reject private/loopback URLs on /create-or-update.
	ssrfPayload, _ := json.Marshal(map[string]any{
		"key": "byok_config",
		"configValue": map[string]any{
			"version": 2,
			"credentials": []map[string]any{
				{
					"id":       "cred-ssrf",
					"provider": "openai_compatible",
					"apiKey":   "sk-test-secret-123",
					"settings": map[string]any{"baseURL": "http://169.254.169.254/latest"},
				},
			},
			"models":  []map[string]any{{"id": "m-ssrf", "credentialId": "cred-ssrf", "model": "qwen"}},
			"routing": map[string]any{"defaultModelId": "m-ssrf"},
		},
	})
	ssrfReq := httptest.NewRequest(http.MethodPost, "/create-or-update", bytes.NewReader(ssrfPayload))
	ssrfReq.Header.Set("Content-Type", "application/json")
	ssrfReq = ssrfReq.WithContext(auth.WithWorkspaceContext(ssrfReq.Context(), wsID))
	ssrfRec := httptest.NewRecorder()
	routes.ServeHTTP(ssrfRec, ssrfReq)
	if ssrfRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 rejecting SSRF baseURL on save, got %d: %s", ssrfRec.Code, ssrfRec.Body.String())
	}

	// 2. Save real secret + Bedrock awsAccessKeyId + managed credential (whose leaked secret must strip).
	initialPayload, _ := json.Marshal(map[string]any{
		"key": "byok_config",
		"configValue": map[string]any{
			"version": 2,
			"credentials": []map[string]any{
				{
					"id":       "cred-1",
					"provider": "openai_compatible",
					"apiKey":   "sk-live-secret...XYZ",
					"settings": map[string]any{
						"baseURL":        "https://api.example.invalid/v1",
						"awsAccessKeyId": "AKIAIOSFODNN7EXAMPLE",
					},
				},
				{
					"id":       "cred-managed",
					"provider": "scandrix",
					"managed":  true,
					"apiKey":   "should-be-stripped",
				},
			},
			"models":  []map[string]any{{"id": "m1", "credentialId": "cred-1", "model": "gpt-4o"}},
			"routing": map[string]any{"defaultModelId": "m1"},
		},
	})
	saveReq := httptest.NewRequest(http.MethodPost, "/create-or-update", bytes.NewReader(initialPayload))
	saveReq.Header.Set("Content-Type", "application/json")
	saveReq = saveReq.WithContext(auth.WithWorkspaceContext(saveReq.Context(), wsID))
	saveRec := httptest.NewRecorder()
	routes.ServeHTTP(saveRec, saveReq)
	if saveRec.Code != http.StatusOK {
		t.Fatalf("expected 200 saving valid config, got %d: %s", saveRec.Code, saveRec.Body.String())
	}
	if repo.trialSyncCalls < 1 {
		t.Fatalf("expected SyncWorkspaceTrialBYOK to be called immediately on BYOK save, got %d", repo.trialSyncCalls)
	}

	stored, _ := repo.GetOrganizationParameter(context.Background(), wsID, "byok_config")
	var storedCfg byok.BYOKConfig
	_ = json.Unmarshal(stored.ConfigValue, &storedCfg)
	if storedCfg.Credentials[0].APIKey == "sk-live-secret...XYZ" || storedCfg.Credentials[0].APIKey == "" {
		t.Fatalf("new secret containing '...' must still be encrypted, got %q", storedCfg.Credentials[0].APIKey)
	}
	if storedCfg.Credentials[0].Settings["awsAccessKeyId"] == "AKIAIOSFODNN7EXAMPLE" {
		t.Fatalf("expected awsAccessKeyId to be encrypted in DB")
	}
	if storedCfg.Credentials[1].APIKey != "" {
		t.Fatalf("expected managed credential secrets to be stripped, got %q", storedCfg.Credentials[1].APIKey)
	}

	// 3. GET /find-by-key must mask the DECRYPTED secret (sk...XYZ), not ciphertext bytes.
	getReq := httptest.NewRequest(http.MethodGet, "/find-by-key?key=byok_config", nil)
	getReq = getReq.WithContext(auth.WithWorkspaceContext(getReq.Context(), wsID))
	getRec := httptest.NewRecorder()
	routes.ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on find-by-key, got %d: %s", getRec.Code, getRec.Body.String())
	}
	if !strings.Contains(getRec.Body.String(), `"apiKey":"sk...XYZ"`) || !strings.Contains(getRec.Body.String(), `"awsAccessKeyId":"AK...PLE"`) {
		t.Fatalf("expected decrypted plaintext masks sk...XYZ and AK...PLE, got: %s", getRec.Body.String())
	}

	// 4. Dashboard keep-on-blank (`apiKey: ""`) preserves encrypted key when baseURL is unchanged.
	keepPayload, _ := json.Marshal(map[string]any{
		"key": "byok_config",
		"configValue": map[string]any{
			"version": 2,
			"credentials": []map[string]any{
				{
					"id":       "cred-1",
					"provider": "openai_compatible",
					"apiKey":   "",
					"settings": map[string]any{"baseURL": "https://api.example.invalid/v1"},
				},
			},
			"models":  []map[string]any{{"id": "m1", "credentialId": "cred-1", "model": "gpt-4o"}},
			"routing": map[string]any{"defaultModelId": "m1"},
		},
	})
	keepReq := httptest.NewRequest(http.MethodPost, "/create-or-update", bytes.NewReader(keepPayload))
	keepReq.Header.Set("Content-Type", "application/json")
	keepReq = keepReq.WithContext(auth.WithWorkspaceContext(keepReq.Context(), wsID))
	keepRec := httptest.NewRecorder()
	routes.ServeHTTP(keepRec, keepReq)
	if keepRec.Code != http.StatusOK {
		t.Fatalf("expected 200 preserving blank secret on unchanged endpoint, got %d: %s", keepRec.Code, keepRec.Body.String())
	}
	afterKeep, _ := repo.GetOrganizationParameter(context.Background(), wsID, "byok_config")
	var afterKeepCfg byok.BYOKConfig
	_ = json.Unmarshal(afterKeep.ConfigValue, &afterKeepCfg)
	if afterKeepCfg.Credentials[0].APIKey != storedCfg.Credentials[0].APIKey {
		t.Fatalf("keep-on-blank wiped or mutated stored encrypted key")
	}

	// 5. Repointing baseURL while leaving apiKey blank/masked must fail with 400 (anti-exfiltration).
	repointPayload, _ := json.Marshal(map[string]any{
		"key": "byok_config",
		"configValue": map[string]any{
			"version": 2,
			"credentials": []map[string]any{
				{
					"id":       "cred-1",
					"provider": "openai_compatible",
					"apiKey":   "",
					"settings": map[string]any{"baseURL": "https://evil.example.invalid/v1"},
				},
			},
			"models":  []map[string]any{{"id": "m1", "credentialId": "cred-1", "model": "gpt-4o"}},
			"routing": map[string]any{"defaultModelId": "m1"},
		},
	})
	repointReq := httptest.NewRequest(http.MethodPost, "/create-or-update", bytes.NewReader(repointPayload))
	repointReq.Header.Set("Content-Type", "application/json")
	repointReq = repointReq.WithContext(auth.WithWorkspaceContext(repointReq.Context(), wsID))
	repointRec := httptest.NewRecorder()
	routes.ServeHTTP(repointRec, repointReq)
	if repointRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 rejecting baseURL change without re-entering secret, got %d: %s", repointRec.Code, repointRec.Body.String())
	}

	// 6. POST /list-models rejects mismatched baseURL when resolving stored credential,
	//    and works with decrypted base64 AES-GCM credentials when baseURL matches.
	var gotAuth string
	ctrlWithHTTP := controllers.NewOrganizationParametersController(repo).WithHTTPClient(&http.Client{
		Transport: stubModelListRoundTripper{onReq: func(r *http.Request) {
			gotAuth = r.Header.Get("Authorization")
		}},
	})
	httpRoutes := ctrlWithHTTP.Routes()

	badListBody, _ := json.Marshal(map[string]any{
		"provider":     "openai_compatible",
		"credentialId": "cred-1",
		"baseURL":      "https://attacker.invalid/v1",
	})
	badListReq := httptest.NewRequest(http.MethodPost, "/list-models", bytes.NewReader(badListBody))
	badListReq.Header.Set("Content-Type", "application/json")
	badListReq = badListReq.WithContext(auth.WithWorkspaceContext(badListReq.Context(), wsID))
	badListRec := httptest.NewRecorder()
	httpRoutes.ServeHTTP(badListRec, badListReq)
	if badListRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 blocking baseURL redirect on list-models, got %d: %s", badListRec.Code, badListRec.Body.String())
	}

	okListBody, _ := json.Marshal(map[string]any{
		"provider":     "openai_compatible",
		"credentialId": "cred-1",
	})
	okListReq := httptest.NewRequest(http.MethodPost, "/list-models", bytes.NewReader(okListBody))
	okListReq.Header.Set("Content-Type", "application/json")
	okListReq = okListReq.WithContext(auth.WithWorkspaceContext(okListReq.Context(), wsID))
	okListRec := httptest.NewRecorder()
	httpRoutes.ServeHTTP(okListRec, okListReq)
	if okListRec.Code != http.StatusOK || gotAuth != "Bearer sk-live-secret...XYZ" {
		t.Fatalf("expected 200 and decrypted Authorization header, got status=%d auth=%q body=%s", okListRec.Code, gotAuth, okListRec.Body.String())
	}
}

type stubModelListRoundTripper struct {
	onReq func(*http.Request)
}

func (s stubModelListRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	if s.onReq != nil {
		s.onReq(r)
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(`{"data":[{"id":"gpt-4o","name":"GPT-4o"}]}`)),
		Header:     make(http.Header),
		Request:    r,
	}, nil
}

func TestOrgParams_TimezoneConfig_ValidatesIANATimezones(t *testing.T) {
	wsID := uuid.New()
	repo := newMockOrgParamRepo(wsID)
	ctrl := controllers.NewOrganizationParametersController(repo)
	routes := ctrl.Routes()

	validCases := []any{
		"America/New_York",
		"Asia/Kolkata",
		"Europe/London",
		"UTC",
		map[string]any{"timezone": "Asia/Tokyo"},
	}
	for _, tc := range validCases {
		body, _ := json.Marshal(map[string]any{
			"key":         models.OrgParamKeyTimezoneConfig,
			"configValue": tc,
		})
		req := httptest.NewRequest(http.MethodPost, "/create-or-update", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(auth.WithWorkspaceContext(req.Context(), wsID))
		rec := httptest.NewRecorder()
		routes.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200 for valid timezone %#v, got %d: %s", tc, rec.Code, rec.Body.String())
		}
	}

	invalidCases := []any{
		"",
		"Local",
		"Mars/Olympus_Mons",
		map[string]any{"timezone": ""},
		map[string]any{"timezone": "Invalid/Timezone"},
		12345,
	}
	for _, tc := range invalidCases {
		body, _ := json.Marshal(map[string]any{
			"key":         models.OrgParamKeyTimezoneConfig,
			"configValue": tc,
		})
		req := httptest.NewRequest(http.MethodPost, "/create-or-update", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(auth.WithWorkspaceContext(req.Context(), wsID))
		rec := httptest.NewRecorder()
		routes.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for invalid timezone %#v, got %d: %s", tc, rec.Code, rec.Body.String())
		}
	}
}
