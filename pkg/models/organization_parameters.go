package models

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// MaxOrganizationParameterPayloadBytes bounds individual organization config JSON payloads (64 KB).
const MaxOrganizationParameterPayloadBytes = 64 * 1024

// CockpitVisibilityTabs mirrors dashboard cockpit tab toggles.
type CockpitVisibilityTabs struct {
	ScanDrixReview bool `json:"scandrixReview"`
	Productivity   bool `json:"productivity"`
	Intent         bool `json:"intent"`
}

// CockpitVisibilitySummary mirrors dashboard cockpit summary metric toggles.
type CockpitVisibilitySummary struct {
	DeployFrequency  bool `json:"deployFrequency"`
	PRCycleTime      bool `json:"prCycleTime"`
	DrixySuggestions bool `json:"drixySuggestions"`
	BugRatio         bool `json:"bugRatio"`
	PRSize           bool `json:"prSize"`
}

// CockpitVisibilityDetails mirrors dashboard cockpit detail chart toggles.
type CockpitVisibilityDetails struct {
	LeadTimeBreakdown    bool `json:"leadTimeBreakdown"`
	PRCycleTime          bool `json:"prCycleTime"`
	PRsOpenedVsClosed    bool `json:"prsOpenedVsClosed"`
	PRsMergedByDeveloper bool `json:"prsMergedByDeveloper"`
	TeamActivity         bool `json:"teamActivity"`
}

// OrganizationCockpitConfig stores normalized Engineering Cockpit visibility and filter preferences.
type OrganizationCockpitConfig struct {
	ShowMetrics          bool                      `json:"showMetrics"`
	OverallDORAMetrics   bool                      `json:"overallDoraMetrics"`
	DeploymentFrequency  bool                      `json:"deploymentFrequency"`
	LeadTimeForChanges   bool                      `json:"leadTimeForChanges"`
	ChangeFailureRate    bool                      `json:"changeFailureRate"`
	TimeToRestore        bool                      `json:"timeToRestore"`
	PRVelocity           bool                      `json:"prVelocity"`
	PRSizeMetrics        bool                      `json:"prSizeMetrics"`
	DrixyImpactMetrics   bool                      `json:"drixyImpactMetrics"`
	BotPatterns          []string                  `json:"botPatterns"`
	ExcludedAuthors      []string                  `json:"excludedAuthors"`
	TargetCycleTimeHours *int                      `json:"targetCycleTimeHours,omitempty"`
	Tabs                 *CockpitVisibilityTabs    `json:"tabs,omitempty"`
	Summary              *CockpitVisibilitySummary `json:"summary,omitempty"`
	Details              *CockpitVisibilityDetails `json:"details,omitempty"`
}

// ToDashboardVisibility converts flat or structured cockpit flags into dashboard visibility sections.
func (c OrganizationCockpitConfig) ToDashboardVisibility() (CockpitVisibilityTabs, CockpitVisibilitySummary, CockpitVisibilityDetails) {
	tabs := CockpitVisibilityTabs{
		ScanDrixReview: c.ShowMetrics && c.DrixyImpactMetrics,
		Productivity:   c.ShowMetrics,
		Intent:         c.ShowMetrics,
	}
	if c.Tabs != nil {
		tabs = *c.Tabs
	}
	summary := CockpitVisibilitySummary{
		DeployFrequency:  c.DeploymentFrequency,
		PRCycleTime:      c.LeadTimeForChanges,
		DrixySuggestions: c.DrixyImpactMetrics,
		BugRatio:         c.ChangeFailureRate,
		PRSize:           c.PRSizeMetrics,
	}
	if c.Summary != nil {
		summary = *c.Summary
	}
	details := CockpitVisibilityDetails{
		LeadTimeBreakdown:    c.LeadTimeForChanges,
		PRCycleTime:          c.PRVelocity,
		PRsOpenedVsClosed:    c.PRVelocity,
		PRsMergedByDeveloper: c.OverallDORAMetrics,
		TeamActivity:         c.OverallDORAMetrics,
	}
	if c.Details != nil {
		details = *c.Details
	}
	return tabs, summary, details
}

// DefaultOrganizationCockpitConfig returns default cockpit config with metrics visible and empty filters.
func DefaultOrganizationCockpitConfig() OrganizationCockpitConfig {
	return OrganizationCockpitConfig{
		ShowMetrics:         true,
		OverallDORAMetrics:  true,
		DeploymentFrequency: true,
		LeadTimeForChanges:  true,
		ChangeFailureRate:   true,
		TimeToRestore:       true,
		PRVelocity:          true,
		PRSizeMetrics:       true,
		DrixyImpactMetrics:  true,
		BotPatterns:         []string{},
		ExcludedAuthors:     []string{},
	}
}

