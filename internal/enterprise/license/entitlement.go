package license

import (
	"fmt"
	"sort"
	"time"
)

// EntitlementSource identifies which authority produced an Entitlement.
type EntitlementSource string

const (
	// SourceCommunity is the default answer when no license and no plan exist.
	SourceCommunity EntitlementSource = "community"
	// SourceSigned is an Ed25519-signed license file (self-hosted / air-gapped).
	SourceSigned EntitlementSource = "signed"
	// SourcePlan is a database plan_configurations row (cloud / subscription).
	SourcePlan EntitlementSource = "plan"
)

// Entitlement is the single resolved answer to "what may this workspace do".
// Both the signed-license path and the database plan path produce one of these,
// so gating code never has to know which authority is in play.
type Entitlement struct {
	Tier            LicenseTier          `json:"tier"`
	Valid           bool                 `json:"valid"`
	IsTrial         bool                 `json:"is_trial,omitempty"`
	ExpiresAt       time.Time            `json:"expires_at"`
	MaxSeats        int                  `json:"max_seats"`        // 0 = unlimited
	MaxRepositories int                  `json:"max_repositories"` // 0 = unlimited
	Quota           PlanQuota            `json:"quota"`
	Features        map[FeatureFlag]bool `json:"features"`
	Source          EntitlementSource    `json:"source"`
	Reason          string               `json:"reason,omitempty"`
}

// TrialTeamFeatures returns the exact commercial feature slugs granted during an
// active 14-day trial (Teams capabilities without Enterprise-only SSO/SCIM/Audit/AirGapped).
func TrialTeamFeatures() []string {
	return []string{
		"automated_reviews",
		"custom_rules",
		"global_rule_sources",
		"plugins_unlimited",
		"unlimited_repos",
		"unlimited_users",
		"byok_encryption",
		"scandrix_credits",
		"conditional_approval",
		"risk_assessment",
		"custom_agents",
		"business_logic_validation",
		"heavy_mode",
		"ultra_review",
		"linked_repositories",
		"cockpit",
		"dora_metrics",
		"code_hotspots",
		"priority_ai_router",
	}
}

// Community features are available on every plan, including the unlicensed
// Community plan. BYOK is deliberately not a paid capability: a customer
// supplying their own provider key funds that inference themselves.
var communityFeatures = []FeatureFlag{FeatureBYOK}

// CommunityEntitlement returns the default entitlement for a workspace with no
// license and no plan. It is valid and unlocks only the community features.
func CommunityEntitlement() *Entitlement {
	return &Entitlement{
		Tier:            TierCommunity,
		Valid:           true,
		MaxSeats:        QuotaCommunity.MaxSeats,
		MaxRepositories: QuotaCommunity.MaxRepositories,
		Quota:           QuotaCommunity,
		Features:        newFeatureSet(),
		Source:          SourceCommunity,
	}
}

// EntitlementFromLicense resolves an Entitlement from a signed license payload.
func EntitlementFromLicense(p *LicensePayload) *Entitlement {
	if p == nil {
		return CommunityEntitlement()
	}

	tier := NormalizeTier(p.Tier)
	ent := &Entitlement{
		Tier:            tier,
		ExpiresAt:       p.ExpiresAt,
		MaxSeats:        p.MaxSeats,
		MaxRepositories: p.MaxRepositories,
		Quota:           GetPlanQuota(tier),
		Features:        newFeatureSet(),
		Source:          SourceSigned,
	}

	// Grace period matches LoadLicense; an expired license keeps its tier for
	// display but unlocks nothing, because Allows denies an invalid entitlement.
	if time.Now().UTC().After(p.ExpiresAt.Add(LicenseGracePeriod)) {
		ent.Valid = false
		ent.Reason = fmt.Sprintf("license expired on %s", p.ExpiresAt.UTC().Format(time.RFC3339))
		return ent
	}

	ent.Valid = true
	grantFeatures(ent.Features, p.Features)
	return ent
}

// EntitlementFromPlan resolves an Entitlement from a database plan row.
func EntitlementFromPlan(tier LicenseTier, features []string, maxSeats, maxRepositories int, expiresAt time.Time) *Entitlement {
	normalized := NormalizeTier(tier)
	ent := &Entitlement{
		Tier:            normalized,
		ExpiresAt:       expiresAt,
		MaxSeats:        maxSeats,
		MaxRepositories: maxRepositories,
		Quota:           GetPlanQuota(normalized),
		Features:        newFeatureSet(),
		Source:          SourcePlan,
	}

	// The plan row honours the same grace window as a signed license, so the two
	// sources cannot disagree about whether a lapsed subscription still works.
	// GetWorkspacePlanDetails independently reports a GRACE_PERIOD state over the
	// same constant; before this, EntitlementFromPlan cut off at the instant of
	// expiry while the signed path stayed valid for LicenseGracePeriod, which
	// meant the same customer was entitled on one path and not the other.
	if !expiresAt.IsZero() && time.Now().UTC().After(expiresAt.Add(LicenseGracePeriod)) {
		ent.Valid = false
		ent.Reason = fmt.Sprintf("plan expired on %s (grace period of %s exceeded)",
			expiresAt.UTC().Format(time.RFC3339), LicenseGracePeriod)
		return ent
	}

	ent.Valid = true
	grantFeatures(ent.Features, features)
	return ent
}

