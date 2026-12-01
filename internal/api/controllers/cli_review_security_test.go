package controllers_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/scandrix/backend/internal/api/controllers"
	"github.com/scandrix/backend/internal/clireview"
	"github.com/scandrix/backend/internal/rules"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setupSecureCliReviewTest(maxConcurrentPerTeam int) (*controllers.CliReviewController, *clireview.SessionStore, *clireview.KeyValidator) {
	evaluator, _ := rules.NewEvaluator(rules.DefaultCatalog())
	authLimiter := clireview.NewAuthenticatedRateLimiter(maxConcurrentPerTeam)
	engine := clireview.NewEngine(evaluator, authLimiter)
	keyValidator := clireview.NewKeyValidator("jwt-secret-for-test-32bytes-12345", nil)

	keyValidator.RegisterTeamKey("scandrix_team_org_1", clireview.TeamKeyRecord{
		KeyID:          "key-1",
		TeamID:         "team-1",
		TeamName:       "Team One",
		OrganizationID: "org-1",
		OrgName:        "Org One",
		Active:         true,
	})
	keyValidator.RegisterTeamKey("scandrix_team_org_2", clireview.TeamKeyRecord{
		KeyID:          "key-2",
		TeamID:         "team-2",
		TeamName:       "Team Two",
		OrganizationID: "org-2",
		OrgName:        "Org Two",
		Active:         true,
	})

	trialLimiter := clireview.NewTrialRateLimiter(2, time.Hour)
	sessionStore := clireview.NewSessionStore()
	ingester := clireview.NewSessionIngester(sessionStore, clireview.NewSessionClassifier())
	ctrl := controllers.NewCliReviewController(engine, keyValidator, trialLimiter, ingester, sessionStore)
	return ctrl, sessionStore, keyValidator
}

func TestCliReviewSecurity_SessionsAndMemoryRequireAuthAndTenantIsolation(t *testing.T) {
	ctrl, store, _ := setupSecureCliReviewTest(5)
	sessionRouter := ctrl.SessionsRoutes()
	memoryRouter := ctrl.MemoryRoutes()

	t.Run("unauthenticated requests to sessions and memory return 401", func(t *testing.T) {
		reqEv := httptest.NewRequest(http.MethodPost, "/events", bytes.NewBufferString(`{"sessionId":"s1","eventType":"stop"}`))
		recEv := httptest.NewRecorder()
		sessionRouter.ServeHTTP(recEv, reqEv)
		assert.Equal(t, http.StatusUnauthorized, recEv.Code)

		reqMem := httptest.NewRequest(http.MethodPost, "/captures", bytes.NewBufferString(`{"captureId":"c1","summary":"secret"}`))
		recMem := httptest.NewRecorder()
		memoryRouter.ServeHTTP(recMem, reqMem)
		assert.Equal(t, http.StatusUnauthorized, recMem.Code)
	})

	t.Run("spoofed organizationId and teamId are overwritten with verified tenant", func(t *testing.T) {
		reqEv := httptest.NewRequest(http.MethodPost, "/events", bytes.NewBufferString(`{
			"sessionId":"sess-org1",
			"organizationId":"victim-org",
			"teamId":"victim-team",
			"eventType":"stop",
			"payload":{"summary":"test summary"}
		}`))
		reqEv.Header.Set("X-Team-Key", "scandrix_team_org_1")
		recEv := httptest.NewRecorder()
		sessionRouter.ServeHTTP(recEv, reqEv)
		require.Equal(t, http.StatusCreated, recEv.Code, recEv.Body.String())

		capEv, ok := store.GetCapture("sess-org1")
		require.True(t, ok)
		assert.Equal(t, "org-1", capEv.OrganizationID)
		assert.Equal(t, "team-1", capEv.TeamID)

		reqMem := httptest.NewRequest(http.MethodPost, "/captures", bytes.NewBufferString(`{
			"captureId":"cap-org1",
			"organizationId":"victim-org",
			"teamId":"victim-team",
			"summary":"mem summary"
		}`))
		reqMem.Header.Set("X-Team-Key", "scandrix_team_org_1")
		recMem := httptest.NewRecorder()
		memoryRouter.ServeHTTP(recMem, reqMem)
		require.Equal(t, http.StatusCreated, recMem.Code, recMem.Body.String())

		capMem, ok := store.GetCapture("cap-org1")
		require.True(t, ok)
		assert.Equal(t, "org-1", capMem.OrganizationID)
		assert.Equal(t, "team-1", capMem.TeamID)
	})

	t.Run("cross-tenant overwrite of existing session or capture returns 403", func(t *testing.T) {
		reqEv := httptest.NewRequest(http.MethodPost, "/events", bytes.NewBufferString(`{
			"sessionId":"sess-org1",
			"eventType":"stop"
		}`))
		reqEv.Header.Set("X-Team-Key", "scandrix_team_org_2")
		recEv := httptest.NewRecorder()
		sessionRouter.ServeHTTP(recEv, reqEv)
		assert.Equal(t, http.StatusForbidden, recEv.Code)

		reqMem := httptest.NewRequest(http.MethodPost, "/captures", bytes.NewBufferString(`{
			"captureId":"cap-org1",
			"summary":"hijack"
		}`))
		reqMem.Header.Set("X-Team-Key", "scandrix_team_org_2")
		recMem := httptest.NewRecorder()
		memoryRouter.ServeHTTP(recMem, reqMem)
		assert.Equal(t, http.StatusForbidden, recMem.Code)
	})
}

