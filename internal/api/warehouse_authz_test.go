package api_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/pkg/models"
)

// TestWarehouseRoutesRequireWorkspaceUpdate verifies that Member and Viewer roles
// are rejected by RBAC (403 "Insufficient permissions") ahead of entitlement checks,
// while Admin/Owner pass RBAC and unauthenticated callers receive 401.
func TestWarehouseRoutesRequireWorkspaceUpdate(t *testing.T) {
	const secret = "authz-test-secret-key-abcdefghijklmnop"
	router := newAuthzTestRouter(t, secret)
	otherWsID := uuid.New()

	cases := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/api/v1/analytics/warehouse/config", ""},
		{http.MethodGet, "/api/v1/analytics/warehouse/" + otherWsID.String() + "/config", ""},
		{http.MethodPut, "/api/v1/analytics/warehouse/config", `{"type":"snowflake"}`},
		{http.MethodPost, "/api/v1/analytics/warehouse/test", `{"type":"snowflake"}`},
		{http.MethodPost, "/api/v1/analytics/warehouse/sync?dry_run=true", ""},
		{http.MethodGet, "/api/v1/analytics/warehouse/history", ""},
		{http.MethodGet, "/api/v1/analytics/warehouse/schema-ddl", ""},
		{http.MethodGet, "/api/v1/analytics/warehouse/preview-payload", ""},
	}

	for _, role := range []models.UserRole{models.RoleViewer, models.RoleMember} {
		for _, tc := range cases {
			rec := authzRequest(t, router, secret, role, tc.method, tc.path, tc.body)
			if rec.Code != http.StatusForbidden {
				t.Errorf("%s %s %s: expected 403 Forbidden, got %d (body %q)",
					role, tc.method, tc.path, rec.Code, rec.Body.String())
			}
			// Must be rejected by RBAC specifically (before reaching feature gate).
			if !strings.Contains(strings.ToLower(rec.Body.String()), "permission") &&
				!strings.Contains(strings.ToLower(rec.Body.String()), "forbidden") {
				t.Errorf("%s %s %s: expected RBAC denial body, got %q", role, tc.method, tc.path, rec.Body.String())
			}
		}
	}

	// Admin/Owner must NOT hit RBAC denial (here router has no paid enterprise license,
	// so entitlement gate responds with upgrade prompt rather than RBAC permission error).
	for _, role := range []models.UserRole{models.RoleAdmin, models.RoleOwner} {
		rec := authzRequest(t, router, secret, role, http.MethodGet, "/api/v1/analytics/warehouse/config", "")
		if strings.Contains(strings.ToLower(rec.Body.String()), "permission") {
			t.Errorf("%s should pass RBAC on warehouse endpoints, got permission denial %q", role, rec.Body.String())
		}
	}

	// Unauthenticated request must return 401.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/analytics/warehouse/config", nil)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("unauthenticated GET /api/v1/analytics/warehouse/config: expected 401, got %d", rec.Code)
	}
}
