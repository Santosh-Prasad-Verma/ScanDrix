package review

import (
	"os"
	"testing"
)

// TestMain makes this package hermetic with respect to LLM credentials.
//
// The gateway treats a configured base URL as an override only when no
// OPENAI_BASE_URL is present in the environment:
//
//	if g.localEndpoint != "" && env.OpenAIBaseURL == "" {
//	    env.OpenAIBaseURL = g.localEndpoint
//	}
//
// So a developer with real provider credentials in their shell or .env caused
// these tests to ignore their httptest mock and issue live API calls against a
// paid provider. That is slow, non-deterministic, costs money, and in CI can
// leak a real key to a third party.
//
// Clearing the variables here keeps every test in this package on its mock
// server. Tests that genuinely need a provider must opt in explicitly.
func TestMain(m *testing.M) {
	// Provider keys and endpoints. Empty values stop the gateway from
	// selecting a real backend.
	for _, key := range []string{
		"OPENAI_API_KEY", "OPENAI_BASE_URL", "OPENAI_ORGANIZATION",
		"API_OPEN_AI_API_KEY", "API_OPENAI_API_KEY", "API_OPENAI_FORCE_BASE_URL", "API_OPEN_ROUTER_API_KEY", "API_OPENROUTER_API_KEY", "OPENROUTER_API_KEY", "OPENROUTER_API_KEYS",
		"ANTHROPIC_API_KEY", "API_ANTHROPIC_API_KEY",
		"GEMINI_API_KEY", "GEMINI_API_KEYS", "GOOGLE_API_KEY", "GOOGLE_GENERATIVE_AI_API_KEY", "API_GOOGLE_AI_API_KEY", "API_VERTEX_AI_API_KEY", "GOOGLE_CLOUD_PROJECT", "GCLOUD_PROJECT",
		"MISTRAL_API_KEY", "MISTRAL_API_KEYS", "API_MISTRAL_API_KEY", "API_MISTRAL_BASE_URL",
		"GROQ_API_KEY", "GROQ_API_KEYS", "API_GROQ_API_KEY",
		"COHERE_API_KEY", "COHERE_API_KEYS", "API_COHERE_API_KEY",
		"REQUESTY_API_KEY", "REQUESTY_API_KEYS",
		"CLOUDFLARE_AI_API_TOKEN", "CLOUDFLARE_AI_API_TOKENS", "CLOUDFLARE_AI_ACCOUNT_ID", "CLOUDFLARE_ACCOUNT_ID",
		"NEON_AI_GATEWAY_TOKEN", "NEON_AI_GATEWAY_BASE_URL",
		"NVIDIA_API_KEY", "API_NVIDIA_API_KEY",
		"BEDROCK_BEARER_TOKEN", "BEDROCK_REGION", "AWS_BEARER_TOKEN_BEDROCK",
		"AZURE_OPENAI_API_KEY", "AZURE_OPENAI_ENDPOINT",
		"DEEPSEEK_API_KEY", "API_DEEPSEEK_API_KEY", "API_DEEPSEEK_BASE_URL",
		"FIREWORKS_API_KEY", "FIREWORKS_API_KEYS", "API_FIREWORKS_API_KEY", "API_FIREWORKS_BASE_URL",
		"MOONSHOT_API_KEY", "API_MOONSHOT_API_KEY",
		"NOVITA_API_KEY", "API_NOVITA_AI_API_KEY",
		"ZAI_API_KEY", "API_ZAI_API_KEY", "XAI_API_KEY", "API_XAI_API_KEY", "MINIMAX_API_KEY", "ALIBABA_API_KEY",
		"API_LLM_PROVIDER_MODEL", "AI_LLM_FALLBACK_CHAIN",
		// Keep package tests hermetic against .env runtime feature toggles loaded via database.init().
		"SCANDRIX_AGENTCORE_REVIEW_ENABLED", "SCANDRIX_FEATURE_AGENTIC_REVIEW", "SCANDRIX_AGENTCORE_ENABLE_VERIFIER",
		"SCANDRIX_BEHAVIOR_LLM_ENABLED", "SCANDRIX_FEATURE_BEHAVIOR_LLM",
		"SCANDRIX_FEATURE_MULTI_AGENT_REVIEW", "API_AGENT_REVIEW_ENABLED",
	} {
		_ = os.Setenv(key, "")
	}

	os.Exit(m.Run())
}
