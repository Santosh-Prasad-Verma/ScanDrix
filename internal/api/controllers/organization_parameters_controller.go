// Copyright (c) ScanDrix Authors. All rights reserved.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).

package controllers

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/cache"
	"github.com/scandrix/backend/internal/llm/byok"
	_ "github.com/scandrix/backend/internal/llm/providers/all"
	orgparamusecases "github.com/scandrix/backend/internal/organization/application/usecases/organizationparameters"
	orgparamdomain "github.com/scandrix/backend/internal/organization/domain/organizationparameters"
	"github.com/scandrix/backend/internal/security/kms"
	"github.com/scandrix/backend/pkg/models"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"
	_ "time/tzdata"
)

// OrgParametersRepository defines the data access contract for organization parameter configurations (Clean Architecture).
type OrgParametersRepository interface {
	ListWorkspacesForUser(ctx context.Context, email string) ([]models.Workspace, error)
	GetOrganizationParameter(ctx context.Context, wsID uuid.UUID, key string) (*models.OrganizationParameter, error)
	SetOrganizationParameter(ctx context.Context, wsID uuid.UUID, key string, val []byte, desc string) error
	DeleteOrganizationParameter(ctx context.Context, wsID uuid.UUID, key string) error
	ListOrganizationParameters(ctx context.Context, wsID uuid.UUID) ([]models.OrganizationParameter, error)
}

// OrganizationParametersController manages organization-level settings, BYOK, models, and metric visibility.
type OrganizationParametersController struct {
	repo                   OrgParametersRepository
	cache                  *cache.Client
	findByKeyUC            *orgparamusecases.FindByKeyUseCase
	createOrUpdateUC       *orgparamusecases.CreateOrUpdateUseCase
	getCockpitMetricsVisUC *orgparamusecases.GetCockpitMetricsVisibilityUseCase
	getLLMConfigStatusUC   *orgparamusecases.GetLLMConfigStatusUseCase
	listModelOverridesUC   *orgparamusecases.ListModelOverridesUseCase
	clearModelOverridesUC  *orgparamusecases.ClearModelOverridesUseCase
	deleteBYOKConfigUC     *orgparamusecases.DeleteBYOKConfigUseCase
	getByokProvidersUC     *orgparamusecases.GetBYOKProvidersUseCase
	getModelsByProviderUC  *orgparamusecases.GetModelsByProviderUseCase
	getModelCapabilitiesUC *orgparamusecases.GetModelCapabilitiesUseCase
	ignoreBotsUC           *orgparamusecases.IgnoreBotsUseCase
	testByokConnUC         *orgparamusecases.TestBYOKConnectionUseCase
	testByokModelUC        *orgparamusecases.TestBYOKModelUseCase
	httpClient             *http.Client
	kmsRouter              *kms.TenantKMSRouter
}

// NewOrganizationParametersController initializes the organization parameters controller.
func NewOrganizationParametersController(repo OrgParametersRepository) *OrganizationParametersController {
	if isNilInterface(repo) {
		repo = nil
	}
	return &OrganizationParametersController{
		repo:       repo,
		httpClient: orgparamusecases.NewSafeHTTPClient(10 * time.Second),
	}
}

// SetCacheClient attaches a Redis cache client for sanitized workspace parameter & LLM status caching.
func (c *OrganizationParametersController) SetCacheClient(client *cache.Client) {
	if c != nil {
		c.cache = client
	}
}

// WithHTTPClient injects the HTTP client used for live BYOK provider model listing.
func (c *OrganizationParametersController) WithHTTPClient(client *http.Client) *OrganizationParametersController {
	if c != nil && client != nil {
		c.httpClient = client
	}
	return c
}

// WithKMSRouter injects the tenant CMEK router used for workspace-scoped BYOK sealing/unsealing.
func (c *OrganizationParametersController) WithKMSRouter(router *kms.TenantKMSRouter) *OrganizationParametersController {
	if c != nil {
		c.kmsRouter = router
	}
	return c
}

