package github_test

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/scandrix/backend/internal/platform/github"
)

func TestAppTokenRotatorJWT(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("failed generating test key: %v", err)
	}

	pemBytes := pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(key),
	})

	rotator, err := github.NewAppTokenRotator("123456", pemBytes)
	if err != nil {
		t.Fatalf("failed creating rotator: %v", err)
	}

	jwtStr, err := rotator.GenerateAppJWT()
	if err != nil {
		t.Fatalf("failed generating App JWT: %v", err)
	}

	if jwtStr == "" {
		t.Error("expected non-empty JWT string")
	}
}

func TestAppTokenRotatorRateLimiting(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("failed generating test key: %v", err)
	}

	pemBytes := pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(key),
	})

	rotator, err := github.NewAppTokenRotator("123456", pemBytes)
	if err != nil {
		t.Fatalf("failed creating rotator: %v", err)
	}

	ctx := t.Context()
	instID := int64(99999)

	// Consuming within initial capacity (100) should be allowed
	for i := 0; i < 50; i++ {
		if !rotator.AllowInstallationRequest(ctx, instID) {
			t.Fatalf("request %d should have been allowed within burst budget", i)
		}
	}
}

type rtFunc func(*http.Request) (*http.Response, error)

func (f rtFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestMintScopedRepoReadTokenAndRevoke(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("failed generating test key: %v", err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(key),
	})
	rotator, err := github.NewAppTokenRotator("123456", pemBytes)
	if err != nil {
		t.Fatalf("failed creating rotator: %v", err)
	}

	var sawMint, sawRevoke bool
	rotator.SetHTTPClient(&http.Client{
		Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
			switch {
			case r.Method == http.MethodPost && r.URL.String() == "https://api.github.com/app/installations/77/access_tokens":
				sawMint = true
				body, _ := io.ReadAll(r.Body)
				var payload struct {
					Repositories []string          `json:"repositories"`
					Permissions  map[string]string `json:"permissions"`
				}
				if err := json.Unmarshal(body, &payload); err != nil {
					t.Fatalf("invalid mint payload JSON: %v", err)
				}
				if len(payload.Repositories) != 1 || payload.Repositories[0] != "widget" {
					t.Fatalf("expected single-repo [widget], got %v", payload.Repositories)
				}
				if payload.Permissions["contents"] != "read" || len(payload.Permissions) != 1 {
					t.Fatalf("expected permissions {contents: read} only, got %v", payload.Permissions)
				}
				return &http.Response{
					StatusCode: http.StatusCreated,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"token":"ghs_scoped_single_repo_tok","expires_at":"2099-01-01T00:00:00Z"}`)),
				}, nil

			case r.Method == http.MethodDelete && r.URL.String() == "https://api.github.com/installation/token":
				sawRevoke = true
				if r.Header.Get("Authorization") != "Bearer ghs_scoped_single_repo_tok" {
					t.Fatalf("unexpected revoke auth header %q", r.Header.Get("Authorization"))
				}
				return &http.Response{
					StatusCode: http.StatusNoContent,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader("")),
				}, nil

			default:
				t.Fatalf("unexpected HTTP call %s %s", r.Method, r.URL.String())
				return nil, nil
			}
		}),
	})

	tok, err := rotator.MintScopedRepoReadToken(context.Background(), 77, "acme/widget")
	if err != nil {
		t.Fatalf("MintScopedRepoReadToken failed: %v", err)
	}
	if tok != "ghs_scoped_single_repo_tok" {
		t.Fatalf("unexpected token %q", tok)
	}
	if err := rotator.RevokeInstallationToken(context.Background(), tok); err != nil {
		t.Fatalf("RevokeInstallationToken failed: %v", err)
	}
	if !sawMint || !sawRevoke {
		t.Fatalf("expected mint=%v and revoke=%v to both execute", sawMint, sawRevoke)
	}
}
