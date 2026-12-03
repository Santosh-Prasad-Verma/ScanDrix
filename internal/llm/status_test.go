// ═══════════════════════════════════════════════════════════════
// ScanDrix AI - Enterprise Code Review Platform
// Copyright (c) 2026 ScanDrix AI.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).
// ═══════════════════════════════════════════════════════════════

package llm_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/scandrix/backend/internal/llm"
	"github.com/scandrix/backend/internal/llm/byok"
	_ "github.com/scandrix/backend/internal/llm/providers/all"
)

func TestDescribeLLMConfigStatus_ConfiguredBYOK(t *testing.T) {
	cfg := &byok.BYOKConfig{
		Version: 2,
		Credentials: []byok.BYOKCredential{
			{
				ID:       "cred-1",
				Provider: "openai",
				APIKey:   "enc-api-key-test",
			},
		},
		Models: []byok.BYOKModelConfig{
			{
				ID:           "model-1",
				CredentialID: "cred-1",
				Model:        "gpt-5",
			},
		},
		Routing: byok.BYOKRouting{
			DefaultModelID: "model-1",
		},
	}

	status := llm.DescribeLLMConfigStatus(cfg)
	if status.Source != llm.SourceBYOK {
		t.Errorf("expected source to be byok, got %s", status.Source)
	}
	if !status.BYOK.Configured {
		t.Errorf("expected BYOK.Configured to be true")
	}
	if status.BYOK.Model != "gpt-5" {
		t.Errorf("expected BYOK.Model to be gpt-5, got %s", status.BYOK.Model)
	}
	if len(status.Models) != 1 {
		t.Fatalf("expected 1 model status, got %d", len(status.Models))
	}
	if !status.Models[0].Resolvable {
		t.Errorf("expected model-1 to be resolvable")
	}
}

func TestIsBYOKSlotConfigured(t *testing.T) {
	if llm.IsBYOKSlotConfigured(nil) {
		t.Errorf("expected false for nil slot")
	}

	openaiSlot := &byok.NormalizedModel{
		Provider: byok.ProviderOpenAI,
		APIKey:   "sk-test",
	}
	if !llm.IsBYOKSlotConfigured(openaiSlot) {
		t.Errorf("expected true for OpenAI slot with API key")
	}

	bedrockSlot := &byok.NormalizedModel{
		Provider:       byok.ProviderAmazonBedrock,
		AWSBearerToken: "token-test",
	}
	if !llm.IsBYOKSlotConfigured(bedrockSlot) {
		t.Errorf("expected true for Bedrock slot with Bearer token")
	}

	emptySlot := &byok.NormalizedModel{
		Provider: byok.ProviderAnthropic,
	}
	if llm.IsBYOKSlotConfigured(emptySlot) {
		t.Errorf("expected false for slot with no auth")
	}
}

