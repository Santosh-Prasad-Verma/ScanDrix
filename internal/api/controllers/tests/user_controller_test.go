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
	"github.com/scandrix/backend/internal/notifications/templates"
	"github.com/scandrix/backend/pkg/models"
	"github.com/stretchr/testify/require"
)

type spyEmailChangeToken struct {
	wsID     uuid.UUID
	userID   uuid.UUID
	oldEmail string
	newEmail string
	used     bool
}

type spyUserSurveyProfileRepo struct {
	surveys        map[string][]byte
	users          map[uuid.UUID]*database.UpdatedUserProfile
	passwordHashes map[uuid.UUID]string
	emailTokens    map[string]*spyEmailChangeToken
}

func newSpyUserSurveyProfileRepo() *spyUserSurveyProfileRepo {
	return &spyUserSurveyProfileRepo{
		surveys:        make(map[string][]byte),
		users:          make(map[uuid.UUID]*database.UpdatedUserProfile),
		passwordHashes: make(map[uuid.UUID]string),
		emailTokens:    make(map[string]*spyEmailChangeToken),
	}
}

func (s *spyUserSurveyProfileRepo) GetUserByID(_ context.Context, userID uuid.UUID) (*database.UserRecord, error) {
	u, ok := s.users[userID]
	if !ok {
		return nil, database.ErrUserNotFoundInWorkspace
	}
	ws := u.WorkspaceID
	return &database.UserRecord{
		UUID:           u.ID,
		Email:          u.Email,
		Password:       s.passwordHashes[userID],
		Role:           u.Role,
		Status:         "active",
		OrganizationID: &ws,
	}, nil
}
func (s *spyUserSurveyProfileRepo) GetUserByEmail(context.Context, string) (*database.UserRecord, error) {
	return nil, nil
}
func (s *spyUserSurveyProfileRepo) UpdateUserStatus(context.Context, uuid.UUID, string) error {
	return nil
}
func (s *spyUserSurveyProfileRepo) UpdateUserPassword(context.Context, string, string) error {
	return nil
}

func (s *spyUserSurveyProfileRepo) SaveMarketingSurvey(_ context.Context, wsID, userID uuid.UUID, survey []byte) error {
	s.surveys[wsID.String()+":"+userID.String()] = append([]byte(nil), survey...)
	return nil
}

func (s *spyUserSurveyProfileRepo) UpdateUserProfile(_ context.Context, wsID, targetUserID uuid.UUID, updates database.UserProfileUpdate) (*database.UpdatedUserProfile, error) {
	u, ok := s.users[targetUserID]
	if !ok || u.WorkspaceID != wsID {
		return nil, database.ErrUserNotFoundInWorkspace
	}
	if updates.DisplayName != "" {
		u.DisplayName = updates.DisplayName
	}
	u.UpdatedAt = time.Now().UTC()
	out := *u
	return &out, nil
}

func (s *spyUserSurveyProfileRepo) CreateEmailChangeToken(_ context.Context, wsID, userID uuid.UUID, oldEmail, newEmail, _, rawToken string, _ time.Duration) error {
	u, ok := s.users[userID]
	if !ok || u.WorkspaceID != wsID {
		return database.ErrUserNotFoundInWorkspace
	}
	s.emailTokens[rawToken] = &spyEmailChangeToken{
		wsID:     wsID,
		userID:   userID,
		oldEmail: oldEmail,
		newEmail: newEmail,
	}
	return nil
}

func (s *spyUserSurveyProfileRepo) ConsumeEmailChangeTokenAndUpdateEmail(_ context.Context, wsID, userID uuid.UUID, rawToken string) (*database.UpdatedUserProfile, error) {
	tok, ok := s.emailTokens[rawToken]
	if !ok || tok.used || tok.wsID != wsID || tok.userID != userID {
		return nil, database.ErrEmailChangeTokenInvalid
	}
	u, ok := s.users[userID]
	if !ok || u.WorkspaceID != wsID {
		return nil, database.ErrUserNotFoundInWorkspace
	}
	tok.used = true
	prev := u.Email
	u.Email = tok.newEmail
	u.UpdatedAt = time.Now().UTC()
	out := *u
	out.PreviousEmail = prev
	return &out, nil
}

