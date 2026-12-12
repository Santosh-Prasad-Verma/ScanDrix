package docdiscovery

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestCloudflareAISearchProvider_FailOpenWhenUnconfigured(t *testing.T) {
	p, err := NewCloudflareAISearchProvider(CloudflareAISearchConfig{})
	if err != nil {
		t.Fatalf("unexpected error for empty config: %v", err)
	}
	if p != nil {
		t.Fatalf("expected nil provider when unconfigured, got %+v", p)
	}
}

func TestCloudflareAISearchProvider_RejectsPlainHTTPNonLocal(t *testing.T) {
	_, err := NewCloudflareAISearchProvider(CloudflareAISearchConfig{
		AccountID: "acc-1",
		Namespace: "ns-1",
		APIToken:  "tok-1",
		BaseURL:   "http://evil.example.com/client/v4/accounts",
	})
	if err == nil {
		t.Fatalf("expected SSRF HTTPS enforcement error for non-local http endpoint")
	}
}

func TestCloudflareAISearchProvider_SearchAndSingleflightIntegration(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		if r.Header.Get("Authorization") != "Bearer test-ai-search-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var reqBody cfAISearchRequest
		if err := json.NewDecoder(r.Body).Decode(&reqBody); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		if len(reqBody.Messages) != 1 || reqBody.Messages[0].Content == "" {
			http.Error(w, "missing query message", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"success": true,
			"result": {
				"chunks": [
					{
						"id": "c1",
						"score": 0.42,
						"text": "Secondary ADR snippet about TLS.",
						"item": {"key": "docs/security/adr-002.md"}
					},
					{
						"id": "c2",
						"score": 0.91,
						"text": "Primary runbook: never disable CSRF validation on cookie mutations.",
						"item": {"key": "docs/security/adr-001.md"}
					}
				]
			}
		}`))
	}))
	defer srv.Close()

	provider, err := NewCloudflareAISearchProvider(CloudflareAISearchConfig{
		AccountID: "acc-123",
		Namespace: "search-ns",
		Instance:  "scandrix.dev",
		APIToken:  "test-ai-search-token",
		BaseURL:   srv.URL,
	})
	if err != nil || provider == nil {
		t.Fatalf("failed to build provider: %v", err)
	}

	cache := NewDocSearchCache(0)
	svc := NewDocumentationSearchService(provider, cache, nil)
	pack, err := svc.ExecuteDocumentationPlan(context.Background(), []DocQueryTask{
		{PackageName: "csrf-runbook", Query: "CSRF cookie mutation policy", Priority: 1},
	}, nil)
	if err != nil || pack == nil || len(pack.Snippets) != 2 {
		t.Fatalf("expected 2 documentation snippets, got err=%v pack=%+v", err, pack)
	}
	if pack.Snippets[0].RelevanceScore < pack.Snippets[1].RelevanceScore {
		t.Fatalf("expected snippets sorted descending by relevance score: %+v", pack.Snippets)
	}
	if hits != 1 {
		t.Fatalf("expected single upstream request, got %d", hits)
	}
}
