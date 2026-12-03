// ═══════════════════════════════════════════════════════════════
// ScanDrix AI - Enterprise Code Review Platform
// Copyright (c) 2026 ScanDrix AI.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).
// ═══════════════════════════════════════════════════════════════

package llm

import (
	"strings"

	"github.com/scandrix/backend/internal/llm/byok"
	"github.com/scandrix/backend/internal/llm/providers/kernel"
)

// LLMConfigSource defines whether the effective LLM configuration resolves from BYOK, environment, or none.
type LLMConfigSource string

const (
	SourceBYOK LLMConfigSource = "byok"
	SourceEnv  LLMConfigSource = "env"
	SourceNone LLMConfigSource = "none"
)

// LLMModelCapabilities provides metadata on structured outputs and tool calling support.
type LLMModelCapabilities struct {
	StructuredOutput string `json:"structuredOutput,omitempty"`
	ToolCalling      string `json:"toolCalling,omitempty"`
}

// LLMModelStatus describes the status and resolvability of a configured model in an organization.
type LLMModelStatus struct {
	ModelID      string                `json:"modelId"`
	Model        string                `json:"model,omitempty"`
	ProviderID   string                `json:"providerId,omitempty"`
	BaseURL      string                `json:"baseUrl,omitempty"`
	Resolvable   bool                  `json:"resolvable"`
	Capabilities *LLMModelCapabilities `json:"capabilities,omitempty"`
}

// BYOKStatusSummary provides metadata on the active primary BYOK slot (secrets masked).
type BYOKStatusSummary struct {
	Configured bool   `json:"configured"`
	Model      string `json:"model,omitempty"`
	ProviderID string `json:"providerId,omitempty"`
	BaseURL    string `json:"baseUrl,omitempty"`
}

// EnvStatusSummary describes the host system-managed environment LLM configuration.
type EnvStatusSummary struct {
	Configured          bool     `json:"configured"`
	Model               string   `json:"model,omitempty"`
	ProviderID          string   `json:"providerId,omitempty"`
	ProviderSource      string   `json:"providerSource,omitempty"`
	BaseURL             string   `json:"baseUrl,omitempty"`
	VertexLocation      string   `json:"vertexLocation,omitempty"`
	ReasoningEffort     string   `json:"reasoningEffort,omitempty"`
	TemperatureOverride *float64 `json:"temperatureOverride,omitempty"`
	FallbackModels      []string `json:"fallbackModels,omitempty"`
}

// LLMConfigStatus is the per-org projected LLM configuration status.
type LLMConfigStatus struct {
	Source LLMConfigSource   `json:"source"`
	Models []LLMModelStatus  `json:"models"`
	BYOK   BYOKStatusSummary `json:"byok"`
	Env    EnvStatusSummary  `json:"env"`
}

// IsBYOKSlotConfigured determines whether a slot carries usable credentials to run inference.
func IsBYOKSlotConfigured(slot *byok.NormalizedModel) bool {
	return byok.IsBYOKSlotConfigured(slot)
}

// IsModelResolvable reports whether a configured model can actually execute.
func IsModelResolvable(model *byok.BYOKModelConfig, cred *byok.BYOKCredential, envReachable bool) bool {
	if model == nil || cred == nil {
		return false
	}
	if cred.IsManaged {
		return envReachable
	}
	if cred.Provider == "" || model.Model == "" {
		return false
	}

	slot := &byok.NormalizedModel{
		Provider: byok.BYOKProvider(cred.Provider),
		APIKey:   cred.APIKey,
	}
	if cred.Settings != nil {
		if t, ok := cred.Settings["awsBearerToken"].(string); ok {
			slot.AWSBearerToken = t
		}
		if id, ok := cred.Settings["awsAccessKeyId"].(string); ok {
			slot.AWSAccessKeyID = id
		}
		if sec, ok := cred.Settings["awsSecretAccessKey"].(string); ok {
			slot.AWSSecretAccessKey = sec
		}
	}

	return IsBYOKSlotConfigured(slot)
}

func getModelCapabilities(providerID, model string) *LLMModelCapabilities {
	if providerID == "" || model == "" || !kernel.DefaultRegistry.Has(providerID) {
		return nil
	}
	mod, ok := kernel.DefaultRegistry.Get(providerID)
	if !ok || mod == nil {
		return nil
	}
	caps := mod.Capabilities(model)
	return &LLMModelCapabilities{
		StructuredOutput: caps.StructuredOutput,
		ToolCalling:      caps.ToolCalling,
	}
}

