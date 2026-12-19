package controllers

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/pkg/models"
)

func withAuthContext(r *http.Request) *http.Request {
	wsID := uuid.New()
	ctx := auth.WithWorkspaceContext(r.Context(), wsID)
	ctx = auth.WithAccountContext(ctx, &models.AccountProfile{
		ID:          uuid.New(),
		WorkspaceID: wsID,
		Email:       "tester@scandrix.dev",
		Role:        models.RoleOwner,
	})
	return r.WithContext(ctx)
}

func TestAnalyticsSuiteControllerValidation(t *testing.T) {
	ctrl := NewAnalyticsSuiteController(nil)
	router := ctrl.Routes(nil)

	cases := []struct {
		name   string
		path   string
		status int
	}{
		{
			name:   "missing workspace context",
			path:   "/analytics/pr-reviews/summary",
			status: http.StatusUnauthorized,
		},
		{
			name:   "invalid start date",
			path:   "/analytics/pr-reviews/summary?start=not-a-date",
			status: http.StatusBadRequest,
		},
		{
			name:   "window exceeds 366 days",
			path:   "/analytics/pr-reviews/summary?start=2025-01-01&end=2026-12-01",
			status: http.StatusBadRequest,
		},
		{
			name:   "invalid repositoryId",
			path:   "/analytics/pr-reviews/pre-merge-checks?repositoryId=bad-uuid",
			status: http.StatusBadRequest,
		},
		{
			name:   "invalid limit",
			path:   "/analytics/pr-reviews/review-details?limit=999",
			status: http.StatusBadRequest,
		},
		{
			name:   "unsupported domain",
			path:   "/analytics/domains/unknown-module",
			status: http.StatusBadRequest,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			if tc.status != http.StatusUnauthorized {
				req = withAuthContext(req)
			}
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != tc.status {
				t.Fatalf("GET %s expected status %d, got %d (%s)", tc.path, tc.status, rec.Code, rec.Body.String())
			}
		})
	}
}
