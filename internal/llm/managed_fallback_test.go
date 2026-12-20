package llm

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/llm/byok"
)

func TestManagedCandidateChainPrioritizesMistralAndFallsBackOn429AndQuota(t *testing.T) {
	t.Setenv("MISTRAL_API_KEY", "test-mistral-key")
	t.Setenv("GEMINI_API_KEY", "test-gemini-key")
	t.Setenv("GROQ_API_KEY", "test-groq-key")
	t.Setenv("OPENROUTER_API_KEY", "test-openrouter-key")
	t.Setenv("OPENAI_API_KEY", "sk-proj-test-openai-key")
	t.Setenv("DEEPSEEK_API_KEY", "test-deepseek-key")
	t.Setenv("COHERE_API_KEY", "test-cohere-key")
	t.Setenv("API_LLM_PROVIDER_MODEL", "nvidia/nemotron-3-ultra-550b-a55b:free")
	t.Setenv("OPENAI_BASE_URL", "https://openrouter.ai/api/v1")
	t.Setenv("API_OPENAI_FORCE_BASE_URL", "https://openrouter.ai/api/v1")

	gw := NewGateway("", "", "", "")
	candidates, err := gw.ResolveReviewSlotCandidates(ReviewRequest{
		WorkspaceID: uuid.New(),
		IsTrial:     true,
	})
	if err != nil {
		t.Fatalf("ResolveReviewSlotCandidates failed: %v", err)
	}
	if len(candidates) < 4 {
		t.Fatalf("expected multi-provider fallback chain, got %d candidates", len(candidates))
	}
	if candidates[0].Model != byok.DefaultMistralTrialModel {
		t.Fatalf("expected trial review to try Mistral first (%q), got %q", byok.DefaultMistralTrialModel, candidates[0].Model)
	}
	if candidates[0].BaseURL != "https://api.mistral.ai/v1" {
		t.Fatalf("expected Mistral endpoint, got %q", candidates[0].BaseURL)
	}

	// OpenAI direct key must remain on https://api.openai.com/v1 rather than OpenRouter URL
	foundOpenAI := false
	for _, c := range candidates {
		if c.Model == "gpt-4o-mini" {
			foundOpenAI = true
			if c.BaseURL != "https://api.openai.com/v1" {
				t.Fatalf("expected direct OpenAI baseURL, got %q", c.BaseURL)
			}
		}
	}
	if !foundOpenAI {
		t.Fatalf("expected gpt-4o-mini backup candidate in chain")
	}

	// Verify ShouldCascadeCandidate accepts BOTH RateLimit (429) and QuotaExceeded (402)
	err429 := ClassifyLLMError(httpErrorStub(429, "rate limit exceeded"), http.StatusTooManyRequests)
	if !ShouldCascadeCandidate(err429) {
		t.Fatalf("expected ShouldCascadeCandidate(429) = true")
	}
	err402 := ClassifyLLMError(httpErrorStub(402, "quota exceeded"), http.StatusPaymentRequired)
	if !ShouldCascadeCandidate(err402) {
		t.Fatalf("expected ShouldCascadeCandidate(402) = true")
	}
}

func httpErrorStub(code int, msg string) error {
	return &struct {
		error
		status int
	}{error: errors.New(msg), status: code}
}

