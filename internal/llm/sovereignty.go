package llm

import (
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"github.com/scandrix/backend/internal/llm/byok"
)

// SovereigntyPolicy encodes workspace data residency and retention rules configured under data_sovereignty_config.
type SovereigntyPolicy struct {
	Region            string `json:"region"`
	StrictGDPR        bool   `json:"strictGdpr"`
	ZeroDiffRetention bool   `json:"zeroDiffRetention"`
	PrivateVPCOnly    bool   `json:"privateVpcOnly"`
}

// ParseSovereigntyPolicy unmarshals a JSON blob from organization_parameters into a SovereigntyPolicy.
func ParseSovereigntyPolicy(raw []byte) (*SovereigntyPolicy, error) {
	if len(raw) == 0 || string(raw) == "null" || string(raw) == "{}" {
		return nil, nil
	}
	var pol SovereigntyPolicy
	if err := json.Unmarshal(raw, &pol); err != nil {
		return nil, fmt.Errorf("invalid data_sovereignty_config: %w", err)
	}
	pol.Region = strings.ToLower(strings.TrimSpace(pol.Region))
	return &pol, nil
}

// EnforceSovereigntyPolicy validates and pins a resolved model slot against workspace sovereignty rules.
// It mutates missing regional defaults (AWSRegion/VertexLocation) to match the pinned jurisdiction and fails
// closed whenever an endpoint, provider, or fallback would cross a pinned jurisdiction or violate PrivateVPCOnly.
func EnforceSovereigntyPolicy(slot *byok.NormalizedModel, policy *SovereigntyPolicy) error {
	if policy == nil {
		return nil
	}
	pinned := strings.ToLower(strings.TrimSpace(policy.Region))
	if policy.StrictGDPR && pinned != "" && !isEURegion(pinned) {
		return fmt.Errorf("data sovereignty violation: strict EU GDPR residency lock requires an EU pinned region, got %q", pinned)
	}
	if slot == nil {
		if policy.PrivateVPCOnly || policy.StrictGDPR || pinned != "" {
			return fmt.Errorf("data sovereignty violation: no active model slot available for pinned policy (region=%q)", pinned)
		}
		return nil
	}

	if err := enforceSlotAgainstPolicy(slot, pinned, policy); err != nil {
		return err
	}
	if slot.Fallback != nil {
		fbCopy := &byok.NormalizedModel{
			Provider:       slot.Fallback.Provider,
			APIKey:         slot.Fallback.APIKey,
			Model:          slot.Fallback.Model,
			BaseURL:        slot.Fallback.BaseURL,
			VertexLocation: slot.Fallback.VertexLocation,
			AWSRegion:      slot.Fallback.AWSRegion,
		}
		if fbErr := enforceSlotAgainstPolicy(fbCopy, pinned, policy); fbErr != nil {
			// Never silently fall back across sovereignty boundaries.
			slot.Fallback = nil
		} else {
			slot.Fallback.AWSRegion = fbCopy.AWSRegion
			slot.Fallback.VertexLocation = fbCopy.VertexLocation
		}
	}
	return nil
}