func TestDescribeLLMConfigStatus_EnvInferenceAndVertexLocation(t *testing.T) {
	clearEnv := func() {
		for _, k := range []string{
			"ANTHROPIC_API_KEY", "API_ANTHROPIC_API_KEY",
			"OPENAI_API_KEY", "API_OPEN_AI_API_KEY",
			"GEMINI_API_KEY", "API_GOOGLE_AI_API_KEY", "GOOGLE_GENERATIVE_AI_API_KEY",
			"VERTEX_ACCESS_TOKEN", "API_VERTEX_AI_API_KEY",
			"VERTEX_LOCATION", "API_VERTEX_AI_LOCATION",
			"VERTEX_PROJECT_ID", "GOOGLE_CLOUD_PROJECT", "GCLOUD_PROJECT",
			"BEDROCK_BEARER_TOKEN", "API_BEDROCK_BEARER_TOKEN",
			"OPENROUTER_API_KEY", "API_OPEN_ROUTER_API_KEY",
			"NOVITA_API_KEY", "API_NOVITA_AI_API_KEY",
			"MOONSHOT_API_KEY", "API_MOONSHOT_API_KEY",
			"ZAI_API_KEY", "API_ZAI_API_KEY",
			"AZURE_OPENAI_API_KEY", "API_AZURE_OPENAI_API_KEY",
			"AZURE_OPENAI_ENDPOINT", "API_AZURE_OPENAI_ENDPOINT",
			"FIREWORKS_API_KEY", "API_FIREWORKS_API_KEY",
			"MISTRAL_API_KEY", "API_MISTRAL_API_KEY",
			"GROQ_API_KEY", "API_GROQ_API_KEY",
			"COHERE_API_KEY", "API_COHERE_API_KEY",
			"OPENAI_BASE_URL", "API_OPENAI_FORCE_BASE_URL",
			"API_LLM_PROVIDER_MODEL", "AI_MODEL_DEFAULT", "SCANDRIX_DEFAULT_MODEL",
			"API_LLM_PROVIDER", "AI_PROVIDER_DEFAULT", "SCANDRIX_DEFAULT_PROVIDER",
		} {
			t.Setenv(k, "")
		}
	}

	t.Run("infers openrouter from endpoint and suppresses unused vertex location", func(t *testing.T) {
		clearEnv()
		t.Setenv("OPENAI_API_KEY", "sk-or-v1-test")
		t.Setenv("OPENAI_BASE_URL", "https://openrouter.ai/api/v1")
		t.Setenv("API_LLM_PROVIDER_MODEL", "nvidia/nemotron-3-ultra-550b-a55b:free")
		t.Setenv("VERTEX_LOCATION", "us-central1")

		status := llm.DescribeLLMConfigStatus(nil)
		if !status.Env.Configured {
			t.Fatalf("expected env to be configured")
		}
		if status.Env.ProviderID != "open_router" {
			t.Errorf("expected ProviderID open_router, got %q", status.Env.ProviderID)
		}
		if status.Env.ProviderSource != "inferred" {
			t.Errorf("expected ProviderSource inferred, got %q", status.Env.ProviderSource)
		}
		if status.Env.BaseURL != "https://openrouter.ai/api/v1" {
			t.Errorf("expected BaseURL https://openrouter.ai/api/v1, got %q", status.Env.BaseURL)
		}
		if status.Env.VertexLocation != "" {
			t.Errorf("expected VertexLocation omitted for OpenRouter, got %q", status.Env.VertexLocation)
		}
	})

	t.Run("preserves vertex location when google_vertex is active", func(t *testing.T) {
		clearEnv()
		t.Setenv("VERTEX_ACCESS_TOKEN", "ya29.test")
		t.Setenv("VERTEX_LOCATION", "us-central1")
		t.Setenv("API_LLM_PROVIDER_MODEL", "gemini-2.5-pro")

		status := llm.DescribeLLMConfigStatus(nil)
		if status.Env.ProviderID != "google_vertex" {
			t.Errorf("expected google_vertex, got %q", status.Env.ProviderID)
		}
		if status.Env.VertexLocation != "us-central1" {
			t.Errorf("expected VertexLocation us-central1, got %q", status.Env.VertexLocation)
		}
	})

	t.Run("serializes empty models as empty JSON array instead of null", func(t *testing.T) {
		clearEnv()
		status := llm.DescribeLLMConfigStatus(&byok.BYOKConfig{})
		if status.Models == nil {
			t.Fatalf("expected non-nil Models slice")
		}
		raw, err := json.Marshal(status)
		if err != nil {
			t.Fatalf("marshal failed: %v", err)
		}
		if !strings.Contains(string(raw), `"models":[]`) {
			t.Fatalf("expected \"models\":[] in JSON, got %s", string(raw))
		}
	})

	t.Run("prefers mistral-first managed chain over inferred openrouter default when MISTRAL_API_KEY is set", func(t *testing.T) {
		clearEnv()
		t.Setenv("TRIAL_PRIMARY_MODEL", "")
		t.Setenv("DEEPSEEK_API_KEY", "")
		t.Setenv("API_DEEPSEEK_API_KEY", "")
		t.Setenv("MISTRAL_API_KEY", "mistral-test-key")
		t.Setenv("GEMINI_API_KEY", "gemini-test-key")
		t.Setenv("GROQ_API_KEY", "groq-test-key")
		t.Setenv("OPENROUTER_API_KEY", "sk-or-v1-test")
		t.Setenv("OPENAI_BASE_URL", "https://openrouter.ai/api/v1")
		t.Setenv("API_LLM_PROVIDER_MODEL", "nvidia/nemotron-3-ultra-550b-a55b:free")

		for _, status := range []llm.LLMConfigStatus{
			llm.DescribeLLMConfigStatus(nil),
			llm.DescribeLLMConfigStatusForWorkspace(nil, true),
		} {
			if !status.Env.Configured {
				t.Fatalf("expected env to be configured")
			}
			if status.Env.Model != byok.DefaultMistralTrialModel {
				t.Errorf("expected primary model %q, got %q", byok.DefaultMistralTrialModel, status.Env.Model)
			}
			if status.Env.ProviderID != "mistral" {
				t.Errorf("expected ProviderID mistral, got %q", status.Env.ProviderID)
			}
			if status.Env.ProviderSource != "managed_chain" {
				t.Errorf("expected ProviderSource managed_chain, got %q", status.Env.ProviderSource)
			}
			if status.Env.BaseURL != "https://api.mistral.ai/v1" {
				t.Errorf("expected BaseURL https://api.mistral.ai/v1, got %q", status.Env.BaseURL)
			}
			if len(status.Env.FallbackModels) == 0 {
				t.Fatalf("expected non-empty FallbackModels, got %+v", status.Env.FallbackModels)
			}
		}
	})

	t.Run("respects explicit API_LLM_PROVIDER override while reporting managed fallbackModels", func(t *testing.T) {
		clearEnv()
		t.Setenv("TRIAL_PRIMARY_MODEL", "")
		t.Setenv("MISTRAL_API_KEY", "mistral-test-key")
		t.Setenv("OPENROUTER_API_KEY", "sk-or-v1-test")
		t.Setenv("OPENAI_BASE_URL", "https://openrouter.ai/api/v1")
		t.Setenv("API_LLM_PROVIDER_MODEL", "nvidia/nemotron-3-ultra-550b-a55b:free")
		t.Setenv("API_LLM_PROVIDER", "open_router")

		status := llm.DescribeLLMConfigStatus(nil)
		if status.Env.ProviderID != "open_router" {
			t.Errorf("expected explicit ProviderID open_router, got %q", status.Env.ProviderID)
		}
		if status.Env.ProviderSource != "declared" {
			t.Errorf("expected ProviderSource declared, got %q", status.Env.ProviderSource)
		}
		if len(status.Env.FallbackModels) == 0 {
			t.Errorf("expected fallback models populated alongside declared provider, got nil/empty")
		}
	})
}
