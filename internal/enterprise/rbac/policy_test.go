package rbac_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/enterprise/rbac"
	"github.com/scandrix/backend/pkg/models"
)

func TestRBACPermissionsAndCASLCan(t *testing.T) {
	pe := rbac.NewPolicyEngine()

	// Owner: full manage on everything
	if !pe.Can(models.RoleOwner, rbac.ActionDelete, rbac.ResourceWorkspace) {
		t.Error("expected owner to be able to delete workspace")
	}
	if !pe.Can(models.RoleOwner, rbac.ActionManage, rbac.ResourceBilling) {
		t.Error("expected owner to be able to manage billing")
	}

	// Admin: can manage rules, but cannot delete workspace
	if !pe.Can(models.RoleAdmin, rbac.ActionCreate, rbac.ResourceRules) {
		t.Error("expected admin to be able to create rules")
	}
	if !pe.Can(models.RoleAdmin, rbac.ActionUpdate, rbac.ResourceRules) {
		t.Error("expected admin to be able to update rules")
	}
	if pe.Can(models.RoleAdmin, rbac.ActionDelete, rbac.ResourceWorkspace) {
		t.Error("expected admin to be DENIED deleting workspace")
	}

	// Member: can create reviews, but cannot create rules
	if !pe.Can(models.RoleMember, rbac.ActionCreate, rbac.ResourceReviews) {
		t.Error("expected member to be able to create reviews")
	}
	if pe.Can(models.RoleMember, rbac.ActionCreate, rbac.ResourceRules) {
		t.Error("expected member to be DENIED creating rules")
	}

	// Viewer: read only
	if !pe.Can(models.RoleViewer, rbac.ActionRead, rbac.ResourceReviews) {
		t.Error("expected viewer to be able to read reviews")
	}
	if pe.Can(models.RoleViewer, rbac.ActionCreate, rbac.ResourceReviews) {
		t.Error("expected viewer to be DENIED creating reviews")
	}
}