func enforceSlotAgainstPolicy(slot *byok.NormalizedModel, pinned string, policy *SovereigntyPolicy) error {
	if policy.ZeroDiffRetention && !isZeroRetentionCapable(slot) {
		return fmt.Errorf("data sovereignty violation: provider %q endpoint %q lacks zeroDiffRetention guarantee", slot.Provider, slot.BaseURL)
	}

	switch slot.Provider {
	case byok.ProviderAmazonBedrock:
		if strings.TrimSpace(slot.AWSRegion) == "" && pinned != "" {
			slot.AWSRegion = pinned
		}
		awsReg := strings.ToLower(strings.TrimSpace(slot.AWSRegion))
		if policy.StrictGDPR && !isEURegion(awsReg) {
			return fmt.Errorf("data sovereignty violation: AWS Bedrock region %q violates strict EU GDPR residency", awsReg)
		}
		if pinned != "" && awsReg != "" && awsReg != pinned {
			return fmt.Errorf("data sovereignty violation: AWS Bedrock region %q does not match pinned region %q", awsReg, pinned)
		}
		if policy.PrivateVPCOnly && slot.BaseURL != "" && isPublicSaaSHost(slot.BaseURL) {
			return fmt.Errorf("data sovereignty violation: endpoint %q cannot be used when privateVpcOnly is enabled", slot.BaseURL)
		}
		return nil

	case byok.ProviderGoogleVertex:
		if strings.TrimSpace(slot.VertexLocation) == "" && pinned != "" {
			slot.VertexLocation = defaultVertexLocationForPinned(pinned)
		}
		loc := strings.ToLower(strings.TrimSpace(slot.VertexLocation))
		if policy.StrictGDPR && !strings.HasPrefix(loc, "europe-") {
			return fmt.Errorf("data sovereignty violation: Google Vertex location %q violates strict EU GDPR residency", loc)
		}
		if pinned != "" && loc != "" && !vertexMatchesPinnedRegion(loc, pinned) {
			return fmt.Errorf("data sovereignty violation: Google Vertex location %q is outside pinned region %q", loc, pinned)
		}
		if policy.PrivateVPCOnly && slot.BaseURL != "" && isPublicSaaSHost(slot.BaseURL) {
			return fmt.Errorf("data sovereignty violation: endpoint %q cannot be used when privateVpcOnly is enabled", slot.BaseURL)
		}
		return nil

	case byok.ProviderOpenAICompatible, byok.ProviderAnthropicCompatible, byok.ProviderAzure:
		baseURL := strings.TrimSpace(slot.BaseURL)
		if policy.PrivateVPCOnly {
			if slot.Provider != byok.ProviderAzure && baseURL == "" {
				return fmt.Errorf("data sovereignty violation: custom endpoint URL is required for %s when privateVpcOnly is enabled", slot.Provider)
			}
			if baseURL != "" && isPublicSaaSHost(baseURL) {
				return fmt.Errorf("data sovereignty violation: public endpoint %q disallowed by privateVpcOnly policy", baseURL)
			}
		}
		if policy.StrictGDPR && !slotSatisfiesStrictGDPR(slot.Provider, baseURL) {
			return fmt.Errorf("data sovereignty violation: endpoint %q lacks EU residency guarantee under strict GDPR lock", baseURL)
		}
		if pinned != "" && baseURL != "" && !endpointMatchesPinnedRegion(baseURL, pinned) {
			return fmt.Errorf("data sovereignty violation: endpoint %q does not match pinned region %q", baseURL, pinned)
		}
		return nil

	default:
		baseURL := strings.TrimSpace(slot.BaseURL)
		if policy.PrivateVPCOnly && (baseURL == "" || isPublicSaaSHost(baseURL)) {
			return fmt.Errorf("data sovereignty violation: public SaaS provider %q blocked by privateVpcOnly policy (configure AWS Bedrock VPC endpoint, Vertex AI, or PrivateLink URL)", slot.Provider)
		}
		if policy.StrictGDPR && !slotSatisfiesStrictGDPR(slot.Provider, baseURL) {
			return fmt.Errorf("data sovereignty violation: provider %q lacks EU data residency guarantee under strict GDPR lock", slot.Provider)
		}
		if pinned != "" && baseURL != "" && !endpointMatchesPinnedRegion(baseURL, pinned) {
			return fmt.Errorf("data sovereignty violation: endpoint %q does not match pinned region %q", baseURL, pinned)
		}
		return nil
	}
}

var (
	cloudRegionTokenRegex = regexp.MustCompile(`\b(?:eu|europe|us|ap|asia|ca|sa|me|af|australia)-(?:[a-z]+-)?\d+\b`)
	strictEUGDPRHosts     = map[string]bool{
		"eu.api.openai.com":    true,
		"eu.api.anthropic.com": true,
		"api.mistral.ai":       true,
		"codestral.mistral.ai": true,
	}
	zeroRetentionExcludedHosts = map[string]bool{
		"api.moonshot.cn":             true,
		"open.bigmodel.cn":            true,
		"api.deepseek.com":            true,
		"dashscope.aliyuncs.com":      true,
		"dashscope-intl.aliyuncs.com": true,
		"api.minimax.chat":            true,
		"api.minimaxi.com":            true,
		"api.groq.com":                true,
		"api.together.xyz":            true,
		"api.fireworks.ai":            true,
		"api.perplexity.ai":           true,
		"api.x.ai":                    true,
	}
)

func slotSatisfiesStrictGDPR(provider byok.BYOKProvider, baseURL string) bool {
	if baseURL == "" {
		return false
	}
	return urlHasEUResidency(baseURL)
}

func isLoopbackHost(host string) bool {
	return host == "127.0.0.1" || host == "localhost" || host == "::1"
}

