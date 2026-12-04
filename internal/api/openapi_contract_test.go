package api_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/scandrix/backend/internal/api"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/auth/cliauth"
	"github.com/scandrix/backend/internal/auth/mailer"
	"github.com/scandrix/backend/internal/auth/oauth"
	"github.com/scandrix/backend/internal/review"
	"github.com/scandrix/backend/internal/rules"
)

func TestOpenAPISpecValidRefsNoEmptyKeysAndRouterParity(t *testing.T) {
	rawSpec, err := os.ReadFile("../../docs/openapi.json")
	if err != nil {
		t.Fatalf("read docs/openapi.json: %v", err)
	}

	var doc map[string]any
	if err := json.Unmarshal(rawSpec, &doc); err != nil {
		t.Fatalf("parse docs/openapi.json: %v", err)
	}

	components, ok := doc["components"].(map[string]any)
	if !ok {
		t.Fatalf("openapi components must be an object")
	}
	schemas, ok := components["schemas"].(map[string]any)
	if !ok || len(schemas) == 0 {
		t.Fatalf("openapi components.schemas must be non-empty")
	}

	var inspectValue func(path string, v any)
	inspectValue = func(path string, v any) {
		switch typed := v.(type) {
		case map[string]any:
			for k, child := range typed {
				if k == "" {
					t.Errorf("found malformed empty JSON key at %s", path)
				}
				if k == "$ref" {
					ref, _ := child.(string)
					if !strings.HasPrefix(ref, "#/components/schemas/") {
						t.Errorf("unsupported $ref %q at %s", ref, path)
						continue
					}
					target := strings.TrimPrefix(ref, "#/components/schemas/")
					if _, exists := schemas[target]; !exists {
						t.Errorf("unresolved $ref %q at %s", ref, path)
					}
				}
				inspectValue(path+"."+k, child)
			}
		case []any:
			for _, elem := range typed {
				inspectValue(path+"[]", elem)
			}
		}
	}
	inspectValue("$", doc)

	// Verify dashboard synced copy matches docs/openapi.json when sibling repo checkout is present.
	const dashContractPath = "../../scandrix-dashboard/contracts/openapi.json"
	if dashSpec, dashErr := os.ReadFile(dashContractPath); dashErr == nil {
		if !bytes.Equal(bytes.TrimSpace(rawSpec), bytes.TrimSpace(dashSpec)) {
			t.Errorf("scandrix-dashboard/contracts/openapi.json diverges from docs/openapi.json")
		}
	}

	evaluator, err := rules.NewEvaluator(rules.DefaultCatalog())
	if err != nil {
		t.Fatalf("build evaluator: %v", err)
	}

	router := api.BuildRouter(api.RouterConfig{
		Repo:         nil,
		AuthService:  auth.NewAuthenticator("openapi-contract-test-secret-0123456789"),
		StreamHub:    review.NewStreamHub(),
		Evaluator:    evaluator,
		SCIMService:  nil,
		DeviceFlow:   cliauth.NewDeviceFlowManager(cliauth.NewInMemorySessionStore(), "https://app.scandrix.dev"),
		OAuthService: oauth.NewOAuthService(oauth.ProviderConfig{}, oauth.ProviderConfig{}),
		Mailer:       mailer.NewNoopSender(),
		AppBaseURL:   "https://app.scandrix.dev",
		JWTSecret:    "openapi-contract-test-secret-0123456789",
	})

	chiRoutes, ok := router.(chi.Routes)
	if !ok {
		t.Fatalf("expected chi.Routes from BuildRouter, got %T", router)
	}

	registered := make(map[string]map[string]struct{})
	err = chi.Walk(chiRoutes, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		norm := normalizeRoutePath(route)
		if registered[norm] == nil {
			registered[norm] = make(map[string]struct{})
		}
		registered[norm][strings.ToUpper(method)] = struct{}{}
		return nil
	})
	if err != nil {
		t.Fatalf("walk router: %v", err)
	}

	pathsObj, ok := doc["paths"].(map[string]any)
	if !ok || len(pathsObj) == 0 {
		t.Fatalf("openapi paths must be non-empty")
	}

	for rawPath, rawItem := range pathsObj {
		item, ok := rawItem.(map[string]any)
		if !ok {
			t.Errorf("path item %q is not an object", rawPath)
			continue
		}
		normPath := normalizeRoutePath(rawPath)
		methods, pathExists := registered[normPath]
		if !pathExists {
			t.Errorf("documented OpenAPI path %q (%s) is not mounted on BuildRouter", rawPath, normPath)
			continue
		}
		for methodKey := range item {
			upper := strings.ToUpper(methodKey)
			switch upper {
			case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodHead, http.MethodOptions:
				if _, mounted := methods[upper]; !mounted {
					t.Errorf("documented OpenAPI route %s %s is not mounted on BuildRouter (mounted methods: %v)", upper, rawPath, methods)
				}
			}
		}
	}
}

func normalizeRoutePath(p string) string {
	// Collapse chi nested router slashes (e.g. "/api/v1/usage//" or "/{id}/" trailing slash)
	for strings.Contains(p, "//") {
		p = strings.ReplaceAll(p, "//", "/")
	}
	if len(p) > 1 {
		p = strings.TrimSuffix(p, "/")
	}
	return p
}