// WithUseCases injects Clean Architecture organization parameter use cases.
func (c *OrganizationParametersController) WithUseCases(
	findByKeyUC *orgparamusecases.FindByKeyUseCase,
	createOrUpdateUC *orgparamusecases.CreateOrUpdateUseCase,
	getCockpitMetricsVisUC *orgparamusecases.GetCockpitMetricsVisibilityUseCase,
	getLLMConfigStatusUC *orgparamusecases.GetLLMConfigStatusUseCase,
	listModelOverridesUC *orgparamusecases.ListModelOverridesUseCase,
	clearModelOverridesUC *orgparamusecases.ClearModelOverridesUseCase,
	deleteBYOKConfigUC *orgparamusecases.DeleteBYOKConfigUseCase,
	getByokProvidersUC *orgparamusecases.GetBYOKProvidersUseCase,
	getModelsByProviderUC *orgparamusecases.GetModelsByProviderUseCase,
	getModelCapabilitiesUC *orgparamusecases.GetModelCapabilitiesUseCase,
	ignoreBotsUC *orgparamusecases.IgnoreBotsUseCase,
	testByokConnUC *orgparamusecases.TestBYOKConnectionUseCase,
	testByokModelUC *orgparamusecases.TestBYOKModelUseCase,
) *OrganizationParametersController {
	c.findByKeyUC = findByKeyUC
	c.createOrUpdateUC = createOrUpdateUC
	c.getCockpitMetricsVisUC = getCockpitMetricsVisUC
	c.getLLMConfigStatusUC = getLLMConfigStatusUC
	c.listModelOverridesUC = listModelOverridesUC
	c.clearModelOverridesUC = clearModelOverridesUC
	c.deleteBYOKConfigUC = deleteBYOKConfigUC
	c.getByokProvidersUC = getByokProvidersUC
	c.getModelsByProviderUC = getModelsByProviderUC
	c.getModelCapabilitiesUC = getModelCapabilitiesUC
	c.ignoreBotsUC = ignoreBotsUC
	c.testByokConnUC = testByokConnUC
	c.testByokModelUC = testByokModelUC
	return c
}

// Routes mounts organization parameters routes.
func (c *OrganizationParametersController) Routes() chi.Router {
	r := chi.NewRouter()

	r.Get("/find-by-key", c.handleFindByKey)
	r.Post("/create-or-update", c.handleCreateOrUpdate)
	r.Get("/list-providers", c.handleListProviders)
	r.Get("/list-models", c.handleListModels)
	r.Post("/list-models", c.handleListModels)
	r.Get("/model-capabilities", c.handleModelCapabilities)
	r.Delete("/delete-byok-config", c.handleDeleteBYOK)
	r.Post("/test-byok", c.handleTestBYOK)
	r.Post("/test-byok-model", c.handleTestBYOK)
	r.Get("/model-overrides", c.handleModelOverrides)
	r.Post("/model-overrides/clear", c.handleClearModelOverrides)
	r.Get("/llm-config/status", c.handleLLMConfigStatus)
	r.Get("/byok/providers", c.handleBYOKProviders)
	r.Get("/cockpit-metrics-visibility", c.handleGetCockpitMetricsVisibility)
	r.Post("/cockpit-metrics-visibility", c.handleUpdateCockpitMetricsVisibility)
	r.Get("/fixed-egress-ip", c.handleGetFixedEgressIP)
	r.Put("/fixed-egress-ip", c.handleSetFixedEgressIP)
	r.Post("/author-filters", c.handleUpdateAuthorFilters)
	r.Post("/auto-license/allowed-users", c.handleUpdateAutoLicenseAllowedUsers)
	r.Post("/update-auto-license-allowed-users", c.handleUpdateAutoLicenseAllowedUsers)

	return r
}

// ReadRoutes returns only the read-only organization-parameter endpoints.
func (c *OrganizationParametersController) ReadRoutes() chi.Router {
	r := chi.NewRouter()

	r.Get("/find-by-key", c.handleFindByKey)
	r.Get("/list-providers", c.handleListProviders)
	r.Get("/list-models", c.handleListModels)
	r.Get("/model-capabilities", c.handleModelCapabilities)
	r.Get("/model-overrides", c.handleModelOverrides)
	r.Get("/llm-config/status", c.handleLLMConfigStatus)
	r.Get("/byok/providers", c.handleBYOKProviders)
	r.Get("/cockpit-metrics-visibility", c.handleGetCockpitMetricsVisibility)
	r.Get("/fixed-egress-ip", c.handleGetFixedEgressIP)

	return r
}

type fixedEgressPrefStore interface {
	GetFixedEgressIPPreference(ctx context.Context, wsID uuid.UUID) (bool, *time.Time, error)
	SetFixedEgressIPPreference(ctx context.Context, wsID uuid.UUID, enabled bool) (*time.Time, error)
}