// DescribeLLMConfigStatus inspects a stored BYOKConfig blob and returns the effective
// per-organization LLM status with secrets masked.
func DescribeLLMConfigStatus(config *byok.BYOKConfig) LLMConfigStatus {
	return DescribeLLMConfigStatusForWorkspace(config, false)
}

// DescribeLLMConfigStatusForWorkspace inspects a stored BYOKConfig blob alongside
// workspace trial state so env-managed routing reflects active primary & fallback selection.
func DescribeLLMConfigStatusForWorkspace(config *byok.BYOKConfig, isTrial bool) LLMConfigStatus {
	envConf := byok.LoadEnvLLMConfig()
	envSummary := resolveEnvStatusSummary(envConf, isTrial)
	envReachable := envSummary.Configured

	byokSlot := byok.ResolveDefaultSlot(config)
	byokConfigured := IsBYOKSlotConfigured(byokSlot)

	byokSummary := BYOKStatusSummary{
		Configured: byokConfigured,
	}
	if byokConfigured && byokSlot != nil {
		byokSummary.Model = byokSlot.Model
		byokSummary.ProviderID = string(byokSlot.Provider)
		byokSummary.BaseURL = byokSlot.BaseURL
	}

	source := SourceNone
	if byokSummary.Configured {
		source = SourceBYOK
	} else if envSummary.Configured {
		source = SourceEnv
	}

	models := make([]LLMModelStatus, 0)
	if config != nil && len(config.Models) > 0 {
		credMap := make(map[string]*byok.BYOKCredential)
		for i := range config.Credentials {
			credMap[config.Credentials[i].ID] = &config.Credentials[i]
		}

		for _, m := range config.Models {
			cred := credMap[m.CredentialID]
			baseURL := ""
			var provID string
			if cred != nil {
				provID = cred.Provider
				if cred.Settings != nil {
					if u, ok := cred.Settings["baseURL"].(string); ok {
						baseURL = u
					}
				}
			}

			models = append(models, LLMModelStatus{
				ModelID:      m.ID,
				Model:        m.Model,
				ProviderID:   provID,
				BaseURL:      baseURL,
				Resolvable:   IsModelResolvable(&m, cred, envReachable),
				Capabilities: getModelCapabilities(provID, m.Model),
			})
		}
	}

	return LLMConfigStatus{
		Source: source,
		Models: models,
		BYOK:   byokSummary,
		Env:    envSummary,
	}
}

