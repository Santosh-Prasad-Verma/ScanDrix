package api_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/pkg/models"
)

func assertPassRBAC(t *testing.T, role models.UserRole, method, path, body string, router http.Handler, secret string) {
	t.Helper()
	rec := authzRequest(t, router, secret, role, method, path, body)
	if rec.Code == http.StatusUnauthorized || rec.Code == http.StatusForbidden {
		t.Errorf("%s %s %s: expected RBAC pass (not 401/403), got %d (body %q)", role, method, path, rec.Code, rec.Body.String())
	}
}

func assertForbiddenRBAC(t *testing.T, role models.UserRole, method, path, body string, router http.Handler, secret string) {
	t.Helper()
	rec := authzRequest(t, router, secret, role, method, path, body)
	if rec.Code != http.StatusForbidden {
		t.Errorf("%s %s %s: expected 403 Forbidden, got %d (body %q)", role, method, path, rec.Code, rec.Body.String())
		return
	}
	lower := strings.ToLower(rec.Body.String())
	if !strings.Contains(lower, "permission") && !strings.Contains(lower, "forbidden") {
		t.Errorf("%s %s %s: expected RBAC denial message, got %q", role, method, path, rec.Body.String())
	}
}

// TestRouterRBACMatrix enforces the workspace role matrix across every
// authenticated route mount so Viewer/Member cannot mutate privileged state and
// read routes match policy.go/permissions.ts.
func TestRouterRBACMatrix(t *testing.T) {
	const secret = "rbac-matrix-test-secret-key-0123456789"
	router := newAuthzTestRouter(t, secret)
	randomID := uuid.New().String()

	// 1. Routes readable by ALL workspace roles (Owner, Admin, Member, Viewer).
	allReadRoutes := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/v1/rules/catalog"},
		{http.MethodGet, "/api/v1/drixy-rules/find-library-drixy-rules-buckets"},
		{http.MethodGet, "/api/v1/automations/"},
		{http.MethodGet, "/api/v1/parameters/review"},
		{http.MethodGet, "/api/v1/parameters/code-review-parameter"},
		{http.MethodGet, "/api/v1/config/centralized/status"},
		{http.MethodGet, "/api/v1/cli/config/centralized/status"},
		{http.MethodGet, "/api/v1/integration/connections"},
		{http.MethodGet, "/api/v1/integration/organization-id"},
		{http.MethodGet, "/api/v1/github/organization-name"},
		{http.MethodGet, "/api/v1/repos/"},
		{http.MethodGet, "/api/v1/cli/config/repositories/selected"},
		{http.MethodGet, "/api/v1/organization/name"},
		{http.MethodGet, "/api/v1/notifications/channels"},
		{http.MethodGet, "/api/v1/onboarding/checklist-status"},
		{http.MethodGet, "/api/v1/pull-request-messages/"},
		{http.MethodGet, "/api/v1/cockpit/access"},
		{http.MethodGet, "/api/v1/issues/"},
		{http.MethodGet, "/api/v1/teams/"},
		{http.MethodGet, "/api/v1/teams/list-with-integrations"},
	}

	// Use a dedicated router instance per section so test requests do not exhaust
	// the global per-IP rate limiter across 200+ matrix combinations.
	for _, role := range []models.UserRole{models.RoleViewer, models.RoleMember, models.RoleAdmin, models.RoleOwner} {
		for _, tc := range allReadRoutes {
			t.Run("read_all/"+string(role)+"/"+tc.path, func(t *testing.T) {
				assertPassRBAC(t, role, tc.method, tc.path, "", router, secret)
			})
		}
	}

	router = newAuthzTestRouter(t, secret)

	// 2. Rules, Parameters, Integrations, Repositories, Organization metadata, Notifications,
	//    User logs, and Checklist dismiss mutations require Admin or Owner (403 for Viewer/Member).
	adminOrOwnerOnly := []struct {
		method string
		path   string
		body   string
	}{
		// Rules / Automations mutations (including /rules/test & toggle)
		{http.MethodPost, "/api/v1/rules/test", `{"regex_rule":"foo","code_snippet":"foo"}`},
		{http.MethodPost, "/api/v1/rules/test/batch", `{}`},
		{http.MethodPost, "/api/v1/rules/", `{"name":"r"}`},
		{http.MethodDelete, "/api/v1/rules/" + randomID, ""},
		{http.MethodPost, "/api/v1/drixy-rules/change-status-drixy-rules", `{}`},
		{http.MethodPost, "/api/v1/automations/", `{"name":"a"}`},
		{http.MethodPatch, "/api/v1/automations/" + randomID + "/toggle", `{"enabled":false}`},

		// Parameters & Centralized config mutations (including legacy GET init/sync)
		{http.MethodPost, "/api/v1/parameters/create-or-update", `{"configKey":"k","configValue":{}}`},
		{http.MethodPost, "/api/v1/parameters/create-or-update-code-review", `{}`},
		{http.MethodPut, "/api/v1/parameters/review", `{}`},
		{http.MethodPut, "/api/v1/parameters/org", `{}`},
		{http.MethodDelete, "/api/v1/parameters/delete-repository-code-review-parameter", ""},
		{http.MethodGet, "/api/v1/parameters/centralized-config-init", ""},
		{http.MethodGet, "/api/v1/parameters/centralized-config-sync", ""},
		{http.MethodPost, "/api/v1/config/centralized/init", `{}`},
		{http.MethodPost, "/api/v1/config/centralized/sync", `{}`},
		{http.MethodPost, "/api/v1/config/centralized/disable", `{}`},
		{http.MethodPost, "/api/v1/cli/config/centralized/sync", `{}`},

		// Integration / GitHub mutations
		{http.MethodPost, "/api/v1/integration/connect", `{"provider":"GITHUB","access_token":"tok"}`},
		{http.MethodPost, "/api/v1/integration/test", `{"provider":"GITHUB"}`},
		{http.MethodPost, "/api/v1/integration/pm/connect", `{"platform":"JIRA","api_token":"tok"}`},
		{http.MethodPost, "/api/v1/integration/pm/export", `{}`},
		{http.MethodPut, "/api/v1/integration/pm/auto-ticket", `{}`},
		{http.MethodPost, "/api/v1/github/installation", `{"installation_id":123}`},

		// Repository configuration mutations
		{http.MethodPost, "/api/v1/repos/track", `{"namespace_path":"org/repo","default_branch":"main"}`},
		{http.MethodPost, "/api/v1/code-management/repositories", `{}`},
		{http.MethodDelete, "/api/v1/code-management/delete-integration", ""},
		{http.MethodPost, "/api/v1/cli/config/repositories/", `{}`},
		{http.MethodPatch, "/api/v1/cli/config/repositories/" + randomID + "/settings", `{}`},

		// Organization metadata, Notification channels, User audit logs, Onboarding dismiss
		{http.MethodPost, "/api/v1/organization/update-infos", `{"name":"Acme"}`},
		{http.MethodPatch, "/api/v1/organization/update-infos", `{"name":"Acme"}`},
		{http.MethodPost, "/api/v1/notifications/channels", `{"name":"ops"}`},
		{http.MethodGet, "/api/v1/user-log/code-review-settings", ""},
		{http.MethodPost, "/api/v1/user-log/status-change", `{}`},
		{http.MethodPost, "/api/v1/onboarding/checklist-dismiss", `{}`},
		{http.MethodPost, "/api/v1/pull-request-messages/", `{}`},
		{http.MethodPost, "/api/v1/billing/trial/unlocks/recalculate", `{}`},
		{http.MethodPost, "/api/v1/teams/", `{"name":"RBACTeam"}`},
	}

	for _, tc := range adminOrOwnerOnly {
		for _, deniedRole := range []models.UserRole{models.RoleViewer, models.RoleMember} {
			t.Run("admin_only_deny/"+string(deniedRole)+"/"+tc.method+"_"+tc.path, func(t *testing.T) {
				assertForbiddenRBAC(t, deniedRole, tc.method, tc.path, tc.body, router, secret)
			})
		}
		for _, allowedRole := range []models.UserRole{models.RoleAdmin, models.RoleOwner} {
			t.Run("admin_only_allow/"+string(allowedRole)+"/"+tc.method+"_"+tc.path, func(t *testing.T) {
				// Note: non-exempt /rules/ and /automations/ mutations pass RBAC then hit FeatureCustomRules entitlement gate;
				// verify specifically it is not an RBAC permissions denial ("permission" / "forbidden") when non-200.
				rec := authzRequest(t, router, secret, allowedRole, tc.method, tc.path, tc.body)
				if rec.Code == http.StatusUnauthorized {
					t.Errorf("%s %s %s: unexpected 401: %s", allowedRole, tc.method, tc.path, rec.Body.String())
				}
				if rec.Code == http.StatusForbidden {
					lower := strings.ToLower(rec.Body.String())
					if strings.Contains(lower, "insufficient permissions") {
						t.Errorf("%s %s %s: should pass RBAC but got RBAC denial: %s", allowedRole, tc.method, tc.path, rec.Body.String())
					}
				}
			})
		}
	}

	// 3. Review/Issue/Feedback/Agent actions allow Member/Admin/Owner, deny Viewer.
	router = newAuthzTestRouter(t, secret)
	memberOrAbove := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodPatch, "/api/v1/issues/" + randomID, `{"status":"RESOLVED"}`},
		{http.MethodPost, "/api/v1/findings/" + randomID + "/feedback", `{"sentiment":"HELPFUL"}`},
		{http.MethodPost, "/api/v1/agent/conversation", `{"prompt":"Explain this diff"}`},
		{http.MethodPost, "/api/v1/agent/business-rules-validation", `{"taskContext":"test","prDiff":"diff"}`},
	}

	for _, tc := range memberOrAbove {
		t.Run("viewer_deny/"+tc.method+"_"+tc.path, func(t *testing.T) {
			assertForbiddenRBAC(t, models.RoleViewer, tc.method, tc.path, tc.body, router, secret)
		})
		for _, allowedRole := range []models.UserRole{models.RoleMember, models.RoleAdmin, models.RoleOwner} {
			t.Run("member_allow/"+string(allowedRole)+"/"+tc.method+"_"+tc.path, func(t *testing.T) {
				assertPassRBAC(t, allowedRole, tc.method, tc.path, tc.body, router, secret)
			})
		}
	}

	// 4. Organization deletion and SSO/SCIM credential mutations remain Owner-only;
	//    Admin may read SSO/SCIM config status while Viewer/Member get 403 RBAC denial.
	for _, role := range []models.UserRole{models.RoleViewer, models.RoleMember, models.RoleAdmin} {
		rec := authzRequest(t, router, secret, role, http.MethodDelete, "/api/v1/organization/", "")
		if rec.Code != http.StatusForbidden {
			t.Errorf("%s DELETE /api/v1/organization/: expected 403, got %d", role, rec.Code)
		}
		for _, tc := range []struct {
			method string
			path   string
			body   string
		}{
			{http.MethodPost, "/api/v1/sso-config/", `{"protocol":"SAML"}`},
			{http.MethodPost, "/api/v1/scim-config/token", `{}`},
			{http.MethodDelete, "/api/v1/scim-config/token", ""},
		} {
			assertForbiddenRBAC(t, role, tc.method, tc.path, tc.body, router, secret)
		}
	}
	for _, role := range []models.UserRole{models.RoleViewer, models.RoleMember} {
		assertForbiddenRBAC(t, role, http.MethodGet, "/api/v1/sso-config/", "", router, secret)
		assertForbiddenRBAC(t, role, http.MethodGet, "/api/v1/scim-config/token", "", router, secret)
	}
	// Unrecognized role fails closed (401 from token validator or 403 from RBAC policy) on cockpit, DORA, checklist, and PR messages.
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/v1/cockpit/access"},
		{http.MethodGet, "/api/v1/cockpit/overview"},
		{http.MethodGet, "/api/v1/code-health/overview"},
		{http.MethodGet, "/api/v1/productivity/dora"},
		{http.MethodGet, "/api/v1/onboarding/checklist-status"},
		{http.MethodGet, "/api/v1/pull-request-messages/"},
	} {
		rec := authzRequest(t, router, secret, models.UserRole("unknown_role"), tc.method, tc.path, "")
		if rec.Code != http.StatusUnauthorized && rec.Code != http.StatusForbidden {
			t.Errorf("unknown_role %s %s: expected 401/403 fail-closed, got %d (body %q)", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}

	// 5. Workspace creation denies Viewer/Member with 403 and fails closed (503) when owner-binding persistence is unavailable.
	for _, role := range []models.UserRole{models.RoleViewer, models.RoleMember} {
		assertForbiddenRBAC(t, role, http.MethodPost, "/api/v1/workspaces/", `{"name":"RestrictedWs"}`, router, secret)
	}
	recWS := authzRequest(t, router, secret, models.RoleOwner, http.MethodPost, "/api/v1/workspaces/", `{"name":"Orphan Workspace"}`)
	if recWS.Code != http.StatusServiceUnavailable {
		t.Errorf("POST /api/v1/workspaces/ with nil repo: expected 503 fail-closed, got %d (body %q)", recWS.Code, recWS.Body.String())
	}

	// 6. Unauthenticated spot checks must return 401.
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/v1/rules/catalog"},
		{http.MethodGet, "/api/v1/parameters/review"},
		{http.MethodPost, "/api/v1/integration/connect"},
		{http.MethodPost, "/api/v1/organization/update-infos"},
		{http.MethodPost, "/api/v1/notifications/channels"},
		{http.MethodGet, "/api/v1/user-log/code-review-settings"},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("unauthenticated %s %s: expected 401, got %d", tc.method, tc.path, rec.Code)
		}
	}
}
