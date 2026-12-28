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
	var capturedURL, capturedHeader, capturedGeminiHeader string
	uc := NewTestBYOKConnectionUseCase().WithHTTPClient(&http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			capturedURL = r.URL.String()
			capturedHeader = r.Header.Get("api-key")
			capturedGeminiHeader = r.Header.Get("x-goog-api-key")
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
	if strings.Contains(capturedURL, "test-gemini-key") || strings.Contains(capturedURL, "key=") {
		t.Fatalf("Gemini API key must never be sent in URL query string: %s", capturedURL)
	}
	if capturedGeminiHeader != "test-gemini-key" {
		t.Fatalf("expected x-goog-api-key header for google_gemini, got %q", capturedGeminiHeader)
	}

	azureRes := uc.Execute(context.Background(), ByokTestInput{
		Provider: "azure_openai",
		APIKey:   "test-azure-key",
		BaseURL:  "https://example-resource.openai.azure.com.invalid",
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

func TestBYOKConnectionUseCaseGeminiModelNormalizationAndErrors(t *testing.T) {
	var capturedURL string
	var statusCode int
	var respBody string
	uc := NewTestBYOKConnectionUseCase().WithHTTPClient(&http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			capturedURL = r.URL.String()
			return &http.Response{
				StatusCode: statusCode,
				Body:       io.NopCloser(strings.NewReader(respBody)),
				Header:     make(http.Header),
			}, nil
		}),
	})

	statusCode = http.StatusOK
	respBody = `{"candidates":[{"content":{"parts":[{"text":"pong"}]}}]}`
	okRes := uc.Execute(context.Background(), ByokTestInput{
		Provider: "google_gemini",
		APIKey:   "AIza-test",
		ModelID:  "models/gemini-2.5-flash",
	})
	if !okRes.Success {
		t.Fatalf("expected gemini probe success, got %+v", okRes)
	}
	if capturedURL != "https://generativelanguage.googleapis.com/v1beta/models/gemini-2.5-flash:generateContent" {
		t.Fatalf("expected normalized gemini URL without double models/ prefix, got %q", capturedURL)
	}

	statusCode = http.StatusBadRequest
	respBody = `{"error":{"code":400,"message":"API key not valid. Please pass a valid API key.","status":"INVALID_ARGUMENT"}}`
	errRes := uc.Execute(context.Background(), ByokTestInput{
		Provider: "google_gemini",
		APIKey:   "AIza-invalid",
		ModelID:  "google_gemini:gemini-2.5-flash",
	})
	if errRes.Success || errRes.Code != "bad_request" || errRes.HTTPStatus != 400 {
		t.Fatalf("expected bad_request with HTTP 400, got %+v", errRes)
	}
	if errRes.ProviderMessage != "API key not valid. Please pass a valid API key." {
		t.Fatalf("expected extracted concise Google error message, got %q", errRes.ProviderMessage)
	}

	statusCode = http.StatusPaymentRequired
	respBody = `{"error":{"message":"billing inactive"}}`
	payRes := uc.Execute(context.Background(), ByokTestInput{
		Provider: "openai",
		APIKey:   "sk-test",
		ModelID:  "gpt-4o",
	})
	if payRes.Code != "payment" {
		t.Fatalf("expected 402 to classify as payment, got %+v", payRes)
	}
}

func TestBYOKConnectionUseCase_EscapesAzureModelAndScrubsExactKey(t *testing.T) {
	var capturedPath string
	uc := NewTestBYOKConnectionUseCase().WithHTTPClient(&http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			capturedPath = r.URL.EscapedPath()
			return &http.Response{
				StatusCode: http.StatusUnauthorized,
				Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"invalid custom token myrawtok_9988776655"}}`)),
				Header:     make(http.Header),
			}, nil
		}),
	})

	res := uc.Execute(context.Background(), ByokTestInput{
		Provider: "azure_openai",
		APIKey:   "myrawtok_9988776655",
		BaseURL:  "https://example-resource.openai.azure.com.invalid",
		ModelID:  "gpt-4o/../../admin",
	})
	if res.Success || res.Code != "auth" {
		t.Fatalf("expected auth failure, got %+v", res)
	}
	if strings.Contains(capturedPath, "/../../") {
		t.Fatalf("expected escaped Azure model path segment, got %q", capturedPath)
	}
	if strings.Contains(res.ProviderMessage, "myrawtok_9988776655") || strings.Contains(res.Message, "myrawtok_9988776655") {
		t.Fatalf("expected exact API key scrubbed from probe error messages, got %+v", res)
	}
}