func TestCliReviewSecurity_TrialLimiterBoundToClientIPNotFingerprint(t *testing.T) {
	ctrl, _, _ := setupSecureCliReviewTest(5)
	trialRouter := ctrl.TrialRoutes()

	for i, fp := range []string{"fp-rotate-1", "fp-rotate-2"} {
		body, _ := json.Marshal(map[string]any{
			"diff":        "diff --git a/a.go b/a.go\n+var x = 1",
			"fingerprint": fp,
		})
		req := httptest.NewRequest(http.MethodPost, "/review", bytes.NewReader(body))
		req.RemoteAddr = "198.51.100.42:54321"
		rec := httptest.NewRecorder()
		trialRouter.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusOK, rec.Code, "attempt %d failed: %s", i+1, rec.Body.String())
	}

	// 3rd request from same IP with brand new fingerprint AND X-Fingerprint header MUST hit 429
	body3, _ := json.Marshal(map[string]any{
		"diff":        "diff --git a/a.go b/a.go\n+var x = 3",
		"fingerprint": "fp-rotate-3",
	})
	req3 := httptest.NewRequest(http.MethodPost, "/review", bytes.NewReader(body3))
	req3.RemoteAddr = "198.51.100.42:54322"
	req3.Header.Set("X-Fingerprint", "fp-header-spoof")
	rec3 := httptest.NewRecorder()
	trialRouter.ServeHTTP(rec3, req3)
	assert.Equal(t, http.StatusTooManyRequests, rec3.Code, "rotating fingerprint must not bypass IP rate limit")

	// Status check from same IP (with new query fingerprint) also reports 0 remaining
	reqStatus := httptest.NewRequest(http.MethodGet, "/status?fingerprint=brand-new-fp", nil)
	reqStatus.RemoteAddr = "198.51.100.42:54323"
	recStatus := httptest.NewRecorder()
	trialRouter.ServeHTTP(recStatus, reqStatus)
	require.Equal(t, http.StatusOK, recStatus.Code)
	var statusResp map[string]any
	require.NoError(t, json.Unmarshal(recStatus.Body.Bytes(), &statusResp))
	assert.Equal(t, false, statusResp["allowed"])
	assert.Equal(t, float64(0), statusResp["remaining"])

	// Empty RemoteAddr rejects with 400 rather than minting an empty/bypassable bucket
	reqNoIP := httptest.NewRequest(http.MethodPost, "/review", bytes.NewReader(body3))
	reqNoIP.RemoteAddr = ""
	recNoIP := httptest.NewRecorder()
	trialRouter.ServeHTTP(recNoIP, reqNoIP)
	assert.Equal(t, http.StatusBadRequest, recNoIP.Code)
}

func TestCliReviewSecurity_FastModeEnforcesTeamRateLimiter(t *testing.T) {
	evaluator, _ := rules.NewEvaluator(rules.DefaultCatalog())
	// Limit team concurrency to 1 slot and occupy it via a background async job or manual slot acquisition
	authLimiter := clireview.NewAuthenticatedRateLimiter(1)
	require.True(t, authLimiter.Acquire("team-1"))
	defer authLimiter.Release("team-1")

	engine := clireview.NewEngine(evaluator, authLimiter)
	keyValidator := clireview.NewKeyValidator("jwt-secret-for-test-32bytes-12345", nil)
	keyValidator.RegisterTeamKey("scandrix_team_org_1", clireview.TeamKeyRecord{
		KeyID:          "key-1",
		TeamID:         "team-1",
		OrganizationID: "org-1",
		Active:         true,
	})
	ctrl := controllers.NewCliReviewController(engine, keyValidator, nil, nil, nil)
	router := ctrl.ReviewRoutes()

	req := httptest.NewRequest(http.MethodPost, "/", bytes.NewBufferString(`{
		"diff":"diff --git a/a.go b/a.go\n+func Hello(){}",
		"config":{"fast":true}
	}`))
	req.Header.Set("X-Team-Key", "scandrix_team_org_1")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusTooManyRequests, rec.Code, "fast mode must enforce team concurrency limit, got %d: %s", rec.Code, rec.Body.String())

	// Also make sure concurrent fast mode releases its slot on completion
	authLimiter.Release("team-1")
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		reqOK := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/", bytes.NewBufferString(`{
			"diff":"diff --git a/a.go b/a.go\n+func Hello(){}",
			"config":{"fast":true}
		}`))
		reqOK.Header.Set("X-Team-Key", "scandrix_team_org_1")
		recOK := httptest.NewRecorder()
		router.ServeHTTP(recOK, reqOK)
		assert.Equal(t, http.StatusOK, recOK.Code)
	}()
	wg.Wait()
	require.True(t, authLimiter.Acquire("team-1"), "fast mode must release its limiter slot when finished")
}
