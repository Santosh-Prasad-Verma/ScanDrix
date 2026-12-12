// Copyright (c) 2026 ScanDrix AI.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).

package gemini

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/scandrix/backend/internal/llm/byok"
	"github.com/scandrix/backend/internal/llm/providers/kernel"
)

func TestGeminiModuleExecution(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-goog-api-key") != "test-gemini-key" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}

		resp := geminiGenerateResponseWire{
			Candidates: []struct {
				Content struct {
					Parts []geminiPartWire `json:"parts"`
					Role  string           `json:"role"`
				} `json:"content"`
				FinishReason string `json:"finishReason"`
			}{
				{
					Content: struct {
						Parts []geminiPartWire `json:"parts"`
						Role  string           `json:"role"`
					}{
						Parts: []geminiPartWire{
							{Text: "Gemini review from ScanDrix"},
						},
						Role: "model",
					},
					FinishReason: "STOP",
				},
			},
		}
		resp.UsageMetadata.PromptTokenCount = 12
		resp.UsageMetadata.CandidatesTokenCount = 7
		resp.UsageMetadata.TotalTokenCount = 19

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()

	mod := New(WithHTTPClient(server.Client()))
	cfg := byok.NormalizedModel{
		Provider: "google-gemini",
		Model:    "gemini-2.5-pro",
		APIKey:   "test-gemini-key",
		BaseURL:  server.URL,
	}

	req := kernel.ExecutionRequest{
		Messages: []kernel.ChatMessage{
			{Role: "user", Content: "review this code"},
		},
	}

	res, err := mod.Execute(context.Background(), cfg, req)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if res.Text != "Gemini review from ScanDrix" {
		t.Fatalf("expected 'Gemini review from ScanDrix', got %s", res.Text)
	}

	if res.Usage.TotalTokens != 19 {
		t.Fatalf("expected 19 total tokens, got %d", res.Usage.TotalTokens)
	}
}

func TestGeminiModuleStripsThoughtPartsAndRecognizesGemini4(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resp := geminiGenerateResponseWire{
			Candidates: []struct {
				Content struct {
					Parts []geminiPartWire `json:"parts"`
					Role  string           `json:"role"`
				} `json:"content"`
				FinishReason string `json:"finishReason"`
			}{
				{
					Content: struct {
						Parts []geminiPartWire `json:"parts"`
						Role  string           `json:"role"`
					}{
						Parts: []geminiPartWire{
							{Text: "internal chain of thought", Thought: true},
							{Text: `{"ok":true}`},
						},
						Role: "model",
					},
					FinishReason: "STOP",
				},
			},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()

	mod := New(WithHTTPClient(server.Client()))
	caps := mod.Capabilities("gemini-4-hydrogen")
	if !caps.SupportsReasoning || caps.MaxInputTokens != 1_048_576 {
		t.Fatalf("expected gemini-4-hydrogen reasoning + 1M context, got %+v", caps)
	}

	res, err := mod.Execute(context.Background(), byok.NormalizedModel{
		Provider: byok.ProviderGoogleGemini,
		Model:    "gemini-4-hydrogen",
		APIKey:   "test-gemini-key",
		BaseURL:  server.URL,
	}, kernel.ExecutionRequest{
		Messages: []kernel.ChatMessage{{Role: "user", Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.Text != `{"ok":true}` {
		t.Fatalf("expected thought part stripped, got %q", res.Text)
	}
}

func TestGeminiModelListingFiltersNonGenerateContentModels(t *testing.T) {
	mod := New()
	listing := mod.ModelListing("google_gemini")
	if listing == nil || listing.Parse == nil {
		t.Fatal("expected google_gemini HTTP model listing parser")
	}

	payload := []byte(`{
		"models": [
			{"name": "models/gemini-2.5-flash", "supportedGenerationMethods": ["generateContent", "countTokens"]},
			{"name": "models/gemini-embedding-001", "supportedGenerationMethods": ["embedContent"]},
			{"name": "models/gemini-2.0-flash-live-001", "supportedGenerationMethods": ["bidiGenerateContent"]},
			{"name": "models/gemini-legacy-no-methods"}
		]
	}`)

	models, err := listing.Parse(payload)
	if err != nil {
		t.Fatalf("unexpected parse error: %v", err)
	}
	if len(models) != 2 {
		t.Fatalf("expected 2 generateContent/legacy models, got %d (%+v)", len(models), models)
	}
	if models[0].ID != "gemini-2.5-flash" || models[1].ID != "gemini-legacy-no-methods" {
		t.Fatalf("unexpected parsed model IDs: %+v", models)
	}
}
