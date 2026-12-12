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
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"
	_ "time/tzdata"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/cache"
	"github.com/scandrix/backend/internal/llm"
	"github.com/scandrix/backend/internal/llm/byok"
	"github.com/scandrix/backend/internal/llm/providers"
	_ "github.com/scandrix/backend/internal/llm/providers/all"
	"github.com/scandrix/backend/internal/llm/providers/kernel"
	"github.com/scandrix/backend/internal/llm/validation"
	orgparamusecases "github.com/scandrix/backend/internal/organization/application/usecases/organizationparameters"
	orgparamdomain "github.com/scandrix/backend/internal/organization/domain/organizationparameters"
	"github.com/scandrix/backend/internal/security/kms"
	"github.com/scandrix/backend/pkg/models"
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
		http.Error(w, `{"error":"organization not found"}`, http.StatusBadRequest)
		return
	}
	var req struct {
		Enabled bool `json:"enabled"`
	}
	if !decodeBoundedOrgJSON(w, r, models.MaxOrganizationParameterPayloadBytes, &req, "invalid payload") {
		return
	}
	if c.repo == nil {
		http.Error(w, `{"error":"organization parameters unavailable"}`, http.StatusServiceUnavailable)
		return
	}
	prefStore, ok := c.repo.(fixedEgressPrefStore)
	if !ok {
		http.Error(w, `{"error":"fixed egress persistence unavailable on repository"}`, http.StatusServiceUnavailable)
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
		http.Error(w, `{"error":"organization not found"}`, http.StatusBadRequest)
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
		http.Error(w, `{"error":"too many author filter entries (max 500)"}`, http.StatusBadRequest)
		return
	}
	if c.repo == nil {
		http.Error(w, `{"error":"organization parameters unavailable"}`, http.StatusServiceUnavailable)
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
		http.Error(w, `{"error":"key parameter is required"}`, http.StatusBadRequest)
		return
	}

	wsID, err := c.resolveWorkspaceID(r)
	if err != nil {
		http.Error(w, `{"error":"organization not found"}`, http.StatusBadRequest)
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
		http.Error(w, `{"error":"organization parameters unavailable: no data source"}`, http.StatusServiceUnavailable)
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
			http.Error(w,
				fmt.Sprintf(`{"error":"no organization parameter with key %q exists for this workspace","persisted":false}`, key),
				http.StatusNotFound,
			)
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

// writableOrgParamKeys is the allow-list of configuration keys that
// handleCreateOrUpdate may write.
//
// The handler previously accepted any caller-supplied key, which meant a caller
// with workspace update authority could also write rows they had no legitimate
// route to: licensing state, the first-review timestamp, or the code-review
// preset. Restricting writes to the keys this endpoint actually owns keeps the
// blast radius of a single credential write confined to provider configuration.
//
// Keys that are deliberately absent are managed elsewhere or by the system:
// license_key / license_assigned_users / license_key issuance, auto_license_assignment,
// spend_limit_config (owned by the spend-limit routes), first_review_at (set by the
// review pipeline), and global_rules_source_repositories (owned by repository rules).
var writableOrgParamKeys = map[string]bool{
	models.OrgParamKeyBYOKConfig:                 true,
	models.OrgParamKeyCockpitMetricsVisibility:   true,
	models.OrgParamKeyAutoLicenseAllowedUsers:    true,
	models.OrgParamKeyModelOverrides:             true,
	models.OrgParamKeyTimezoneConfig:             true,
	models.OrgParamKeyAutoJoinConfig:             true,
	string(models.OrgParamReviewModeConfig):      true,
	string(models.OrgParamDrixyFineTuningConfig): true,
	string(models.OrgParamCategoryWorkitemTypes): true,
}

const maxOrgParamEnvelopeBytes = 128 * 1024

func writeOrgParamPayloadTooLarge(w http.ResponseWriter, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusRequestEntityTooLarge)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"statusCode": http.StatusRequestEntityTooLarge,
		"error":      msg,
	})
}

func decodeBoundedOrgJSON(w http.ResponseWriter, r *http.Request, maxBytes int64, dst any, invalidMsg string) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
	if err := json.NewDecoder(r.Body).Decode(dst); err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			writeOrgParamPayloadTooLarge(w, "parameters payload exceeds maximum allowed size")
			return false
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"statusCode": http.StatusBadRequest,
			"error":      invalidMsg,
		})
		return false
	}
	return true
}

