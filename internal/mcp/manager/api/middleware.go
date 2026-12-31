package api

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/mcp/manager/internalauth"
	"github.com/scandrix/backend/internal/mcp/manager/models"
)

type contextKey string

const (
	OrgIDContextKey contextKey = "mcp_organization_id"
	RoleContextKey  contextKey = "mcp_organization_role"
)

// GetOrgIDFromContext extracts verified organizationId from request context.
func GetOrgIDFromContext(ctx context.Context) string {
	if val, ok := ctx.Value(OrgIDContextKey).(string); ok {
		return val
	}
	return ""
}

// ContextWithOrgID attaches an organizationId to request context.
func ContextWithOrgID(ctx context.Context, orgID string) context.Context {
	return context.WithValue(ctx, OrgIDContextKey, orgID)
}

// GetRoleFromContext extracts the verified workspace role from request context.
func GetRoleFromContext(ctx context.Context) string {
	if val, ok := ctx.Value(RoleContextKey).(string); ok {
		return val
	}
	return ""
}

// ContextWithRole attaches a normalized uppercase role string to request context.
func ContextWithRole(ctx context.Context, role string) context.Context {
	return context.WithValue(ctx, RoleContextKey, strings.ToUpper(strings.TrimSpace(role)))
}

func isMCPProductionEnv() bool {
	for _, k := range []string{"APP_ENV", "ENVIRONMENT", "SCANDRIX_ENV", "GO_ENV", "API_NODE_ENV"} {
		switch strings.ToLower(strings.TrimSpace(os.Getenv(k))) {
		case "production", "prod", "staging", "stage":
			return true
		}
	}
	return false
}

// AuthGuard validates JWT Bearer tokens (EdDSA, or legacy HS256 only when explicitly opted in)
// and injects verified organizationId and role.
func AuthGuard(jwtSecret string) func(http.Handler) http.Handler {
	trimmedSecret := strings.TrimSpace(jwtSecret)
	issuer := strings.TrimSpace(os.Getenv("MCP_JWT_ISSUER"))
	audience := strings.TrimSpace(os.Getenv("MCP_JWT_AUDIENCE"))
	pubKeys := strings.TrimSpace(os.Getenv("JWT_PUBLIC_KEYS"))
	privKey := strings.TrimSpace(os.Getenv("JWT_PRIVATE_KEY"))
	allowLegacyHS256 := strings.EqualFold(strings.TrimSpace(os.Getenv("MCP_ALLOW_LEGACY_HS256")), "true") ||
		strings.EqualFold(strings.TrimSpace(os.Getenv("JWT_ALLOW_LEGACY_HS256")), "true")
	isProd := isMCPProductionEnv()

	var authSvc *auth.Authenticator
	if (allowLegacyHS256 && trimmedSecret != "") || pubKeys != "" || privKey != "" {
		authSvc, _ = auth.NewAuthenticatorWithConfig(auth.AuthenticatorConfig{
			JWTSecret:          trimmedSecret,
			PrivateKeyPEMOrRaw: privKey,
			PublicKeysRaw:      pubKeys,
			AllowLegacyHS256:   allowLegacyHS256 && trimmedSecret != "",
		})
	}

	validMethods := []string{"EdDSA"}
	if allowLegacyHS256 && trimmedSecret != "" {
		validMethods = append(validMethods, "HS256")
	}

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if authSvc == nil {
				writeError(w, http.StatusUnauthorized, "Authentication secret not configured")
				return
			}
			if isProd && issuer == "" {
				writeError(w, http.StatusUnauthorized, "Authentication issuer not configured")
				return
			}

			authHeader := r.Header.Get("Authorization")
			if authHeader == "" {
				writeError(w, http.StatusUnauthorized, "No token provided")
				return
			}

			parts := strings.SplitN(authHeader, " ", 2)
			if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
				writeError(w, http.StatusUnauthorized, "Invalid authorization header format")
				return
			}

			tokenStr := parts[1]
			opts := []jwt.ParserOption{
				jwt.WithValidMethods(validMethods),
				jwt.WithExpirationRequired(),
			}
			if issuer != "" {
				opts = append(opts, jwt.WithIssuer(issuer))
			}
			if audience != "" {
				opts = append(opts, jwt.WithAudience(audience))
			}

			token, err := jwt.Parse(tokenStr, authSvc.Keyfunc(), opts...)

			if err != nil || !token.Valid {
				writeError(w, http.StatusUnauthorized, "Invalid or expired token")
				return
			}

			claims, ok := token.Claims.(jwt.MapClaims)
			if !ok {
				writeError(w, http.StatusUnauthorized, "Invalid token claims")
				return
			}

			orgID, _ := claims["organizationId"].(string)
			if orgID == "" {
				// Fallback to "org_id", "orgId", "workspace_id", "workspaceId", or standard "ws"
				if alt, ok := claims["org_id"].(string); ok && alt != "" {
					orgID = alt
				} else if alt, ok := claims["orgId"].(string); ok && alt != "" {
					orgID = alt
				} else if alt, ok := claims["ws"].(string); ok && alt != "" {
					orgID = alt
				} else if alt, ok := claims["workspace_id"].(string); ok && alt != "" {
					orgID = alt
				} else if alt, ok := claims["workspaceId"].(string); ok && alt != "" {
					orgID = alt
				}
			}

			if orgID == "" {
				writeError(w, http.StatusForbidden, "Token missing organizationId/workspaceId claim")
				return
			}

			roleStr, _ := claims["role"].(string)
			if roleStr == "" {
				if alt, ok := claims["orgRole"].(string); ok && alt != "" {
					roleStr = alt
				} else if alt, ok := claims["org_role"].(string); ok && alt != "" {
					roleStr = alt
				}
			}
			roleUpper := strings.ToUpper(strings.TrimSpace(roleStr))
			if roleUpper == "" {
				writeError(w, http.StatusForbidden, "Token missing role claim")
				return
			}
			switch roleUpper {
			case "OWNER", "ADMIN", "MEMBER", "VIEWER":
			default:
				writeError(w, http.StatusForbidden, "Invalid role claim")
				return
			}

			ctx := ContextWithOrgID(r.Context(), orgID)
			ctx = ContextWithRole(ctx, roleUpper)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// RequireAdminRole restricts secret-mutating and integration administration endpoints
