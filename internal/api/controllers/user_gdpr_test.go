package controllers

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/api/dtos"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/pkg/models"
)

type gdprStubUserRepo struct {
	exportData  *database.GDPRUserExport
	exportErr   error
	deleteErr   error
	exportedID  uuid.UUID
	deletedID   uuid.UUID
	deletedWSID uuid.UUID
	prefs       *database.UserPrivacyPreferences
	grievances  []database.PrivacyGrievance
}

func (s *gdprStubUserRepo) GetUserByID(context.Context, uuid.UUID) (*database.UserRecord, error) {
	return nil, database.ErrUserNotFoundInWorkspace
}

func (s *gdprStubUserRepo) GetUserByEmail(context.Context, string) (*database.UserRecord, error) {
	return nil, database.ErrUserNotFoundInWorkspace
}

func (s *gdprStubUserRepo) UpdateUserStatus(context.Context, uuid.UUID, string) error {
	return nil
}

func (s *gdprStubUserRepo) UpdateUserPassword(context.Context, string, string) error {
	return nil
}

func (s *gdprStubUserRepo) ExportUserGDPRData(_ context.Context, userID, wsID uuid.UUID) (*database.GDPRUserExport, error) {
	s.exportedID = userID
	if s.exportErr != nil {
		return nil, s.exportErr
	}
	if s.exportData != nil {
		return s.exportData, nil
	}
	return &database.GDPRUserExport{
		ExportedAt: time.Now().UTC(),
		User: database.GDPRUserAccountExport{
			UUID:                   userID,
			Email:                  "caller@example.test",
			Role:                   "owner",
			Status:                 "active",
			OrganizationID:         &wsID,
			MarketingOptIn:         false,
			UnsubscribedCategories: []string{"marketing"},
		},
		TeamMemberships:   []database.GDPRTeamMembershipExport{},
		OnboardingSurveys: []database.GDPROnboardingSurveyExport{},
		Referrals:         []database.GDPRReferralExport{},
		AuditLogs:         []database.GDPRAuditLogExport{},
	}, nil
}

func (s *gdprStubUserRepo) DeleteUserAccountGDPR(_ context.Context, userID, wsID uuid.UUID) error {
	s.deletedID = userID
	s.deletedWSID = wsID
	return s.deleteErr
}

func (s *gdprStubUserRepo) GetUserPrivacyPreferences(_ context.Context, _ uuid.UUID) (*database.UserPrivacyPreferences, error) {
	if s.prefs == nil {
		s.prefs = &database.UserPrivacyPreferences{
			ConsentNoticeVersion:   "2026-12",
			UnsubscribedCategories: []string{},
		}
	}
	cp := *s.prefs
	return &cp, nil
}

func (s *gdprStubUserRepo) UpdateUserPrivacyPreferences(_ context.Context, _, _ uuid.UUID, upd database.UserPrivacyPreferencesUpdate) (*database.UserPrivacyPreferences, error) {
	if s.prefs == nil {
		s.prefs = &database.UserPrivacyPreferences{ConsentNoticeVersion: "2026-12"}
	}
	if upd.DPDPNomineeEmail != nil && *upd.DPDPNomineeEmail != "" && !strings.Contains(*upd.DPDPNomineeEmail, "@") {
		return nil, context.DeadlineExceeded
	}
	if upd.WithdrawAll {
		s.prefs.MarketingOptIn = false
		s.prefs.AnalyticsConsent = false
		now := time.Now().UTC()
		s.prefs.ConsentWithdrawnAt = &now
	} else {
		if upd.MarketingOptIn != nil {
			s.prefs.MarketingOptIn = *upd.MarketingOptIn
		}
		if upd.AnalyticsConsent != nil {
			s.prefs.AnalyticsConsent = *upd.AnalyticsConsent
		}
	}
	if upd.DPDPNomineeName != nil {
		s.prefs.DPDPNomineeName = *upd.DPDPNomineeName
	}
	if upd.DPDPNomineeEmail != nil {
		s.prefs.DPDPNomineeEmail = *upd.DPDPNomineeEmail
	}
	cp := *s.prefs
	return &cp, nil
}

