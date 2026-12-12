// Copyright (c) 2026 ScanDrix AI.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).

package byok

import (
	"os"
	"strings"
)

// EnvLLMConfig captures the system-managed AI provider environment configuration.
type EnvLLMConfig struct {
	AnthropicKey        string
	OpenAIKey           string
	GeminiKey           string
	GeminiKeys          []string
	VertexKey           string
	VertexLocation      string
	VertexProject       string
	BedrockToken        string
	BedrockRegion       string
	OpenRouterKey       string
	OpenRouterKeys      []string
	OpenRouterChatModel string
	NovitaKey           string
	MoonshotKey         string
	ZaiKey              string
	AzureKey            string
	AzureEndpoint       string
	FireworksKey        string
	MistralKey          string
	MistralKeys         []string
	GroqKey             string
	GroqKeys            []string
	CohereKey           string
	CohereKeys          []string
	CohereChatModel     string
	RequestyKeys        []string
	RequestyBaseURL     string
	RequestyModel       string
	CloudflareAITokens  []string
	CloudflareAccountID string
	CloudflareAIBaseURL string
	CloudflareAIModel   string
	OpenAIBaseURL       string
	DefaultModel        string
	DefaultProvider     string
}

func getEnvFirst(keys ...string) string {
	for _, k := range keys {
		v := strings.TrimSpace(os.Getenv(k))
		if v != "" {
			return v
		}
	}
	return ""
}

// ParseAPIKeyList splits comma/newline/semicolon-separated credentials into a deduplicated slice preserving order.
func ParseAPIKeyList(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var out []string
	seen := make(map[string]struct{})
	fields := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == '\n' || r == '\r' || r == ';'
	})
	for _, part := range fields {
		k := strings.TrimSpace(part)
		k = strings.Trim(k, `"'`)
		k = strings.TrimSpace(k)
		if k == "" {
			continue
		}
		if _, ok := seen[k]; ok {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, k)
	}
	return out
}

// MergeKeyLists flattens and deduplicates explicit key values and comma-separated key lists in priority order.
func MergeKeyLists(rawValues ...string) []string {
	var out []string
	seen := make(map[string]struct{})
	for _, raw := range rawValues {
		for _, k := range ParseAPIKeyList(raw) {
			if _, ok := seen[k]; ok {
				continue
			}
			seen[k] = struct{}{}
			out = append(out, k)
		}
	}
	return out
}

// LoadAPIKeyList reads and deduplicates credentials from one or more environment variable names.
func LoadAPIKeyList(envNames ...string) []string {
	var vals []string
	for _, name := range envNames {
		if v := strings.TrimSpace(os.Getenv(name)); v != "" {
			vals = append(vals, v)
		}
	}
	return MergeKeyLists(vals...)
}