// strictly to workspace OWNER or ADMIN roles (fails closed if role is missing or lower).
func RequireAdminRole(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		role := GetRoleFromContext(r.Context())
		if role != "OWNER" && role != "ADMIN" {
			writeError(w, http.StatusForbidden, "Admin or Owner role required for MCP integration mutations")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// InternalServiceAuthGuard enforces timestamped HMAC-SHA256 internal service-to-service
// authentication using INTERNAL_MCP_MANAGER_SECRET. Fails closed whenever unset or invalid.
func InternalServiceAuthGuard(internalSecret string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			orgID, err := internalauth.VerifyRequest(r, internalSecret, time.Now().UTC())
			if err != nil {
				writeError(w, http.StatusUnauthorized, "Unauthorized internal service request")
				return
			}
			next.ServeHTTP(w, r.WithContext(ContextWithOrgID(r.Context(), orgID)))
		})
	}
}

// DocsBasicAuth guards documentation with HTTP Basic Authentication.
func DocsBasicAuth(user, pass string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if user == "" || pass == "" {
				writeError(w, http.StatusUnauthorized, "Unauthorized")
				return
			}

			reqUser, reqPass, ok := r.BasicAuth()
			if !ok || subtle.ConstantTimeCompare([]byte(reqUser), []byte(user)) != 1 ||
				subtle.ConstantTimeCompare([]byte(reqPass), []byte(pass)) != 1 {
				w.Header().Set("WWW-Authenticate", `Basic realm="docs"`)
				writeError(w, http.StatusUnauthorized, "Unauthorized")
				return
			}

			next.ServeHTTP(w, r)
		})
	}
}

func writeError(w http.ResponseWriter, statusCode int, message string) {
	if statusCode >= http.StatusInternalServerError {
		slog.Error("MCP manager internal error", "status", statusCode, "error", message)
		message = "Internal server error"
	} else if looksLikeInternalError(message) {
		slog.Warn("Masked internal detail from MCP error response", "status", statusCode, "error", message)
		message = "Request could not be processed"
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	_ = json.NewEncoder(w).Encode(models.ErrorResponseDTO{
		StatusCode: statusCode,
		Message:    message,
	})
}

func looksLikeInternalError(msg string) bool {
	lower := strings.ToLower(msg)
	for _, needle := range []string{"sqlstate", "pq:", "dial tcp", "connection refused", "context deadline exceeded", "eof", "relation \""} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}