type spyEmailChangeMailer struct {
	mailer.NoopSender
	mu         sync.Mutex
	ch         chan templates.EmailChangeVerificationDetails
	sentTo     string
	lastChange templates.EmailChangeVerificationDetails
}

func newSpyEmailChangeMailer() *spyEmailChangeMailer {
	return &spyEmailChangeMailer{
		ch: make(chan templates.EmailChangeVerificationDetails, 4),
	}
}

func (m *spyEmailChangeMailer) SendEmailChangeVerificationEmail(_ context.Context, recipient string, details templates.EmailChangeVerificationDetails) error {
	m.mu.Lock()
	m.sentTo = recipient
	m.lastChange = details
	m.mu.Unlock()
	select {
	case m.ch <- details:
	default:
	}
	return nil
}

func mountTestUserController(ctrl *ctrlpkg.UserController) http.Handler {
	r := chi.NewRouter()
	r.Mount("/user", ctrl.Routes())
	return r
}

func mintTestUserBearer(t *testing.T, a *auth.Authenticator, userID, wsID uuid.UUID, role models.UserRole, email string) string {
	t.Helper()
	tok, _, err := a.GenerateTokenPairWithEmail(userID, wsID, role, email)
	require.NoError(t, err)
	return "Bearer " + tok
}

func TestUserController_MarketingSurveyPersistence(t *testing.T) {
	const secret = "test-jwt-secret-key-123456789012"
	authSvc := auth.NewAuthenticator(secret)
	repo := newSpyUserSurveyProfileRepo()
	ctrl := ctrlpkg.NewUserController(ctrlpkg.NewAuthController(authSvc, nil), repo)
	router := mountTestUserController(ctrl)

	userID := uuid.New()
	wsID := uuid.New()
	bearer := mintTestUserBearer(t, authSvc, userID, wsID, models.RoleMember, "dev@acme.dev")

	// Empty payload rejected cleanly.
	reqBad := httptest.NewRequest(http.MethodPatch, "/user/marketing-survey", strings.NewReader(`{}`))
	reqBad.Header.Set("Authorization", bearer)
	recBad := httptest.NewRecorder()
	router.ServeHTTP(recBad, reqBad)
	require.Equal(t, http.StatusBadRequest, recBad.Code)

	// Valid survey persists and returns 200 OK with persisted=true.
	reqOK := httptest.NewRequest(http.MethodPatch, "/user/marketing-survey", strings.NewReader(`{"engineeringRole":"tech_lead","primaryGoal":"pr_review_speed"}`))
	reqOK.Header.Set("Authorization", bearer)
	recOK := httptest.NewRecorder()
	router.ServeHTTP(recOK, reqOK)
	require.Equal(t, http.StatusOK, recOK.Code, recOK.Body.String())

	var resp map[string]any
	require.NoError(t, json.Unmarshal(recOK.Body.Bytes(), &resp))
	require.Equal(t, true, resp["persisted"])
	require.NotEmpty(t, repo.surveys[wsID.String()+":"+userID.String()])
}