func (c *OrganizationParametersController) handleCreateOrUpdate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Key         string `json:"key"`
		ConfigValue any    `json:"configValue"`
		Description string `json:"description"`
	}
	if !decodeBoundedOrgJSON(w, r, maxOrgParamEnvelopeBytes, &req, "invalid parameters payload") {
		return
	}

	key := strings.TrimSpace(req.Key)
	if key == "" {
		http.Error(w, `{"error":"key is required"}`, http.StatusBadRequest)
		return
	}
	if !writableOrgParamKeys[key] {
		http.Error(w, `{"error":"key is not writable through this endpoint"}`, http.StatusBadRequest)
		return
	}

	wsID, err := c.resolveWorkspaceID(r)
	if err != nil {
		http.Error(w, `{"error":"organization not found"}`, http.StatusBadRequest)
		return
	}

	valBytes, err := json.Marshal(req.ConfigValue)
	if err != nil {
		http.Error(w, `{"error":"failed encoding configValue"}`, http.StatusBadRequest)
		return
	}
	if len(valBytes) > models.MaxOrganizationParameterPayloadBytes {
		writeOrgParamPayloadTooLarge(w, "configValue exceeds maximum 64 KB size limit")
		return
	}
	if key == models.OrgParamKeyCockpitMetricsVisibility {
		if _, pErr := models.ParseOrganizationCockpitConfig(valBytes); pErr != nil {
			http.Error(w, `{"error":"invalid cockpit_metrics_visibility configValue"}`, http.StatusBadRequest)
			return
		}
	}
	if key == models.OrgParamKeyTimezoneConfig {
		if tzErr := validateTimezoneConfig(valBytes); tzErr != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"statusCode": http.StatusBadRequest,
				"error":      tzErr.Error(),
			})
			return
		}
	}

	// Referential integrity validation and secret encryption for BYOK
	if key == models.OrgParamKeyBYOKConfig {
		var cfg byok.BYOKConfig
		if err := json.Unmarshal(valBytes, &cfg); err != nil {
			http.Error(w, `{"error":"invalid BYOK config JSON"}`, http.StatusBadRequest)
			return
		}

		refRes := validation.ValidateByokConfigRefs(&cfg)
		if !refRes.Valid {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"statusCode": http.StatusBadRequest,
				"error":      "Invalid BYOK configuration: unresolved model/routing references",
				"details":    refRes.Errors,
			})
			return
		}

		// Load existing credentials to retain unchanged masked secrets
		var existingCreds = make(map[string]byok.BYOKCredential)
		if c.repo != nil {
			if existingParam, _ := c.repo.GetOrganizationParameter(r.Context(), wsID, key); existingParam != nil {
				var existingCfg byok.BYOKConfig
				if json.Unmarshal(existingParam.ConfigValue, &existingCfg) == nil {
					for _, cr := range existingCfg.Credentials {
						existingCreds[cr.ID] = cr
					}
				}
			}
		}

		for i := range cfg.Credentials {
			cred := &cfg.Credentials[i]

			// Managed credentials never hold customer-supplied secrets.
			if cred.IsManaged {
				cred.APIKey = ""
				if cred.Settings != nil {
					for _, k := range byokSecretSettingKeys {
						delete(cred.Settings, k)
					}
				}
				continue
			}

			// Validate endpoint SSRF & cloud location hygiene on save (not only probe).
			newBaseURL := extractCredBaseURL(cred.Settings)
			if newBaseURL != "" {
				if ssrfErr := orgparamusecases.AssertSafeURL(newBaseURL); ssrfErr != nil {
					writeByokTestError(w, http.StatusBadRequest, fmt.Sprintf("Insecure baseURL for provider %s: %v", cred.Provider, ssrfErr))
					return
				}
			}
			if cred.Settings != nil {
				for _, rk := range []string{"awsRegion", "vertexLocation"} {
					if rv, ok := cred.Settings[rk].(string); ok && strings.TrimSpace(rv) != "" {
						cleanRegion := strings.TrimSpace(rv)
						if cleanRegion != "global" && !byokCloudRegionRegex.MatchString(cleanRegion) {
							writeByokTestError(w, http.StatusBadRequest, fmt.Sprintf("Invalid %s %q for provider %s", rk, cleanRegion, cred.Provider))
							return
						}
					}
				}
				if sa, ok := cred.Settings["serviceAccountJson"].(string); ok && strings.HasPrefix(strings.TrimSpace(sa), "{") {
					var parsedSA map[string]any
					if json.Unmarshal([]byte(sa), &parsedSA) != nil || parsedSA["type"] != "service_account" {
						writeByokTestError(w, http.StatusBadRequest, "Invalid GCP Vertex serviceAccountJson: expected JSON with type \"service_account\"")
						return
					}
				}
			}

			old, hadOld := existingCreds[cred.ID]
			oldBaseURL := extractCredBaseURL(old.Settings)
			sameEndpoint := !hadOld || normalizeBYOKEndpoint(oldBaseURL) == normalizeBYOKEndpoint(newBaseURL)

			resolveSecret := func(incoming string, oldCipher string) (string, int, string) {
				trimmedIn := strings.TrimSpace(incoming)
				// Support Kodus keep-on-blank (`""`) AND legacy masked placeholder on edits
				// ONLY when bound to the exact same endpoint (prevents secret exfiltration).
				if hadOld && strings.TrimSpace(oldCipher) != "" && (trimmedIn == "" || isMasked(trimmedIn)) {
					if !sameEndpoint {
						return "", http.StatusBadRequest, "Endpoint baseURL changed; re-enter API credentials to bind them to the new endpoint"
					}
					if !kms.IsTenantKMSEnvelope(oldCipher) && c.kmsRouter != nil {
						if plainOld, decErr := decryptBYOKStoredValueForWorkspace(r.Context(), c.kmsRouter, wsID, oldCipher); decErr == nil && plainOld != "" {
							if upgraded, encErr := byok.EncryptKeyForWorkspace(r.Context(), c.kmsRouter, wsID, plainOld); encErr == nil {
								return upgraded, 0, ""
							}
						}
					}
					return oldCipher, 0, ""
				}
				if trimmedIn == "" {
					return "", 0, ""
				}
				if !hadOld && trimmedIn == "••••" {
					return "", http.StatusBadRequest, "Cannot persist masked placeholder without an existing credential"
				}
				enc, encErr := byok.EncryptKeyForWorkspace(r.Context(), c.kmsRouter, wsID, incoming)
				if encErr != nil {
					slog.Error("byok.encrypt_secret_failed", "workspace_id", wsID, "credential_id", cred.ID, "error", encErr)
					return "", http.StatusServiceUnavailable, "encryption service unavailable: cannot persist credentials"
				}
				return enc, 0, ""
			}

			if cred.APIKey != "" || hadOld {
				resolvedKey, errCode, errMsg := resolveSecret(cred.APIKey, old.APIKey)
				if errCode != 0 {
					writeByokTestError(w, errCode, errMsg)
					return
				}
				cred.APIKey = resolvedKey
			}

			if cred.Settings != nil {
				for _, k := range byokSecretSettingKeys {
					v, exists := cred.Settings[k]
					if !exists {
						if hadOld && old.Settings != nil {
							if oldStr, ok := old.Settings[k].(string); ok && oldStr != "" {
								if !sameEndpoint {
									writeByokTestError(w, http.StatusBadRequest, "Endpoint baseURL changed; re-enter API credentials to bind them to the new endpoint")
									return
								}
								cred.Settings[k] = oldStr
							}
						}
						continue
					}
					if strV, ok := v.(string); ok {
						oldStr := ""
						if hadOld && old.Settings != nil {
							if osV, ok := old.Settings[k].(string); ok {
								oldStr = osV
							}
						}
						resolvedVal, errCode, errMsg := resolveSecret(strV, oldStr)
						if errCode != 0 {
							writeByokTestError(w, errCode, errMsg)
							return
						}
						cred.Settings[k] = resolvedVal
					}
				}
			}
		}

		valBytes, _ = json.Marshal(cfg)
	}

	if c.repo != nil {
		if err := c.repo.SetOrganizationParameter(r.Context(), wsID, key, valBytes, req.Description); err != nil {
			writeJSONError(w, r, http.StatusInternalServerError, "Failed to save organization parameter", err)
			return
		}
		if c.cache != nil && wsID != uuid.Nil {
			_ = c.cache.Delete(r.Context(), "scandrix:v1:ws:"+wsID.String()+":llm_config_status", "scandrix:v1:ws:"+wsID.String()+":llm_config_status:v2")
			_ = c.cache.Delete(r.Context(), "scandrix:v1:ws:"+wsID.String()+":org_param:"+key)
		}
		if key == models.OrgParamKeyBYOKConfig {
			c.syncWorkspaceTrialBYOK(r.Context(), wsID)
		}

		if auditLogger, ok := c.repo.(interface {
			InsertAuditLog(ctx context.Context, wsID uuid.UUID, actorID, actorEmail, ipAddress, action, targetType, targetID string, metadata []byte) error
		}); ok {
			var actorID, actorEmail string
			if profile, ok := auth.AccountProfileFromContext(r.Context()); ok && profile != nil {
				actorID = profile.ID.String()
				actorEmail = profile.Email
			}
			if actorEmail == "" {
				actorEmail, _ = auth.CallerEmail(r.Context())
			}
			_ = auditLogger.InsertAuditLog(r.Context(), wsID, actorID, actorEmail, r.RemoteAddr, "organization_parameter.updated", "organization_parameter", key, []byte(fmt.Sprintf(`{"key":%q}`, key)))
		}
	}

	var respConfigValue any = req.ConfigValue
	if key == models.OrgParamKeyBYOKConfig {
		var respCfg byok.BYOKConfig
		if json.Unmarshal(valBytes, &respCfg) == nil {
			stripAndMaskBYOKConfigForWorkspace(r.Context(), c.kmsRouter, wsID, &respCfg)
			respConfigValue = respCfg
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"statusCode": http.StatusOK,
		"data": map[string]any{
			"key":         req.Key,
			"configValue": respConfigValue,
			"success":     true,
		},
	})
}