// grantFeatures normalizes both canonical FEATURE_* flags and DB features_enabled
// slugs into FeatureFlag entries so DB plan rows and signed licenses share one gate model.
func grantFeatures(dst map[FeatureFlag]bool, raw []string) {
	for _, f := range raw {
		dst[FeatureFlag(f)] = true
		switch f {
		case "saml_sso":
			dst[FeatureSSOSAML] = true
		case "scim_provisioning":
			dst[FeatureSCIM] = true
		case "audit_log_cef", "data_warehouse_exports":
			dst[FeatureAuditWarehouse] = true
		case "custom_agents", "heavy_mode", "ultra_review", "business_logic_validation":
			dst[FeatureMultiAgentDeliberation] = true
		case "custom_rules", "custom_rules_10", "global_rule_sources":
			dst[FeatureCustomRules] = true
		case "dora_metrics", "cockpit", "code_hotspots":
			dst[FeatureDORAMetrics] = true
		case "air_gapped":
			dst[FeatureAirGapped] = true
		case "byok_encryption":
			dst[FeatureBYOK] = true
		}
	}
}

// FeatureList returns the entitled feature flags as a sorted string slice, for
// serialization in API responses.
func (e *Entitlement) FeatureList() []string {
	out := make([]string, 0, len(e.Features))
	for flag, granted := range e.Features {
		if granted && e.Allows(flag) {
			out = append(out, string(flag))
		}
	}
	sort.Strings(out)
	return out
}

// IsCommunityFeature reports whether a feature is available on every plan.
func IsCommunityFeature(flag FeatureFlag) bool {
	for _, f := range communityFeatures {
		if f == flag {
			return true
		}
	}
	return false
}

// newFeatureSet returns a feature map seeded with the community features.
func newFeatureSet() map[FeatureFlag]bool {
	features := make(map[FeatureFlag]bool, len(communityFeatures)+4)
	for _, flag := range communityFeatures {
		features[flag] = true
	}
	return features
}

// Allows reports whether a gated feature is entitled. An invalid entitlement
// unlocks nothing. Community features are entitled on every valid plan.
func (e *Entitlement) Allows(flag FeatureFlag) bool {
	if e == nil || !e.Valid {
		return false
	}
	if IsCommunityFeature(flag) {
		return true
	}
	if e.Tier == TierEnterprise {
		return true
	}
	return e.Features[flag]
}

// AssertAllows returns a descriptive error when a gated feature is not entitled.
func (e *Entitlement) AssertAllows(flag FeatureFlag) error {
	if e.Allows(flag) {
		return nil
	}
	tier := TierCommunity
	if e != nil {
		tier = e.Tier
	}
	return fmt.Errorf("feature '%s' is not entitled under current %s license", flag, tier)
}

// SeatLimit returns the seat cap, where 0 means unlimited.
func (e *Entitlement) SeatLimit() int {
	if e == nil {
		return QuotaCommunity.MaxSeats
	}
	return e.MaxSeats
}

// RepoLimit returns the repository cap, where 0 means unlimited.
func (e *Entitlement) RepoLimit() int {
	if e == nil {
		return QuotaCommunity.MaxRepositories
	}
	return e.MaxRepositories
}

// CheckSeats validates an active seat count against the entitlement.
func (e *Entitlement) CheckSeats(activeSeats int) error {
	limit := e.SeatLimit()
	if limit > 0 && activeSeats > limit {
		return fmt.Errorf("license seat quota (%d) exceeded: %d active seats", limit, activeSeats)
	}
	return nil
}

// CheckRepositories validates an active repository count against the entitlement.
func (e *Entitlement) CheckRepositories(activeRepos int) error {
	limit := e.RepoLimit()
	if limit > 0 && activeRepos > limit {
		return fmt.Errorf("license repository quota (%d) exceeded: %d active repos", limit, activeRepos)
	}
	return nil
}

// Entitlement resolves the current active license into an Entitlement.
func (m *LicenseManager) Entitlement() *Entitlement {
	return EntitlementFromLicense(m.GetActiveLicense())
}
