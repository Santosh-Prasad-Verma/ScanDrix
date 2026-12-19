package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestUnversionedDeprecationMiddleware(t *testing.T) {
	inner := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	handler := UnversionedDeprecationMiddleware(inner)

	tests := []struct {
		path          string
		wantDeprecate bool
		wantLink      string
	}{
		{
			path:          "/organization/name",
			wantDeprecate: true,
			wantLink:      `</api/v1/organization/name>; rel="successor-version"`,
		},
		{
			path:          "/pull-requests/executions",
			wantDeprecate: true,
			wantLink:      `</api/v1/pull-requests/executions>; rel="successor-version"`,
		},
		{path: "/.well-known/oauth-protected-resource", wantDeprecate: false},
		{path: "/webhooks/github", wantDeprecate: false},
		{path: "/github/webhook", wantDeprecate: false},
		{path: "/mcp/sse", wantDeprecate: false},
		{path: "/health", wantDeprecate: false},
		{path: "/metrics", wantDeprecate: false},
		{path: "/api/v1/organization/name", wantDeprecate: false},
	}

	for _, tc := range tests {
		req := httptest.NewRequest(http.MethodGet, tc.path, nil)
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)

		gotDep := rr.Header().Get("Deprecation")
		gotLink := rr.Header().Get("Link")
		if tc.wantDeprecate {
			if gotDep != "true" || gotLink != tc.wantLink {
				t.Errorf("%s: expected Deprecation=true Link=%q, got Deprecation=%q Link=%q", tc.path, tc.wantLink, gotDep, gotLink)
			}
		} else {
			if gotDep != "" || gotLink != "" {
				t.Errorf("%s: expected no deprecation headers, got Deprecation=%q Link=%q", tc.path, gotDep, gotLink)
			}
		}
	}
}