func (c *OrganizationParametersController) handleDeleteBYOK(w http.ResponseWriter, r *http.Request) {
	modelID := strings.TrimSpace(r.URL.Query().Get("modelId"))
	if modelID == "" {
		var req struct {
			ModelID string `json:"modelId"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		modelID = strings.TrimSpace(req.ModelID)
	}

	wsID, err := c.resolveWorkspaceID(r)
	if err != nil {
		http.Error(w, `{"error":"organization not found"}`, http.StatusBadRequest)
		return
	}

	if c.repo == nil {
		// This reported {"success":true} without deleting anything, so an
		// operator could believe a BYOK API credential was revoked while it
		// remained live in the database (AUDIT_REMEDIATION.md F-10).
		http.Error(w, `{"error":"cannot delete: no data source"}`, http.StatusServiceUnavailable)
		return
	}

	param, err := c.repo.GetOrganizationParameter(r.Context(), wsID, models.OrgParamKeyBYOKConfig)
	if err != nil || param == nil {
		http.Error(w, `{"error":"BYOK configuration not found"}`, http.StatusBadRequest)
		return
	}

	var cfg byok.BYOKConfig
	migrated, err := byok.MigrateLegacyToV2(param.ConfigValue)
	if err != nil || migrated == nil {
		http.Error(w, `{"error":"corrupted BYOK configuration"}`, http.StatusInternalServerError)
		return
	}
	cfg = *migrated

	if modelID != "" {
		found := false
		for _, m := range cfg.Models {
			if m.ID == modelID {
				found = true
				break
			}
		}
		if !found {
			http.Error(w, fmt.Sprintf(`{"error":"model %s not found in BYOK config"}`, modelID), http.StatusBadRequest)
			return
		}

		remainingCount := 0
		for _, m := range cfg.Models {
			if m.ID != modelID {
				remainingCount++
			}
		}

		// Multi-model referential integrity guard
		if remainingCount > 0 {
			refs := validation.FindModelReferences(&cfg, modelID)
			if len(refs) > 0 {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"statusCode": http.StatusBadRequest,
					"error":      fmt.Sprintf("Cannot delete model %s because it is referenced in routing: %v", modelID, refs),
				})
				return
			}

			var updatedModels []byok.BYOKModelConfig
			for _, m := range cfg.Models {
				if m.ID != modelID {
					updatedModels = append(updatedModels, m)
				}
			}
			cfg.Models = updatedModels
			valBytes, _ := json.Marshal(cfg)
			_ = c.repo.SetOrganizationParameter(r.Context(), wsID, models.OrgParamKeyBYOKConfig, valBytes, param.Description)
			c.syncWorkspaceTrialBYOK(r.Context(), wsID)
			if c.cache != nil && wsID != uuid.Nil {
				_ = c.cache.Delete(r.Context(), "scandrix:v1:ws:"+wsID.String()+":llm_config_status", "scandrix:v1:ws:"+wsID.String()+":llm_config_status:v2")
			}

			if auditLogger, ok := c.repo.(interface {
				InsertAuditLog(ctx context.Context, wsID uuid.UUID, actorID, actorEmail, ipAddress, action, targetType, targetID string, metadata []byte) error
			}); ok {
				var actorID, actorEmail string
			if profile, ok := auth.AccountProfileFromContext(r.Context()); ok && profile != nil {
				actorID = profile.ID.String()
				actorEmail = profile.Email
			}
			if actorEmail == "" {
				actorEmail, _ = auth.CallerEmail(r.Context())
			}
				_ = auditLogger.InsertAuditLog(r.Context(), wsID, actorID, actorEmail, r.RemoteAddr, "byok_model.deleted", "byok_model", modelID, []byte(fmt.Sprintf(`{"modelId":%q}`, modelID)))
			}

			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"statusCode": http.StatusOK,
				"data":       map[string]any{"success": true},
			})
			return
		}
	}

	// Last model or full teardown: delete entire BYOK config
	_ = c.repo.DeleteOrganizationParameter(r.Context(), wsID, models.OrgParamKeyBYOKConfig)
	c.syncWorkspaceTrialBYOK(r.Context(), wsID)
	if c.cache != nil && wsID != uuid.Nil {
		_ = c.cache.Delete(r.Context(), "scandrix:v1:ws:"+wsID.String()+":llm_config_status", "scandrix:v1:ws:"+wsID.String()+":llm_config_status:v2")
	}
	if auditLogger, ok := c.repo.(interface {
		InsertAuditLog(ctx context.Context, wsID uuid.UUID, actorID, actorEmail, ipAddress, action, targetType, targetID string, metadata []byte) error
	}); ok {
		var actorID, actorEmail string
		if profile, ok := auth.AccountProfileFromContext(r.Context()); ok && profile != nil {
			actorID = profile.ID.String()
			actorEmail = profile.Email
		}
		if actorEmail == "" {
			actorEmail, _ = auth.CallerEmail(r.Context())
		}
		_ = auditLogger.InsertAuditLog(r.Context(), wsID, actorID, actorEmail, r.RemoteAddr, "byok_config.deleted", "organization_parameter", models.OrgParamKeyBYOKConfig, []byte(`{"key":"byok_config"}`))
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"statusCode": http.StatusOK,
		"data": map[string]any{
			"success": true,
		},
	})
}

func (c *OrganizationParametersController) handleTestBYOK(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Provider        string         `json:"provider"`
		CredentialID    string         `json:"credentialId"`
		APIKey          string         `json:"apiKey"`
		BaseURL         string         `json:"baseURL"`
		Model           string         `json:"model"`
		Region          string         `json:"region"`
		AWSRegion       string         `json:"awsRegion"`
		VertexLocation  string         `json:"vertexLocation"`
		Temperature     *float64       `json:"temperature"`
		ReasoningEffort string         `json:"reasoningEffort"`
		Settings        map[string]any `json:"settings"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"invalid test-byok payload"}`, http.StatusBadRequest)
		return
	}

	provider := strings.TrimSpace(req.Provider)
	if provider == "" {
		http.Error(w, `{"error":"provider is required"}`, http.StatusBadRequest)
		return
	}

	if !kernel.DefaultRegistry.Has(provider) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"statusCode": http.StatusBadRequest,
			"error":      fmt.Sprintf("unknown provider %s", provider),
		})
		return
	}

	issues := validation.ValidateModelTuning(validation.ModelTuningInput{
		Provider:        provider,
		Model:           req.Model,
		Temperature:     req.Temperature,
		ReasoningEffort: req.ReasoningEffort,
	})
	if len(issues) > 0 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"statusCode": http.StatusBadRequest,
			"error":      "Invalid model tuning parameters",
			"issues":     issues,
		})
		return
	}

	apiKey := strings.TrimSpace(req.APIKey)
	baseURL := strings.TrimSpace(req.BaseURL)
	if baseURL == "" {
		baseURL = extractCredBaseURL(req.Settings)
	}
	region := strings.TrimSpace(req.Region)
	if region == "" {
		if v := strings.TrimSpace(req.AWSRegion); v != "" {
			region = v
		} else if v := strings.TrimSpace(req.VertexLocation); v != "" {
			region = v
		}
	}
	if region == "" && req.Settings != nil {
		if rStr, ok := req.Settings["awsRegion"].(string); ok && strings.TrimSpace(rStr) != "" {
			region = strings.TrimSpace(rStr)
		} else if vStr, ok := req.Settings["vertexLocation"].(string); ok && strings.TrimSpace(vStr) != "" {
			region = strings.TrimSpace(vStr)
		}
	}

	isModelProbe := strings.HasSuffix(r.URL.Path, "/test-byok-model")
	credID := strings.TrimSpace(req.CredentialID)

	// Server-side credential lookup when testing a stored credential or when apiKey is omitted/masked.
	// Refuses redirecting a stored credential to a different baseURL (anti-exfiltration).
	if (credID != "" || apiKey == "" || isMasked(apiKey)) && c.repo != nil {
		saved, found, errStatus, err := c.resolveStoredBYOKListingCreds(r, provider, credID)
		if err != nil {
			writeByokTestError(w, errStatus, err.Error())
			return
		}
		if found {
			if baseURL != "" && normalizeBYOKEndpoint(baseURL) != normalizeBYOKEndpoint(saved.BaseURL) {
				writeByokTestError(w, http.StatusBadRequest, "Cannot probe stored credential against a different baseURL; supply explicit credentials")
				return
			}
			if apiKey == "" || isMasked(apiKey) {
				apiKey = saved.APIKey
			}
			if baseURL == "" {
				baseURL = saved.BaseURL
			}
			if region == "" {
				region = saved.AWSRegion
			}
		}
	}

	probeInput := orgparamusecases.ByokTestInput{
		Provider:        provider,
		APIKey:          apiKey,
		BaseURL:         baseURL,
		Region:          region,
		ModelID:         req.Model,
		Temperature:     req.Temperature,
		ReasoningEffort: req.ReasoningEffort,
	}

	var result orgparamusecases.ByokTestResult
	switch {
	case isModelProbe:
		if c.testByokModelUC == nil {
			writeByokTestError(w, http.StatusServiceUnavailable,
				"BYOK verification is not available on this deployment")
			return
		}
		result = c.testByokModelUC.Execute(r.Context(), probeInput)
	case strings.TrimSpace(req.Model) == "" && c.testByokConnUC != nil:
		result = c.testByokConnUC.Execute(r.Context(), probeInput)
	case c.testByokModelUC != nil:
		result = c.testByokModelUC.Execute(r.Context(), probeInput)
	case c.testByokConnUC != nil:
		result = c.testByokConnUC.Execute(r.Context(), probeInput)
	default:
		writeByokTestError(w, http.StatusServiceUnavailable,
			"BYOK verification is not available on this deployment")
		return
	}

	status := http.StatusOK
	if !result.Success {
		// A refused credential is a client-visible outcome, not a server fault.
		switch result.Code {
		case "auth", "not_found", "bad_request", "payment", "rate_limit":
			status = http.StatusBadRequest
		default:
			status = http.StatusBadGateway
		}
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"statusCode": status,
		"data": map[string]any{
			"ok":              result.Success,
			"code":            result.Code,
			"latencyMs":       result.LatencyMs,
			"message":         result.Message,
			"httpStatus":      result.HTTPStatus,
			"providerMessage": result.ProviderMessage,
		},
	})
}

func writeByokTestError(w http.ResponseWriter, code int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"statusCode": code,
		"error":      message,
	})
}

func (c *OrganizationParametersController) handleListProviders(w http.ResponseWriter, r *http.Request) {
	descriptors := providers.DescribeAllProviderIDs(kernel.DefaultRegistry.List())

	type ProviderDTO struct {
		ID              string `json:"id"`
		Name            string `json:"name"`
		Label           string `json:"label"`
		Description     string `json:"description"`
		RequiresApiKey  bool   `json:"requiresApiKey"`
		RequiresBaseUrl bool   `json:"requiresBaseUrl"`
		AcceptsBaseUrl  bool   `json:"acceptsBaseUrl"`
		AutoListModels  bool   `json:"autoListModels"`
		ListsModelsLive bool   `json:"listsModelsLive"`
		Doc             string `json:"doc"`
	}

	res := make([]ProviderDTO, 0, len(descriptors))
	for _, d := range descriptors {
		acceptsBaseURL := d.RequiresBaseURL
		if !acceptsBaseURL {
			if mod, ok := kernel.Get(d.ID); ok && mod != nil {
				for _, field := range mod.UIFields() {
					if field.Key == "baseURL" {
						acceptsBaseURL = true
						break
					}
				}
			}
		}
		res = append(res, ProviderDTO{
			ID:              d.ID,
			Name:            d.Label,
			Label:           d.Label,
			Description:     d.Doc,
			RequiresApiKey:  d.RequiresAPIKey,
			RequiresBaseUrl: d.RequiresBaseURL,
			AcceptsBaseUrl:  acceptsBaseURL,
			AutoListModels:  d.AutoListModels,
			ListsModelsLive: d.ListsModelsLive,
			Doc:             d.Doc,
		})
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"statusCode": http.StatusOK,
		"data": map[string]any{
			"providers": res,
		},
	})
}

type listModelsRequest struct {
	Provider       string `json:"provider"`
	APIKey         string `json:"apiKey"`
	BaseURL        string `json:"baseURL"`
	AWSBearerToken string `json:"awsBearerToken"`
	AWSRegion      string `json:"awsRegion"`
	CredentialID   string `json:"credentialId"`
}

func (c *OrganizationParametersController) resolveStoredBYOKListingCreds(
	r *http.Request,
	provider string,
	credentialID string,
) (kernel.ResolvedListingCreds, bool, int, error) {
	var resolved kernel.ResolvedListingCreds
	if c.repo == nil {
		if credentialID != "" {
			return resolved, false, http.StatusNotFound, errors.New("credential repository unavailable")
		}
		return resolved, false, 0, nil
	}

	wsID, err := c.resolveWorkspaceID(r)
	if err != nil {
		if credentialID != "" {
			return resolved, false, http.StatusBadRequest, errors.New("organization not found")
		}
		return resolved, false, 0, nil
	}

	param, err := c.repo.GetOrganizationParameter(r.Context(), wsID, models.OrgParamKeyBYOKConfig)
	if err != nil || param == nil || len(param.ConfigValue) == 0 {
		if credentialID != "" {
			return resolved, false, http.StatusNotFound, errors.New("credential not found")
		}
		return resolved, false, 0, nil
	}

	cfg, err := byok.MigrateLegacyToV2(param.ConfigValue)
	if err != nil || cfg == nil {
		if credentialID != "" {
			return resolved, false, http.StatusInternalServerError, errors.New("stored BYOK configuration is malformed")
		}
		return resolved, false, 0, nil
	}

	var matched *byok.BYOKCredential
	for i := range cfg.Credentials {
		cr := &cfg.Credentials[i]
		if credentialID != "" {
			if cr.ID == credentialID {
				matched = cr
				break
			}
			continue
		}
		if provider != "" && strings.EqualFold(strings.TrimSpace(cr.Provider), strings.TrimSpace(provider)) {
			matched = cr
			break
		}
	}

	if matched == nil {
		if credentialID != "" {
			return resolved, false, http.StatusNotFound, errors.New("credential not found")
		}
		return resolved, false, 0, nil
	}

	if matched.IsManaged {
		return resolved, false, 0, nil
	}

	if strings.TrimSpace(matched.APIKey) != "" {
		decKey, err := decryptBYOKStoredValueForWorkspace(r.Context(), c.kmsRouter, wsID, matched.APIKey)
		if err != nil {
			return resolved, false, http.StatusInternalServerError, errors.New("failed to decrypt stored credential")
		}
		resolved.APIKey = strings.TrimSpace(decKey)
	}
	if matched.Settings != nil {
		resolved.BaseURL = extractCredBaseURL(matched.Settings)
		if v, ok := matched.Settings["awsBearerToken"].(string); ok && strings.TrimSpace(v) != "" {
			decTok, err := decryptBYOKStoredValueForWorkspace(r.Context(), c.kmsRouter, wsID, v)
			if err != nil {
				return resolved, false, http.StatusInternalServerError, errors.New("failed to decrypt stored bearer token")
			}
			resolved.AWSBearerToken = strings.TrimSpace(decTok)
		}
		if v, ok := matched.Settings["awsRegion"].(string); ok && strings.TrimSpace(v) != "" {
			resolved.AWSRegion = strings.TrimSpace(v)
		}
	}
	return resolved, true, 0, nil
}

func (c *OrganizationParametersController) fetchLiveCatalogModels(
	ctx context.Context,
	listing *kernel.ModelListing,
	creds kernel.ResolvedListingCreds,
) ([]kernel.CatalogModel, int, error) {
	if listing.RequiresBaseURL && strings.TrimSpace(creds.BaseURL) == "" {
		return nil, http.StatusBadRequest, errors.New("baseURL is required to list models for this provider")
	}
	reqURL := listing.URL(creds)
	if reqURL == "" {
		return nil, http.StatusBadRequest, errors.New("provider model listing URL is unavailable")
	}
	if err := orgparamusecases.AssertSafeURL(reqURL); err != nil {
		return nil, http.StatusBadRequest, err
	}

	timeout := 10 * time.Second
	if listing.TimeoutMs > 0 {
		timeout = time.Duration(listing.TimeoutMs) * time.Millisecond
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, http.StatusBadRequest, fmt.Errorf("invalid model listing request: %w", err)
	}
	if listing.Headers != nil {
		for k, v := range listing.Headers(creds) {
			req.Header.Set(k, v)
		}
	}

	client := c.httpClient
	if client == nil {
		client = orgparamusecases.NewSafeHTTPClient(timeout)
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, http.StatusBadGateway, errors.New("failed to reach provider model listing endpoint")
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
	if err != nil {
		return nil, http.StatusBadGateway, errors.New("failed to read provider model listing response")
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		status := http.StatusBadGateway
		if resp.StatusCode == http.StatusBadRequest ||
			resp.StatusCode == http.StatusUnauthorized ||
			resp.StatusCode == http.StatusForbidden ||
			resp.StatusCode == http.StatusNotFound ||
			resp.StatusCode == http.StatusTooManyRequests {
			status = http.StatusBadRequest
		}
		return nil, status, fmt.Errorf("provider rejected model listing request (HTTP %d)", resp.StatusCode)
	}

	parsed, err := listing.Parse(body)
	if err != nil {
		return nil, http.StatusBadGateway, errors.New("failed to parse provider model listing response")
	}
	return parsed, http.StatusOK, nil
}

func (c *OrganizationParametersController) handleListModels(w http.ResponseWriter, r *http.Request) {
	var body listModelsRequest
	if r.Method == http.MethodPost && r.Body != nil {
		if !decodeBoundedOrgJSON(w, r, models.MaxOrganizationParameterPayloadBytes, &body, "invalid list-models payload") {
			return
		}
	}

	provider := strings.TrimSpace(r.URL.Query().Get("provider"))
	if provider == "" {
		provider = strings.TrimSpace(body.Provider)
	}
	explicitKey := strings.TrimSpace(body.APIKey)
	explicitBaseURL := strings.TrimSpace(body.BaseURL)
	explicitAWSBearer := strings.TrimSpace(body.AWSBearerToken)
	explicitAWSRegion := strings.TrimSpace(body.AWSRegion)
	credentialID := strings.TrimSpace(body.CredentialID)

	if explicitBaseURL != "" {
		if err := orgparamusecases.AssertSafeURL(explicitBaseURL); err != nil {
			writeByokTestError(w, http.StatusBadRequest, err.Error())
			return
		}
	}

	type ModelDTO struct {
		ID                string         `json:"id"`
		Name              string         `json:"name"`
		Provider          string         `json:"provider"`
		Description       string         `json:"description,omitempty"`
		Recommended       bool           `json:"recommended,omitempty"`
		SupportsReasoning bool           `json:"supportsReasoning,omitempty"`
		ReasoningConfig   map[string]any `json:"reasoningConfig,omitempty"`
	}

	appendCatalog := func(dst []ModelDTO, provID string, items []kernel.CatalogModel) []ModelDTO {
		for _, cm := range items {
			dst = append(dst, ModelDTO{
				ID:                cm.ID,
				Name:              cm.Name,
				Provider:          provID,
				SupportsReasoning: cm.SupportsReasoning,
				ReasoningConfig:   cm.ReasoningConfig,
			})
		}
		return dst
	}

	modelsList := make([]ModelDTO, 0)

	if provider != "" {
		m, ok := kernel.Get(provider)
		if !ok {
			writeByokTestError(w, http.StatusNotFound, fmt.Sprintf("unknown provider %s", provider))
			return
		}

		listing := m.ModelListing(provider)
		if listing != nil {
			switch listing.Kind {
			case kernel.ListingStatic:
				modelsList = appendCatalog(modelsList, provider, listing.StaticModels)

			case kernel.ListingManual:
				modelsList = appendCatalog(modelsList, provider, listing.FallbackModels)

			case kernel.ListingHTTP:
				hasExplicitCreds := explicitKey != "" || explicitAWSBearer != ""
				creds := kernel.ResolvedListingCreds{
					APIKey:         explicitKey,
					BaseURL:        explicitBaseURL,
					AWSBearerToken: explicitAWSBearer,
					AWSRegion:      explicitAWSRegion,
				}
				hasSavedCreds := false

				if !hasExplicitCreds || credentialID != "" {
					saved, found, errStatus, err := c.resolveStoredBYOKListingCreds(r, provider, credentialID)
					if err != nil {
						writeByokTestError(w, errStatus, err.Error())
						return
					}
					if found {
						if explicitBaseURL != "" {
							allowedBase := saved.BaseURL
							if allowedBase == "" {
								allowedBase = listing.DefaultBaseURL
							}
							if normalizeBYOKEndpoint(explicitBaseURL) != normalizeBYOKEndpoint(allowedBase) {
								writeByokTestError(w, http.StatusBadRequest, "Cannot send stored credentials to a different baseURL; supply explicit credentials")
								return
							}
						}
						hasSavedCreds = true
						if creds.APIKey == "" {
							creds.APIKey = saved.APIKey
						}
						if creds.BaseURL == "" {
							creds.BaseURL = saved.BaseURL
						}
						if creds.AWSBearerToken == "" {
							creds.AWSBearerToken = saved.AWSBearerToken
						}
						if creds.AWSRegion == "" {
							creds.AWSRegion = saved.AWSRegion
						}
					}
				}

				if creds.BaseURL != "" {
					if err := orgparamusecases.AssertSafeURL(creds.BaseURL); err != nil {
						writeByokTestError(w, http.StatusBadRequest, err.Error())
						return
					}
				}
				if creds.BaseURL == "" && listing.BaseURLEnv != "" {
					creds.BaseURL = strings.TrimSpace(os.Getenv(listing.BaseURLEnv))
				}
				if creds.BaseURL == "" {
					creds.BaseURL = listing.DefaultBaseURL
				}
				if !hasExplicitCreds && !hasSavedCreds && r.Method == http.MethodGet && listing.APIKeyEnv != "" {
					creds.APIKey = strings.TrimSpace(os.Getenv(listing.APIKeyEnv))
				}

				canCallLive := listing.URL != nil && listing.Parse != nil &&
					(creds.APIKey != "" || creds.AWSBearerToken != "")
				if canCallLive {
					liveModels, errStatus, err := c.fetchLiveCatalogModels(r.Context(), listing, creds)
					if err != nil {
						writeByokTestError(w, errStatus, err.Error())
						return
					}
					modelsList = appendCatalog(modelsList, provider, liveModels)
				} else if len(listing.FallbackModels) > 0 {
					modelsList = appendCatalog(modelsList, provider, listing.FallbackModels)
				} else if r.Method == http.MethodPost {
					writeByokTestError(w, http.StatusBadRequest, "credentials are required to list live models for this provider")
					return
				}
			}
		}
	} else {
		for _, m := range kernel.DefaultRegistry.List() {
			id := m.ID()
			listing := m.ModelListing(id)
			if listing != nil {
				modelsList = appendCatalog(modelsList, id, listing.StaticModels)
				modelsList = appendCatalog(modelsList, id, listing.FallbackModels)
			}
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"statusCode": http.StatusOK,
		"data": map[string]any{
			"models": modelsList,
		},
	})
}

func (c *OrganizationParametersController) handleModelCapabilities(w http.ResponseWriter, r *http.Request) {
	provider := strings.TrimSpace(r.URL.Query().Get("provider"))
	model := strings.TrimSpace(r.URL.Query().Get("model"))

	if provider == "" {
		http.Error(w, `{"error":"provider parameter is required"}`, http.StatusBadRequest)
		return
	}

	m, ok := kernel.Get(provider)
	if !ok {
		http.Error(w, fmt.Sprintf(`{"error":"provider %s not found"}`, provider), http.StatusNotFound)
		return
	}

	caps := m.Capabilities(model)
	traits := m.ReasoningTraits(byok.NormalizedModel{
		Provider: byok.BYOKProvider(provider),
		Model:    model,
	})
	policy := m.TemperaturePolicy(byok.NormalizedModel{
		Provider: byok.BYOKProvider(provider),
		Model:    model,
	})

	supportsTemp := true
	tempPolicy := map[string]any{"kind": "adjustable"}
	if policy != nil {
		switch policy.Mode {
		case kernel.TemperatureUnsupported:
			supportsTemp = false
			tempPolicy = map[string]any{"kind": "unsupported"}
		case kernel.TemperatureFixed:
			val := 1.0
			if policy.FixedValue != nil {
				val = *policy.FixedValue
			} else if policy.Value != nil {
				val = *policy.Value
			}
			tempPolicy = map[string]any{"kind": "fixed", "value": val}
		}
	}

	supportsReasoning := caps.SupportsReasoning || traits.ThinksByDefault
	reasoningOptions := make([]string, 0)
	if supportsReasoning && traits.BudgetMode != "none" {
		reasoningOptions = []string{"low", "medium", "high"}
	}
	reasoningAlwaysOn := traits.ThinksByDefault && !traits.CanDisableThinking

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"statusCode": http.StatusOK,
		"data": map[string]any{
			"temperature":            tempPolicy,
			"supportsReasoning":      supportsReasoning,
			"reasoningAlwaysOn":      reasoningAlwaysOn,
			"reasoningOptions":       reasoningOptions,
			"supportsThinking":       supportsReasoning,
			"supportsStreaming":      caps.SupportsStreaming,
			"supportsTools":          caps.ToolCalling == "native",
			"supportsJsonSchema":     caps.StructuredOutput == "json_schema",
			"supportsVision":         true,
			"supportsTemperature":    supportsTemp,
			"maxContextWindowTokens": caps.MaxInputTokens,
		},
	})
}

func (c *OrganizationParametersController) handleModelOverrides(w http.ResponseWriter, r *http.Request) {
	wsID, err := c.resolveWorkspaceID(r)
	if err != nil {
		http.Error(w, `{"error":"organization not found"}`, http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	if c.repo == nil {
		http.Error(w, `{"error":"model overrides unavailable: no data source"}`, http.StatusServiceUnavailable)
		return
	}

	param, err := c.repo.GetOrganizationParameter(r.Context(), wsID, models.OrgParamKeyModelOverrides)
	if err != nil {
		// A query failure used to be reported as "no overrides configured",
		// which is indistinguishable from a real empty result and hides the
		// outage (AUDIT_REMEDIATION.md F-43).
		slog.Error("orgparams.model_overrides_failed", "workspace_id", wsID, "error", err)
		http.Error(w, `{"error":"model overrides unavailable"}`, http.StatusServiceUnavailable)
		return
	}
	if param == nil {
		// Genuinely absent: an empty list is the truthful answer here.
		_ = json.NewEncoder(w).Encode(map[string]any{
			"statusCode": http.StatusOK,
			"data":       map[string]any{"overrides": []any{}},
		})
		return
	}

	var overrides any
	if err := json.Unmarshal(param.ConfigValue, &overrides); err != nil {
		// The stored value is not the expected shape. Returning an empty list
		// here would silently discard real configuration.
		slog.Error("orgparams.model_overrides_malformed", "workspace_id", wsID, "error", err)
		http.Error(w, `{"error":"stored model overrides are malformed"}`, http.StatusInternalServerError)
		return
	}

	_ = json.NewEncoder(w).Encode(map[string]any{
		"statusCode": http.StatusOK,
		"data": map[string]any{
			"overrides": overrides,
		},
	})
}

func (c *OrganizationParametersController) handleClearModelOverrides(w http.ResponseWriter, r *http.Request) {
	wsID, err := c.resolveWorkspaceID(r)
	if err != nil {
		http.Error(w, `{"error":"organization not found"}`, http.StatusBadRequest)
		return
	}

	if c.repo != nil {
		_ = c.repo.DeleteOrganizationParameter(r.Context(), wsID, models.OrgParamKeyModelOverrides)
	}
	if c.cache != nil && wsID != uuid.Nil {
		_ = c.cache.Delete(r.Context(), "scandrix:v1:ws:"+wsID.String()+":llm_config_status", "scandrix:v1:ws:"+wsID.String()+":llm_config_status:v2")
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"statusCode": http.StatusOK,
		"data":       map[string]any{"success": true},
	})
}

func (c *OrganizationParametersController) loadLLMConfigStatus(ctx context.Context, wsID uuid.UUID) llm.LLMConfigStatus {
	cKey := ""
	if wsID != uuid.Nil {
		cKey = "scandrix:v1:ws:" + wsID.String() + ":llm_config_status:v2"
		if cached, ok := cache.GetJSON[llm.LLMConfigStatus](ctx, c.cache, cKey); ok {
			if cached.Models == nil {
				cached.Models = []llm.LLMModelStatus{}
			}
			return cached
		}
	}

	var cfg byok.BYOKConfig
	isTrial := false
	if c.repo != nil && wsID != uuid.Nil {
		param, _ := c.repo.GetOrganizationParameter(ctx, wsID, models.OrgParamKeyBYOKConfig)
		if param != nil && len(param.ConfigValue) > 0 {
			if migrated, err := byok.MigrateLegacyToV2(param.ConfigValue); err == nil && migrated != nil {
				migrated.WorkspaceID = wsID
				migrated.KMSRouter = c.kmsRouter
				cfg = *migrated
			}
		}
		if trialStore, ok := c.repo.(interface {
			HasActiveWorkspaceTrial(ctx context.Context, wsID uuid.UUID) (bool, error)
		}); ok {
			if active, tErr := trialStore.HasActiveWorkspaceTrial(ctx, wsID); tErr == nil && active {
				isTrial = true
			}
		}
		if !isTrial {
			if planStore, ok := c.repo.(interface {
				GetWorkspacePlanDetails(ctx context.Context, wsID uuid.UUID) (*models.WorkspacePlanDetails, error)
			}); ok {
				if pd, pErr := planStore.GetWorkspacePlanDetails(ctx, wsID); pErr == nil && pd != nil &&
					strings.Contains(strings.ToUpper(pd.SubscriptionStatus), "TRIAL") {
					isTrial = true
				}
			}
		}
	}

	status := llm.DescribeLLMConfigStatusForWorkspace(&cfg, isTrial)
	if cKey != "" {
		cache.SetJSON(ctx, c.cache, cKey, status, 60*time.Second)
	}
	return status
}

func (c *OrganizationParametersController) handleLLMConfigStatus(w http.ResponseWriter, r *http.Request) {
	wsID, err := c.resolveWorkspaceID(r)
	if err != nil {
		http.Error(w, `{"error":"organization not found"}`, http.StatusBadRequest)
		return
	}

	status := c.loadLLMConfigStatus(r.Context(), wsID)

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"statusCode": http.StatusOK,
		"data":       status,
	})
}

func sortProviderModules(modules []kernel.ProviderModule) {
	priority := map[string]int{
		"openai":         10,
		"anthropic":      20,
		"google_gemini":  30,
		"open_router":    40,
		"google_vertex":  50,
		"amazon_bedrock": 60,
		"azure":          70,
		"novita":         80,
		"moonshot":       90,
		"zai":            100,
	}
	sort.Slice(modules, func(i, j int) bool {
		if modules[i] == nil || modules[j] == nil {
			return modules[i] != nil
		}
		idI, idJ := modules[i].ID(), modules[j].ID()
		pI, okI := priority[idI]
		pJ, okJ := priority[idJ]
		if okI && okJ && pI != pJ {
			return pI < pJ
		}
		if okI != okJ {
			return okI
		}
		return idI < idJ
	})
}

func (c *OrganizationParametersController) handleBYOKProviders(w http.ResponseWriter, r *http.Request) {
	if _, err := c.resolveWorkspaceID(r); err != nil {
		http.Error(w, `{"error":"organization not found"}`, http.StatusBadRequest)
		return
	}

	modules := kernel.DefaultRegistry.List()
	sortProviderModules(modules)

	type byokProviderDescriptor struct {
		ID              string   `json:"id"`
		Name            string   `json:"name"`
		Label           string   `json:"label"`
		Aliases         []string `json:"aliases"`
		Description     string   `json:"description"`
		RequiresApiKey  bool     `json:"requiresApiKey"`
		RequiresBaseUrl bool     `json:"requiresBaseUrl"`
		AcceptsBaseUrl  bool     `json:"acceptsBaseUrl"`
		AutoListModels  bool     `json:"autoListModels"`
		ListsModelsLive bool     `json:"listsModelsLive"`
		Doc             string   `json:"doc,omitempty"`
	}

	providerList := make([]byokProviderDescriptor, 0, len(modules))
	for _, mod := range modules {
		if mod == nil {
			continue
		}
		desc := providers.DescribeProviderID(mod, mod.ID())
		acceptsBaseURL := desc.RequiresBaseURL
		if !acceptsBaseURL {
			for _, field := range mod.UIFields() {
				if field.Key == "baseURL" {
					acceptsBaseURL = true
					break
				}
			}
		}

		// Only advertise genuine custom-endpoint variants as distinct UI cards;
		// internal routing aliases (e.g. "gemini", "vertex") would create duplicate cards.
		aliases := make([]string, 0)
		for _, alias := range mod.Aliases() {
			if providers.IsCustomEndpoint(alias) {
				aliases = append(aliases, alias)
			}
		}

		providerList = append(providerList, byokProviderDescriptor{
			ID:              desc.ID,
			Name:            desc.Label,
			Label:           desc.Label,
			Aliases:         aliases,
			Description:     desc.Doc,
			RequiresApiKey:  desc.RequiresAPIKey,
			RequiresBaseUrl: desc.RequiresBaseURL,
			AcceptsBaseUrl:  acceptsBaseURL,
			AutoListModels:  desc.AutoListModels,
			ListsModelsLive: desc.ListsModelsLive,
			Doc:             desc.Doc,
		})
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"statusCode": http.StatusOK,
		"data": map[string]any{
			"providers": providerList,
		},
	})
}

const orgParamKeyCockpitVisibilitySections = "cockpit_metrics_visibility_sections"

func (c *OrganizationParametersController) handleGetCockpitMetricsVisibility(w http.ResponseWriter, r *http.Request) {
	wsID, err := c.resolveWorkspaceID(r)
	if err != nil {
		http.Error(w, `{"error":"organization not found"}`, http.StatusBadRequest)
		return
	}

	cKey := ""
	if c.cache != nil && wsID != uuid.Nil {
		cKey = "scandrix:v1:ws:" + wsID.String() + ":cockpit_visibility"
		if cached, ok := cache.GetJSON[map[string]any](r.Context(), c.cache, cKey); ok {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(cached)
			return
		}
	}

	cfg := models.DefaultOrganizationCockpitConfig()
	if c.repo != nil {
		loadedFromNormalized := false
		if cockpitStore, ok := c.repo.(interface {
			GetOrganizationCockpitConfig(ctx context.Context, wsID uuid.UUID) (*models.OrganizationCockpitConfig, error)
		}); ok {
			storedCfg, gErr := cockpitStore.GetOrganizationCockpitConfig(r.Context(), wsID)
			if gErr != nil {
				writeJSONError(w, r, http.StatusInternalServerError, "Failed to load cockpit metrics configuration", gErr)
				return
			}
			if storedCfg != nil {
				cfg = *storedCfg
				loadedFromNormalized = true
			}
		}
		if !loadedFromNormalized {
			param, pErr := c.repo.GetOrganizationParameter(r.Context(), wsID, models.OrgParamKeyCockpitMetricsVisibility)
			if pErr != nil {
				writeJSONError(w, r, http.StatusInternalServerError, "Failed to load cockpit metrics configuration", pErr)
				return
			}
			if param != nil && len(param.ConfigValue) > 0 {
				if parsed, parseErr := models.ParseOrganizationCockpitConfig(param.ConfigValue); parseErr == nil {
					cfg = parsed
				}
			}
		}
		if secParam, sErr := c.repo.GetOrganizationParameter(r.Context(), wsID, orgParamKeyCockpitVisibilitySections); sErr == nil && secParam != nil && len(secParam.ConfigValue) > 0 {
			var sections struct {
				Tabs    *models.CockpitVisibilityTabs    `json:"tabs"`
				Summary *models.CockpitVisibilitySummary `json:"summary"`
				Details *models.CockpitVisibilityDetails `json:"details"`
			}
			if json.Unmarshal(secParam.ConfigValue, &sections) == nil {
				if sections.Tabs != nil {
					cfg.Tabs = sections.Tabs
				}
				if sections.Summary != nil {
					cfg.Summary = sections.Summary
				}
				if sections.Details != nil {
					cfg.Details = sections.Details
				}
			}
		}
	}

	tabs, summary, details := cfg.ToDashboardVisibility()
	payload := map[string]any{
		"statusCode": http.StatusOK,
		"data": map[string]any{
			"showMetrics":          cfg.ShowMetrics,
			"overallDoraMetrics":   cfg.OverallDORAMetrics,
			"deploymentFrequency":  cfg.DeploymentFrequency,
			"leadTimeForChanges":   cfg.LeadTimeForChanges,
			"changeFailureRate":    cfg.ChangeFailureRate,
			"timeToRestore":        cfg.TimeToRestore,
			"prVelocity":           cfg.PRVelocity,
			"prSizeMetrics":        cfg.PRSizeMetrics,
			"drixyImpactMetrics":   cfg.DrixyImpactMetrics,
			"botPatterns":          cfg.BotPatterns,
			"excludedAuthors":      cfg.ExcludedAuthors,
			"targetCycleTimeHours": cfg.TargetCycleTimeHours,
			"tabs":                 tabs,
			"summary":              summary,
			"details":              details,
			"configValue":          cfg,
		},
	}
	if cKey != "" {
		cache.SetJSON(r.Context(), c.cache, cKey, payload, 60*time.Second)
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(payload)
}

func (c *OrganizationParametersController) handleUpdateCockpitMetricsVisibility(w http.ResponseWriter, r *http.Request) {
	wsID, err := c.resolveWorkspaceID(r)
	if err != nil {
		http.Error(w, `{"error":"organization not found"}`, http.StatusBadRequest)
		return
	}

	var req map[string]any
	if !decodeBoundedOrgJSON(w, r, models.MaxOrganizationParameterPayloadBytes, &req, "invalid payload") {
		return
	}

	rawBodyBytes, err := json.Marshal(req)
	if err != nil {
		http.Error(w, `{"error":"invalid payload"}`, http.StatusBadRequest)
		return
	}
	if len(rawBodyBytes) > models.MaxOrganizationParameterPayloadBytes {
		writeOrgParamPayloadTooLarge(w, "configValue exceeds maximum 64 KB size limit")
		return
	}

	effectiveReq := req
	if nested, ok := req["config"].(map[string]any); ok {
		effectiveReq = nested
	}

	valBytes, err := json.Marshal(effectiveReq)
	if err != nil {
		http.Error(w, `{"error":"invalid payload"}`, http.StatusBadRequest)
		return
	}
	if _, pErr := models.ParseOrganizationCockpitConfig(valBytes); pErr != nil {
		http.Error(w, `{"error":"invalid cockpit metrics visibility payload"}`, http.StatusBadRequest)
		return
	}

	var sections struct {
		Tabs    *models.CockpitVisibilityTabs    `json:"tabs"`
		Summary *models.CockpitVisibilitySummary `json:"summary"`
		Details *models.CockpitVisibilityDetails `json:"details"`
	}
	if json.Unmarshal(valBytes, &sections) == nil && (sections.Tabs != nil || sections.Summary != nil || sections.Details != nil) {
		flat := make(map[string]any)
		for k, v := range effectiveReq {
			flat[k] = v
		}
		if sections.Tabs != nil {
			flat["showMetrics"] = sections.Tabs.Productivity || sections.Tabs.Intent || sections.Tabs.ScanDrixReview
			flat["drixyImpactMetrics"] = sections.Tabs.ScanDrixReview
		}
		if sections.Summary != nil {
			flat["deploymentFrequency"] = sections.Summary.DeployFrequency
			flat["leadTimeForChanges"] = sections.Summary.PRCycleTime
			flat["changeFailureRate"] = sections.Summary.BugRatio
			flat["prSizeMetrics"] = sections.Summary.PRSize
			flat["drixyImpactMetrics"] = sections.Summary.DrixySuggestions
		}
		if sections.Details != nil {
			flat["leadTimeForChanges"] = sections.Details.LeadTimeBreakdown
			flat["prVelocity"] = sections.Details.PRCycleTime || sections.Details.PRsOpenedVsClosed
			flat["overallDoraMetrics"] = sections.Details.PRsMergedByDeveloper || sections.Details.TeamActivity
		}
		if updatedBytes, mErr := json.Marshal(flat); mErr == nil {
			valBytes = updatedBytes
		}
	}

	if c.repo != nil {
		if err := c.repo.SetOrganizationParameter(r.Context(), wsID, models.OrgParamKeyCockpitMetricsVisibility, valBytes, "Cockpit metrics visibility"); err != nil {
			writeJSONError(w, r, http.StatusInternalServerError, "Failed to save cockpit metrics visibility", err)
			return
		}
		if sections.Tabs != nil || sections.Summary != nil || sections.Details != nil {
			if secBytes, mErr := json.Marshal(sections); mErr == nil {
				_ = c.repo.SetOrganizationParameter(r.Context(), wsID, orgParamKeyCockpitVisibilitySections, secBytes, "Cockpit dashboard visibility sections")
			}
		}
	}
	if c.cache != nil && wsID != uuid.Nil {
		prefix := "scandrix:v1:ws:" + wsID.String() + ":"
		_ = c.cache.Delete(r.Context(), prefix+"cockpit_visibility", prefix+"org_cockpit_cfg", prefix+"org_param:"+models.OrgParamKeyCockpitMetricsVisibility, prefix+"org_param:"+orgParamKeyCockpitVisibilitySections)
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"statusCode": http.StatusOK,
		"data":       map[string]any{"success": true},
	})
}

func (c *OrganizationParametersController) handleUpdateAutoLicenseAllowedUsers(w http.ResponseWriter, r *http.Request) {
	wsID, err := c.resolveWorkspaceID(r)
	if err != nil {
		http.Error(w, `{"error":"organization not found"}`, http.StatusBadRequest)
		return
	}

	var req any
	if !decodeBoundedOrgJSON(w, r, models.MaxOrganizationParameterPayloadBytes, &req, "invalid payload") {
		return
	}

	valBytes, err := json.Marshal(req)
	if err != nil {
		http.Error(w, `{"error":"invalid payload"}`, http.StatusBadRequest)
		return
	}
	if len(valBytes) > models.MaxOrganizationParameterPayloadBytes {
		writeOrgParamPayloadTooLarge(w, "configValue exceeds maximum 64 KB size limit")
		return
	}

	if c.repo != nil {
		if err := c.repo.SetOrganizationParameter(r.Context(), wsID, models.OrgParamKeyAutoLicenseAllowedUsers, valBytes, "Auto-license allowed users"); err != nil {
			writeJSONError(w, r, http.StatusInternalServerError, "Failed to save allowed users", err)
			return
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"statusCode": http.StatusOK,
		"data":       map[string]any{"success": true},
	})
}

func validateTimezoneConfig(valBytes []byte) error {
	trimmed := strings.TrimSpace(string(valBytes))
	if trimmed == "" || trimmed == "null" {
		return errors.New("timezone cannot be empty")
	}

	var tzStr string
	if err := json.Unmarshal(valBytes, &tzStr); err == nil {
		return validateIANATimezoneName(tzStr)
	}

	var obj struct {
		Timezone *string `json:"timezone"`
	}
	if err := json.Unmarshal(valBytes, &obj); err == nil && obj.Timezone != nil {
		return validateIANATimezoneName(*obj.Timezone)
	}

	return errors.New("invalid timezone_config: expected IANA timezone string or {\"timezone\": \"<IANA>\"}")
}

func validateIANATimezoneName(raw string) error {
	tz := strings.TrimSpace(raw)
	if tz == "" || strings.EqualFold(tz, "Local") {
		return errors.New("timezone cannot be empty or Local")
	}
	if _, err := time.LoadLocation(tz); err != nil {
		return fmt.Errorf("unknown IANA timezone: %s", tz)
	}
	return nil
}
