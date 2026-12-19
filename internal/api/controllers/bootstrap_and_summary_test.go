package controllers_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/api/controllers"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/enterprise/license"
	"github.com/scandrix/backend/pkg/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBillingEntitlementSummary_ReturnsSingleHopPayload(t *testing.T) {
	wsID := uuid.New()
	repo := newMockBillingRepo()
	repo.workspacePlans[wsID] = &models.WorkspacePlanDetails{
		PlanTier:           "TEAM",
		TotalSeats:         10,
		SubscriptionStatus: "active",
	}

	ctrl := controllers.NewBillingController(nil, repo, nil, "")
	ctrl.WithLicenseResolver(license.NewResolver(nil, nil))

	ctx := context.WithValue(context.Background(), auth.WorkspaceContextKey, wsID)
	req := httptest.NewRequest(http.MethodGet, "/entitlement-summary", nil).WithContext(ctx)
	rec := httptest.NewRecorder()
	ctrl.ProtectedRoutes().ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	var body struct {
		OrgStatus     map[string]any               `json:"orgStatus"`
		WorkspacePlan *models.WorkspacePlanDetails `json:"workspacePlan"`
		Access        any                          `json:"access"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.NotNil(t, body.OrgStatus)
	assert.Equal(t, "COMMUNITY", body.OrgStatus["plan"])
	require.NotNil(t, body.WorkspacePlan)
	assert.Equal(t, "TEAM", body.WorkspacePlan.PlanTier)
	assert.Equal(t, 10, body.WorkspacePlan.TotalSeats)
}

func TestBootstrapController_EnforcesRBACPerSection(t *testing.T) {
	wsID := uuid.New()
	repo := newMockBillingRepo()
	repo.workspacePlans[wsID] = &models.WorkspacePlanDetails{
		PlanTier:           "TEAM",
		SubscriptionStatus: "active",
	}

	billingCtrl := controllers.NewBillingController(nil, repo, nil, "").WithLicenseResolver(license.NewResolver(nil, nil))
	paramCtrl := controllers.NewParametersController(nil)
	orgCtrl := controllers.NewOrganizationController(nil)
	orgParamCtrl := controllers.NewOrganizationParametersController(nil)
	permCtrl := controllers.NewPermissionsController(nil)
	capsCtrl := controllers.NewCapabilitiesController(license.NewResolver(nil, nil))
	licCtrl := controllers.NewLicenseController(nil)
	teamCtrl := controllers.NewTeamController(nil)

	bootstrap := controllers.NewBootstrapController(controllers.BootstrapConfig{
		Teams:        teamCtrl,
		Parameters:   paramCtrl,
		OrgParams:    orgParamCtrl,
		Organization: orgCtrl,
		Permissions:  permCtrl,
		Capabilities: capsCtrl,
		License:      licCtrl,
		Billing:      billingCtrl,
	})

	// 1. Member can read workspace bootstrap shell, but receives nil for billing summary & licensed seats.
	memberCtx := context.WithValue(context.Background(), auth.WorkspaceContextKey, wsID)
	memberCtx = auth.WithAccountContext(memberCtx, &models.AccountProfile{
		ID:          uuid.New(),
		WorkspaceID: wsID,
		Role:        models.RoleMember,
	})
	reqMember := httptest.NewRequest(http.MethodGet, "/bootstrap", nil).WithContext(memberCtx)
	recMember := httptest.NewRecorder()
	bootstrap.Routes().ServeHTTP(recMember, reqMember)
	require.Equal(t, http.StatusOK, recMember.Code)

	var memberResp struct {
		WorkspaceID              string         `json:"workspaceId"`
		EntitlementSummary       map[string]any `json:"entitlementSummary"`
		UsersWithAssignedLicense any            `json:"usersWithAssignedLicense"`
		PlatformConfigs          map[string]any `json:"platformConfigs"`
		Access                   struct {
			CanReadBilling   bool `json:"canReadBilling"`
			CanManageMembers bool `json:"canManageMembers"`
		} `json:"access"`
	}
	require.NoError(t, json.Unmarshal(recMember.Body.Bytes(), &memberResp))
	assert.Equal(t, wsID.String(), memberResp.WorkspaceID)
	assert.False(t, memberResp.Access.CanReadBilling)
	assert.False(t, memberResp.Access.CanManageMembers)
	assert.Nil(t, memberResp.EntitlementSummary)
	assert.Nil(t, memberResp.UsersWithAssignedLicense)
	require.NotNil(t, memberResp.PlatformConfigs)

	// 2. Owner receives both entitlementSummary and usersWithAssignedLicense.
	ownerCtx := context.WithValue(context.Background(), auth.WorkspaceContextKey, wsID)
	ownerCtx = auth.WithAccountContext(ownerCtx, &models.AccountProfile{
		ID:          uuid.New(),
		WorkspaceID: wsID,
		Role:        models.RoleOwner,
	})
	reqOwner := httptest.NewRequest(http.MethodGet, "/bootstrap", nil).WithContext(ownerCtx)
	recOwner := httptest.NewRecorder()
	bootstrap.Routes().ServeHTTP(recOwner, reqOwner)
	require.Equal(t, http.StatusOK, recOwner.Code)

	var ownerResp struct {
		EntitlementSummary       map[string]any `json:"entitlementSummary"`
		UsersWithAssignedLicense []any          `json:"usersWithAssignedLicense"`
		Access                   struct {
			CanReadBilling   bool `json:"canReadBilling"`
			CanManageMembers bool `json:"canManageMembers"`
		} `json:"access"`
	}
	require.NoError(t, json.Unmarshal(recOwner.Body.Bytes(), &ownerResp))
	assert.True(t, ownerResp.Access.CanReadBilling)
	assert.True(t, ownerResp.Access.CanManageMembers)
	require.NotNil(t, ownerResp.EntitlementSummary)
	assert.NotNil(t, ownerResp.UsersWithAssignedLicense)
	_ = time.Second
}
