package license

import "strings"

// IsTeamsOrEnterprisePlan reports whether the normalized tier unlocks Teams
// capabilities (Custom Agents, Business Logic, Heavy Mode, Ultra Review,
// Global Rule Sources, Fixed Egress IP, Linked Repositories, Cockpit / DORA).
func IsTeamsOrEnterprisePlan(tier LicenseTier) bool {
	norm := NormalizeTier(tier)
	return norm == TierTeam || norm == TierEnterprise
}

// IsEnterprisePlan reports whether the tier unlocks Enterprise-only capabilities
// (SAML 2.0 SSO, SCIM provisioning, RBAC guards, Activity / Audit logs & exports,
// Self-Hosted deployment).
func IsEnterprisePlan(tier LicenseTier) bool {
	return NormalizeTier(tier) == TierEnterprise
}

// IsTeamsOrEnterpriseString checks a raw tier string (or "TRIAL") for Teams access.
func IsTeamsOrEnterpriseString(raw string, trialActive bool) bool {
	if trialActive {
		return true
	}
	if strings.EqualFold(strings.TrimSpace(raw), "TRIAL") {
		return true
	}
	return IsTeamsOrEnterprisePlan(LicenseTier(raw))
}

// IsEnterpriseOrTrialString checks a raw tier string for Enterprise access (or active trial preview).
func IsEnterpriseOrTrialString(raw string, trialActive bool) bool {
	if trialActive {
		return true
	}
	return IsEnterprisePlan(LicenseTier(raw))
}

// MaxCustomRulesForPlan returns the custom rule limit (0 = unlimited).
func MaxCustomRulesForPlan(tier LicenseTier, trialActive bool) int {
	if trialActive || IsTeamsOrEnterprisePlan(tier) {
		return 0
	}
	return FreeRuleLimit
}

// MaxPluginsForPlan returns the active plugin limit (0 = unlimited).
func MaxPluginsForPlan(tier LicenseTier, trialActive bool) int {
	if trialActive || IsTeamsOrEnterprisePlan(tier) {
		return 0
	}
	return FreePluginLimit
}
