package controllers_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/scandrix/backend/internal/api/controllers"
	"github.com/scandrix/backend/internal/api/middleware"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/cache"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/pkg/models"
	"github.com/stretchr/testify/require"
)

type seatQuotaSAMLRepo struct {
	*stubSAMLAuthRepo
	seatLimit int
}

func (s *seatQuotaSAMLRepo) GetActiveLicense(_ context.Context, wsID uuid.UUID) (*models.OrganizationLicense, error) {
	return &models.OrganizationLicense{
		WorkspaceID: wsID,
		PlanTier:    "ENTERPRISE",
		TotalSeats:  s.seatLimit,
	}, nil
}

func (s *seatQuotaSAMLRepo) CountSeats(_ context.Context, wsID uuid.UUID) (int, error) {
	count := 0
	for _, u := range s.usersByEmail {
		if u != nil && u.OrganizationID != nil && *u.OrganizationID == wsID &&
			(u.Status == "active" || u.Status == "pending" || u.Status == "awaiting_approval" || u.Status == "pending_email") {
			count++
		}
	}
	return count, nil
}

func TestB4_SAMLACS_CSRFExemption_SeatQuota_And_DynamicExpiresIn(t *testing.T) {
	t.Setenv("APP_ENV", "test")

	orgID := uuid.New()
	now := time.Now().UTC()
	appBase := "https://api.scandrix.dev"
	audience := appBase + "/api/v1/auth/saml/metadata"

	repo := &seatQuotaSAMLRepo{
		stubSAMLAuthRepo: newStubSAMLAuthRepo(),
		seatLimit:        2,
	}
	repo.domainToOrg["acme.com"] = orgID

	b64U1, certU1 := signTestSAMLResponse(t, "_b4_assert_u1", "https://idp.acme.com", "alice@acme.com", audience, now)
	b64U2, certU2 := signTestSAMLResponse(t, "_b4_assert_u2", "https://idp.acme.com", "bob@acme.com", audience, now)
	b64U3, certU3 := signTestSAMLResponse(t, "_b4_assert_u3", "https://idp.acme.com", "charlie@acme.com", audience, now)
	b64U1LoginAgain, certU1Again := signTestSAMLResponse(t, "_b4_assert_u1_login2", "https://idp.acme.com", "alice@acme.com", audience, now)

	repo.ssoConfigs[orgID] = &models.SSOConfig{
		WorkspaceID: orgID,
		Protocol:    models.SSOProtocolSAML,
		Active:      true,
		Domains:     []string{"acme.com"},
		Provider: models.SSOProviderConfig{
			Issuer:  "https://idp.acme.com",
			IdPCert: certU1,
		},
	}

	authSvc := auth.NewAuthenticator("b4-saml-test-jwt-secret-key-32-bytes!!")
	authSvc.SetAccessTokenTTL(30 * time.Minute) // Must reflect 1800 in ExpiresIn, NOT hardcoded 86400
	ctrl := controllers.NewAuthController(authSvc, repo)
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	ctrl.SetCacheClient(cache.NewClientFromRedis(rdb))
	ctrl.SetAppBaseURL(appBase)

	r := chi.NewRouter()
	r.Use(middleware.CSRFProtection([]string{"https://app.scandrix.dev"}))
	r.Mount("/api/v1/auth", ctrl.Routes())

	postCrossSite := func(path, samlB64 string) *httptest.ResponseRecorder {
		form := url.Values{}
		form.Set("SAMLResponse", samlB64)
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		// Simulate IdP cross-site POST from third-party IdP origin with ambient cookies
		req.Header.Set("Origin", "https://idp.acme.com")
		req.Header.Set("Sec-Fetch-Site", "cross-site")
		req.Header.Set("Cookie", "scandrix_token=ambient")
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}

	// Non-SAML state-changing POST with cross-site Origin MUST still be blocked 403 by CSRFProtection.
	csrfBlocked := postCrossSite("/api/v1/auth/logout", "")
	require.Equal(t, http.StatusForbidden, csrfBlocked.Code, "regular cross-site auth POST must remain CSRF-blocked")

	// 1. Cross-site SAML IdP POST to /api/v1/auth/sso/saml/callback/{orgID} succeeds despite cross-site headers
	rec1 := postCrossSite("/api/v1/auth/sso/saml/callback/"+orgID.String(), b64U1)
	require.Equal(t, http.StatusOK, rec1.Code, "SAML ACS callback must bypass browser CSRF and succeed: %s", rec1.Body.String())
	var tok1 map[string]any
	require.NoError(t, json.Unmarshal(rec1.Body.Bytes(), &tok1))
	require.EqualValues(t, 1800, tok1["expires_in"], "ExpiresIn must match AccessTokenTTL (30m = 1800s), not 86400")

	// Replay of exact same assertion must fail closed (401), proving single-use AssertionID still holds.
	recReplay := postCrossSite("/api/v1/auth/sso/saml/callback/"+orgID.String(), b64U1)
	require.Equal(t, http.StatusUnauthorized, recReplay.Code)

	// 2. Second distinct SAML user takes seat 2 of 2 (on /api/v1/auth/saml/acs) -> 200.
	repo.ssoConfigs[orgID].Provider.IdPCert = certU2
	rec2 := postCrossSite("/api/v1/auth/saml/acs", b64U2)
	require.Equal(t, http.StatusOK, rec2.Code, "second user within 2-seat cap should succeed: %s", rec2.Body.String())

	// 3. Third new SAML user exceeds 2-seat cap -> 403 Forbidden (seat limit exhausted).
	repo.ssoConfigs[orgID].Provider.IdPCert = certU3
	rec3 := postCrossSite("/api/v1/auth/sso/saml/callback/"+orgID.String(), b64U3)
	require.Equal(t, http.StatusForbidden, rec3.Code, "third SAML JIT user must be rejected 403 when seats are full: %s", rec3.Body.String())

	// 4. Existing provisioned user signing in again when seats are full STILL succeeds (200).
	repo.ssoConfigs[orgID].Provider.IdPCert = certU1Again
	recExisting := postCrossSite("/api/v1/auth/sso/saml/callback/"+orgID.String(), b64U1LoginAgain)
	require.Equal(t, http.StatusOK, recExisting.Code, "existing SAML user must sign in when workspace seats are full: %s", recExisting.Body.String())
	var _ *database.UserRecord
}
