package api

import (
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/jackc/pgx/v5/pgxpool"
	scandrixMiddleware "github.com/scandrix/backend/internal/api/middleware"
	"github.com/scandrix/backend/internal/cache/limiter"
)

// RouterConfig defines settings for wiring the MCP Manager HTTP router.
type RouterConfig struct {
	Handler        *MCPHandler
	Pool           *pgxpool.Pool
	JWTSecret      string
	InternalSecret string
	CORSOrigins    []string
	RateLimiter    limiter.RateLimiter
	DocsUser       string
	DocsPass       string
	DocsEnabled    bool
	DocsPath       string
	DocsSpecPath   string
}

// NewRouter constructs a complete production Chi HTTP router for the MCP Manager.
func NewRouter(cfg RouterConfig) http.Handler {
	r := chi.NewRouter()

	// Base middleware (resolve trusted proxy client IP before RequestID/Logger clone the request)
	r.Use(scandrixMiddleware.TrustedClientIP)
	r.Use(middleware.RequestID)
	r.Use(middleware.Logger)
	r.Use(middleware.Recoverer)
	r.Use(scandrixMiddleware.SecurityHeaders)
	r.Use(scandrixMiddleware.RequestBodyLimit(1 << 20))
	rl := cfg.RateLimiter
	if rl == nil {
		rl = limiter.NewTokenBucketLimiter(limiter.RateLimitConfig{
			Capacity:          120,
			RefillRatePerSec:  2,
			ExpirationTimeout: 5 * time.Minute,
		})
	}
	r.Use(scandrixMiddleware.RateLimit(rl))

	// CORS configuration
	allowedOrigins := cfg.CORSOrigins
	if len(allowedOrigins) == 0 {
		allowedOrigins = scandrixMiddleware.DefaultCORSConfig().AllowedOrigins
	}
	r.Use(scandrixMiddleware.CORS(scandrixMiddleware.CORSConfig{
		AllowedOrigins:   allowedOrigins,
		AllowedMethods:   []string{"GET", "POST", "PUT", "PATCH", "DELETE", "OPTIONS"},
		AllowedHeaders:   []string{"Accept", "Authorization", "Content-Type", "X-CSRF-Token"},
		AllowCredentials: true,
	}))

	// 1. Health probe with live DB ping
	healthH := NewHealthHandler(cfg.Pool)
	r.Get("/health", healthH)
	r.Get("/healthz", healthH)

	// 2. Interactive OpenAPI Documentation & Swagger UI
	docsPath := cfg.DocsPath
	if docsPath == "" {
		docsPath = "/docs"
	}
	if !strings.HasPrefix(docsPath, "/") {
		docsPath = "/" + docsPath
	}
	docsSpecPath := cfg.DocsSpecPath
	if docsSpecPath == "" {
		docsSpecPath = "/openapi.json"
	}
	if !strings.HasPrefix(docsSpecPath, "/") {
		docsSpecPath = "/" + docsSpecPath
	}

	if cfg.DocsEnabled {
		r.Group(func(docs chi.Router) {
			docs.Use(DocsBasicAuth(cfg.DocsUser, cfg.DocsPass))
			docs.Get(docsSpecPath, OpenAPISpecHandler)
			docs.Get(docsPath, SwaggerUIHandler(docsSpecPath))
			docs.Get(docsPath+"/*", SwaggerUIHandler(docsSpecPath))
		})
	}

	// 3. Authenticated MCP APIs
	h := cfg.Handler
	r.Route("/mcp", func(mcp chi.Router) {
		mcp.Use(AuthGuard(cfg.JWTSecret))

		// Connections (read for authenticated org users, mutations restricted to Admin/Owner)
		mcp.Get("/connections", h.GetConnections)
		mcp.Get("/connections/{connectionId}", h.GetConnection)

		// Catalog & custom read endpoints
		mcp.Get("/integrations", h.GetIntegrations)
		mcp.Get("/{provider}/integrations/{integrationId}", h.GetIntegration)
		mcp.Get("/{provider}/integrations/{integrationId}/required-params", h.GetIntegrationRequiredParams)
		mcp.Get("/{provider}/integrations/{integrationId}/tools", h.GetIntegrationTools)
		mcp.Get("/integration/custom", h.GetCustomIntegrations)
		mcp.Get("/integration/custom/{integrationId}", h.GetCustomIntegration)

		// Secret-mutating & integration admin operations (strictly OWNER / ADMIN)
		mcp.Group(func(admin chi.Router) {
			admin.Use(RequireAdminRole)

			admin.Patch("/connections", h.UpdateConnection)
			admin.Delete("/connections/{connectionId}", h.DeleteConnection)
			admin.Put("/connections/{integrationId}/allowed-tools", h.UpdateAllowedTools)
			admin.Post("/{provider}/connect", h.InitiateConnection)

			// Bring-Your-Own-Token (scandrixmcp)
			admin.Post("/integration/scandrixmcp/{integrationId}/token", h.ConnectManagedToken)

			// Custom & dynamic provider CRUD
			admin.Post("/integration/{provider}", h.CreateIntegration)
			admin.Put("/integration/{provider}/{integrationId}", h.EditIntegration)
			admin.Delete("/integration/{provider}/{integrationId}", h.DeleteIntegration)

			// OAuth lifecycle
			admin.Post("/integration/{provider}/oauth/initialize", h.InitializeOAuthIntegration)
			admin.Post("/integration/{provider}/oauth/finalize", h.FinalizeOAuthIntegration)
		})
	})

	// 4. Internal service-to-service credential resolution (signed HMAC via INTERNAL_MCP_MANAGER_SECRET)
	r.Route("/internal/mcp", func(internal chi.Router) {
		internal.Use(InternalServiceAuthGuard(cfg.InternalSecret))
		internal.Get("/integration/scandrixmcp/{integrationId}/connection-config", h.GetManagedConnectionConfig)
		internal.Get("/integration/custom/{integrationId}/connection-config", h.GetCustomIntegrationConnectionConfig)
	})

	return r
}
