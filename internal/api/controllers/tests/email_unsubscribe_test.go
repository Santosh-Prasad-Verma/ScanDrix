package controllers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	ctrlpkg "github.com/scandrix/backend/internal/api/controllers"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/auth/mailer"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/pkg/models"
	"github.com/stretchr/testify/require"
)

type spyEmailPrefsUserRepo struct {
	mu       sync.Mutex
	byEmail  map[string]map[string]bool
	byUserID map[uuid.UUID][]string
}

func newSpyEmailPrefsUserRepo() *spyEmailPrefsUserRepo {
	return &spyEmailPrefsUserRepo{
		byEmail:  make(map[string]map[string]bool),
		byUserID: make(map[uuid.UUID][]string),
	}
}

func (s *spyEmailPrefsUserRepo) GetUserByID(context.Context, uuid.UUID) (*database.UserRecord, error) {
	return nil, nil
}
func (s *spyEmailPrefsUserRepo) GetUserByEmail(context.Context, string) (*database.UserRecord, error) {
	return nil, nil
}
func (s *spyEmailPrefsUserRepo) UpdateUserStatus(context.Context, uuid.UUID, string) error {
	return nil
}
func (s *spyEmailPrefsUserRepo) UpdateUserPassword(context.Context, string, string) error {
	return nil
}

func (s *spyEmailPrefsUserRepo) UnsubscribeEmailCategory(_ context.Context, email, category string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := strings.ToLower(strings.TrimSpace(email))
	if s.byEmail[key] == nil {
		s.byEmail[key] = make(map[string]bool)
	}
	s.byEmail[key][category] = true
	return nil
}

func (s *spyEmailPrefsUserRepo) GetUserEmailPreferences(_ context.Context, userID uuid.UUID) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.byUserID[userID]...), nil
}

func (s *spyEmailPrefsUserRepo) SetUserEmailPreferences(_ context.Context, userID uuid.UUID, categories []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.byUserID[userID] = append([]string(nil), categories...)
	return nil
}

func TestUserController_UnsubscribeAndEmailPreferences(t *testing.T) {
	const secret = "test-jwt-secret-key-123456789012"
	authSvc := auth.NewAuthenticator(secret)
	authCtrl := ctrlpkg.NewAuthController(authSvc, nil)
	authCtrl.SetJWTSecret(secret)
	repo := newSpyEmailPrefsUserRepo()
	ctrl := ctrlpkg.NewUserController(authCtrl, repo)

	r := chi.NewRouter()
	r.Mount("/user", ctrl.Routes())
	r.Get("/api/v1/email/unsubscribe", ctrl.HandlePublicUnsubscribe)
	r.Post("/api/v1/email/unsubscribe", ctrl.HandlePublicUnsubscribe)

	// 1. Missing token -> 400 Bad Request
	recMissing := httptest.NewRecorder()
	r.ServeHTTP(recMissing, httptest.NewRequest(http.MethodGet, "/api/v1/email/unsubscribe", nil))
	require.Equal(t, http.StatusBadRequest, recMissing.Code)

	// 2. Tampered token -> 401 Unauthorized
	recBad := httptest.NewRecorder()
	r.ServeHTTP(recBad, httptest.NewRequest(http.MethodGet, "/api/v1/email/unsubscribe?token=forged.token", nil))
	require.Equal(t, http.StatusUnauthorized, recBad.Code)

	// 3. Valid GET via RFC 8058 /api/v1/email/unsubscribe
	tokGet, err := mailer.CreateUnsubscribeToken("alice@acme.dev", mailer.CategoryTrialReminders, secret, time.Now().UTC())
	require.NoError(t, err)
	recGet := httptest.NewRecorder()
	r.ServeHTTP(recGet, httptest.NewRequest(http.MethodGet, "/api/v1/email/unsubscribe?token="+url.QueryEscape(tokGet), nil))
	require.Equal(t, http.StatusOK, recGet.Code, recGet.Body.String())
	require.True(t, repo.byEmail["alice@acme.dev"][mailer.CategoryTrialReminders])

	// 4. Valid POST via JSON body on /user/unsubscribe
	tokPost, err := mailer.CreateUnsubscribeToken("bob@acme.dev", mailer.CategoryMarketing, secret, time.Now().UTC())
	require.NoError(t, err)
	recPost := httptest.NewRecorder()
	reqPost := httptest.NewRequest(http.MethodPost, "/user/unsubscribe", strings.NewReader(`{"token":"`+tokPost+`"}`))
	reqPost.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(recPost, reqPost)
	require.Equal(t, http.StatusOK, recPost.Code, recPost.Body.String())
	require.True(t, repo.byEmail["bob@acme.dev"][mailer.CategoryMarketing])

	// 5. Email preferences require authentication
	recUnauth := httptest.NewRecorder()
	r.ServeHTTP(recUnauth, httptest.NewRequest(http.MethodGet, "/user/email-preferences", nil))
	require.Equal(t, http.StatusUnauthorized, recUnauth.Code)

	userID := uuid.New()
	wsID := uuid.New()
	bearer := mintTestUserBearer(t, authSvc, userID, wsID, models.RoleMember, "alice@acme.dev")

	// 6. Reject unknown or security-critical category
	recInvalidCat := httptest.NewRecorder()
	reqInvalidCat := httptest.NewRequest(http.MethodPut, "/user/email-preferences", strings.NewReader(`{"unsubscribedCategories":["password_reset"]}`))
	reqInvalidCat.Header.Set("Authorization", bearer)
	r.ServeHTTP(recInvalidCat, reqInvalidCat)
	require.Equal(t, http.StatusBadRequest, recInvalidCat.Code)

	// 7. Save and fetch valid categories
	recPut := httptest.NewRecorder()
	reqPut := httptest.NewRequest(http.MethodPut, "/user/email-preferences", strings.NewReader(`{"unsubscribedCategories":["marketing","usage_alerts"]}`))
	reqPut.Header.Set("Authorization", bearer)
	r.ServeHTTP(recPut, reqPut)
	require.Equal(t, http.StatusOK, recPut.Code, recPut.Body.String())

	recPrefs := httptest.NewRecorder()
	reqPrefs := httptest.NewRequest(http.MethodGet, "/user/email-preferences", nil)
	reqPrefs.Header.Set("Authorization", bearer)
	r.ServeHTTP(recPrefs, reqPrefs)
	require.Equal(t, http.StatusOK, recPrefs.Code, recPrefs.Body.String())

	var prefsResp struct {
		UnsubscribedCategories []string `json:"unsubscribedCategories"`
		AvailableCategories    []string `json:"availableCategories"`
	}
	require.NoError(t, json.Unmarshal(recPrefs.Body.Bytes(), &prefsResp))
	require.Equal(t, []string{"marketing", "usage_alerts"}, prefsResp.UnsubscribedCategories)
	require.Contains(t, prefsResp.AvailableCategories, mailer.CategoryOnboarding)
	require.Contains(t, prefsResp.AvailableCategories, mailer.CategoryBillingReminders)
}
