package mcp

import (
	"context"
	"strings"

	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/pkg/models"
)

const (
	ScopeMCPRead  = "mcp:read"
	ScopeMCPWrite = "mcp:write"
	ScopeMCPAdmin = "mcp:admin"
)

type mcpScopesContextKey struct{}

// WithMCPScopes binds explicit granted OAuth scopes onto the request context.
func WithMCPScopes(ctx context.Context, scopes []string) context.Context {
	normalized := make([]string, 0, len(scopes))
	for _, s := range scopes {
		if clean := strings.ToLower(strings.TrimSpace(s)); clean != "" {
			normalized = append(normalized, clean)
		}
	}
	return context.WithValue(ctx, mcpScopesContextKey{}, normalized)
}

// ParseScopeHeader parses space or comma separated OAuth scope strings.
func ParseScopeHeader(raw string) []string {
	fields := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\t'
	})
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		if clean := strings.ToLower(strings.TrimSpace(f)); clean != "" {
			out = append(out, clean)
		}
	}
	return out
}

// RequiredScopeForTool returns the minimum OAuth scope required to execute toolName.
func RequiredScopeForTool(toolName string) string {
	switch strings.TrimSpace(toolName) {
	case "drixy_list_rules", "scandrix_list_rules", "drixy_gate_status",
		"get_pull_request", "list_pull_requests", "get_review_issues", "list_drixy_rules":
		return ScopeMCPRead
	case "delete_drixy_rule", "merge_pull_request", "approve_fix_commit":
		return ScopeMCPAdmin
	default:
		return ScopeMCPWrite
	}
}

// CheckToolScopeAuthorization verifies both role-derived capabilities and explicit X-MCP-Scopes constraints.
func CheckToolScopeAuthorization(ctx context.Context, toolName string) (required string, granted bool) {
	required = RequiredScopeForTool(toolName)

	roleScopes := map[string]bool{
		ScopeMCPRead:  true,
		ScopeMCPWrite: true,
		ScopeMCPAdmin: true,
	}
	if profile, ok := auth.AccountProfileFromContext(ctx); ok && profile != nil {
		roleScopes = scopesForRole(profile.Role)
	}

	if explicit, hasExplicit := ctx.Value(mcpScopesContextKey{}).([]string); hasExplicit {
		explicitSet := make(map[string]bool, len(explicit))
		for _, sc := range explicit {
			explicitSet[sc] = true
		}
		return required, roleScopes[required] && hasScope(explicitSet, required)
	}
	return required, roleScopes[required]
}

func scopesForRole(role models.UserRole) map[string]bool {
	switch models.UserRole(strings.ToUpper(strings.TrimSpace(string(role)))) {
	case models.RoleOwner, models.RoleAdmin:
		return map[string]bool{ScopeMCPRead: true, ScopeMCPWrite: true, ScopeMCPAdmin: true}
	case models.RoleMember:
		return map[string]bool{ScopeMCPRead: true, ScopeMCPWrite: true}
	case models.RoleViewer:
		return map[string]bool{ScopeMCPRead: true}
	default:
		return map[string]bool{}
	}
}

func hasScope(set map[string]bool, req string) bool {
	if set[ScopeMCPAdmin] {
		return true
	}
	if req == ScopeMCPRead && (set[ScopeMCPRead] || set[ScopeMCPWrite]) {
		return true
	}
	return set[req]
}
