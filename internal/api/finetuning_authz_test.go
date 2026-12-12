package api_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/pkg/models"
)

// TestFineTuningRoutesRequireWorkspaceUpdate locks down the fine-tuning dataset
// export endpoints so viewers and regular members cannot extract workspace PR
// diffs and feedback corpora, and cross-tenant workspaceId path overrides fail closed.
func TestFineTuningRoutesRequireWorkspaceUpdate(t *testing.T) {
	const secret = "authz-test-secret-key-abcdefghijklmnop"
	router := newAuthzTestRouter(t, secret)
	otherWsID := uuid.New()

	paths := []string{
		"/api/v1/finetuning/export",
		"/api/v1/finetuning/" + otherWsID.String() + "/export",
	}

	for _, role := range []models.UserRole{models.RoleViewer, models.RoleMember} {
		for _, path := range paths {
			rec := authzRequest(t, router, secret, role, http.MethodGet, path, "")
			if rec.Code != http.StatusForbidden {
				t.Errorf("%s GET %s: expected 403, got %d (body %q)", role, path, rec.Code, rec.Body.String())
			}
		}
	}

	// Admin and Owner hold workspace update authority: same-workspace request passes
	// RBAC and reaches the controller (503 when nil repo), while cross-tenant path ID
	// must still return 403 Forbidden.
	for _, role := range []models.UserRole{models.RoleAdmin, models.RoleOwner} {
		recSame := authzRequest(t, router, secret, role, http.MethodGet, "/api/v1/finetuning/export", "")
		if recSame.Code == http.StatusUnauthorized || recSame.Code == http.StatusForbidden || recSame.Code >= 500 && recSame.Code != http.StatusServiceUnavailable {
			t.Errorf("%s GET /api/v1/finetuning/export: unexpected status %d (body %q)", role, recSame.Code, recSame.Body.String())
		}

		recOther := authzRequest(t, router, secret, role, http.MethodGet, "/api/v1/finetuning/"+otherWsID.String()+"/export", "")
		if recOther.Code != http.StatusForbidden {
			t.Errorf("%s cross-tenant GET: expected 403, got %d (body %q)", role, recOther.Code, recOther.Body.String())
		}
	}

	// Unauthenticated callers must receive 401.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/finetuning/export", nil)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("unauthenticated GET /api/v1/finetuning/export: expected 401, got %d", rec.Code)
	}
}
