package controllers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/cache"
	"github.com/scandrix/backend/internal/llm"
	"github.com/scandrix/backend/internal/llm/byok"
	"github.com/scandrix/backend/internal/llm/providers"
	"github.com/scandrix/backend/internal/llm/providers/kernel"
	"github.com/scandrix/backend/internal/llm/validation"
	orgparamusecases "github.com/scandrix/backend/internal/organization/application/usecases/organizationparameters"
	"github.com/scandrix/backend/pkg/models"
	"io"
	"log/slog"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"
)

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
		writeJSONError(w, r, http.StatusBadRequest, "invalid test-byok payload", nil)
		return
	}

	provider := strings.TrimSpace(req.Provider)
	if provider == "" {
		writeJSONError(w, r, http.StatusBadRequest, "provider is required", nil)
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
		writeJSONError(w, r, http.StatusBadRequest, "provider parameter is required", nil)
		return
	}

	m, ok := kernel.Get(provider)
	if !ok {
		writeJSONError(w, r, http.StatusNotFound, fmt.Sprintf("provider %s not found", provider), nil)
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
		writeJSONError(w, r, http.StatusBadRequest, "organization not found", nil)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	if c.repo == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "model overrides unavailable: no data source", nil)
		return
	}

	param, err := c.repo.GetOrganizationParameter(r.Context(), wsID, models.OrgParamKeyModelOverrides)
	if err != nil {
		// A query failure used to be reported as "no overrides configured",
		// which is indistinguishable from a real empty result and hides the
		// outage (AUDIT_REMEDIATION.md F-43).
		slog.Error("orgparams.model_overrides_failed", "workspace_id", wsID, "error", err)
		writeJSONError(w, r, http.StatusServiceUnavailable, "model overrides unavailable", nil)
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
		writeJSONError(w, r, http.StatusInternalServerError, "stored model overrides are malformed", nil)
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
		writeJSONError(w, r, http.StatusBadRequest, "organization not found", nil)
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
		writeJSONError(w, r, http.StatusBadRequest, "organization not found", nil)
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