func (s *gdprStubUserRepo) CreatePrivacyGrievance(_ context.Context, wsID, userID uuid.UUID, reporterEmail string, in database.PrivacyGrievanceInput) (*database.PrivacyGrievance, error) {
	if strings.TrimSpace(in.Subject) == "" || strings.TrimSpace(in.Description) == "" {
		return nil, errors.New("subject and description are required")
	}
	now := time.Now().UTC()
	item := database.PrivacyGrievance{
		ID:              uuid.New(),
		WorkspaceID:     wsID,
		UserID:          userID,
		ReporterEmail:   reporterEmail,
		Category:        in.Category,
		Jurisdiction:    in.Jurisdiction,
		Subject:         in.Subject,
		Description:     in.Description,
		Status:          "open",
		AckDueAt:        now.Add(7 * 24 * time.Hour),
		ResolutionDueAt: now.Add(30 * 24 * time.Hour),
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	s.grievances = append(s.grievances, item)
	return &item, nil
}

func (s *gdprStubUserRepo) ListUserPrivacyGrievances(_ context.Context, _, _ uuid.UUID) ([]database.PrivacyGrievance, error) {
	return append([]database.PrivacyGrievance(nil), s.grievances...), nil
}

type gdprStubAvatarStore struct {
	deletedBucket string
	deletedFileID string
}

func (a *gdprStubAvatarStore) UploadArtifact(context.Context, string, string, string, io.Reader) (string, error) {
	return "", nil
}

func (a *gdprStubAvatarStore) DownloadArtifact(context.Context, string, string) ([]byte, error) {
	return nil, nil
}

func (a *gdprStubAvatarStore) DeleteArtifact(_ context.Context, bucketID, fileID string) error {
	a.deletedBucket = bucketID
	a.deletedFileID = fileID
	return nil
}

func TestUserControllerGDPRExport(t *testing.T) {
	authSvc := auth.NewAuthenticator("test-gdpr-signing-secret-0123456789abcdef")
	repo := &gdprStubUserRepo{}
	ctrl := NewUserController(NewAuthController(authSvc, nil), repo)

	userID := uuid.New()
	token := bearerFor(t, authSvc, userID, models.RoleOwner)

	// Unauthenticated requests must be rejected.
	unauth := serveMountedUserRoute(t, ctrl, http.MethodGet, "/user/export", "", "")
	if unauth.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without auth token, got %d", unauth.Code)
	}

	// Authenticated caller downloads portable JSON archive.
	res := serveMountedUserRoute(t, ctrl, http.MethodGet, "/user/export", "", token)
	if res.Code != http.StatusOK {
		t.Fatalf("expected 200 on export, got %d (%s)", res.Code, res.Body.String())
	}
	if repo.exportedID != userID {
		t.Fatalf("expected export for %s, got %s", userID, repo.exportedID)
	}
	if disp := res.Header().Get("Content-Disposition"); !strings.Contains(disp, userID.String()) {
		t.Fatalf("expected Content-Disposition with user id, got %q", disp)
	}
	var payload database.GDPRUserExport
	if err := json.Unmarshal(res.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode export payload: %v", err)
	}
	if payload.User.UUID != userID || payload.User.MarketingOptIn {
		t.Fatalf("unexpected exported user data: %+v", payload.User)
	}
}

func TestUserControllerGDPRDeleteAccount(t *testing.T) {
	authSvc := auth.NewAuthenticator("test-gdpr-signing-secret-0123456789abcdef")
	userID := uuid.New()
	token := bearerFor(t, authSvc, userID, models.RoleOwner)

	t.Run("sole owner conflict returns 409", func(t *testing.T) {
		repo := &gdprStubUserRepo{deleteErr: database.ErrSoleOwnerHasMembers}
		ctrl := NewUserController(NewAuthController(authSvc, nil), repo)
		res := serveMountedUserRoute(t, ctrl, http.MethodDelete, "/user/", "", token)
		if res.Code != http.StatusConflict {
			t.Fatalf("expected 409 when sole owner has members, got %d (%s)", res.Code, res.Body.String())
		}
	})

	t.Run("successful erasure deletes avatar and returns 200", func(t *testing.T) {
		repo := &gdprStubUserRepo{}
		avatar := &gdprStubAvatarStore{}
		ctrl := NewUserController(NewAuthController(authSvc, nil), repo).WithAvatarStorage(avatar, "avatars-test")
		res := serveMountedUserRoute(t, ctrl, http.MethodDelete, "/user/", "", token)
		if res.Code != http.StatusOK {
			t.Fatalf("expected 200 on delete account, got %d (%s)", res.Code, res.Body.String())
		}
		if repo.deletedID != userID {
			t.Fatalf("expected erasure for %s, got %s", userID, repo.deletedID)
		}
		if avatar.deletedBucket != "avatars-test" || avatar.deletedFileID != userID.String()+".png" {
			t.Fatalf("expected avatar deletion for %s, got bucket=%q file=%q", userID, avatar.deletedBucket, avatar.deletedFileID)
		}
		if cacheHdr := res.Header().Get("Cache-Control"); cacheHdr != "no-store" {
			t.Fatalf("expected Cache-Control: no-store, got %q", cacheHdr)
		}

		// Verify un-slashed /user also routes cleanly via frontend proxy path.
		resNoSlash := serveMountedUserRoute(t, ctrl, http.MethodDelete, "/user", "", token)
		if resNoSlash.Code != http.StatusOK {
			t.Fatalf("expected 200 on DELETE /user without trailing slash, got %d (%s)", resNoSlash.Code, resNoSlash.Body.String())
		}
	})
}

