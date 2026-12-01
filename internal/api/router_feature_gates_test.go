package api_test

import (
	"net/http"
	"testing"

	"github.com/scandrix/backend/pkg/models"
)

func TestCommunityFeatureGatesBlockUnentitledPaidRoutes(t *testing.T) {
	const secret = "feature-gates-test-secret-key-0123456789"
	router := newAuthzTestRouter(t, secret)

	// Community tier owner must be denied (403 Forbidden) on all paid feature routes.
	paidRoutes := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/api/v1/cockpit/overview", ""},
		{http.MethodGet, "/api/v1/cockpit/review-summary", ""},
		{http.MethodGet, "/api/v1/cockpit/suggestions", ""},
		{http.MethodGet, "/api/v1/review-analytics/suggestions", ""},
		{http.MethodGet, "/api/v1/review-analytics/tables/drixy-rules-health", ""},
		{http.MethodGet, "/api/v1/code-health/overview", ""},
		{http.MethodGet, "/api/v1/productivity/dora", ""},
		{http.MethodGet, "/api/v1/security-scans/", ""},
		{http.MethodGet, "/api/v1/code-review/custom-agents/", ""},
		{http.MethodPost, "/api/v1/code-review/risk/analyze", `{}`},
		{http.MethodGet, "/api/v1/business-logic/rules", ""},
		{http.MethodPost, "/api/v1/drixy-rules/change-status-drixy-rules", `{"ruleIds":["r1"],"status":"active"}`},
	}

	for _, tc := range paidRoutes {
		t.Run(tc.method+"_"+tc.path, func(t *testing.T) {
			rec := authzRequest(t, router, secret, models.RoleOwner, tc.method, tc.path, tc.body)
			if rec.Code != http.StatusForbidden {
				t.Errorf("Community workspace calling %s %s: expected 403 Forbidden, got %d (body: %s)",
					tc.method, tc.path, rec.Code, rec.Body.String())
			}
		})
	}

	// /cockpit/access stays readable on Community so dashboard renders upgrade CTA cleanly.
	recAccess := authzRequest(t, router, secret, models.RoleOwner, http.MethodGet, "/api/v1/cockpit/access", "")
	if recAccess.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/cockpit/access must return 200 on Community, got %d: %s", recAccess.Code, recAccess.Body.String())
	}
}
