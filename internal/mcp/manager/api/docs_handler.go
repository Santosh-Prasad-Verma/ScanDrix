package api

import (
	"encoding/json"
	"fmt"
	"html/template"
	"net/http"
	"strings"
)

// OpenAPISpecHandler returns OpenAPI 3.0 JSON specification for the MCP Manager.
func OpenAPISpecHandler(w http.ResponseWriter, r *http.Request) {
	spec := map[string]any{
		"openapi": "3.0.3",
		"info": map[string]any{
			"title":       "ScanDrix MCP Manager API",
			"description": "Model Context Protocol Connection & Integration Manager - ScanDrix AI Enterprise Platform",
			"version":     "1.0.0",
		},
		"servers": []map[string]string{
			{"url": "/"},
		},
		"components": map[string]any{
			"securitySchemes": map[string]any{
				"bearerAuth": map[string]string{
					"type":         "http",
					"scheme":       "bearer",
					"bearerFormat": "JWT",
				},
			},
		},
		"security": []map[string][]string{
			{"bearerAuth": {}},
		},
		"paths": map[string]any{
			"/health": map[string]any{
				"get": map[string]any{
					"summary":     "Liveness Probe",
					"description": "Health status of MCP Manager microservice",
					"responses": map[string]any{
						"200": map[string]string{"description": "Healthy"},
					},
				},
			},
			"/mcp/connections": map[string]any{
				"get": map[string]any{
					"summary":     "List Connections",
					"description": "Lists MCP connections for authenticated organization.",
					"responses": map[string]any{
						"200": map[string]string{"description": "Paginated list of connections"},
						"401": map[string]string{"description": "Unauthorized"},
					},
				},
				"patch": map[string]any{
					"summary":     "Update Connection",
					"description": "Updates connection status or metadata by integration ID.",
					"responses": map[string]any{
						"200": map[string]string{"description": "Updated connection"},
					},
				},
			},
			"/mcp/connections/{connectionId}": map[string]any{
				"get": map[string]any{
					"summary": "Get Connection",
					"responses": map[string]any{
						"200": map[string]string{"description": "Connection details"},
						"404": map[string]string{"description": "Not Found"},
					},
				},
				"delete": map[string]any{
					"summary": "Delete Connection",
					"responses": map[string]any{
						"200": map[string]string{"description": "Deleted"},
					},
				},
			},
			"/mcp/integrations": map[string]any{
				"get": map[string]any{
					"summary": "List Available Integrations",
					"responses": map[string]any{
						"200": map[string]string{"description": "List of catalog integrations"},
					},
				},
			},
		},
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(spec)
}

// SwaggerUIHandler serves a self-contained API documentation viewer with no external CDN dependencies.
func SwaggerUIHandler(docsSpecPath string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		specURL := strings.TrimSpace(docsSpecPath)
		if specURL == "" || !strings.HasPrefix(specURL, "/") {
			specURL = "/openapi.json"
		}
		html := fmt.Sprintf(`<!DOCTYPE html>
<html lang="en">
<head>
    <meta charset="UTF-8">
    <title>ScanDrix MCP Manager - API Documentation</title>
    <style>
        body { font-family: ui-sans-serif, system-ui, sans-serif; margin: 2rem; background: #fafafa; color: #111; }
        pre { background: #111; color: #f5f5f5; padding: 1rem; border-radius: 6px; overflow: auto; }
        a { color: #0f4c81; }
    </style>
</head>
<body>
    <h1>ScanDrix MCP Manager — OpenAPI Spec</h1>
    <p>Raw JSON: <a href="%s">%s</a></p>
    <pre id="spec">Loading OpenAPI specification…</pre>
    <script>
        fetch('%s', { credentials: 'same-origin' })
            .then((res) => res.ok ? res.json() : Promise.reject(new Error('HTTP ' + res.status)))
            .then((data) => { document.getElementById('spec').textContent = JSON.stringify(data, null, 2); })
            .catch((err) => { document.getElementById('spec').textContent = 'Failed to load spec: ' + err.message; });
    </script>
</body>
</html>`, template.HTMLEscapeString(specURL), template.HTMLEscapeString(specURL), template.JSEscapeString(specURL))

		w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; connect-src 'self'; base-uri 'none'; frame-ancestors 'none'")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(html))
	}
}