func normalizeEnvProviderID(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return ""
	case "open_router", "openrouter":
		return string(byok.ProviderOpenRouter)
	case "gemini", "google", "google-gemini", "google_gemini":
		return string(byok.ProviderGoogleGemini)
	case "vertex", "vertex_ai", "google_vertex":
		return string(byok.ProviderGoogleVertex)
	case "bedrock", "aws_bedrock", "amazon_bedrock":
		return string(byok.ProviderAmazonBedrock)
	case "z.ai", "zai", "zhipu":
		return string(byok.ProviderZAI)
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

func inferEnvProviderID(envConf byok.EnvLLMConfig, baseURL string) string {
	if slot := byok.ResolveManagedSlotFromConfig(envConf); slot != nil {
		return normalizeEnvProviderID(string(slot.Provider))
	}
	lowerURL := strings.ToLower(strings.TrimSpace(baseURL))
	switch {
	case strings.Contains(lowerURL, "openrouter.ai"):
		return string(byok.ProviderOpenRouter)
	case strings.Contains(lowerURL, "novita.ai"):
		return string(byok.ProviderNovita)
	case strings.Contains(lowerURL, "moonshot."):
		return string(byok.ProviderMoonshot)
	case strings.Contains(lowerURL, "z.ai") || strings.Contains(lowerURL, "bigmodel.cn"):
		return string(byok.ProviderZAI)
	case envConf.OpenRouterKey != "":
		return string(byok.ProviderOpenRouter)
	case envConf.OpenAIBaseURL != "" && envConf.OpenAIKey != "":
		return string(byok.ProviderOpenAICompatible)
	case envConf.OpenAIKey != "":
		return string(byok.ProviderOpenAI)
	case envConf.AnthropicKey != "":
		return string(byok.ProviderAnthropic)
	case envConf.GeminiKey != "":
		return string(byok.ProviderGoogleGemini)
	case envConf.VertexKey != "":
		return string(byok.ProviderGoogleVertex)
	case envConf.BedrockToken != "":
		return string(byok.ProviderAmazonBedrock)
	case envConf.NovitaKey != "":
		return string(byok.ProviderNovita)
	case envConf.MoonshotKey != "":
		return string(byok.ProviderMoonshot)
	case envConf.ZaiKey != "":
		return string(byok.ProviderZAI)
	case envConf.AzureKey != "" && envConf.AzureEndpoint != "":
		return string(byok.ProviderAzure)
	case envConf.MistralKey != "", envConf.GroqKey != "", envConf.CohereKey != "", envConf.FireworksKey != "":
		return string(byok.ProviderOpenAICompatible)
	default:
		return ""
	}
}

func refineProviderByBaseURL(providerID, baseURL string) string {
	lowerURL := strings.ToLower(strings.TrimSpace(baseURL))
	if lowerURL == "" {
		return providerID
	}
	if providerID == "" || providerID == string(byok.ProviderOpenAI) || providerID == string(byok.ProviderOpenAICompatible) {
		switch {
		case strings.Contains(lowerURL, "openrouter.ai"):
			return string(byok.ProviderOpenRouter)
		case strings.Contains(lowerURL, "novita.ai"):
			return string(byok.ProviderNovita)
		case strings.Contains(lowerURL, "moonshot."):
			return string(byok.ProviderMoonshot)
		case strings.Contains(lowerURL, "z.ai") || strings.Contains(lowerURL, "bigmodel.cn"):
			return string(byok.ProviderZAI)
		case !strings.Contains(lowerURL, "api.openai.com"):
			return string(byok.ProviderOpenAICompatible)
		}
	}
	return providerID
}

func canonicalManagedProviderID(slot *byok.NormalizedModel) string {
	if slot == nil {
		return ""
	}
	lowerURL := strings.ToLower(strings.TrimSpace(slot.BaseURL))
	switch {
	case strings.Contains(lowerURL, "api.mistral.ai"):
		return "mistral"
	case strings.Contains(lowerURL, "api.groq.com"):
		return "groq"
	case strings.Contains(lowerURL, "api.deepseek.com"):
		return "deepseek"
	case strings.Contains(lowerURL, "cohere.ai") || strings.Contains(lowerURL, "cohere.com"):
		return "cohere"
	default:
		prov := refineProviderByBaseURL(string(slot.Provider), slot.BaseURL)
		if prov != "" {
			return prov
		}
		return string(slot.Provider)
	}
}

func formatManagedFallbackEntry(slot *byok.NormalizedModel) string {
	if slot == nil || strings.TrimSpace(slot.Model) == "" {
		return ""
	}
	switch canonicalManagedProviderID(slot) {
	case "mistral":
		return slot.Model + " (Mistral)"
	case string(byok.ProviderGoogleGemini):
		return slot.Model + " (Gemini)"
	case "groq":
		return slot.Model + " (Groq)"
	case string(byok.ProviderOpenRouter):
		return slot.Model + " (OpenRouter)"
	case string(byok.ProviderOpenAI):
		return slot.Model + " (OpenAI)"
	case "deepseek":
		return slot.Model + " (DeepSeek)"
	case "cohere":
		return slot.Model + " (Cohere)"
	case string(byok.ProviderAnthropic):
		return slot.Model + " (Anthropic)"
	default:
		return slot.Model
	}
}

func collectManagedFallbackLabels(candidates []*byok.NormalizedModel, primaryModel, primaryProv, primaryBaseURL string) []string {
	if len(candidates) == 0 {
		return nil
	}
	out := make([]string, 0, len(candidates))
	seen := make(map[string]struct{}, len(candidates))
	primaryKey := strings.ToLower(strings.TrimSpace(primaryProv) + "|" + strings.TrimRight(strings.TrimSpace(primaryBaseURL), "/") + "|" + strings.TrimSpace(primaryModel))
	for _, slot := range candidates {
		if slot == nil || strings.TrimSpace(slot.Model) == "" {
			continue
		}
		prov := canonicalManagedProviderID(slot)
		slotKey := strings.ToLower(strings.TrimSpace(prov) + "|" + strings.TrimRight(strings.TrimSpace(slot.BaseURL), "/") + "|" + strings.TrimSpace(slot.Model))
		if slotKey == primaryKey {
			continue
		}
		label := formatManagedFallbackEntry(slot)
		if label == "" {
			continue
		}
		if _, exists := seen[label]; exists {
			continue
		}
		seen[label] = struct{}{}
		out = append(out, label)
		if len(out) >= 8 {
			break
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func resolveEnvStatusSummary(envConf byok.EnvLLMConfig, isTrial bool) EnvStatusSummary {
	envReachable := envConf.HasManagedCredentials()
	if !envReachable {
		return EnvStatusSummary{
			Configured: false,
			Model:      envConf.DefaultModel,
		}
	}

	keys := byok.LoadEnvProviderKeys(byok.EnvProviderKeys{
		MistralKey:    envConf.MistralKey,
		GeminiKey:     envConf.GeminiKey,
		GroqKey:       envConf.GroqKey,
		OpenRouterKey: envConf.OpenRouterKey,
		OpenAIKey:     envConf.OpenAIKey,
		OpenAIURL:     envConf.OpenAIBaseURL,
		CohereKey:     envConf.CohereKey,
		AnthropicKey:  envConf.AnthropicKey,
		DefaultModel:  envConf.DefaultModel,
	})

	declaredProvider := normalizeEnvProviderID(envConf.DefaultProvider)
	providerID := declaredProvider
	providerSource := "inferred"
	baseURL := strings.TrimSpace(envConf.OpenAIBaseURL)

	// Managed runtime executes Mistral first when API_LLM_PROVIDER is unset and MISTRAL_API_KEY
	// is configured (or selects the top managed trial fallback when DefaultModel is unset).
	preferMistralFirst := declaredProvider == "" && keys.MistralKey != ""
	if preferMistralFirst || (declaredProvider == "" && isTrial && strings.TrimSpace(envConf.DefaultModel) == "") {
		chain := byok.BuildManagedCandidateChain(keys, "", preferMistralFirst)
		if len(chain) > 0 {
			primary := chain[0]
			primaryProv := canonicalManagedProviderID(primary)
			vertexLocation := ""
			if primaryProv == string(byok.ProviderGoogleVertex) {
				vertexLocation = envConf.VertexLocation
			}
			return EnvStatusSummary{
				Configured:     true,
				Model:          primary.Model,
				ProviderID:     primaryProv,
				ProviderSource: "managed_chain",
				BaseURL:        strings.TrimSpace(primary.BaseURL),
				VertexLocation: vertexLocation,
				FallbackModels: collectManagedFallbackLabels(chain[1:], primary.Model, primaryProv, primary.BaseURL),
			}
		}
	}

	if declaredProvider != "" {
		providerSource = "declared"
		if baseURL == "" && providerID == string(byok.ProviderAzure) {
			baseURL = strings.TrimSpace(envConf.AzureEndpoint)
		}
	} else {
		providerID = inferEnvProviderID(envConf, baseURL)
		if baseURL == "" {
			if slot := byok.ResolveManagedSlotFromConfig(envConf); slot != nil && slot.BaseURL != "" {
				baseURL = slot.BaseURL
			} else if providerID == string(byok.ProviderAzure) {
				baseURL = strings.TrimSpace(envConf.AzureEndpoint)
			}
		}
		providerID = refineProviderByBaseURL(providerID, baseURL)
	}

	vertexLocation := ""
	if providerID == string(byok.ProviderGoogleVertex) {
		vertexLocation = envConf.VertexLocation
	}

	chain := byok.BuildManagedCandidateChain(keys, envConf.DefaultModel, isTrial && keys.MistralKey != "")
	fallbacks := collectManagedFallbackLabels(chain, envConf.DefaultModel, providerID, baseURL)

	return EnvStatusSummary{
		Configured:     true,
		Model:          envConf.DefaultModel,
		ProviderID:     providerID,
		ProviderSource: providerSource,
		BaseURL:        baseURL,
		VertexLocation: vertexLocation,
		FallbackModels: fallbacks,
	}
}
