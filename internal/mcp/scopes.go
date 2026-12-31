package mcp

import (
	"context"
	"strings"

	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/mcp/tools"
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
		"get_pull_request", "list_pull_requests", "get_review_issues", "list_drixy_rules",
		"list_repositories":
		return ScopeMCPRead
	case "list_security_findings", "list_security_scans":
		return "security:read"
	case "update_security_finding", "start_security_scan", "trigger_security_scan":
		return "security:write"
	case "list_triage_prs", "get_triage_focus":
		return "triage:read"
	case "get_pr_explain_snapshots":
		return "explain:read"
	case "list_verify_runs":
		return "verify:read"
	case "run_nl_report":
		return "reports:read"
	case "list_coding_plans", "get_coding_plan":
		return "plans:read"
	case "delete_drixy_rule", "merge_pull_request", "approve_fix_commit":
		return ScopeMCPAdmin
	default:
		return ScopeMCPWrite
	}
}

// CheckToolScopeAuthorization verifies both role-derived capabilities and explicit X-MCP-Scopes constraints.
func CheckToolScopeAuthorization(ctx context.Context, toolName string) (required string, granted bool) {
	required = RequiredScopeForTool(toolName)

	// Fail closed in HTTP mode: deny all scopes when authenticated account profile is missing.
	// Local developer stdio transport explicitly opts in via tools.WithLocalStdioContext.
	roleScopes := map[string]bool{}
	if profile, ok := auth.AccountProfileFromContext(ctx); ok && profile != nil {
		roleScopes = scopesForRole(profile.Role)
	} else if tools.IsLocalStdioContext(ctx) {
		roleScopes = map[string]bool{
			ScopeMCPRead:  true,
			ScopeMCPWrite: true,
			ScopeMCPAdmin: true,
		}
	}

	if explicit, hasExplicit := ctx.Value(mcpScopesContextKey{}).([]string); hasExplicit {
		explicitSet := make(map[string]bool, len(explicit))
		for _, sc := range explicit {
			explicitSet[sc] = true
		}
		return required, hasScope(roleScopes, required) && hasScope(explicitSet, required)
	}
	return required, hasScope(roleScopes, required)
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
	if strings.HasSuffix(req, ":read") && set[ScopeMCPRead] {
		return true
	}
	if req == ScopeMCPRead && (set[ScopeMCPRead] || set[ScopeMCPWrite]) {
		return true
	}
	if req == "security:write" && set[ScopeMCPWrite] {
		return true
	}
	return set[req]
}
