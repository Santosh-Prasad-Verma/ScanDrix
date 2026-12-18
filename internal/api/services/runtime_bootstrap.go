package services

import (
	"fmt"
	"log/slog"

	"github.com/scandrix/backend/internal/config"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/llm"
	"github.com/scandrix/backend/internal/llm/byok"
	"github.com/scandrix/backend/internal/provenance/intoto"
)

// ValidateSecurityBootstrap enforces uniform startup cryptographic and signing key validation
// across cmd/api, cmd/server, and cmd/worker entrypoints (ARCH-002).
func ValidateSecurityBootstrap(cfg *config.Config) error {
	if cfg == nil {
		return fmt.Errorf("nil runtime config")
	}
	if err := database.ValidateStartupEncryption(cfg.Environment == config.EnvDevelopment); err != nil {
		return fmt.Errorf("integration encryption configuration error: %w", err)
	}
	if err := byok.ValidateEncryptionConfig(); err != nil {
		return fmt.Errorf("BYOK encryption configuration error: %w", err)
	}
	if err := intoto.ValidateDurableSigningConfig(string(cfg.Environment)); err != nil {
		return fmt.Errorf("provenance signing key configuration error: %w", err)
	}
	return nil
}

// BuildLLMGatewayFromConfig constructs the canonical multi-provider LLM gateway consistently
// across cmd/api, cmd/server, and cmd/worker so no entrypoint drops configured providers (ARCH-002).
func BuildLLMGatewayFromConfig(cfg *config.Config, extraOpts ...llm.GatewayOption) *llm.Gateway {
	if cfg == nil {
		return llm.NewGateway("", "", "", "", extraOpts...)
	}

	opts := make([]llm.GatewayOption, 0, 16+len(extraOpts))
	if cfg.OpenAIBaseURL != "" {
		opts = append(opts, llm.WithOpenAIBaseURL(cfg.OpenAIBaseURL))
	}
	opts = append(opts, llm.WithOpenAIModels(
		cfg.AIModelDefault,
		cfg.AIModelFallback,
		cfg.AIModelSecurity,
		cfg.AIModelLogic,
		cfg.AIModelTriage,
		cfg.AIModelThreatModel,
		cfg.AIModelArbiter,
		cfg.AIModelSynthesizer,
	))

	if len(cfg.OpenRouterAPIKeys) > 0 || cfg.OpenRouterAPIKey != "" {
		opts = append(opts,
			llm.WithOpenRouterKeys(append(append([]string{}, cfg.OpenRouterAPIKeys...), cfg.OpenRouterAPIKey)...),
			llm.WithOpenRouterModels(
				cfg.AIModelDefault,
				cfg.AIModelFallback,
				cfg.AIModelSecurity,
				cfg.AIModelLogic,
				cfg.AIModelTriage,
				cfg.AIModelThreatModel,
				cfg.AIModelArbiter,
				cfg.AIModelSynthesizer,
			),
		)
	}
	if cfg.NovitaAPIKey != "" {
		opts = append(opts, llm.WithNovita(cfg.NovitaAPIKey))
	}
	if len(cfg.MistralAPIKeys) > 0 || cfg.MistralAPIKey != "" {
		opts = append(opts, llm.WithMistralKeys(append(append([]string{}, cfg.MistralAPIKeys...), cfg.MistralAPIKey)...))
	}
	if len(cfg.GeminiAPIKeys) > 0 {
		opts = append(opts, llm.WithGeminiKeys(cfg.GeminiAPIKeys...))
	}
	if len(cfg.GroqAPIKeys) > 0 || cfg.GroqAPIKey != "" {
		opts = append(opts, llm.WithGroqKeys(append(append([]string{}, cfg.GroqAPIKeys...), cfg.GroqAPIKey)...))
	}
	if len(cfg.CohereAPIKeys) > 0 || cfg.CohereAPIKey != "" {
		opts = append(opts, llm.WithCohereKeys(append(append([]string{}, cfg.CohereAPIKeys...), cfg.CohereAPIKey)...))
	}
	if len(cfg.RequestyAPIKeys) > 0 || cfg.RequestyAPIKey != "" {
		opts = append(opts, llm.WithRequestyKeys(append(append([]string{}, cfg.RequestyAPIKeys...), cfg.RequestyAPIKey)...))
	}
	if len(cfg.CloudflareAIAPITokens) > 0 || cfg.CloudflareAIAPIToken != "" {
		opts = append(opts, llm.WithCloudflareAI(cfg.CloudflareAIAccountID, append(append([]string{}, cfg.CloudflareAIAPITokens...), cfg.CloudflareAIAPIToken)...))
	}
	if cfg.XAIAPIKey != "" {
		opts = append(opts, llm.WithXAI(cfg.XAIAPIKey))
	}
	if cfg.MiniMaxAPIKey != "" {
		opts = append(opts, llm.WithMiniMax(cfg.MiniMaxAPIKey))
	}
	if cfg.MoonshotAPIKey != "" {
		opts = append(opts, llm.WithMoonshot(cfg.MoonshotAPIKey))
	}
	if cfg.AlibabaAPIKey != "" {
		opts = append(opts, llm.WithAlibaba(cfg.AlibabaAPIKey))
	}
	if cfg.VLLMEndpoint != "" {
		opts = append(opts, llm.WithVLLM(cfg.VLLMEndpoint))
	}
	if cfg.BedrockToken != "" {
		opts = append(opts, llm.WithBedrock(cfg.BedrockRegion, cfg.BedrockToken))
	}
	if cfg.VertexToken != "" {
		opts = append(opts, llm.WithVertex(cfg.VertexProject, cfg.VertexLocation, cfg.VertexToken))
	}
	if cfg.NeonAIGatewayBaseURL != "" && cfg.NeonAIGatewayToken != "" {
		opts = append(opts, llm.WithNeonAIGateway(cfg.NeonAIGatewayBaseURL, cfg.NeonAIGatewayToken, cfg.NeonAIGatewayModel))
	}
	opts = append(opts, extraOpts...)

	slog.Info("Initialized LLM gateway provider chain",
		"default_model", cfg.AIModelDefault,
		"fallback_model", cfg.AIModelFallback,
		"security_model", cfg.AIModelSecurity,
	)
	return llm.NewGateway(cfg.AnthropicAPIKey, cfg.OpenAIAPIKey, cfg.GeminiAPIKey, cfg.LocalLLMEndpoint, opts...)
}
