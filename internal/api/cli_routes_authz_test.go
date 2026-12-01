package api_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/scandrix/backend/pkg/models"
)

func TestCLIRoutesAuthz_RequireAuthentication(t *testing.T) {
	const secret = "authz-test-secret-key-abcdefghijklmnop"
	router := newAuthzTestRouter(t, secret)

	protectedPosts := []struct {
		path string
		body string
	}{
		{path: "/api/v1/cli/sessions/events", body: `{"sessionId":"s1","eventType":"stop"}`},
		{path: "/api/v1/cli/memory/captures", body: `{"captureId":"c1","summary":"s"}`},
		{path: "/api/v1/cli/review", body: `{"diff":"diff --git a/a b/a"}`},
	}

	for _, tc := range protectedPosts {
		req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("unauthenticated POST %s: expected 401, got %d (body %q)", tc.path, rec.Code, rec.Body.String())
		}

		// Authenticated workspace member passes middleware & controller auth
		authRec := authzRequest(t, router, secret, models.RoleMember, http.MethodPost, tc.path, tc.body)
		if authRec.Code == http.StatusUnauthorized || authRec.Code == http.StatusForbidden {
			t.Errorf("authenticated POST %s: unexpected status %d (body %q)", tc.path, authRec.Code, authRec.Body.String())
		}
	}
}
