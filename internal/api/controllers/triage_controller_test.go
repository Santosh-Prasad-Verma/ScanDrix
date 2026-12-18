package controllers

import (
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/enterprise/rbac"
	"github.com/scandrix/backend/pkg/models"
)

func TestTriageController_RBACAndStoreFailClosed(t *testing.T) {
	pe := rbac.NewPolicyEngine()
	ctrl := NewTriageController(nil, nil, "https://app.scandrix.dev")
	router := ctrl.Routes(pe)

	wsID := uuid.New()
	userID := uuid.New()

	// Viewer cannot mutate workspace priority guidance or DNF rules
	if rec := invokeControllerAs(router, wsID, userID, models.RoleViewer, http.MethodPut, "/priority-guidance", `{"raw_instructions":"security"}`); rec.Code != http.StatusForbidden {
		t.Fatalf("Viewer PUT /priority-guidance expected 403, got %d", rec.Code)
	}
	if rec := invokeControllerAs(router, wsID, userID, models.RoleViewer, http.MethodPost, "/rules", `{"title":"rule"}`); rec.Code != http.StatusForbidden {
		t.Fatalf("Viewer POST /rules expected 403, got %d", rec.Code)
	}
	// Member cannot approve/manage workspace DNF rules (requires Admin/ManageWorkspace)
	if rec := invokeControllerAs(router, wsID, userID, models.RoleMember, http.MethodPost, "/rules/"+uuid.NewString()+"/approve", `{"activate":true}`); rec.Code != http.StatusForbidden {
		t.Fatalf("Member POST /rules/approve expected 403, got %d", rec.Code)
	}
	// Member with valid permissions gets 503 fail-closed when DB store is uninitialized
	if rec := invokeControllerAs(router, wsID, userID, models.RoleMember, http.MethodGet, "/focus", ""); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("Member GET /focus with nil store expected 503, got %d", rec.Code)
	}
}
