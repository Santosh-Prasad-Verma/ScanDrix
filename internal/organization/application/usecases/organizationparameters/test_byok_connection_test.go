package orgparamusecases

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestBYOKConnectionUseCaseProviderURLs(t *testing.T) {
	var capturedURL, capturedHeader string
	uc := NewTestBYOKConnectionUseCase().WithHTTPClient(&http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			capturedURL = r.URL.String()
			capturedHeader = r.Header.Get("api-key")
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(`{"ok":true}`)),
				Header:     make(http.Header),
			}, nil
		}),
	})

	geminiRes := uc.Execute(context.Background(), ByokTestInput{
		Provider: "google_gemini",
		APIKey:   "test-gemini-key",
	})
	if !geminiRes.Success {
		t.Fatalf("expected google_gemini probe success, got %+v", geminiRes)
	}
	if !strings.Contains(capturedURL, "generativelanguage.googleapis.com/v1beta/models") {
		t.Fatalf("expected Gemini API endpoint for google_gemini, got %s", capturedURL)
	}

	azureRes := uc.Execute(context.Background(), ByokTestInput{
		Provider: "azure_openai",
		APIKey:   "test-azure-key",
		BaseURL:  "https://example-resource.openai.azure.com",
		ModelID:  "gpt-4o",
	})
	if !azureRes.Success {
		t.Fatalf("expected azure_openai probe success, got %+v", azureRes)
	}
	if !strings.Contains(capturedURL, "/openai/deployments/gpt-4o/chat/completions?api-version=2024-02-01") {
		t.Fatalf("expected Azure OpenAI deployment endpoint, got %s", capturedURL)
	}
	if capturedHeader != "test-azure-key" {
		t.Fatalf("expected api-key header for azure_openai, got %q", capturedHeader)
	}
}
