package llm

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
)

func TestGatewayRunSpecialistPromptAndResolveSlot(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id":"chatcmpl-test",
			"model":"gpt-4o-mini",
			"choices":[{"index":0,"message":{"role":"assistant","content":"{\"findings\":[]}"},"finish_reason":"stop"}],
			"usage":{"prompt_tokens":12,"completion_tokens":5,"total_tokens":17}
		}`))
	}))
	defer srv.Close()

	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("OPENROUTER_API_KEY", "")

	gw := NewGateway("", "", "", srv.URL)
	text, usage, modelName, err := gw.RunSpecialistPrompt(context.Background(), ReviewRequest{
		WorkspaceID:   uuid.New(),
		RepoNamespace: "acme/core",
		Model:         "test-configured-model",
		BaseURL:       srv.URL,
	}, "You are a code reviewer.", "Review diff")
	if err != nil {
		t.Fatalf("RunSpecialistPrompt failed: %v", err)
	}
	if text != `{"findings":[]}` {
		t.Fatalf("expected raw response text, got %q", text)
	}
	if usage.Total() != 17 || modelName != "test-configured-model" {
		t.Fatalf("unexpected usage=%+v model=%q", usage, modelName)
	}
}