// MergeOrganizationCockpitConfig applies JSON fields from patch onto base, validating constraints.
func MergeOrganizationCockpitConfig(base OrganizationCockpitConfig, raw []byte) (OrganizationCockpitConfig, error) {
	cfg := base
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &cfg); err != nil {
			return OrganizationCockpitConfig{}, fmt.Errorf("invalid cockpit config JSON: %w", err)
		}
	}
	if cfg.BotPatterns == nil {
		cfg.BotPatterns = []string{}
	}
	if cfg.ExcludedAuthors == nil {
		cfg.ExcludedAuthors = []string{}
	}
	if cfg.TargetCycleTimeHours != nil && *cfg.TargetCycleTimeHours < 0 {
		return OrganizationCockpitConfig{}, fmt.Errorf("targetCycleTimeHours must be non-negative")
	}
	return cfg, nil
}

// ParseOrganizationCockpitConfig decodes a cockpit configuration JSON payload using default values for omitted fields.
func ParseOrganizationCockpitConfig(raw []byte) (OrganizationCockpitConfig, error) {
	return MergeOrganizationCockpitConfig(DefaultOrganizationCockpitConfig(), raw)
}

// OrganizationParametersKey represents known configuration keys for organization parameters.
type OrganizationParametersKey string

const (
	OrgParamCategoryWorkitemTypes         OrganizationParametersKey = "category_workitems_type"
	OrgParamTimezoneConfig                OrganizationParametersKey = "timezone_config"
	OrgParamReviewModeConfig              OrganizationParametersKey = "review_mode_config"
	OrgParamDrixyFineTuningConfig         OrganizationParametersKey = "drixy_fine_tuning_config"
	OrgParamAutoJoinConfig                OrganizationParametersKey = "auto_join_config"
	OrgParamBYOKConfig                    OrganizationParametersKey = "byok_config"
	OrgParamCockpitMetricsVisibility      OrganizationParametersKey = "cockpit_metrics_visibility"
	OrgParamAutoLicenseAssignment         OrganizationParametersKey = "auto_license_assignment"
	OrgParamAutoLicenseAllowedUsers       OrganizationParametersKey = "auto_license_allowed_users"
	OrgParamModelOverrides                OrganizationParametersKey = "model_overrides"
	OrgParamCodeReviewPreset              OrganizationParametersKey = "code_review_preset"
	OrgParamLicenseKey                    OrganizationParametersKey = "license_key"
	OrgParamLicenseAssignedUsers          OrganizationParametersKey = "license_assigned_users"
	OrgParamFirstReviewAt                 OrganizationParametersKey = "first_review_at"
	OrgParamSpendLimitConfig              OrganizationParametersKey = "spend_limit_config"
	OrgParamGlobalRulesSourceRepositories OrganizationParametersKey = "global_rules_source_repositories"
)

// String helpers for OrganizationParametersKey
const (
	OrgParamKeyBYOKConfig               = string(OrgParamBYOKConfig)
	OrgParamKeyCockpitMetricsVisibility = string(OrgParamCockpitMetricsVisibility)
	OrgParamKeyAutoLicenseAssignment    = string(OrgParamAutoLicenseAssignment)
	OrgParamKeyAutoLicenseAllowedUsers  = string(OrgParamAutoLicenseAllowedUsers)
	OrgParamKeyModelOverrides           = string(OrgParamModelOverrides)
	OrgParamKeyTimezoneConfig           = string(OrgParamTimezoneConfig)
	OrgParamKeyAutoJoinConfig           = string(OrgParamAutoJoinConfig)
)

// OrganizationParameter represents an organization-level parameter row.
type OrganizationParameter struct {
	ID          uuid.UUID       `json:"id" db:"id"`
	WorkspaceID uuid.UUID       `json:"workspace_id" db:"workspace_id"`
	ConfigKey   string          `json:"config_key" db:"config_key"`
	ConfigValue json.RawMessage `json:"config_value" db:"config_value"`
	Description string          `json:"description" db:"description"`
	IsActive    bool            `json:"is_active" db:"is_active"`
	CreatedAt   time.Time       `json:"created_at" db:"created_at"`
	UpdatedAt   time.Time       `json:"updated_at" db:"updated_at"`
}
