package middleware

import (
	"fmt"
	"net/http"
	"strings"
)

// UnversionedDeprecationMiddleware attaches RFC 8594 Deprecation and Link
// successor-version headers on unversioned root REST compatibility aliases,
// while excluding canonical non-versioned endpoints (.well-known, webhooks,
// MCP, health/metrics probes).
func UnversionedDeprecationMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r != nil && r.URL != nil && !shouldSkipUnversionedDeprecation(r.URL.Path) {
			cleanPath := strings.NewReplacer("\r", "", "\n", "").Replace(r.URL.Path)
			if !strings.HasPrefix(cleanPath, "/") {
				cleanPath = "/" + cleanPath
			}
			w.Header().Set("Deprecation", "true")
			w.Header().Set("Link", fmt.Sprintf("</api/v1%s>; rel=\"successor-version\"", cleanPath))
		}
		next.ServeHTTP(w, r)
	})
}

func shouldSkipUnversionedDeprecation(path string) bool {
	if path == "" || path == "/" {
		return true
	}
	if strings.HasPrefix(path, "/api/v1") || strings.HasPrefix(path, "/v1/") || path == "/v1" {
		return true
	}
	if strings.HasPrefix(path, "/.well-known") ||
		strings.HasPrefix(path, "/webhooks") ||
		strings.HasPrefix(path, "/api/webhooks") ||
		strings.HasPrefix(path, "/mcp") ||
		strings.HasPrefix(path, "/health") {
		return true
	}
	switch path {
	case "/healthz", "/livez", "/readyz", "/metrics",
		"/github/webhook", "/gitlab/webhook", "/bitbucket/webhook",
		"/azure-repos/webhook", "/azure/webhook", "/forgejo/webhook",
		"/jira/webhook", "/linear/webhook",
		"/slack/actions", "/teams/actions",
		"/notifications/slack/actions", "/notifications/teams/actions":
		return true
	}
	return strings.HasPrefix(path, "/billing/webhook")
}