func TestExecuteWithCandidateFallback_CascadesOn429AndQuota(t *testing.T) {
	var mistralCalls int32
	mistralSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&mistralCalls, 1)
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"rate limit reached (429)"}}`))
	}))
	defer mistralSrv.Close()

	var secondaryCalls int32
	secondarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&secondaryCalls, 1)
		if n == 1 {
			w.WriteHeader(http.StatusPaymentRequired)
			_, _ = w.Write([]byte(`{"error":{"message":"insufficient_quota exceeded"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"ok","model":"fallback-model","choices":[{"index":0,"message":{"role":"assistant","content":"{\"findings\":[]}"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":4,"total_tokens":14}}`))
	}))
	defer secondarySrv.Close()

	candidates := []*byok.NormalizedModel{
		{Provider: byok.ProviderOpenAICompatible, Model: "mistral-large-latest", APIKey: "k1", BaseURL: mistralSrv.URL},
		{Provider: byok.ProviderOpenAICompatible, Model: "groq-backup", APIKey: "k2", BaseURL: secondarySrv.URL},
		{Provider: byok.ProviderOpenAICompatible, Model: "openrouter-backup", APIKey: "k3", BaseURL: secondarySrv.URL},
	}

	res, used, err := executeWithCandidateFallback(context.Background(), candidates, nil, "test-cascade", func(ctx context.Context, slot *byok.NormalizedModel) (*ReviewCallResult, error) {
		return RunTextReviewCall(ctx, TextReviewCallParams{
			BaseReviewCallParams: BaseReviewCallParams{
				Slot:        slot,
				System:      "sys",
				User:        "usr",
				RunName:     "test",
				Sovereignty: nil,
			},
		})
	})
	if err != nil {
		t.Fatalf("expected cascade across 429 and quota exceeded to succeed, got err=%v", err)
	}
	if atomic.LoadInt32(&mistralCalls) == 0 || atomic.LoadInt32(&secondaryCalls) != 2 {
		t.Fatalf("expected mistral attempt + 2 backup attempts (quota then success), got mistral=%d secondary=%d", mistralCalls, secondaryCalls)
	}
	if used == nil || used.Model != "openrouter-backup" {
		t.Fatalf("expected third candidate openrouter-backup to succeed, got %+v", used)
	}
	if res.Text != `{"findings":[]}` {
		t.Fatalf("unexpected response text %q", res.Text)
	}
}

func TestResolveReviewSlotCandidates_RequireBYOKBlocksManagedKeys(t *testing.T) {
	t.Setenv("MISTRAL_API_KEY", "managed-mistral-key")
	t.Setenv("GEMINI_API_KEY", "managed-gemini-key")

	gw := NewGateway("", "", "", "")
	if _, err := gw.ResolveReviewSlotCandidates(ReviewRequest{
		WorkspaceID: uuid.New(),
		IsTrial:     false,
		RequireBYOK: true,
	}); err == nil {
		t.Fatalf("expected RequireBYOK without customer BYOK credentials to reject managed fallback keys")
	}

	candidates, err := gw.ResolveReviewSlotCandidates(ReviewRequest{
		WorkspaceID:   uuid.New(),
		IsTrial:       false,
		RequireBYOK:   true,
		BYOKGeminiKey: "customer-gemini-key",
	})
	if err != nil {
		t.Fatalf("expected RequireBYOK with customer BYOK key to succeed, got %v", err)
	}
	if len(candidates) == 0 || candidates[0].APIKey != "customer-gemini-key" {
		t.Fatalf("expected customer Gemini slot, got %+v", candidates)
	}

	v2Cfg := &byok.BYOKConfig{
		Version: 2,
		Credentials: []byok.BYOKCredential{
			{ID: "cred-1", Provider: string(byok.ProviderOpenAI), APIKey: "sk-cust-v2"},
		},
		Models: []byok.BYOKModelConfig{
			{ID: "slot-1", CredentialID: "cred-1", Model: "gpt-4o"},
		},
		Routing: byok.BYOKRouting{
			DefaultModelID: "slot-1",
		},
	}
	v2Candidates, err := gw.ResolveReviewSlotCandidates(ReviewRequest{
		WorkspaceID: uuid.New(),
		IsTrial:     false,
		RequireBYOK: true,
		BYOKConfig:  v2Cfg,
	})
	if err != nil {
		t.Fatalf("expected RequireBYOK with BYOKConfig to succeed, got %v", err)
	}
	if len(v2Candidates) == 0 || v2Candidates[0].APIKey != "sk-cust-v2" {
		t.Fatalf("expected customer BYOKConfig slot, got %+v", v2Candidates)
	}
}

func TestResolveReviewSlotCandidates_UndecryptableBYOKDoesNotFallbackToManaged(t *testing.T) {
	t.Setenv("ENVIRONMENT", "production")
	t.Setenv("OPENROUTER_API_KEY", "managed-openrouter-must-not-run")
	t.Setenv("AI_MODEL_DEFAULT", "nvidia/nemotron-3-ultra-550b-a55b:free")
	t.Setenv("KMS_MASTER_KEY", "primary-kms-key-does-not-match-ciphertext")
	t.Setenv("SCANDRIX_ENCRYPTION_KEY", "")
	t.Setenv("SCANDRIX_MASTER_ENCRYPTION_KEY", "")
	t.Setenv("INTEGRATION_ENCRYPTION_KEY", "")

	gw := NewGateway("", "", "", "")
	cfg := &byok.BYOKConfig{
		Version: 2,
		Credentials: []byok.BYOKCredential{
			{ID: "cred-bad", Provider: string(byok.ProviderGoogleGemini), APIKey: "dGhpcy1pcy1hbi11bmRlY3J5cHRhYmxlLWFlcy1nY20tYmxvYi1mb3ItdGVzdGluZy1vbmx5LTEyMzQ1Njc4OTA="},
		},
		Models: []byok.BYOKModelConfig{
			{ID: "slot-1", CredentialID: "cred-bad", Model: "gemini-4-hydrogen"},
		},
		Routing: byok.BYOKRouting{
			DefaultModelID: "slot-1",
		},
	}

	candidates, err := gw.ResolveReviewSlotCandidates(ReviewRequest{
		WorkspaceID: uuid.New(),
		IsTrial:     false,
		RequireBYOK: false,
		BYOKConfig:  cfg,
	})
	if err == nil {
		t.Fatalf("expected error when customer BYOK key cannot be decrypted, got candidates=%+v", candidates)
	}
	if len(candidates) != 0 {
		t.Fatalf("expected zero managed fallback candidates, got %+v", candidates)
	}
}
