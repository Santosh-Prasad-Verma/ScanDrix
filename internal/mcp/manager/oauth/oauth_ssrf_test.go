package oauth

import (
	"bytes"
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

func TestOAuthBlocksSSRFEndpointsAndPoisonedMetadata(t *testing.T) {
	ctx := context.Background()

	// 1. Direct SSRF targets to DiscoverOAuth, RegisterOAuthClient, BuildAuthorizationURL, ExchangeCodeForTokens, RefreshToken
	badURLs := []string{
		"http://example.com/oauth",
		"https://127.0.0.1/oauth",
		"https://169.254.169.254/latest",
		"https://10.0.0.1/token",
		"https://metadata.google.internal/token",
		"javascript:alert(1)",
	}
	for _, u := range badURLs {
		if _, _, err := DiscoverOAuth(ctx, nil, u); err == nil {
			t.Fatalf("DiscoverOAuth should block %q", u)
		}
		if _, _, err := RegisterOAuthClient(ctx, nil, u, "https://app.scandrix.dev/cb", nil); err == nil {
			t.Fatalf("RegisterOAuthClient should block %q", u)
		}
		if _, err := BuildAuthorizationURL(u, "cid", "https://app.scandrix.dev/cb", "ch", "st", "", nil); err == nil {
			t.Fatalf("BuildAuthorizationURL should block %q", u)
		}
		if _, err := ExchangeCodeForTokens(ctx, nil, u, "cid", "", "code", "ver", "https://app.scandrix.dev/cb", ""); err == nil {
			t.Fatalf("ExchangeCodeForTokens should block %q", u)
		}
		if _, err := RefreshToken(ctx, nil, u, "cid", "", "rt"); err == nil {
			t.Fatalf("RefreshToken should block %q", u)
		}
	}

	// 2. Poisoned RS metadata pointing AuthorizationServers to cloud metadata IP must be rejected.
	poisonedRSClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(bytes.NewBufferString(`{"authorization_servers":["https://169.254.169.254/metadata"]}`)),
				Header:     make(http.Header),
			}, nil
		}),
	}
	if _, _, err := DiscoverOAuth(ctx, poisonedRSClient, "https://mcp.public-vendor.example"); err == nil || !strings.Contains(err.Error(), "SSRF") {
		t.Fatalf("expected poisoned RS authorization_servers to be blocked, got %v", err)
	}

	// 3. Poisoned AS metadata pointing token_endpoint to localhost must be rejected.
	poisonedASClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if strings.Contains(r.URL.Path, "oauth-protected-resource") {
				return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader("")), Header: make(http.Header)}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(bytes.NewBufferString(`{"authorization_endpoint":"https://mcp.public-vendor.example/auth","token_endpoint":"http://127.0.0.1:9000/internal-token"}`)),
				Header:     make(http.Header),
			}, nil
		}),
	}
	if _, _, err := DiscoverOAuth(ctx, poisonedASClient, "https://mcp.public-vendor.example"); err == nil || !strings.Contains(err.Error(), "SSRF") {
		t.Fatalf("expected poisoned AS token_endpoint to be blocked, got %v", err)
	}
}