func (c *OrganizationParametersController) buildFixedEgressView(ctx context.Context, wsID uuid.UUID) map[string]any {
	raw := strings.TrimSpace(os.Getenv("SCANDRIX_EGRESS_IP"))
	if raw == "" {
		raw = strings.TrimSpace(os.Getenv("E2B_EGRESS_IP"))
	}
	var ips []string
	if raw != "" {
		for _, part := range strings.Split(raw, ",") {
			if t := strings.TrimSpace(part); t != "" {
				ips = append(ips, t)
			}
		}
	}
	fixedIP := ""
	if len(ips) > 0 {
		fixedIP = ips[0]
	}
	available := fixedIP != ""
	allowedByPlan := available

	// Check active subscription tier (or active trial) if repository supports it.
	if licStore, ok := c.repo.(interface {
		GetActiveLicense(ctx context.Context, wsID uuid.UUID) (*models.OrganizationLicense, error)
	}); ok && wsID != uuid.Nil {
		if lic, err := licStore.GetActiveLicense(ctx, wsID); err == nil && lic != nil {
			tier := strings.ToUpper(strings.TrimSpace(lic.PlanTier))
			allowedByPlan = available && (tier == "TEAM" || tier == "SCALE" || tier == "ENTERPRISE" || tier == "TRIAL" || tier == "DEVELOPER" || tier == "PRO")
		}
	}
	if !allowedByPlan && available && wsID != uuid.Nil {
		if trialStore, ok := c.repo.(interface {
			HasActiveWorkspaceTrial(ctx context.Context, wsID uuid.UUID) (bool, error)
		}); ok {
			if active, tErr := trialStore.HasActiveWorkspaceTrial(ctx, wsID); tErr == nil && active {
				allowedByPlan = true
			}
		}
	}

	savedOn := available
	var updatedAt *string
	if c.repo != nil && wsID != uuid.Nil {
		if prefStore, ok := c.repo.(fixedEgressPrefStore); ok {
			if prefEnabled, ts, err := prefStore.GetFixedEgressIPPreference(ctx, wsID); err == nil {
				if ts != nil {
					savedOn = prefEnabled
					formatted := ts.UTC().Format(time.RFC3339)
					updatedAt = &formatted
				}
			}
		}
	}

	effectiveEnabled := available && allowedByPlan && savedOn
	view := map[string]any{
		"available":     available,
		"allowedByPlan": allowedByPlan,
		"enabled":       effectiveEnabled,
		"savedOn":       savedOn,
		"inRollout":     available,
		"source":        "manual",
		"turnedOff":     !savedOn,
		"ips":           ips,
	}
	if fixedIP != "" {
		view["fixedIp"] = fixedIP
	}
	if updatedAt != nil {
		view["updatedAt"] = *updatedAt
	}
	return view
}

func (c *OrganizationParametersController) handleGetFixedEgressIP(w http.ResponseWriter, r *http.Request) {
	wsID, _ := c.resolveWorkspaceID(r)
	view := c.buildFixedEgressView(r.Context(), wsID)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"statusCode": http.StatusOK,
		"type":       "success",
		"data":       view,
	})
}

func (c *OrganizationParametersController) handleSetFixedEgressIP(w http.ResponseWriter, r *http.Request) {
	wsID, err := c.resolveWorkspaceID(r)
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "organization not found", nil)
		return
	}
	var req struct {
		Enabled bool `json:"enabled"`
	}
	if !decodeBoundedOrgJSON(w, r, models.MaxOrganizationParameterPayloadBytes, &req, "invalid payload") {
		return
	}
	if c.repo == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "organization parameters unavailable", nil)
		return
	}
	prefStore, ok := c.repo.(fixedEgressPrefStore)
	if !ok {
		writeJSONError(w, r, http.StatusServiceUnavailable, "fixed egress persistence unavailable on repository", nil)
		return
	}
	if _, err := prefStore.SetFixedEgressIPPreference(r.Context(), wsID, req.Enabled); err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "Failed to update fixed egress IP preference", err)
		return
	}
	view := c.buildFixedEgressView(r.Context(), wsID)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"statusCode": http.StatusOK,
		"type":       "success",
		"data":       view,
	})
}