func isZeroRetentionCapable(slot *byok.NormalizedModel) bool {
	if slot == nil {
		return false
	}
	switch slot.Provider {
	case byok.ProviderMoonshot, byok.ProviderZAI:
		return false
	case byok.ProviderAmazonBedrock, byok.ProviderGoogleVertex, byok.ProviderAzure,
		byok.ProviderAnthropic, byok.ProviderAnthropicCompatible,
		byok.ProviderOpenAI, byok.ProviderGoogleGemini,
		byok.ProviderOpenRouter, byok.ProviderNovita:
		if strings.TrimSpace(slot.BaseURL) == "" {
			return true
		}
		u, err := url.Parse(strings.TrimSpace(slot.BaseURL))
		if err != nil {
			return false
		}
		return !zeroRetentionExcludedHosts[strings.ToLower(u.Hostname())]
	case byok.ProviderOpenAICompatible:
		baseURL := strings.TrimSpace(slot.BaseURL)
		if baseURL == "" {
			return false
		}
		u, err := url.Parse(baseURL)
		if err != nil || u.Hostname() == "" {
			return false
		}
		host := strings.ToLower(u.Hostname())
		if zeroRetentionExcludedHosts[host] {
			return false
		}
		if !strings.EqualFold(u.Scheme, "https") && !isLoopbackHost(host) {
			return false
		}
		return true
	default:
		return false
	}
}

func urlHasEUResidency(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Hostname() == "" {
		return false
	}
	if containsNonEURegionToken(rawURL) {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if strictEUGDPRHosts[host] || strings.HasSuffix(host, ".mistral.ai") || strings.HasSuffix(host, ".eu.openai.azure.com") {
		return true
	}
	if tok := extractCloudRegionToken(rawURL); tok != "" {
		return isEURegion(tok)
	}
	for _, label := range strings.Split(host, ".") {
		if label == "eu" || label == "europe" || strings.HasPrefix(label, "eu-") || strings.HasPrefix(label, "europe-") {
			return true
		}
	}
	return false
}

func extractCloudRegionToken(rawURL string) string {
	return cloudRegionTokenRegex.FindString(strings.ToLower(strings.TrimSpace(rawURL)))
}

func isEURegion(region string) bool {
	r := strings.ToLower(strings.TrimSpace(region))
	return strings.HasPrefix(r, "eu-") || strings.HasPrefix(r, "europe-")
}

func defaultVertexLocationForPinned(pinned string) string {
	switch strings.ToLower(strings.TrimSpace(pinned)) {
	case "eu-central-1", "eu-west-1", "eu-west-2", "eu-west-3", "eu-north-1":
		return "europe-west3"
	case "ap-south-1":
		return "asia-south1"
	case "ap-southeast-2":
		return "australia-southeast1"
	case "us-east-1":
		return "us-east1"
	case "us-west-2":
		return "us-west1"
	default:
		if strings.HasPrefix(pinned, "europe-") || strings.HasPrefix(pinned, "us-") || strings.HasPrefix(pinned, "asia-") || strings.HasPrefix(pinned, "australia-") {
			return pinned
		}
		return "us-central1"
	}
}

func vertexMatchesPinnedRegion(vertexLoc, pinned string) bool {
	loc := strings.ToLower(strings.TrimSpace(vertexLoc))
	pin := strings.ToLower(strings.TrimSpace(pinned))
	if loc == pin {
		return true
	}
	switch {
	case strings.HasPrefix(pin, "eu-"):
		return strings.HasPrefix(loc, "europe-")
	case strings.HasPrefix(pin, "us-"):
		return strings.HasPrefix(loc, "us-")
	case pin == "ap-south-1":
		return strings.HasPrefix(loc, "asia-south")
	case pin == "ap-southeast-2":
		return strings.HasPrefix(loc, "australia-")
	default:
		return false
	}
}

func isPublicSaaSHost(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	for _, pub := range []string{
		"api.openai.com",
		"api.anthropic.com",
		"generativelanguage.googleapis.com",
		"openrouter.ai",
		"api.novita.ai",
		"api.groq.com",
		"api.mistral.ai",
		"api.cohere.ai",
		"api.moonshot.cn",
	} {
		if host == pub || strings.HasSuffix(host, "."+pub) {
			return true
		}
	}
	return false
}

func containsNonEURegionToken(rawURL string) bool {
	lower := strings.ToLower(rawURL)
	for _, tok := range []string{"us-east-", "us-west-", "us-central", "ap-south-", "ap-southeast-", "ap-northeast-", "asia-"} {
		if strings.Contains(lower, tok) {
			return true
		}
	}
	return false
}

func endpointMatchesPinnedRegion(rawURL, pinned string) bool {
	lower := strings.ToLower(strings.TrimSpace(rawURL))
	pin := strings.ToLower(strings.TrimSpace(pinned))
	if strings.Contains(lower, pin) {
		return true
	}
	// If URL contains explicit foreign cloud region markers, reject; otherwise custom private hosts pass unless strictGDPR caught them.
	if containsNonEURegionToken(lower) && isEURegion(pin) {
		return false
	}
	if regionTok := extractCloudRegionToken(lower); regionTok != "" {
		if isEURegion(regionTok) != isEURegion(pin) {
			return false
		}
	} else if urlHasEUResidency(lower) && !isEURegion(pin) {
		return false
	}
	return true
}