func TestUserController_UpdateTargetUserSelfAdminIDORAndEmailVerification(t *testing.T) {
	const secret = "test-jwt-secret-key-123456789012"
	authSvc := auth.NewAuthenticator(secret)
	repo := newSpyUserSurveyProfileRepo()
	spyMailer := newSpyEmailChangeMailer()
	ctrl := ctrlpkg.NewUserController(ctrlpkg.NewAuthController(authSvc, nil), repo).
		WithMailer(spyMailer, "https://app.scandrix.dev")
	router := mountTestUserController(ctrl)

	wsA := uuid.New()
	wsB := uuid.New()
	memberID := uuid.New()
	colleagueID := uuid.New()
	adminID := uuid.New()
	foreignID := uuid.New()

	memberPass := "AliceCurrentPass!123"
	memberHash, err := auth.HashPassword(memberPass)
	require.NoError(t, err)

	repo.users[memberID] = &database.UpdatedUserProfile{ID: memberID, WorkspaceID: wsA, Email: "alice@acme.dev", DisplayName: "Alice", Role: "member"}
	repo.passwordHashes[memberID] = memberHash
	repo.users[colleagueID] = &database.UpdatedUserProfile{ID: colleagueID, WorkspaceID: wsA, Email: "bob@acme.dev", DisplayName: "Bob", Role: "member"}
	repo.users[foreignID] = &database.UpdatedUserProfile{ID: foreignID, WorkspaceID: wsB, Email: "eve@other.dev", DisplayName: "Eve", Role: "member"}

	memberBearer := mintTestUserBearer(t, authSvc, memberID, wsA, models.RoleMember, "alice@acme.dev")
	adminBearer := mintTestUserBearer(t, authSvc, adminID, wsA, models.RoleAdmin, "admin@acme.dev")

	// 1. Member updating colleague -> 403 Forbidden
	reqForbid := httptest.NewRequest(http.MethodPatch, "/user/"+colleagueID.String(), strings.NewReader(`{"name":"Hacked"}`))
	reqForbid.Header.Set("Authorization", memberBearer)
	recForbid := httptest.NewRecorder()
	router.ServeHTTP(recForbid, reqForbid)
	require.Equal(t, http.StatusForbidden, recForbid.Code)

	// 2a. Member email change without currentPassword -> 401 Unauthorized, email unchanged
	reqNoPass := httptest.NewRequest(http.MethodPatch, "/user/"+memberID.String(), strings.NewReader(`{"displayName":"Alice Updated","email":"alice.new@acme.dev"}`))
	reqNoPass.Header.Set("Authorization", memberBearer)
	recNoPass := httptest.NewRecorder()
	router.ServeHTTP(recNoPass, reqNoPass)
	require.Equal(t, http.StatusUnauthorized, recNoPass.Code)
	require.Equal(t, "alice@acme.dev", repo.users[memberID].Email)

	// 2b. Member email change with wrong currentPassword -> 401 Unauthorized, email unchanged
	reqBadPass := httptest.NewRequest(http.MethodPatch, "/user/"+memberID.String(), strings.NewReader(`{"email":"alice.new@acme.dev","currentPassword":"WrongPassword!"}`))
	reqBadPass.Header.Set("Authorization", memberBearer)
	recBadPass := httptest.NewRecorder()
	router.ServeHTTP(recBadPass, reqBadPass)
	require.Equal(t, http.StatusUnauthorized, recBadPass.Code)
	require.Equal(t, "alice@acme.dev", repo.users[memberID].Email)

	// 2c. Member updating self (name + email + valid currentPassword) -> pending confirmation, email STILL unchanged
	reqSelf := httptest.NewRequest(http.MethodPatch, "/user/"+memberID.String(), strings.NewReader(`{"displayName":"Alice Updated","email":"alice.new@acme.dev","currentPassword":"`+memberPass+`"}`))
	reqSelf.Header.Set("Authorization", memberBearer)
	recSelf := httptest.NewRecorder()
	router.ServeHTTP(recSelf, reqSelf)
	require.Equal(t, http.StatusOK, recSelf.Code, recSelf.Body.String())
	require.Equal(t, "Alice Updated", repo.users[memberID].DisplayName)
	require.Equal(t, "alice@acme.dev", repo.users[memberID].Email, "primary email must not change until token confirmation")

	var verifyDetails, alertDetails templates.EmailChangeVerificationDetails
	for i := 0; i < 2; i++ {
		select {
		case d := <-spyMailer.ch:
			if d.IsSecurityNoticeForOldInbox {
				alertDetails = d
			} else {
				verifyDetails = d
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for email change verification & old-inbox security alert")
		}
	}
	require.Equal(t, "alice@acme.dev", verifyDetails.OldEmail)
	require.Equal(t, "alice.new@acme.dev", verifyDetails.NewEmail)
	require.True(t, alertDetails.IsSecurityNoticeForOldInbox)
	require.NotContains(t, alertDetails.VerifyURL, "emailChangeToken=")

	parsedURL, err := url.Parse(verifyDetails.VerifyURL)
	require.NoError(t, err)
	changeToken := parsedURL.Query().Get("emailChangeToken")
	require.NotEmpty(t, changeToken)

	// 2d. Different user attempting to redeem Alice's emailChangeToken -> 403 Forbidden
	reqWrongUser := httptest.NewRequest(http.MethodPost, "/user/email-change/confirm", strings.NewReader(`{"token":"`+changeToken+`"}`))
	reqWrongUser.Header.Set("Authorization", adminBearer)
	recWrongUser := httptest.NewRecorder()
	router.ServeHTTP(recWrongUser, reqWrongUser)
	require.Equal(t, http.StatusForbidden, recWrongUser.Code)
	require.Equal(t, "alice@acme.dev", repo.users[memberID].Email)

	// 2e. Alice confirms email change -> 200 OK, email updates, replay is rejected
	reqConfirm := httptest.NewRequest(http.MethodPost, "/user/email-change/confirm", strings.NewReader(`{"token":"`+changeToken+`"}`))
	reqConfirm.Header.Set("Authorization", memberBearer)
	recConfirm := httptest.NewRecorder()
	router.ServeHTTP(recConfirm, reqConfirm)
	require.Equal(t, http.StatusOK, recConfirm.Code, recConfirm.Body.String())
	require.Equal(t, "alice.new@acme.dev", repo.users[memberID].Email)

	reqReplay := httptest.NewRequest(http.MethodPost, "/user/email-change/confirm", strings.NewReader(`{"token":"`+changeToken+`"}`))
	reqReplay.Header.Set("Authorization", memberBearer)
	recReplay := httptest.NewRecorder()
	router.ServeHTTP(recReplay, reqReplay)
	require.Equal(t, http.StatusBadRequest, recReplay.Code)

	// 3a. Admin trying to mutate colleague's email -> 403 Forbidden
	reqAdminEmail := httptest.NewRequest(http.MethodPatch, "/user/"+colleagueID.String(), strings.NewReader(`{"email":"hijack@acme.dev"}`))
	reqAdminEmail.Header.Set("Authorization", adminBearer)
	recAdminEmail := httptest.NewRecorder()
	router.ServeHTTP(recAdminEmail, reqAdminEmail)
	require.Equal(t, http.StatusForbidden, recAdminEmail.Code)

	// 3b. Admin updating colleague display name in same workspace -> 200 OK
	reqAdmin := httptest.NewRequest(http.MethodPatch, "/user/"+colleagueID.String(), strings.NewReader(`{"name":"Bob Renamed"}`))
	reqAdmin.Header.Set("Authorization", adminBearer)
	recAdmin := httptest.NewRecorder()
	router.ServeHTTP(recAdmin, reqAdmin)
	require.Equal(t, http.StatusOK, recAdmin.Code, recAdmin.Body.String())
	require.Equal(t, "Bob Renamed", repo.users[colleagueID].DisplayName)

	// 4. Admin attempting IDOR update across workspaces -> 404 Not Found
	reqIDOR := httptest.NewRequest(http.MethodPatch, "/user/"+foreignID.String(), strings.NewReader(`{"name":"CrossTenant"}`))
	reqIDOR.Header.Set("Authorization", adminBearer)
	recIDOR := httptest.NewRecorder()
	router.ServeHTTP(recIDOR, reqIDOR)
	require.Equal(t, http.StatusNotFound, recIDOR.Code)
	require.Equal(t, "Eve", repo.users[foreignID].DisplayName)
}
