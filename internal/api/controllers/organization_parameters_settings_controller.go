package controllers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/cache"
	"github.com/scandrix/backend/internal/llm/providers"
	"github.com/scandrix/backend/internal/llm/providers/kernel"
	"github.com/scandrix/backend/pkg/models"
	"net/http"
	"strings"
	"time"
)

func (c *OrganizationParametersController) handleBYOKProviders(w http.ResponseWriter, r *http.Request) {
	if _, err := c.resolveWorkspaceID(r); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "organization not found", nil)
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
		writeJSONError(w, r, http.StatusBadRequest, "organization not found", nil)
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
		writeJSONError(w, r, http.StatusBadRequest, "organization not found", nil)
		return
	}

	var req map[string]any
	if !decodeBoundedOrgJSON(w, r, models.MaxOrganizationParameterPayloadBytes, &req, "invalid payload") {
		return
	}

	rawBodyBytes, err := json.Marshal(req)
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid payload", nil)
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
		writeJSONError(w, r, http.StatusBadRequest, "invalid payload", nil)
		return
	}
	if _, pErr := models.ParseOrganizationCockpitConfig(valBytes); pErr != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid cockpit metrics visibility payload", nil)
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
		writeJSONError(w, r, http.StatusBadRequest, "organization not found", nil)
		return
	}

	var req any
	if !decodeBoundedOrgJSON(w, r, models.MaxOrganizationParameterPayloadBytes, &req, "invalid payload") {
		return
	}

	valBytes, err := json.Marshal(req)
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid payload", nil)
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