// LoadEnvLLMConfig reads all supported system-managed API keys and provider configurations.
func LoadEnvLLMConfig() EnvLLMConfig {
	mistralKeys := LoadAPIKeyList("MISTRAL_API_KEY", "API_MISTRAL_API_KEY", "MISTRAL_API_KEYS")
	geminiKeys := LoadAPIKeyList("GEMINI_API_KEY", "API_GOOGLE_AI_API_KEY", "GOOGLE_GENERATIVE_AI_API_KEY", "GEMINI_API_KEYS")
	groqKeys := LoadAPIKeyList("GROQ_API_KEY", "API_GROQ_API_KEY", "GROQ_API_KEYS")
	openRouterKeys := LoadAPIKeyList("OPENROUTER_API_KEY", "API_OPEN_ROUTER_API_KEY", "API_OPENROUTER_API_KEY", "OPENROUTER_API_KEYS")
	cohereKeys := LoadAPIKeyList("COHERE_API_KEY", "API_COHERE_API_KEY", "COHERE_API_KEYS")
	requestyKeys := LoadAPIKeyList("REQUESTY_API_KEY", "REQUESTY_API_KEYS")
	cfAITokens := LoadAPIKeyList("CLOUDFLARE_AI_API_TOKEN", "CLOUDFLARE_AI_API_TOKENS")

	firstOrEmpty := func(list []string) string {
		if len(list) > 0 {
			return list[0]
		}
		return ""
	}

	return EnvLLMConfig{
		AnthropicKey:        getEnvFirst("ANTHROPIC_API_KEY", "API_ANTHROPIC_API_KEY"),
		OpenAIKey:           getEnvFirst("OPENAI_API_KEY", "API_OPEN_AI_API_KEY"),
		GeminiKey:           firstOrEmpty(geminiKeys),
		GeminiKeys:          geminiKeys,
		VertexKey:           getEnvFirst("VERTEX_ACCESS_TOKEN", "API_VERTEX_AI_API_KEY"),
		VertexLocation:      getEnvFirst("VERTEX_LOCATION", "API_VERTEX_AI_LOCATION"),
		VertexProject:       getEnvFirst("VERTEX_PROJECT_ID", "GOOGLE_CLOUD_PROJECT", "GCLOUD_PROJECT"),
		BedrockToken:        getEnvFirst("BEDROCK_BEARER_TOKEN", "API_BEDROCK_BEARER_TOKEN"),
		BedrockRegion:       getEnvFirst("BEDROCK_REGION", "AWS_REGION", "AWS_DEFAULT_REGION"),
		OpenRouterKey:       firstOrEmpty(openRouterKeys),
		OpenRouterKeys:      openRouterKeys,
		OpenRouterChatModel: getEnvFirst("OPENROUTER_CHAT_MODEL"),
		NovitaKey:           getEnvFirst("NOVITA_API_KEY", "API_NOVITA_AI_API_KEY"),
		MoonshotKey:         getEnvFirst("MOONSHOT_API_KEY", "API_MOONSHOT_API_KEY"),
		ZaiKey:              getEnvFirst("ZAI_API_KEY", "API_ZAI_API_KEY"),
		AzureKey:            getEnvFirst("AZURE_OPENAI_API_KEY", "API_AZURE_OPENAI_API_KEY"),
		AzureEndpoint:       getEnvFirst("AZURE_OPENAI_ENDPOINT", "API_AZURE_OPENAI_ENDPOINT"),
		FireworksKey:        getEnvFirst("FIREWORKS_API_KEY", "API_FIREWORKS_API_KEY"),
		MistralKey:          firstOrEmpty(mistralKeys),
		MistralKeys:         mistralKeys,
		GroqKey:             firstOrEmpty(groqKeys),
		GroqKeys:            groqKeys,
		CohereKey:           firstOrEmpty(cohereKeys),
		CohereKeys:          cohereKeys,
		CohereChatModel:     getEnvFirst("COHERE_CHAT_MODEL"),
		RequestyKeys:        requestyKeys,
		RequestyBaseURL:     getEnvFirst("REQUESTY_BASE_URL"),
		RequestyModel:       getEnvFirst("REQUESTY_MODEL"),
		CloudflareAITokens:  cfAITokens,
		CloudflareAccountID: getEnvFirst("CLOUDFLARE_AI_ACCOUNT_ID", "CLOUDFLARE_ACCOUNT_ID"),
		CloudflareAIBaseURL: getEnvFirst("CLOUDFLARE_AI_BASE_URL"),
		CloudflareAIModel:   getEnvFirst("CLOUDFLARE_AI_MODEL"),
		OpenAIBaseURL:       getEnvFirst("OPENAI_BASE_URL", "API_OPENAI_FORCE_BASE_URL"),
		DefaultModel:        getEnvFirst("API_LLM_PROVIDER_MODEL", "AI_MODEL_DEFAULT", "SCANDRIX_DEFAULT_MODEL"),
		DefaultProvider:     getEnvFirst("API_LLM_PROVIDER", "AI_PROVIDER_DEFAULT", "SCANDRIX_DEFAULT_PROVIDER"),
	}
}

// HasManagedCredentials returns true if at least one system-managed provider key is set.
func (c EnvLLMConfig) HasManagedCredentials() bool {
	return c.AnthropicKey != "" ||
		c.OpenAIKey != "" ||
		c.GeminiKey != "" ||
		len(c.GeminiKeys) > 0 ||
		c.VertexKey != "" ||
		c.BedrockToken != "" ||
		c.OpenRouterKey != "" ||
		len(c.OpenRouterKeys) > 0 ||
		c.NovitaKey != "" ||
		c.MoonshotKey != "" ||
		c.ZaiKey != "" ||
		c.AzureKey != "" ||
		c.FireworksKey != "" ||
		c.MistralKey != "" ||
		len(c.MistralKeys) > 0 ||
		c.GroqKey != "" ||
		len(c.GroqKeys) > 0 ||
		c.CohereKey != "" ||
		len(c.CohereKeys) > 0 ||
		len(c.RequestyKeys) > 0 ||
		len(c.CloudflareAITokens) > 0
}
