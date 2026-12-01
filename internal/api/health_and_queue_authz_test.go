package api_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/pkg/models"
)

// TestTenantIsolation_HealthAndQueueAuthz verifies:
//   - Mutating /api/v1/health/* endpoints (retry-dlq, outbox-events/{id}/retry) enforce Admin/Owner RBAC (403 for Member/Viewer).
//   - GET /api/v1/health/webhooks remains readable to authenticated workspace members while unauthenticated fails closed with 401.
func TestTenantIsolation_HealthAndQueueAuthz(t *testing.T) {
	const secret = "authz-test-secret-key-abcdefghijklmnop"
	router := newAuthzTestRouter(t, secret)
	eventID := uuid.New()

	mutations := []string{
		"/api/v1/health/retry-dlq",
		"/api/v1/health/outbox-events/" + eventID.String() + "/retry",
	}

	for _, role := range []models.UserRole{models.RoleViewer, models.RoleMember} {
		for _, path := range mutations {
			rec := authzRequest(t, router, secret, role, http.MethodPost, path, "")
			if rec.Code != http.StatusForbidden {
				t.Errorf("%s POST %s: expected 403 Forbidden, got %d (body %q)", role, path, rec.Code, rec.Body.String())
			}
		}
	}

	for _, role := range []models.UserRole{models.RoleViewer, models.RoleMember, models.RoleAdmin, models.RoleOwner} {
		rec := authzRequest(t, router, secret, role, http.MethodGet, "/api/v1/health/webhooks", "")
		if rec.Code == http.StatusUnauthorized || rec.Code == http.StatusForbidden {
			t.Errorf("%s GET /api/v1/health/webhooks: expected authz pass, got %d (body %q)", role, rec.Code, rec.Body.String())
		}
	}

	// Unauthenticated callers rejected cleanly.
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/api/v1/health/retry-dlq"},
		{http.MethodGet, "/api/v1/workflow-queue/metrics"},
		{http.MethodGet, "/api/v1/workflow-queue/jobs/" + eventID.String()},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("unauth %s %s: expected 401, got %d", tc.method, tc.path, rec.Code)
		}
	}
}