func (c *OrganizationParametersController) handleUpdateAuthorFilters(w http.ResponseWriter, r *http.Request) {
	wsID, err := c.resolveWorkspaceID(r)
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "organization not found", nil)
		return
	}
	var req struct {
		ConnectionID string   `json:"connectionId"`
		IgnoredUsers []string `json:"ignoredUsers"`
		AllowedUsers []string `json:"allowedUsers"`
	}
	if !decodeBoundedOrgJSON(w, r, models.MaxOrganizationParameterPayloadBytes, &req, "invalid author filters payload") {
		return
	}
	if len(req.IgnoredUsers) > 500 || len(req.AllowedUsers) > 500 {
		writeJSONError(w, r, http.StatusBadRequest, "too many author filter entries (max 500)", nil)
		return
	}
	if c.repo == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "organization parameters unavailable", nil)
		return
	}
	if updater, ok := c.repo.(interface {
		UpdateAuthorFilters(ctx context.Context, wsID uuid.UUID, connectionID string, ignoredUsers, allowedUsers []string) error
	}); ok {
		if err := updater.UpdateAuthorFilters(r.Context(), wsID, req.ConnectionID, req.IgnoredUsers, req.AllowedUsers); err != nil {
			writeJSONError(w, r, http.StatusInternalServerError, "Failed to save author filters", err)
			return
		}
	} else {
		payload, _ := json.Marshal(map[string]any{
			"connectionId": req.ConnectionID,
			"ignoredUsers": req.IgnoredUsers,
			"allowedUsers": req.AllowedUsers,
		})
		if err := c.repo.SetOrganizationParameter(r.Context(), wsID, models.OrgParamKeyAutoLicenseAssignment, payload, "Auto-license author filters"); err != nil {
			writeJSONError(w, r, http.StatusInternalServerError, "Failed to save author filters", err)
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"statusCode": http.StatusOK,
		"data":       map[string]any{"success": true},
	})
}

// WriteRoutePatterns returns the endpoints that mutate organization parameters
// as discrete method+path+handler triples.
//
// These change BYOK credentials, model routing, cockpit metric visibility and
// the auto-license allow-list. Each alters workspace-wide behaviour, so they are
// registered behind workspace update authority.
//
// The router registers these directly rather than by mounting a second router:
// chi panics if the same path is mounted twice on one mux, and reads and writes
// need different policies.
func (c *OrganizationParametersController) WriteRoutePatterns() []RoutePattern {
	return []RoutePattern{
		{Method: http.MethodPost, Pattern: "/create-or-update", Handler: c.handleCreateOrUpdate},
		{Method: http.MethodPost, Pattern: "/list-models", Handler: c.handleListModels},
		{Method: http.MethodDelete, Pattern: "/delete-byok-config", Handler: c.handleDeleteBYOK},
		{Method: http.MethodPost, Pattern: "/test-byok", Handler: c.handleTestBYOK},
		{Method: http.MethodPost, Pattern: "/test-byok-model", Handler: c.handleTestBYOK},
		{Method: http.MethodPost, Pattern: "/model-overrides/clear", Handler: c.handleClearModelOverrides},
		{Method: http.MethodPost, Pattern: "/cockpit-metrics-visibility", Handler: c.handleUpdateCockpitMetricsVisibility},
		{Method: http.MethodPut, Pattern: "/fixed-egress-ip", Handler: c.handleSetFixedEgressIP},
		{Method: http.MethodPost, Pattern: "/author-filters", Handler: c.handleUpdateAuthorFilters},
		{Method: http.MethodPost, Pattern: "/auto-license/allowed-users", Handler: c.handleUpdateAutoLicenseAllowedUsers},
		{Method: http.MethodPost, Pattern: "/update-auto-license-allowed-users", Handler: c.handleUpdateAutoLicenseAllowedUsers},
	}
}

func (c *OrganizationParametersController) resolveWorkspaceID(r *http.Request) (uuid.UUID, error) {
	wsID, _ := auth.WorkspaceFromContext(r.Context())
	if wsID != uuid.Nil {
		return wsID, nil
	}
	if c.repo != nil {
		// Scoped to the caller. An empty email yields an empty list, never
		// every workspace in the deployment.
		email, _ := auth.CallerEmail(r.Context())
		wsList, err := c.repo.ListWorkspacesForUser(r.Context(), email)
		if err == nil && len(wsList) > 0 {
			return wsList[0].ID, nil
		}
	}
	return uuid.Nil, errors.New("workspace ID missing from request")
}

var byokSecretSettingKeys = []string{
	"awsAccessKeyId",
	"awsSecretAccessKey",
	"awsSessionToken",
	"awsBearerToken",
	"serviceAccountJson",
}

var allowedBYOKSettingKeys = map[string]bool{
	"baseURL":                  true,
	"baseUrl":                  true,
	"vertexLocation":           true,
	"awsRegion":                true,
	"awsAccessKeyId":           true,
	"awsSecretAccessKey":       true,
	"awsSessionToken":          true,
	"awsBearerToken":           true,
	"serviceAccountJson":       true,
	"openrouterProviderOrder":  true,
	"openrouterAllowFallbacks": true,
}

