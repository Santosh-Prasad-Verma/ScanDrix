package api_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/scandrix/backend/internal/api"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/auth/mailer"
	"github.com/scandrix/backend/internal/auth/oauth"
	"github.com/scandrix/backend/internal/review"
	"github.com/scandrix/backend/internal/rules"
)

func TestRouterEmitsRFC8594DeprecationOnUnversionedMirrorOnly(t *testing.T) {
	evaluator, err := rules.NewEvaluator(rules.DefaultCatalog())
	if err != nil {
		t.Fatalf("build evaluator: %v", err)
	}

	const jwtSecret = "router-deprecation-test-secret-0123456789"
	router := api.BuildRouter(api.RouterConfig{
		AuthService:  auth.NewAuthenticator(jwtSecret),
		StreamHub:    review.NewStreamHub(),
		Evaluator:    evaluator,
		OAuthService: oauth.NewOAuthService(oauth.ProviderConfig{}, oauth.ProviderConfig{}),
		Mailer:       mailer.NewNoopSender(),
		AppBaseURL:   "https://app.scandrix.dev",
		JWTSecret:    jwtSecret,
	})

	// Canonical /api/v1 REST routes must NOT carry Deprecation headers.
	v1Req := httptest.NewRequest(http.MethodGet, "/api/v1/plans/catalog", nil)
	v1Rec := httptest.NewRecorder()
	router.ServeHTTP(v1Rec, v1Req)
	if v1Rec.Header().Get("Deprecation") != "" {
		t.Fatalf("expected no Deprecation header on /api/v1 route, got %q", v1Rec.Header().Get("Deprecation"))
	}

	// Unversioned REST mirror must emit RFC 8594 Deprecation + Link successor-version.
	legacyReq := httptest.NewRequest(http.MethodGet, "/plans/catalog", nil)
	legacyRec := httptest.NewRecorder()
	router.ServeHTTP(legacyRec, legacyReq)
	if legacyRec.Header().Get("Deprecation") != "true" {
		t.Fatalf("expected Deprecation=true on unversioned route, got %q", legacyRec.Header().Get("Deprecation"))
	}
	wantLink := `</api/v1/plans/catalog>; rel="successor-version"`
	if legacyRec.Header().Get("Link") != wantLink {
		t.Fatalf("expected Link=%q, got %q", wantLink, legacyRec.Header().Get("Link"))
	}

	// Canonical non-versioned endpoints (.well-known, webhooks, health) remain un-deprecated.
	for _, canonicalPath := range []string{"/health", "/.well-known/oauth-protected-resource", "/webhooks/github"} {
		req := httptest.NewRequest(http.MethodGet, canonicalPath, nil)
		if canonicalPath == "/webhooks/github" {
			req = httptest.NewRequest(http.MethodPost, canonicalPath, nil)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Header().Get("Deprecation") != "" {
			t.Fatalf("%s must not emit Deprecation header, got %q", canonicalPath, rec.Header().Get("Deprecation"))
		}
	}
}