func TestRBACMiddlewareEnforcement(t *testing.T) {
	pe := rbac.NewPolicyEngine()
	nextHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"success"}`))
	})

	mw := rbac.RequirePolicy(pe, rbac.ActionCreate, rbac.ResourceRules)(nextHandler)

	// 1. Unauthorized when missing context
	reqUnauth := httptest.NewRequest("POST", "/rules", nil)
	rrUnauth := httptest.NewRecorder()
	mw.ServeHTTP(rrUnauth, reqUnauth)
	if rrUnauth.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 Unauthorized, got %d", rrUnauth.Code)
	}

	// 2. Forbidden when Member tries to create rule
	memberProfile := &models.AccountProfile{
		ID:          uuid.New(),
		WorkspaceID: uuid.New(),
		Role:        models.RoleMember,
	}
	ctxMember := auth.WithAccountContext(context.Background(), memberProfile)
	reqMember := httptest.NewRequest("POST", "/rules", nil).WithContext(ctxMember)
	rrMember := httptest.NewRecorder()
	mw.ServeHTTP(rrMember, reqMember)
	if rrMember.Code != http.StatusForbidden {
		t.Fatalf("expected 403 Forbidden for member creating rule, got %d", rrMember.Code)
	}

	// 3. Allowed when Admin creates rule
	adminProfile := &models.AccountProfile{
		ID:          uuid.New(),
		WorkspaceID: uuid.New(),
		Role:        models.RoleAdmin,
	}
	ctxAdmin := auth.WithAccountContext(context.Background(), adminProfile)
	reqAdmin := httptest.NewRequest("POST", "/rules", nil).WithContext(ctxAdmin)
	rrAdmin := httptest.NewRecorder()
	mw.ServeHTTP(rrAdmin, reqAdmin)
	if rrAdmin.Code != http.StatusOK {
		t.Fatalf("expected 200 OK for admin creating rule, got %d", rrAdmin.Code)
	}
}

func TestOwnerIsAllowedRegardlessOfRoleCasing(t *testing.T) {
	engine := rbac.NewPolicyEngine()

	// The Postgres enum stores lowercase; the Go constants are uppercase. An
	// owner arriving in either spelling must retain full access.
	for _, role := range []models.UserRole{"owner", "OWNER", "Owner", " owner "} {
		if !engine.Can(role, rbac.ActionManage, rbac.ResourceRules) {
			t.Errorf("role %q should be allowed to manage rules", role)
		}
		if !engine.Can(role, rbac.ActionManage, rbac.ResourceMembers) {
			t.Errorf("role %q should be allowed to manage members", role)
		}
		if !engine.Can(role, rbac.ActionRead, rbac.ResourceBilling) {
			t.Errorf("role %q should be allowed to read billing", role)
		}
	}
}

func TestNormalizeRole(t *testing.T) {
	cases := map[models.UserRole]models.UserRole{
		"owner":   models.RoleOwner,
		"OWNER":   models.RoleOwner,
		"admin":   models.RoleAdmin,
		"MEMBER":  models.RoleMember,
		"viewer":  models.RoleViewer,
		"unknown": "UNKNOWN",
	}
	for in, want := range cases {
		if got := rbac.NormalizeRole(in); got != want {
			t.Errorf("NormalizeRole(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestNonOwnerStillDeniedManageOnRules(t *testing.T) {
	engine := rbac.NewPolicyEngine()

	if engine.Can("member", rbac.ActionManage, rbac.ResourceRules) {
		t.Error("a member must not be allowed to manage rules")
	}
	if engine.Can("viewer", rbac.ActionManage, rbac.ResourceMembers) {
		t.Error("a viewer must not be allowed to manage members")
	}
}

func TestSecurityThreeTierRBAC(t *testing.T) {
	pe := rbac.NewPolicyEngine()

	// Security Read tier: Viewer, Member, Admin, Owner can all read security findings/scans
	for _, role := range []models.UserRole{models.RoleViewer, models.RoleMember, models.RoleAdmin, models.RoleOwner} {
		if !pe.Can(role, rbac.ActionRead, rbac.ResourceSecurity) {
			t.Errorf("role %q must have security read access", role)
		}
		if err := pe.CheckPermission(role, rbac.PermSecurityRead); err != nil {
			t.Errorf("role %q failed PermSecurityRead: %v", role, err)
		}
	}

	// Security Write tier: Viewer denied; Member, Admin, Owner allowed
	if pe.Can(models.RoleViewer, rbac.ActionCreate, rbac.ResourceSecurity) || pe.Can(models.RoleViewer, rbac.ActionUpdate, rbac.ResourceSecurity) {
		t.Error("viewer must be denied security write access")
	}
	if err := pe.CheckPermission(models.RoleViewer, rbac.PermSecurityWrite); err == nil {
		t.Error("viewer must fail PermSecurityWrite")
	}
	for _, role := range []models.UserRole{models.RoleMember, models.RoleAdmin, models.RoleOwner} {
		if !pe.Can(role, rbac.ActionUpdate, rbac.ResourceSecurity) {
			t.Errorf("role %q must have security write access", role)
		}
		if err := pe.CheckPermission(role, rbac.PermSecurityWrite); err != nil {
			t.Errorf("role %q failed PermSecurityWrite: %v", role, err)
		}
	}

	// Security Admin tier: Viewer & Member denied; Admin & Owner allowed
	if pe.Can(models.RoleMember, rbac.ActionManage, rbac.ResourceSecurity) {
		t.Error("member must be denied security admin manage access")
	}
	if err := pe.CheckPermission(models.RoleMember, rbac.PermSecurityAdmin); err == nil {
		t.Error("member must fail PermSecurityAdmin")
	}
	for _, role := range []models.UserRole{models.RoleAdmin, models.RoleOwner} {
		if !pe.Can(role, rbac.ActionManage, rbac.ResourceSecurity) {
			t.Errorf("role %q must have security admin manage access", role)
		}
		if err := pe.CheckPermission(role, rbac.PermSecurityAdmin); err != nil {
			t.Errorf("role %q failed PermSecurityAdmin: %v", role, err)
		}
	}
}