var byokCloudRegionRegex = regexp.MustCompile(`^[a-z0-9-]{2,32}$`)

func maskSecret(s string) string {
	if len(s) <= 6 {
		return "••••"
	}
	return s[:2] + "..." + s[len(s)-3:]
}

func isMasked(s string) bool {
	return s == "••••" || strings.Contains(s, "...")
}

func decryptBYOKStoredValueForWorkspace(ctx context.Context, router *kms.TenantKMSRouter, wsID uuid.UUID, raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	if kms.IsTenantKMSEnvelope(trimmed) {
		return orgparamusecases.DecryptSecretForWorkspace(ctx, router, wsID, trimmed)
	}
	if dec, err := byok.DecryptKeyForWorkspace(ctx, router, wsID, trimmed); err == nil {
		return dec, nil
	}
	if dec, err := orgparamusecases.DecryptSecret(trimmed); err == nil {
		return dec, nil
	}
	return "", errors.New("failed decrypting BYOK secret")
}

func looksLikeEncryptedBYOKPayload(trimmed string) bool {
	if strings.HasPrefix(trimmed, "{") {
		return true
	}
	if b, err := base64.StdEncoding.DecodeString(trimmed); err == nil && len(b) >= 28 {
		return true
	}
	if len(trimmed) >= 56 && len(trimmed)%2 == 0 {
		if b, err := hex.DecodeString(trimmed); err == nil && len(b) >= 28 {
			return true
		}
	}
	return false
}

func maskStoredBYOKSecretForWorkspace(ctx context.Context, router *kms.TenantKMSRouter, wsID uuid.UUID, raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if dec, err := decryptBYOKStoredValueForWorkspace(ctx, router, wsID, trimmed); err == nil {
		return maskSecret(dec)
	}
	// Never return substrings of encrypted envelopes or AES-GCM ciphertexts.
	if looksLikeEncryptedBYOKPayload(trimmed) {
		return "••••"
	}
	return maskSecret(trimmed)
}

func extractCredBaseURL(settings map[string]any) string {
	if settings == nil {
		return ""
	}
	if v, ok := settings["baseURL"].(string); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	if v, ok := settings["baseUrl"].(string); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	return ""
}

func normalizeBYOKEndpoint(raw string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
	if trimmed == "" {
		return ""
	}
	if parsed, err := url.Parse(trimmed); err == nil && parsed.Scheme != "" && parsed.Host != "" {
		parsed.Scheme = strings.ToLower(parsed.Scheme)
		parsed.Host = strings.ToLower(parsed.Host)
		return strings.TrimRight(parsed.String(), "/")
	}
	return strings.ToLower(trimmed)
}

func stripAndMaskBYOKConfigForWorkspace(ctx context.Context, router *kms.TenantKMSRouter, wsID uuid.UUID, cfg *byok.BYOKConfig) {
	if cfg == nil {
		return
	}
	for i := range cfg.Credentials {
		if cfg.Credentials[i].IsManaged {
			cfg.Credentials[i].APIKey = ""
			if cfg.Credentials[i].Settings != nil {
				for _, k := range byokSecretSettingKeys {
					delete(cfg.Credentials[i].Settings, k)
				}
			}
			continue
		}
		if cfg.Credentials[i].APIKey != "" {
			cfg.Credentials[i].APIKey = maskStoredBYOKSecretForWorkspace(ctx, router, wsID, cfg.Credentials[i].APIKey)
		}
		if cfg.Credentials[i].Settings != nil {
			for _, k := range byokSecretSettingKeys {
				if val, ok := cfg.Credentials[i].Settings[k]; ok {
					if strVal, ok := val.(string); ok && strVal != "" {
						cfg.Credentials[i].Settings[k] = maskStoredBYOKSecretForWorkspace(ctx, router, wsID, strVal)
					}
				}
			}
		}
	}
}

func (c *OrganizationParametersController) syncWorkspaceTrialBYOK(ctx context.Context, wsID uuid.UUID) {
	if c == nil || c.repo == nil || wsID == uuid.Nil {
		return
	}
	if syncer, ok := c.repo.(interface {
		SyncWorkspaceTrialBYOK(ctx context.Context, wsID uuid.UUID) error
	}); ok {
		_ = syncer.SyncWorkspaceTrialBYOK(ctx, wsID)
	}
}

