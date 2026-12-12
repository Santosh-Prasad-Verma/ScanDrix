package license

import (
	"fmt"
	"os"
	"strings"
)

// IsCloudMode reports whether ScanDrix is running in hosted Cloud SaaS mode
// rather than Self-Hosted Community/Enterprise mode.
func IsCloudMode() bool {
	for _, k := range []string{"SCANDRIX_CLOUD_MODE", "API_CLOUD_MODE", "CLOUD_MODE"} {
		if strings.EqualFold(strings.TrimSpace(os.Getenv(k)), "true") {
			return true
		}
	}
	return false
}

// PlanQuota defines the resource limits and token rates associated with a subscription plan.
type PlanQuota struct {
	MonthlyTokens        int64 `json:"monthly_tokens"`
	BurstLimitPerMin     int64 `json:"burst_limit_per_min"`
	MaxSeats             int   `json:"max_seats"`
	MaxRepositories      int   `json:"max_repositories"`
	MaxConcurrentReviews int   `json:"max_concurrent_reviews"`
	BYOKAllowed          bool  `json:"byok_allowed"`
	PriorityQueueing     bool  `json:"priority_queueing"`
	AdvancedRulesAllowed bool  `json:"advanced_rules_allowed"`
}

// PlanQuota presets aligned with ScanDrix's 3-tier BYOK + per-developer model:
//   - COMMUNITY (Free): unlimited BYOK reviews, unlimited members & repos,
//     up to 10 custom rules, up to 3 plugins, 2,000 reviewable files cap.
//   - TEAM (Teams): per-developer seat pricing ($10/mo monthly, $8/mo annual),
//     BYOK or ScanDrix Credits, unlimited rules/plugins/repos, advanced AI modes.
//   - ENTERPRISE: custom quoted, adds SAML SSO, SCIM provisioning, Audit Logs, Self-Hosted.
var (
	QuotaCommunity = PlanQuota{
		MonthlyTokens:        0, // Unlimited reviews via BYOK; zero ScanDrix token bundle
		BurstLimitPerMin:     0,
		MaxSeats:             0, // Unlimited free workspace members (no paid license seats)
		MaxRepositories:      0, // Unlimited repositories
		MaxConcurrentReviews: 3,
		BYOKAllowed:          true,
		PriorityQueueing:     false,
		AdvancedRulesAllowed: false,
	}

	QuotaTeam = PlanQuota{
		MonthlyTokens:        0, // BYOK or ScanDrix Credits wallet
		BurstLimitPerMin:     0,
		MaxSeats:             1, // Base 1 developer license unit; multiplied by checkout quantity
		MaxRepositories:      0, // 0 = unlimited
		MaxConcurrentReviews: 15,
		BYOKAllowed:          true,
		PriorityQueueing:     true,
		AdvancedRulesAllowed: true,
	}

	QuotaEnterprise = PlanQuota{
		MonthlyTokens:        0, // BYOK or custom managed LLM agreement
		BurstLimitPerMin:     0,
		MaxSeats:             0, // unlimited / contract-specified
		MaxRepositories:      0, // unlimited
		MaxConcurrentReviews: 50,
		BYOKAllowed:          true,
		PriorityQueueing:     true,
		AdvancedRulesAllowed: true,
	}

	// Deprecated aliases kept for backwards-compatible struct references.
	QuotaDeveloper = QuotaTeam
	QuotaScale     = QuotaEnterprise
)

// GetPlanQuota returns the resource quota assigned to a normalized license tier.
func GetPlanQuota(tier LicenseTier) PlanQuota {
	switch NormalizeTier(tier) {
	case TierTeam:
		return QuotaTeam
	case TierEnterprise:
		return QuotaEnterprise
	default:
		return QuotaCommunity
	}
}

// NormalizeTier standardizes tier string representations onto the canonical
// 3-tier catalog: COMMUNITY, TEAM, ENTERPRISE.
func NormalizeTier(tier LicenseTier) LicenseTier {
	upper := strings.ToUpper(strings.TrimSpace(string(tier)))
	switch upper {
	case "TEAM", "TEAMS", "PRO", "VELOCITY", "DEVELOPER", "DEV", "STARTER", "PLUS", "SPRINT":
		return TierTeam
	case "ENTERPRISE", "ENT", "SCALE":
		return TierEnterprise
	default:
		return TierCommunity
	}
}

// TierRank returns the monotonic commercial ordering of normalized tiers:
// COMMUNITY (0) < TEAM (1) < ENTERPRISE (2).
func TierRank(tier LicenseTier) int {
	switch NormalizeTier(tier) {
	case TierEnterprise:
		return 2
	case TierTeam:
		return 1
	default:
		return 0
	}
}

// IsRecognizedTier reports whether raw matches any canonical or supported legacy tier name.
func IsRecognizedTier(raw string) bool {
	upper := strings.ToUpper(strings.TrimSpace(raw))
	switch upper {
	case "COMMUNITY", "FREE", "TEAM", "TEAMS", "PRO", "VELOCITY", "DEVELOPER", "DEV", "STARTER", "PLUS", "SPRINT", "ENTERPRISE", "ENT", "SCALE":
		return true
	default:
		return false
	}
}

