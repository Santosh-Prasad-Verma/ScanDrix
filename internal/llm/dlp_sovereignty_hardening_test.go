package llm

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/llm/byok"
	"github.com/scandrix/backend/internal/llm/providers/kernel"
	"github.com/scandrix/backend/internal/llm/providers/openrouter"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRedactSecrets_PreservesJSONSchemaKeys(t *testing.T) {
	schemaAndData := `{"properties":{"api_key":{"type":"string"},"secret":{"type":"string"}},"api_key":"sk-live-secret99999","token":"ghp_1234567890123456789012"}`
	out := RedactSecrets(schemaAndData)
	assert.Contains(t, out, `"api_key":{"type":"string"}`)
	assert.Contains(t, out, `"secret":{"type":"string"}`)
	assert.NotContains(t, out, "sk-live-secret99999")
	assert.NotContains(t, out, "ghp_1234567890123456789012")
}

func TestEngineAndReviewCall_RedactSecretsBeforeEgress(t *testing.T) {
	var sentBodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		sentBodies = append(sentBodies, string(raw))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"ok\":true}"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":2,"total_tokens":7}}`))
	}))
	defer srv.Close()

	eng := NewEngine()
	slot := byok.NormalizedModel{
		Provider: byok.ProviderOpenAICompatible,
		Model:    "gpt-4o",
		APIKey:   "sk-slot-test",
		BaseURL:  srv.URL,
	}

	rawSecrets := []string{
		"sk-ant-api03-verysecretvalue12345",
		"AKIAIOSFODNN7EXAMPLEKEY",
		"ghp_abcdefghijklmnopqrstuvwxyz1234",
		"Bearer super-secret-jwt-token",
	}
	secretPayload := strings.Join(rawSecrets, " | ")

	var dst struct {
		Ok bool `json:"ok"`
	}
	_, err := eng.RunStructured(context.Background(), slot, []kernel.ChatMessage{
		{Role: "system", Content: "Return JSON matching schema."},
		{Role: "user", Content: "Audit code:\n" + secretPayload},
	}, map[string]any{
		"type": "object",
		"properties": map[string]any{
			"ok":      map[string]any{"type": "boolean"},
			"api_key": map[string]any{"type": "string"},
		},
		"required": []string{"ok"},
	}, &dst)
	require.NoError(t, err)
	require.True(t, dst.Ok)

	_, err = RunTextReviewCall(context.Background(), TextReviewCallParams{
		BaseReviewCallParams: BaseReviewCallParams{
			Slot:    &slot,
			System:  "Helper",
			User:    "Leaked env:\n" + secretPayload,
			RunName: "test-dlp",
		},
	})
	require.NoError(t, err)

	require.Len(t, sentBodies, 2)
	for i, body := range sentBodies {
		for _, sec := range rawSecrets {
			assert.NotContains(t, body, sec, "request %d leaked secret %q on wire", i, sec)
		}
		assert.Contains(t, body, "[redacted]")
	}
	// Structured JSON schema property definition for api_key must remain intact.
	assert.Contains(t, sentBodies[0], `"api_key"`)
}

func TestOpenRouterWire_EmitsZeroRetentionProviderRouting(t *testing.T) {
	var capturedBody map[string]any
	client := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &capturedBody)
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(`{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]}`)),
				Header:     make(http.Header),
			}, nil
		}),
	}

	mod := openrouter.New(openrouter.WithHTTPClient(client))
	_, err := mod.Execute(context.Background(), byok.NormalizedModel{
		Provider: byok.ProviderOpenRouter,
		Model:    "anthropic/claude-sonnet-4",
		APIKey:   "or-key",
	}, kernel.ExecutionRequest{
		Messages:      []kernel.ChatMessage{{Role: "user", Content: "hi"}},
		ZeroRetention: true,
	})
	require.NoError(t, err)

	prov, ok := capturedBody["provider"].(map[string]any)
	require.True(t, ok, "expected provider routing object in OpenRouter wire request")
	assert.Equal(t, "deny", prov["data_collection"])
	assert.Equal(t, true, prov["zdr"])
}

func TestSovereignty_RejectsExcludedAndCleartextOpenAICompatibleForZDR(t *testing.T) {
	pol := &SovereigntyPolicy{ZeroDiffRetention: true}

	for _, url := range []string{
		"https://api.deepseek.com/v1",
		"https://api.groq.com/openai/v1",
		"http://public.vllm.example.com/v1",
	} {
		err := EnforceSovereigntyPolicy(&byok.NormalizedModel{
			Provider: byok.ProviderOpenAICompatible,
			Model:    "model",
			APIKey:   "key",
			BaseURL:  url,
		}, pol)
		require.Error(t, err, "expected %s to fail ZeroDiffRetention check", url)
	}

	for _, allowedURL := range []string{
		"http://127.0.0.1:8080/v1",
		"https://vllm.internal.company/v1",
	} {
		err := EnforceSovereigntyPolicy(&byok.NormalizedModel{
			Provider: byok.ProviderOpenAICompatible,
			Model:    "model",
			APIKey:   "key",
			BaseURL:  allowedURL,
		}, pol)
		require.NoError(t, err, "expected %s to satisfy ZeroDiffRetention", allowedURL)
	}
}

func TestGenerateChatResponseWithPolicy_EnforcesSovereigntyAndRedactsSecrets(t *testing.T) {
	gw := NewGateway("", "sk-public-openai", "", "")
	_, err := gw.GenerateChatResponseWithPolicy(
		context.Background(),
		uuid.New(),
		&SovereigntyPolicy{Region: "eu-central-1", StrictGDPR: true, PrivateVPCOnly: true},
		"",
		"sys",
		nil,
		"hello",
	)
	require.Error(t, err)
	assert.Contains(t, strings.ToLower(err.Error()), "sovereignty")

	var wiredBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		wiredBody = string(raw)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"safe reply"},"finish_reason":"stop"}]}`))
	}))
	defer srv.Close()

	gwLocal := NewGateway("", "sk-test", "", "", WithOpenAIBaseURL(srv.URL))
	reply, err := gwLocal.GenerateChatResponseWithPolicy(
		context.Background(),
		uuid.New(),
		&SovereigntyPolicy{ZeroDiffRetention: true},
		"gpt-4o-mini",
		"You are helpful.",
		nil,
		"token=sk-leaksecret123456",
	)
	require.NoError(t, err)
	assert.Equal(t, "safe reply", reply)
	assert.NotContains(t, wiredBody, "sk-leaksecret123456")
	assert.Contains(t, wiredBody, "[redacted]")
}