func (c *OrganizationParametersController) handleFindByKey(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimSpace(r.URL.Query().Get("key"))
	if key == "" {
		writeJSONError(w, r, http.StatusBadRequest, "key parameter is required", nil)
		return
	}

	wsID, err := c.resolveWorkspaceID(r)
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "organization not found", nil)
		return
	}

	w.Header().Set("Content-Type", "application/json")

	if c.findByKeyUC != nil && wsID != uuid.Nil {
		entity, err := c.findByKeyUC.Execute(r.Context(), wsID, orgparamdomain.ParameterKey(key), true)
		if err == nil && entity != nil {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"statusCode": http.StatusOK,
				"data": map[string]any{
					"uuid":        entity.UUID.String(),
					"configKey":   string(entity.ConfigKey),
					"configValue": entity.ConfigValue,
					"createdAt":   entity.CreatedAt.Format(time.RFC3339),
					"updatedAt":   entity.UpdatedAt.Format(time.RFC3339),
				},
			})
			return
		}
	}

	if c.repo == nil {
		// This used to invent a record: a fresh UUID and current timestamps for
		// a configuration value that was never stored. A client caching that
		// response would treat invented state as real, which is worse than an
		// error because an error is honest (AUDIT_REMEDIATION.md F-10).
		writeJSONError(w, r, http.StatusServiceUnavailable, "organization parameters unavailable: no data source", nil)
		return
	}

	param, err := c.repo.GetOrganizationParameter(r.Context(), wsID, key)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "Failed to fetch organization parameter", err)
		return
	}

	if param == nil {
		// Nothing is stored for this key.
		//
		// This previously answered 200 with a freshly generated uuid and the
		// current timestamps, presenting a record that was never written as
		// real persisted state (AUDIT_REMEDIATION.md F-10). A client caching
		// that would treat invented identifiers as authoritative.
		//
		// For the keys that have a genuine, documented application default the
		// default is still returned, because it is a real value the application
		// uses — but it is labelled as a default, and uuid/createdAt/updatedAt
		// are null rather than invented. For any other key there is no
		// meaningful default, so the key simply does not exist.
		var defaultVal any
		switch key {
		case models.OrgParamKeyBYOKConfig:
			defaultVal = map[string]any{
				"version":     2,
				"credentials": []any{},
				"models":      []any{},
				"routing":     map[string]any{},
			}
		case models.OrgParamKeyCockpitMetricsVisibility:
			defaultVal = map[string]any{"showMetrics": true}
		case models.OrgParamKeyAutoLicenseAssignment:
			defaultVal = map[string]any{"enabled": true}
		case models.OrgParamKeyTimezoneConfig:
			defaultVal = map[string]any{"timezone": "UTC"}
		default:
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error":     fmt.Sprintf("no organization parameter with key %q exists for this workspace", key),
				"persisted": false,
			})
			return
		}

		_ = json.NewEncoder(w).Encode(map[string]any{
			"statusCode": http.StatusOK,
			"data": map[string]any{
				"uuid":        nil, // nothing persisted, so there is no identifier
				"configKey":   key,
				"configValue": defaultVal,
				"createdAt":   nil,
				"updatedAt":   nil,
				"persisted":   false,
				"isDefault":   true,
				"note":        "no stored value for this key; the configValue is the documented application default and is not persisted",
			},
		})
		return
	}

	var configValue any
	if len(param.ConfigValue) > 0 {
		if err := json.Unmarshal(param.ConfigValue, &configValue); err != nil {
			configValue = map[string]any{}
		}
	} else {
		configValue = map[string]any{}
	}

	// Mask BYOK credentials so plaintext and ciphertext secrets never leak to the client
	if key == models.OrgParamKeyBYOKConfig {
		if migrated, err := byok.MigrateLegacyToV2(param.ConfigValue); err == nil && migrated != nil {
			stripAndMaskBYOKConfigForWorkspace(r.Context(), c.kmsRouter, wsID, migrated)
			configValue = *migrated
		}
	}

	_ = json.NewEncoder(w).Encode(map[string]any{
		"statusCode": http.StatusOK,
		"data": map[string]any{
			"uuid":        param.ID.String(),
			"configKey":   param.ConfigKey,
			"configValue": configValue,
			"description": param.Description,
			"createdAt":   param.CreatedAt.UTC().Format(time.RFC3339),
			"updatedAt":   param.UpdatedAt.UTC().Format(time.RFC3339),
		},
	})
}
