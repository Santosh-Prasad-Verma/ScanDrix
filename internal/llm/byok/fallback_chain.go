package byok

import (
	"os"
	"strings"
)

const (
	// DefaultMistralTrialModel is the primary managed model for 14-day free trial reviews.
	DefaultMistralTrialModel = "mistral-large-latest"
)

// EnvProviderKeys carries explicit env/gateway keys so candidate resolution works
// both from process environment variables and Gateway options.
type EnvProviderKeys struct {
	MistralKey    string
	GeminiKey     string
	GroqKey       string
	OpenRouterKey string
	OpenAIKey     string
	OpenAIURL     string
	DeepSeekKey   string
	CohereKey     string
	AnthropicKey  string
	DefaultModel  string
	TrialModel    string
	FallbackChain []string
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

// LoadEnvProviderKeys inspects process env vars (merged with optional overrides)
// without ever embedding secrets in code.
func LoadEnvProviderKeys(overrides EnvProviderKeys) EnvProviderKeys {
	mistralKey := firstNonEmptyStr(
		overrides.MistralKey,
		os.Getenv("API_MISTRAL_API_KEY"),
		os.Getenv("MISTRAL_API_KEY"),
	)
	geminiKey := firstNonEmptyStr(
		overrides.GeminiKey,
		os.Getenv("API_GOOGLE_AI_API_KEY"),
		os.Getenv("GOOGLE_GENERATIVE_AI_API_KEY"),
		os.Getenv("GEMINI_API_KEY"),
	)
	groqKey := firstNonEmptyStr(
		overrides.GroqKey,
		os.Getenv("API_GROQ_API_KEY"),
		os.Getenv("GROQ_API_KEY"),
	)
	openRouterKey := firstNonEmptyStr(
		overrides.OpenRouterKey,
		os.Getenv("API_OPEN_ROUTER_API_KEY"),
		os.Getenv("API_OPENROUTER_API_KEY"),
		os.Getenv("OPENROUTER_API_KEY"),
	)
	rawOpenAIKey := firstNonEmptyStr(
		overrides.OpenAIKey,
		os.Getenv("API_OPEN_AI_API_KEY"),
		os.Getenv("API_OPENAI_API_KEY"),
		os.Getenv("OPENAI_API_KEY"),
	)
	// If OPENAI_API_KEY holds an OpenRouter key (sk-or-*), keep direct OpenAI separate.
	directOpenAIKey := rawOpenAIKey
	if strings.HasPrefix(rawOpenAIKey, "sk-or-") {
		if openRouterKey == "" {
			openRouterKey = rawOpenAIKey
		}
		directOpenAIKey = ""
	}
	deepSeekKey := firstNonEmptyStr(
		overrides.DeepSeekKey,
		os.Getenv("API_DEEPSEEK_API_KEY"),
		os.Getenv("DEEPSEEK_API_KEY"),
	)
	cohereKey := firstNonEmptyStr(
		overrides.CohereKey,
		os.Getenv("API_COHERE_API_KEY"),
		os.Getenv("COHERE_API_KEY"),
	)
	anthropicKey := firstNonEmptyStr(
		overrides.AnthropicKey,
		os.Getenv("API_ANTHROPIC_API_KEY"),
		os.Getenv("ANTHROPIC_API_KEY"),
	)

	defaultModel := firstNonEmptyStr(
		overrides.DefaultModel,
		os.Getenv("API_LLM_PROVIDER_MODEL"),
		os.Getenv("AI_MODEL_DEFAULT"),
		os.Getenv("SCANDRIX_DEFAULT_MODEL"),
	)
	trialModel := firstNonEmptyStr(
		overrides.TrialModel,
		os.Getenv("TRIAL_PRIMARY_MODEL"),
		os.Getenv("AI_MODEL_TRIAL"),
	)

	var fallbackChain []string
	if rawChain := strings.TrimSpace(os.Getenv("AI_LLM_FALLBACK_CHAIN")); rawChain != "" {
		for _, part := range strings.Split(rawChain, ",") {
			if m := strings.TrimSpace(part); m != "" {
				fallbackChain = append(fallbackChain, m)
			}
		}
	}
	if fb := strings.TrimSpace(os.Getenv("AI_MODEL_FALLBACK")); fb != "" {
		fallbackChain = append(fallbackChain, fb)
	}
	for _, extra := range overrides.FallbackChain {
		if m := strings.TrimSpace(extra); m != "" {
			fallbackChain = append(fallbackChain, m)
		}
	}

	return EnvProviderKeys{
		MistralKey:    mistralKey,
		GeminiKey:     geminiKey,
		GroqKey:       groqKey,
		OpenRouterKey: openRouterKey,
		OpenAIKey:     directOpenAIKey,
		OpenAIURL:     firstNonEmptyStr(overrides.OpenAIURL, os.Getenv("API_OPENAI_FORCE_BASE_URL"), os.Getenv("OPENAI_BASE_URL")),
		DeepSeekKey:   deepSeekKey,
		CohereKey:     cohereKey,
		AnthropicKey:  anthropicKey,
		DefaultModel:  defaultModel,
		TrialModel:    trialModel,
		FallbackChain: fallbackChain,
	}
}

// ResolveManagedCandidateForModel converts a model identifier into a concrete runnable
// NormalizedModel slot using configured provider credentials from keys/env. Returns nil
// when no valid credential backs that provider.
func ResolveManagedCandidateForModel(keys EnvProviderKeys, modelID string) *NormalizedModel {
	modelID = strings.TrimSpace(modelID)
	if modelID == "" || strings.EqualFold(modelID, "auto") {
		return nil
	}
	lower := strings.ToLower(modelID)

	// Explicit vendor/model format (typically OpenRouter unless native vendor matches)
	if strings.Contains(modelID, "/") {
		if strings.HasPrefix(lower, "groq/") && keys.GroqKey != "" {
			groqBase := firstNonEmptyStr(os.Getenv("API_GROQ_BASE_URL"), "https://api.groq.com/openai/v1")
			return &NormalizedModel{
				Provider: ProviderOpenAICompatible,
				Model:    strings.TrimPrefix(modelID, "groq/"),
				APIKey:   keys.GroqKey,
				BaseURL:  groqBase,
			}
		}
		if strings.HasPrefix(lower, "accounts/fireworks/models/") {
			fwKey := firstNonEmptyStr(os.Getenv("API_FIREWORKS_API_KEY"), os.Getenv("FIREWORKS_API_KEY"))
			if fwKey == "" {
				return nil
			}
			fwBase := firstNonEmptyStr(os.Getenv("API_FIREWORKS_BASE_URL"), "https://api.fireworks.ai/inference/v1")
			return &NormalizedModel{
				Provider: ProviderOpenAICompatible,
				Model:    modelID,
				APIKey:   fwKey,
				BaseURL:  fwBase,
			}
		}
		if strings.HasPrefix(lower, "cohere/") && keys.CohereKey != "" && keys.OpenRouterKey == "" {
			cohereBase := firstNonEmptyStr(os.Getenv("API_COHERE_BASE_URL"), "https://api.cohere.ai/compatibility/v1")
			return &NormalizedModel{
				Provider: ProviderOpenAICompatible,
				Model:    strings.TrimPrefix(modelID, "cohere/"),
				APIKey:   keys.CohereKey,
				BaseURL:  cohereBase,
			}
		}
		if keys.OpenRouterKey != "" {
			return &NormalizedModel{
				Provider: ProviderOpenRouter,
				Model:    modelID,
				APIKey:   keys.OpenRouterKey,
				BaseURL:  "https://openrouter.ai/api/v1",
			}
		}
		return nil
	}

	switch {
	case strings.HasPrefix(lower, "mistral") || strings.HasPrefix(lower, "codestral") || strings.HasPrefix(lower, "devstral") || strings.HasPrefix(lower, "ministral") || strings.HasPrefix(lower, "pixtral"):
		if keys.MistralKey != "" {
			mistralBase := firstNonEmptyStr(os.Getenv("API_MISTRAL_BASE_URL"), "https://api.mistral.ai/v1")
			return &NormalizedModel{
				Provider: ProviderOpenAICompatible,
				Model:    modelID,
				APIKey:   keys.MistralKey,
				BaseURL:  mistralBase,
			}
		}
		if keys.OpenRouterKey != "" {
			return &NormalizedModel{
				Provider: ProviderOpenRouter,
				Model:    "mistralai/" + modelID,
				APIKey:   keys.OpenRouterKey,
				BaseURL:  "https://openrouter.ai/api/v1",
			}
		}
		return nil

	case strings.HasPrefix(lower, "gemini"):
		if keys.GeminiKey != "" {
			return &NormalizedModel{
				Provider: ProviderGoogleGemini,
				Model:    modelID,
				APIKey:   keys.GeminiKey,
			}
		}
		if keys.OpenRouterKey != "" {
			return &NormalizedModel{
				Provider: ProviderOpenRouter,
				Model:    "google/" + modelID,
				APIKey:   keys.OpenRouterKey,
				BaseURL:  "https://openrouter.ai/api/v1",
			}
		}
		return nil

	case strings.HasPrefix(lower, "llama") || strings.HasPrefix(lower, "mixtral") || strings.HasPrefix(lower, "gemma") || strings.HasPrefix(lower, "qwen"):
		if keys.GroqKey != "" {
			groqBase := firstNonEmptyStr(os.Getenv("API_GROQ_BASE_URL"), "https://api.groq.com/openai/v1")
			return &NormalizedModel{
				Provider: ProviderOpenAICompatible,
				Model:    modelID,
				APIKey:   keys.GroqKey,
				BaseURL:  groqBase,
			}
		}
		return nil

	case strings.HasPrefix(lower, "command") || strings.HasPrefix(lower, "c4ai"):
		if keys.CohereKey != "" {
			cohereBase := firstNonEmptyStr(os.Getenv("API_COHERE_BASE_URL"), "https://api.cohere.ai/compatibility/v1")
			return &NormalizedModel{
				Provider: ProviderOpenAICompatible,
				Model:    modelID,
				APIKey:   keys.CohereKey,
				BaseURL:  cohereBase,
			}
		}
		return nil

	case strings.HasPrefix(lower, "deepseek"):
		if keys.DeepSeekKey != "" {
			dsBase := firstNonEmptyStr(os.Getenv("API_DEEPSEEK_BASE_URL"), "https://api.deepseek.com/v1")
			if strings.Contains(strings.ToLower(dsBase), "openrouter.ai") {
				dsBase = "https://api.deepseek.com/v1"
			}
			return &NormalizedModel{
				Provider: ProviderOpenAICompatible,
				Model:    modelID,
				APIKey:   keys.DeepSeekKey,
				BaseURL:  dsBase,
			}
		}
		if keys.OpenRouterKey != "" {
			return &NormalizedModel{
				Provider: ProviderOpenRouter,
				Model:    "deepseek/" + modelID,
				APIKey:   keys.OpenRouterKey,
				BaseURL:  "https://openrouter.ai/api/v1",
			}
		}
		return nil

	case strings.HasPrefix(lower, "claude"):
		if keys.AnthropicKey != "" {
			return &NormalizedModel{
				Provider: ProviderAnthropic,
				Model:    modelID,
				APIKey:   keys.AnthropicKey,
			}
		}
		if keys.OpenRouterKey != "" {
			return &NormalizedModel{
				Provider: ProviderOpenRouter,
				Model:    "anthropic/" + modelID,
				APIKey:   keys.OpenRouterKey,
				BaseURL:  "https://openrouter.ai/api/v1",
			}
		}
		return nil

	case strings.HasPrefix(lower, "gpt-") || strings.HasPrefix(lower, "o1") || strings.HasPrefix(lower, "o3") || strings.HasPrefix(lower, "o4"):
		if keys.OpenAIKey != "" {
			return &NormalizedModel{
				Provider: ProviderOpenAI,
				Model:    modelID,
				APIKey:   keys.OpenAIKey,
				BaseURL:  "https://api.openai.com/v1",
			}
		}
		if keys.OpenRouterKey != "" {
			return &NormalizedModel{
				Provider: ProviderOpenRouter,
				Model:    "openai/" + modelID,
				APIKey:   keys.OpenRouterKey,
				BaseURL:  "https://openrouter.ai/api/v1",
			}
		}
		return nil
	}

	return nil
}

// BuildManagedCandidateChain constructs a deduplicated, ordered list of runnable
// managed model slots across configured providers.
// When preferMistralFirst is true and no explicit reqModel overrides it, Mistral
// is placed first, followed by the configured default/fallback chain and remaining
// configured providers (Gemini -> Groq -> OpenRouter -> OpenAI -> DeepSeek -> Cohere).
func BuildManagedCandidateChain(keys EnvProviderKeys, reqModel string, preferMistralFirst bool) []*NormalizedModel {
	var rawModels []string

	explicitModel := strings.TrimSpace(reqModel)
	if explicitModel != "" {
		rawModels = append(rawModels, explicitModel)
	}

	mistralPrimary := firstNonEmptyStr(keys.TrialModel, DefaultMistralTrialModel)
	if preferMistralFirst && explicitModel == "" && keys.MistralKey != "" {
		rawModels = append(rawModels, mistralPrimary, "mistral-small-latest", "codestral-latest")
	}

	if keys.DefaultModel != "" {
		rawModels = append(rawModels, keys.DefaultModel)
	}

	// If preferMistralFirst wasn't placed at index 0 (e.g. explicit override failed),
	// still keep Mistral in the fallback chain before general backups.
	if keys.MistralKey != "" {
		rawModels = append(rawModels, mistralPrimary, "mistral-small-latest", "codestral-latest")
	}

	rawModels = append(rawModels, keys.FallbackChain...)

	// Ordered resilient managed provider fallbacks (skip any without keys during resolution)
	rawModels = append(rawModels,
		"gemini-2.5-flash",
		"groq/openai/gpt-oss-120b",
		"llama-3.3-70b-versatile",
		"nvidia/nemotron-3-ultra-550b-a55b:free",
		"openai/gpt-oss-120b:free",
		"gpt-4o-mini",
		"deepseek-chat",
		"command-a-03-2025",
	)

	seen := make(map[string]struct{}, len(rawModels))
	candidates := make([]*NormalizedModel, 0, len(rawModels))

	for _, m := range rawModels {
		slot := ResolveManagedCandidateForModel(keys, m)
		if slot == nil || !IsBYOKSlotConfigured(slot) {
			continue
		}
		dedupKey := strings.ToLower(string(slot.Provider) + "|" + strings.TrimRight(slot.BaseURL, "/") + "|" + slot.Model)
		if _, ok := seen[dedupKey]; ok {
			continue
		}
		seen[dedupKey] = struct{}{}
		candidates = append(candidates, slot)
	}

	return candidates
}