// Managed models authorized for Free / Community tier (when no customer BYOK is present).
var communityAllowedModels = map[string]bool{
	"gemini-4-hydrogen":                      true,
	"gemini-3.8-flash":                       true,
	"gemini-flash-latest":                    true,
	"gemini-flash-lite-latest":               true,
	"gemma-4-31b-it":                         true,
	"gemini-2.5-flash-lite":                  true,
	"gemini-3.1-flash-lite":                  true,
	"gemini-2.5-flash":                       true,
	"mistral-medium-latest":                  true,
	"mistral-small-latest":                   true,
	"magistral-medium-latest":                true,
	"mistral-large-latest":                   true,
	"codestral-latest":                       true,
	"openai/gpt-oss-120b":                    true,
	"groq/openai/gpt-oss-120b":               true,
	"qwen/qwen3.8-27b":                       true,
	"groq/qwen/qwen3.8-27b":                  true,
	"openai/gpt-oss-20b":                     true,
	"groq/openai/gpt-oss-20b":                true,
	"minimax/minimax-m3:free":                true,
	"glm-5.3-flash":                          true,
	"zai/glm-5.3-flash":                      true,
	"thinkingmachines/inkling:free":          true,
	"nvidia/nemotron-3-ultra-550b-a55b:free": true,
	"free/deepseek-v4-pro-0813":              true,
	"free/gemini-3.7-flash":                  true,
	"free/gemini-3.1-pro":                    true,
	"free/gpt-5.6-luna":                      true,
	"free/deepseek-v4-flash-0731":            true,
	"free/glm-5.3-flash":                     true,
	"free/muse-spark-1.2":                    true,
}

// Frontier heavyweight models reserved for Team and Enterprise tiers (or BYOK).
var teamOnlyModels = map[string]bool{
	"claude-sonnet-5": true,
	"gpt-5.6-terra":   true,
	"grok-3":          true,
}

// Ultra-heavyweight models reserved exclusively for Enterprise tier (or BYOK).
var enterpriseOnlyModels = map[string]bool{
	"claude-opus-5":  true,
	"claude-fable-5": true,
	"gpt-5.6-sol":    true,
	"gpt-5.5":        true,
	"gpt-5.4":        true,
}

// CanAccessModel evaluates whether an organization is authorized to execute inference
// on a target model based on their plan tier and BYOK status.
//
// Policy rules:
//  1. BYOK Exception: If the customer provides their own provider API key (hasBYOK=true),
//     they fund the inference directly and can access ANY model supported by that provider.
//  2. Free / Community: Allowed only approved low-cost / trial models.
//  3. Developer: Allowed high-performance workhorse models (Gemini Flash, DeepSeek, GLM, Qwen, Kimi, Luna).
//  4. Team: Allowed all standard frontier workhorses (Claude Sonnet 5, GPT-5.6 Terra, Grok-3).
//  5. Enterprise: Full access to all models including ultra-flagships and private endpoints.
func CanAccessModel(tier LicenseTier, modelID string, hasBYOK bool) (bool, string) {
	cleanModel := strings.ToLower(strings.TrimSpace(modelID))

	// 1. BYOK always bypasses managed model restrictions
	if hasBYOK {
		return true, ""
	}

	normTier := NormalizeTier(tier)

	// 2. Community (Free) tier
	if normTier == TierCommunity {
		if communityAllowedModels[cleanModel] || strings.HasPrefix(cleanModel, "free/") {
			return true, ""
		}
		return false, fmt.Sprintf(
			"model '%s' is not available on the Free plan without a BYOK key or Teams upgrade. Configure a BYOK API key or upgrade to Teams.",
			modelID,
		)
	}

	// 3. Teams tier
	if normTier == TierTeam {
		if enterpriseOnlyModels[cleanModel] {
			return false, fmt.Sprintf(
				"model '%s' requires an Enterprise subscription or custom BYOK credentials. Current plan: Teams.",
				modelID,
			)
		}
		return true, ""
	}

	// 4. Enterprise tier: all models allowed
	return true, ""
}

// GetAllocatedModelsList returns the list of managed model IDs available to a tier.
func GetAllocatedModelsList(tier LicenseTier) []string {
	normTier := NormalizeTier(tier)
	switch normTier {
	case TierEnterprise:
		return []string{
			"claude-opus-5", "claude-fable-5", "claude-sonnet-5",
			"gpt-5.6-sol", "gpt-5.6-terra", "gpt-5.6-luna",
			"gemini-3.7-flash", "gemini-3.6-flash", "gemini-3.5-flash", "gemini-3.1-pro",
			"qwen3.8-max", "kimi-k3", "deepseek-chat", "grok-3", "mistral-large-latest", "codestral-latest", "mistral-large-3",
			"gemini-2.5-flash-lite", "gemini-3.1-flash-lite",
		}
	case TierTeam:
		return []string{
			"claude-sonnet-5", "gpt-5.6-terra", "gpt-5.6-luna",
			"gemini-3.7-flash", "gemini-3.6-flash", "gemini-3.5-flash", "gemini-3.1-pro",
			"qwen3.8-max", "kimi-k3", "deepseek-chat", "grok-3", "mistral-large-latest", "codestral-latest", "mistral-large-3",
			"gemini-2.5-flash-lite", "gemini-3.1-flash-lite",
		}
	default:
		return []string{
			"mistral-medium-latest",
			"codestral-latest",
			"magistral-medium-latest",
			"gemini-4-hydrogen",
			"gemini-3.8-flash",
			"gemini-flash-lite-latest",
			"groq/openai/gpt-oss-120b",
			"groq/qwen/qwen3.8-27b",
			"gemini-2.5-flash-lite",
			"gemini-3.1-flash-lite",
			"minimax/minimax-m3:free",
			"glm-5.3-flash",
			"thinkingmachines/inkling:free",
		}
	}
}