func TestRegisterRequestMarketingOptInDefaultsFalse(t *testing.T) {
	var implicit dtos.RegisterRequest
	if err := json.Unmarshal([]byte(`{"email":"u@example.com","password":"x"}`), &implicit); err != nil {
		t.Fatalf("unmarshal implicit: %v", err)
	}
	if implicit.MarketingOptIn {
		t.Fatalf("expected marketing_opt_in to default to false when omitted")
	}

	var explicit dtos.RegisterRequest
	if err := json.Unmarshal([]byte(`{"email":"u@example.com","password":"x","marketing_opt_in":true}`), &explicit); err != nil {
		t.Fatalf("unmarshal explicit: %v", err)
	}
	if !explicit.MarketingOptIn {
		t.Fatalf("expected marketing_opt_in=true when explicitly provided")
	}
}

func TestUserControllerDPDPConsentNomineeAndGrievances(t *testing.T) {
	authSvc := auth.NewAuthenticator("test-dpdp-signing-secret-0123456789abcdef")
	repo := &gdprStubUserRepo{}
	ctrl := NewUserController(NewAuthController(authSvc, nil), repo)

	userID := uuid.New()
	token := bearerFor(t, authSvc, userID, models.RoleOwner)

	// Unauthenticated requests are rejected.
	if res := serveMountedUserRoute(t, ctrl, http.MethodGet, "/user/privacy-consent", "", ""); res.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 unauthenticated GET /user/privacy-consent, got %d", res.Code)
	}

	// Update granular consent + DPDP Section 14 nominee.
	putRes := serveMountedUserRoute(t, ctrl, http.MethodPut, "/user/privacy-consent", `{"marketingOptIn":true,"analyticsConsent":true,"dpdpNomineeName":"Asha Verma","dpdpNomineeEmail":"asha@acme.dev"}`, token)
	if putRes.Code != http.StatusOK {
		t.Fatalf("expected 200 on PUT /user/privacy-consent, got %d (%s)", putRes.Code, putRes.Body.String())
	}
	var putBody struct {
		Preferences database.UserPrivacyPreferences `json:"preferences"`
	}
	if err := json.Unmarshal(putRes.Body.Bytes(), &putBody); err != nil {
		t.Fatalf("decode consent response: %v", err)
	}
	if !putBody.Preferences.MarketingOptIn || !putBody.Preferences.AnalyticsConsent || putBody.Preferences.DPDPNomineeEmail != "asha@acme.dev" {
		t.Fatalf("unexpected updated consent preferences: %+v", putBody.Preferences)
	}

	// Withdraw all consent in one action.
	wRes := serveMountedUserRoute(t, ctrl, http.MethodPost, "/user/privacy-consent/withdraw", "", token)
	if wRes.Code != http.StatusOK {
		t.Fatalf("expected 200 on consent withdraw, got %d (%s)", wRes.Code, wRes.Body.String())
	}
	if repo.prefs.MarketingOptIn || repo.prefs.AnalyticsConsent || repo.prefs.ConsentWithdrawnAt == nil {
		t.Fatalf("expected withdraw endpoint to revoke consent flags and stamp ConsentWithdrawnAt")
	}

	// Invalid grievance missing subject returns 400.
	badG := serveMountedUserRoute(t, ctrl, http.MethodPost, "/user/grievances", `{"category":"erasure","jurisdiction":"DPDP"}`, token)
	if badG.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on incomplete grievance, got %d", badG.Code)
	}

	// Valid grievance persists and shows in list.
	okG := serveMountedUserRoute(t, ctrl, http.MethodPost, "/user/grievances", `{"category":"erasure","jurisdiction":"DPDP","subject":"Confirm hard erasure schedule","description":"Please confirm 30-day workspace purge."}`, token)
	if okG.Code != http.StatusCreated {
		t.Fatalf("expected 201 creating grievance, got %d (%s)", okG.Code, okG.Body.String())
	}
	listG := serveMountedUserRoute(t, ctrl, http.MethodGet, "/user/grievances", "", token)
	if listG.Code != http.StatusOK || !strings.Contains(listG.Body.String(), "Confirm hard erasure schedule") {
		t.Fatalf("expected grievance in list response, got %d (%s)", listG.Code, listG.Body.String())
	}
}
