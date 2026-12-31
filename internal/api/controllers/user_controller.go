// ═══════════════════════════════════════════════════════════════
// ScanDrix AI - User Management REST API Controller
// Copyright (c) 2026 ScanDrix AI.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).
// ═══════════════════════════════════════════════════════════════

package controllers

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	stdhtml "html"
	"image"
	"image/draw"
	"image/jpeg"
	"image/png"
	"io"
	"log/slog"
	"net/http"
	"net/mail"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/auth/mailer"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/notifications/templates"
	onboardingusecases "github.com/scandrix/backend/internal/organization/application/usecases/onboarding"
	"github.com/scandrix/backend/pkg/models"
)

const (
	maxAvatarUploadBytes = 512 * 1024 // 512 KB strict server ceiling
	maxAvatarSrcDim      = 2048       // Decompression-bomb guard
	targetAvatarSize     = 256        // Normalized square PNG output dimension
	maxReferralsPerHour  = 10         // Anti-abuse ceiling per user/hour
	defaultAvatarBucket  = "user-avatars"
)

// UserRepository defines the persistence contract for user profile management.
type UserRepository interface {
	GetUserByID(ctx context.Context, userUUID uuid.UUID) (*database.UserRecord, error)
	GetUserByEmail(ctx context.Context, email string) (*database.UserRecord, error)
	UpdateUserStatus(ctx context.Context, userUUID uuid.UUID, status string) error
	UpdateUserPassword(ctx context.Context, email, passwordHash string) error
}

// UserController manages user profile inspections, invitations, avatars, referrals, and organizational joins.
type UserController struct {
	authCtrl     *AuthController
	repo         UserRepository
	joinOrgUC    *onboardingusecases.JoinOrganizationUseCase
	mailer       mailer.EmailSender
	appBaseURL   string
	avatarStore  AvatarObjectStore
	avatarBucket string
}

// AvatarObjectStore stores sanitized user profile images in external object storage (Neon Object Storage).
type AvatarObjectStore interface {
	UploadArtifact(ctx context.Context, bucketID, fileID, filename string, data io.Reader) (string, error)
	DownloadArtifact(ctx context.Context, bucketID, fileID string) ([]byte, error)
	DeleteArtifact(ctx context.Context, bucketID, fileID string) error
}

// NewUserController constructs the user controller.
func NewUserController(authCtrl *AuthController, repo UserRepository) *UserController {
	if isNilInterface(repo) {
		repo = nil
	}
	return &UserController{
		authCtrl: authCtrl,
		repo:     repo,
	}
}

// WithJoinOrganizationUseCase attaches the onboarding JoinOrganizationUseCase.
func (c *UserController) WithJoinOrganizationUseCase(uc *onboardingusecases.JoinOrganizationUseCase) *UserController {
	c.joinOrgUC = uc
	return c
}

// WithMailer attaches transactional email delivery for user referral invitations.
func (c *UserController) WithMailer(sender mailer.EmailSender, appBaseURL string) *UserController {
	c.mailer = sender
	c.appBaseURL = strings.TrimRight(strings.TrimSpace(appBaseURL), "/")
	return c
}

// WithAvatarStorage configures Neon Object Storage as the dedicated object store for user avatars.
func (c *UserController) WithAvatarStorage(store AvatarObjectStore, bucket string) *UserController {
	if isNilInterface(store) {
		store = nil
	}
	c.avatarStore = store
	c.avatarBucket = strings.TrimSpace(bucket)
	if c.avatarBucket == "" {
		c.avatarBucket = defaultAvatarBucket
	}
	return c
}

// Routes mounts /user endpoints.
func (c *UserController) Routes() chi.Router {
	r := chi.NewRouter()

	r.Group(func(pub chi.Router) {
		pub.Use(c.publicRateLimitMiddleware())
		pub.Get("/email", c.handleCheckEmail)
		pub.Get("/avatar/{userId}", c.handleGetAvatar)
		pub.Get("/unsubscribe", c.HandlePublicUnsubscribe)
		pub.Post("/unsubscribe", c.HandlePublicUnsubscribe)
	})

	r.Group(func(pr chi.Router) {
		pr.Use(c.authMiddleware())
		pr.Get("/info", c.handleGetUserInfo)
		pr.Get("/email-preferences", c.handleGetEmailPreferences)
		pr.Put("/email-preferences", c.handleUpdateEmailPreferences)
		pr.Get("/invite", c.handleGetInvite)
		pr.Post("/join-organization", c.handleJoinOrganization)
		pr.Patch("/marketing-survey", c.handleSaveMarketingSurvey)
		pr.Post("/avatar", c.handleUploadAvatar)
		pr.Delete("/avatar", c.handleDeleteAvatar)
		pr.Get("/referral", c.handleGetReferral)
		pr.Post("/referral/invite", c.handleSendReferralInvite)
		pr.Get("/{targetUserId}/invitation-token", c.handleGetInvitationToken)
		pr.Patch("/{targetUserId}", c.handleUpdateTargetUser)
		pr.Post("/email-change/confirm", c.handleConfirmEmailChange)
		pr.Get("/export", c.handleExportUserData)
		pr.Get("/privacy-consent", c.handleGetPrivacyConsent)
		pr.Put("/privacy-consent", c.handleUpdatePrivacyConsent)
		pr.Post("/privacy-consent/withdraw", c.handleWithdrawPrivacyConsent)
		pr.Get("/grievances", c.handleListPrivacyGrievances)
		pr.Post("/grievances", c.handleCreatePrivacyGrievance)
		pr.Delete("/", c.handleDeleteAccount)
	})

	return r
}

// publicRateLimitMiddleware returns the shared authentication rate limiter, or
// a pass-through when no AuthController is wired.
func (c *UserController) publicRateLimitMiddleware() func(http.Handler) http.Handler {
	if c.authCtrl == nil {
		return func(next http.Handler) http.Handler { return next }
	}
	return c.authCtrl.RateLimitMiddleware()
}

// authMiddleware returns the session-authentication middleware, or a
// fail-closed stub when no AuthController is wired.
func (c *UserController) authMiddleware() func(http.Handler) http.Handler {
	if c.authCtrl == nil {
		return func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Error(w, `{"error":"authentication service unavailable"}`, http.StatusServiceUnavailable)
			})
		}
	}
	return c.authCtrl.AuthMiddleware()
}

// authenticatedProfile returns the caller's profile, or writes 401 and reports
// false. This is the single way handlers in this file obtain the acting user.
func authenticatedProfile(w http.ResponseWriter, r *http.Request) (*models.AccountProfile, bool) {
	profile, ok := auth.AccountProfileFromContext(r.Context())
	if !ok || profile == nil || profile.ID == uuid.Nil {
		writeJSONError(w, r, http.StatusUnauthorized, "unauthorized", nil)
		return nil, false
	}
	return profile, true
}

func (c *UserController) handleCheckEmail(w http.ResponseWriter, r *http.Request) {
	if c.authCtrl != nil {
		c.authCtrl.HandleCheckEmail(w, r)
		return
	}

	// No AuthController is wired. The previous fallback answered
	// {"exists": email != ""}, which claimed every address was taken. Answer
	// honestly instead: the check cannot be performed.
	writeJSONError(w, r, http.StatusServiceUnavailable, "email availability check unavailable", nil)
}

// handleGetInvite reports the invitation state for the calling account.
//
// AUDIT_REMEDIATION.md F-49. This was mounted publicly and answered with the
// real stored status of whatever `userId` the caller supplied. The previous
// comment argued the caller "is expected to already hold the userId from the
// invite link", which is not an authorization control: any caller who learned
// or guessed a UUID could enumerate account status across tenants.
//
// It now ignores the query parameter entirely and reports only the
// authenticated caller's own account. That is a stronger guarantee than
// requiring a session, which would still have let one user probe another's
// status by passing a different userId.
func (c *UserController) handleGetInvite(w http.ResponseWriter, r *http.Request) {
	profile, ok := authenticatedProfile(w, r)
	if !ok {
		return
	}
	userUUID := profile.ID

	if c.repo == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "database service unavailable", nil)
		return
	}

	record, err := c.repo.GetUserByID(r.Context(), userUUID)
	if err != nil || record == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"userId":  userUUID.String(),
			"valid":   false,
			"message": "no invitation found for this account",
		})
		return
	}

	// An account is invite-pending only while it is awaiting acceptance.
	invitePending := record.Status == "pending" ||
		record.Status == "awaiting_approval" ||
		record.Status == "pending_email"

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"userId":  userUUID.String(),
		"valid":   invitePending,
		"status":  record.Status,
		"message": invitationMessage(invitePending),
	})
}

func invitationMessage(pending bool) string {
	if pending {
		return "invitation active"
	}
	return "this account is not awaiting invitation acceptance"
}

// handleCompleteInvitation accepted an invitation.
//
// It performed no write: it echoed the submitted userId back with
// {"success":true,"status":"active"}, so a user completing an invite was told
// their account was activated when nothing had changed (AGENTS.md §2.2). The
// route has been removed rather than "fixed" because there is no invitation
// repository on this controller to implement it against.
//
// Invite acceptance is not a supported flow. Register via POST /auth/register,
// or authenticate and use an OAuth provider.

func (c *UserController) handleGetUserInfo(w http.ResponseWriter, r *http.Request) {
	if c.authCtrl != nil {
		c.authCtrl.handleMe(w, r)
		return
	}

	profile, ok := auth.AccountProfileFromContext(r.Context())
	if !ok || profile == nil {
		writeJSONError(w, r, http.StatusUnauthorized, "unauthorized", nil)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(profile)
}

func (c *UserController) handleJoinOrganization(w http.ResponseWriter, r *http.Request) {
	// The acting user is the authenticated caller, full stop. It is never read
	// from the request body and never defaulted: both were unauthenticated
	// cross-tenant account takeover (AUDIT_REMEDIATION.md F-02).
	profile, ok := authenticatedProfile(w, r)
	if !ok {
		return
	}

	var req struct {
		OrganizationID string `json:"organizationId"`
		InvitationCode string `json:"invitationCode,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid JSON request body", nil)
		return
	}

	req.OrganizationID = strings.TrimSpace(req.OrganizationID)
	req.InvitationCode = strings.TrimSpace(req.InvitationCode)
	if req.OrganizationID == "" {
		writeJSONError(w, r, http.StatusBadRequest, "organizationId is required", nil)
		return
	}

	// Reject a malformed identifier outright. The previous code silently derived
	// a deterministic UUID from the string, so a typo looked like a valid target
	// and the write landed somewhere unintended.
	orgUUID, err := uuid.Parse(req.OrganizationID)
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "organizationId must be a UUID", nil)
		return
	}

	if c.joinOrgUC == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "organization join is unavailable", nil)
		return
	}

	res, err := c.joinOrgUC.Execute(r.Context(), onboardingusecases.JoinOrganizationInput{
		UserID:         profile.ID,
		OrganizationID: orgUUID,
		InvitationCode: req.InvitationCode,
	})
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "Failed to join organization", err)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(res)
}

type userMarketingSurveyStore interface {
	SaveMarketingSurvey(ctx context.Context, wsID, userID uuid.UUID, surveyJSON []byte) error
}

type userProfileUpdater interface {
	UpdateUserProfile(ctx context.Context, wsID, targetUserID uuid.UUID, updates database.UserProfileUpdate) (*database.UpdatedUserProfile, error)
}

// handleSaveMarketingSurvey validates and persists onboarding profile survey answers under tenant RLS.
func (c *UserController) handleSaveMarketingSurvey(w http.ResponseWriter, r *http.Request) {
	profile, ok := authenticatedProfile(w, r)
	if !ok {
		return
	}
	if profile.WorkspaceID == uuid.Nil {
		http.Error(w, `{"error":"workspace context required before submitting survey","persisted":false}`, http.StatusBadRequest)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, 64*1024)
	var req map[string]any
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"invalid JSON request body","persisted":false}`, http.StatusBadRequest)
		return
	}
	if len(req) == 0 {
		http.Error(w, `{"error":"survey payload must not be empty","persisted":false}`, http.StatusBadRequest)
		return
	}

	store, ok := c.repo.(userMarketingSurveyStore)
	if !ok || store == nil {
		http.Error(w, `{"status":"unavailable","error":"marketing survey persistence unavailable","persisted":false}`, http.StatusServiceUnavailable)
		return
	}

	rawJSON, err := json.Marshal(req)
	if err != nil {
		http.Error(w, `{"error":"failed serializing survey payload","persisted":false}`, http.StatusBadRequest)
		return
	}
	if err := store.SaveMarketingSurvey(r.Context(), profile.WorkspaceID, profile.ID, rawJSON); err != nil {
		slog.Error("marketing_survey.save_failed", "user_id", profile.ID, "workspace_id", profile.WorkspaceID, "error", err)
		http.Error(w, `{"error":"failed saving survey response","persisted":false}`, http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status":    "saved",
		"persisted": true,
		"survey":    req,
	})
}

// handleUpdateTargetUser validates self-or-admin ownership and persists displayName/email updates.
func (c *UserController) handleUpdateTargetUser(w http.ResponseWriter, r *http.Request) {
	profile, ok := authenticatedProfile(w, r)
	if !ok {
		return
	}

	rawTarget := strings.TrimSpace(chi.URLParam(r, "targetUserId"))
	if rawTarget == "" {
		writeJSONError(w, r, http.StatusBadRequest, "targetUserId is required", nil)
		return
	}

	targetID, err := uuid.Parse(rawTarget)
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "targetUserId must be a UUID", nil)
		return
	}

	// A caller may always update themselves. Updating anyone else requires an
	// administrative role; fail closed when the role cannot be determined.
	isSelf := targetID == profile.ID
	isAdmin := profile.Role == models.RoleOwner || profile.Role == models.RoleAdmin
	if !isSelf && !isAdmin {
		writeJSONError(w, r, http.StatusForbidden, "forbidden: you may only update your own profile", nil)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, 16*1024)
	var req struct {
		Name            string `json:"name"`
		DisplayName     string `json:"displayName"`
		FullName        string `json:"fullName"`
		Email           string `json:"email"`
		CurrentPassword string `json:"currentPassword"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"invalid JSON request body","persisted":false}`, http.StatusBadRequest)
		return
	}

	nextName := strings.TrimSpace(req.DisplayName)
	if nextName == "" {
		nextName = strings.TrimSpace(req.FullName)
	}
	if nextName == "" {
		nextName = strings.TrimSpace(req.Name)
	}
	nextEmail := strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(req.Email, "\r", ""), "\n", ""))
	if nextEmail != "" {
		parsed, err := mail.ParseAddress(nextEmail)
		if err != nil || parsed == nil || !strings.Contains(parsed.Address, "@") {
			http.Error(w, `{"error":"valid email address is required","persisted":false}`, http.StatusBadRequest)
			return
		}
		nextEmail = strings.ToLower(strings.TrimSpace(parsed.Address))
	}
	if nextName == "" && nextEmail == "" {
		http.Error(w, `{"error":"displayName or email is required","persisted":false}`, http.StatusBadRequest)
		return
	}
	if len(nextName) > 120 {
		http.Error(w, `{"error":"displayName exceeds 120 character maximum","persisted":false}`, http.StatusBadRequest)
		return
	}

	updater, ok := c.repo.(userProfileUpdater)
	if !ok || updater == nil {
		http.Error(w, `{"error":"user profile persistence unavailable","persisted":false}`, http.StatusServiceUnavailable)
		return
	}

	var (
		emailChangeRequested bool
		canonNewEmail        string
		cleanNewEmail        string
		curUserRecord        *database.UserRecord
	)
	if nextEmail != "" {
		if !isSelf {
			writeJSONError(w, r, http.StatusForbidden, "forbidden: admins cannot change another user's email address", nil)
			return
		}
		var valErr error
		canonNewEmail, cleanNewEmail, valErr = auth.ValidateEmailSyntax(nextEmail)
		if valErr != nil {
			writeJSONError(w, r, http.StatusBadRequest, "invalid email address", nil)
			return
		}
		if c.repo == nil {
			writeJSONError(w, r, http.StatusServiceUnavailable, "account lookup unavailable", nil)
			return
		}
		var lookupErr error
		curUserRecord, lookupErr = c.repo.GetUserByID(r.Context(), targetID)
		if lookupErr != nil || curUserRecord == nil {
			slog.Error("user.email_change.lookup_failed", "target_user_id", targetID, "workspace_id", profile.WorkspaceID, "error", lookupErr)
			writeJSONError(w, r, http.StatusServiceUnavailable, "failed verifying account credentials", nil)
			return
		}
		currentAddr := profile.Email
		if strings.TrimSpace(curUserRecord.Email) != "" {
			currentAddr = curUserRecord.Email
		}
		if currentAddr == "" || auth.CanonicalizeEmail(currentAddr) != canonNewEmail {
			emailChangeRequested = true
			if strings.TrimSpace(curUserRecord.Password) != "" {
				if req.CurrentPassword == "" {
					writeJSONError(w, r, http.StatusUnauthorized, "current password is required to change your email address", nil)
					return
				}
				if !auth.VerifyPassword(req.CurrentPassword, curUserRecord.Password) {
					writeJSONError(w, r, http.StatusUnauthorized, "invalid current password", nil)
					return
				}
			}
		}
	}

	// Only persist displayName here; primary email mutations require out-of-band token confirmation.
	updated, err := updater.UpdateUserProfile(r.Context(), profile.WorkspaceID, targetID, database.UserProfileUpdate{
		DisplayName: nextName,
	})
	if err != nil {
		switch {
		case errors.Is(err, database.ErrUserNotFoundInWorkspace):
			http.Error(w, `{"error":"user not found in active workspace","persisted":false}`, http.StatusNotFound)
		case errors.Is(err, database.ErrEmailAlreadyInUse):
			http.Error(w, `{"error":"email address is already in use","persisted":false}`, http.StatusConflict)
		default:
			slog.Error("user.profile_update_failed", "target_user_id", targetID, "workspace_id", profile.WorkspaceID, "error", err)
			http.Error(w, `{"error":"failed updating user profile","persisted":false}`, http.StatusInternalServerError)
		}
		return
	}

	if emailChangeRequested {
		ecRepo, ok := c.repo.(emailChangeRepo)
		signingSecret := c.authCtrl.emailChangeSigningSecret()
		if !ok || signingSecret == "" {
			writeJSONError(w, r, http.StatusServiceUnavailable, "email change verification is not configured on this server", nil)
			return
		}

		oldEmail := strings.TrimSpace(updated.Email)
		if oldEmail == "" && curUserRecord != nil {
			oldEmail = strings.TrimSpace(curUserRecord.Email)
		}
		if oldEmail == "" {
			oldEmail = strings.TrimSpace(profile.Email)
		}

		rawToken, tokErr := auth.CreateEmailChangeToken(targetID, profile.WorkspaceID, oldEmail, cleanNewEmail, signingSecret, time.Hour)
		if tokErr != nil {
			writeJSONError(w, r, http.StatusInternalServerError, "failed to create email verification token", nil)
			return
		}
		if storeErr := ecRepo.CreateEmailChangeToken(r.Context(), profile.WorkspaceID, targetID, oldEmail, cleanNewEmail, canonNewEmail, rawToken, time.Hour); storeErr != nil {
			switch {
			case errors.Is(storeErr, database.ErrEmailAlreadyInUse):
				writeJSONError(w, r, http.StatusConflict, "email address is already registered to another user", nil)
			case errors.Is(storeErr, database.ErrUserNotFoundInWorkspace):
				writeJSONError(w, r, http.StatusNotFound, "user not found in workspace", nil)
			default:
				writeJSONError(w, r, http.StatusInternalServerError, "failed to initiate email change", nil)
			}
			return
		}

		if c.mailer != nil {
			recipientName := updated.DisplayName
			if recipientName == "" {
				recipientName = emailLocalPart(oldEmail)
			}
			verifyURL := normalizeMailBaseURL(c.appBaseURL) + "/settings/profile?emailChangeToken=" + url.QueryEscape(rawToken)
			alertURL := normalizeMailBaseURL(c.appBaseURL) + "/settings/profile"
			go func(prevEmail, nextAddr, recName, vURL, aURL string) {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				_ = c.mailer.SendEmailChangeVerificationEmail(ctx, nextAddr, templates.EmailChangeVerificationDetails{
					RecipientName:               recName,
					OldEmail:                    prevEmail,
					NewEmail:                    nextAddr,
					VerifyURL:                   vURL,
					IsSecurityNoticeForOldInbox: false,
				})
				if prevEmail != "" && !strings.EqualFold(prevEmail, nextAddr) {
					_ = c.mailer.SendEmailChangeVerificationEmail(ctx, prevEmail, templates.EmailChangeVerificationDetails{
						RecipientName:               recName,
						OldEmail:                    prevEmail,
						NewEmail:                    nextAddr,
						VerifyURL:                   aURL,
						IsSecurityNoticeForOldInbox: true,
					})
				}
			}(oldEmail, cleanNewEmail, recipientName, verifyURL, alertURL)
		}

		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"user":               updated,
			"emailChangePending": true,
			"pendingEmail":       cleanNewEmail,
		})
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"updated":   true,
		"persisted": true,
		"user":      updated,
	})
}

type userAvatarStore interface {
	SaveUserAvatar(ctx context.Context, userID uuid.UUID, contentType string, data []byte) (string, error)
	GetUserAvatar(ctx context.Context, userID uuid.UUID) (*database.UserAvatarRecord, error)
	DeleteUserAvatar(ctx context.Context, userID uuid.UUID) error
}

type userAvatarURLUpdater interface {
	SaveUserAvatarURL(ctx context.Context, userID uuid.UUID, avatarURL string) error
}

func avatarObjectKey(userID uuid.UUID) string {
	return userID.String() + ".png"
}

func avatarPublicURL(userID uuid.UUID, data []byte) string {
	sum := sha256.Sum256(data)
	versionTag := hex.EncodeToString(sum[:])
	if len(versionTag) > 12 {
		versionTag = versionTag[:12]
	}
	return fmt.Sprintf("/api/v1/user/avatar/%s?v=%s", userID.String(), versionTag)
}

func serveAvatarPNG(w http.ResponseWriter, data []byte) {
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'")
	w.Header().Set("Content-Disposition", `inline; filename="avatar.png"`)
	w.Header().Set("Cross-Origin-Resource-Policy", "cross-origin")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

type userReferralStore interface {
	RecordReferralInvite(ctx context.Context, referrerID uuid.UUID, wsID *uuid.UUID, code, inviteeEmail string) (*database.ReferralInviteRecord, error)
	ListUserReferrals(ctx context.Context, referrerID uuid.UUID) ([]database.ReferralInviteRecord, error)
	CountRecentReferrals(ctx context.Context, referrerID uuid.UUID, window time.Duration) (int, error)
}

func referralCodeForUser(userID uuid.UUID) string {
	sum := sha256.Sum256([]byte("scandrix-ref:" + userID.String()))
	return "SDX-" + strings.ToUpper(hex.EncodeToString(sum[:5]))
}

// SanitizeAvatarImage validates magic bytes (PNG/JPEG only, never SVG), decodes
// pixel bounds, center-crops & scales to <=256x256, and re-encodes as clean PNG
// so all EXIF, metadata chunks, or appended polyglot bytes are stripped.
func SanitizeAvatarImage(raw []byte) ([]byte, error) {
	if len(raw) == 0 {
		return nil, fmt.Errorf("empty image payload")
	}
	if len(raw) > maxAvatarUploadBytes {
		return nil, fmt.Errorf("avatar exceeds 512 KB maximum size")
	}
	detected := http.DetectContentType(raw)
	if detected != "image/png" && detected != "image/jpeg" {
		return nil, fmt.Errorf("unsupported image format (%s): only PNG and JPEG images are permitted", detected)
	}

	var cfg image.Config
	var cfgErr error
	if detected == "image/png" {
		cfg, cfgErr = png.DecodeConfig(bytes.NewReader(raw))
	} else {
		cfg, cfgErr = jpeg.DecodeConfig(bytes.NewReader(raw))
	}
	if cfgErr != nil || cfg.Width <= 0 || cfg.Height <= 0 {
		return nil, fmt.Errorf("corrupt or unreadable image header")
	}
	if cfg.Width > maxAvatarSrcDim || cfg.Height > maxAvatarSrcDim {
		return nil, fmt.Errorf("image dimensions exceed %dx%d limit", maxAvatarSrcDim, maxAvatarSrcDim)
	}

	var decoded image.Image
	var decErr error
	if detected == "image/png" {
		decoded, decErr = png.Decode(bytes.NewReader(raw))
	} else {
		decoded, decErr = jpeg.Decode(bytes.NewReader(raw))
	}
	if decErr != nil || decoded == nil {
		return nil, fmt.Errorf("failed decoding image pixels")
	}

	srcB := decoded.Bounds()
	srcW := srcB.Dx()
	srcH := srcB.Dy()
	side := srcW
	if srcH < side {
		side = srcH
	}
	offX := srcB.Min.X + (srcW-side)/2
	offY := srcB.Min.Y + (srcH-side)/2

	outSize := side
	if outSize > targetAvatarSize {
		outSize = targetAvatarSize
	}
	dst := image.NewRGBA(image.Rect(0, 0, outSize, outSize))
	if outSize == side {
		draw.Draw(dst, dst.Bounds(), decoded, image.Pt(offX, offY), draw.Src)
	} else {
		for y := 0; y < outSize; y++ {
			sy := offY + (y*side)/outSize
			for x := 0; x < outSize; x++ {
				sx := offX + (x*side)/outSize
				dst.Set(x, y, decoded.At(sx, sy))
			}
		}
	}

	var out bytes.Buffer
	if err := png.Encode(&out, dst); err != nil {
		return nil, fmt.Errorf("failed encoding sanitized PNG")
	}
	if out.Len() > maxAvatarUploadBytes {
		return nil, fmt.Errorf("encoded avatar exceeds size limit")
	}
	return out.Bytes(), nil
}

func (c *UserController) handleUploadAvatar(w http.ResponseWriter, r *http.Request) {
	profile, ok := authenticatedProfile(w, r)
	if !ok {
		return
	}
	store, hasRepoAvatarStore := c.repo.(userAvatarStore)
	if c.avatarStore == nil && (!hasRepoAvatarStore || store == nil) {
		writeJSONError(w, r, http.StatusServiceUnavailable, "avatar storage unavailable", nil)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxAvatarUploadBytes+16*1024)
	ct := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type")))
	var raw []byte
	if strings.HasPrefix(ct, "multipart/form-data") {
		if err := r.ParseMultipartForm(maxAvatarUploadBytes + 16*1024); err != nil {
			writeJSONError(w, r, http.StatusRequestEntityTooLarge, "avatar upload too large (max 512 KB)", nil)
			return
		}
		file, _, err := r.FormFile("avatar")
		if err != nil {
			writeJSONError(w, r, http.StatusBadRequest, "multipart field 'avatar' is required", nil)
			return
		}
		defer file.Close()
		var readErr error
		raw, readErr = io.ReadAll(io.LimitReader(file, maxAvatarUploadBytes+1))
		if readErr != nil {
			writeJSONError(w, r, http.StatusBadRequest, "failed reading uploaded image", nil)
			return
		}
	} else {
		var readErr error
		raw, readErr = io.ReadAll(io.LimitReader(r.Body, maxAvatarUploadBytes+1))
		if readErr != nil {
			writeJSONError(w, r, http.StatusBadRequest, "failed reading request payload", nil)
			return
		}
	}

	cleanPNG, err := SanitizeAvatarImage(raw)
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, err.Error(), nil)
		return
	}

	var avatarURL string
	if c.avatarStore != nil {
		bucket := c.avatarBucket
		if bucket == "" {
			bucket = defaultAvatarBucket
		}
		if _, err := c.avatarStore.UploadArtifact(r.Context(), bucket, avatarObjectKey(profile.ID), "avatar.png", bytes.NewReader(cleanPNG)); err != nil {
			slog.Error("Avatar storage upload failed", "user_id", profile.ID, "bucket", bucket, "error", err)
			writeJSONError(w, r, http.StatusInternalServerError, "failed persisting profile avatar", nil)
			return
		}
		avatarURL = avatarPublicURL(profile.ID, cleanPNG)
		if urlUpdater, ok := c.repo.(userAvatarURLUpdater); ok && urlUpdater != nil {
			if err := urlUpdater.SaveUserAvatarURL(r.Context(), profile.ID, avatarURL); err != nil {
				slog.Error("Avatar metadata persistence failed", "user_id", profile.ID, "error", err)
				writeJSONError(w, r, http.StatusInternalServerError, "failed updating profile avatar metadata", nil)
				return
			}
		}
	} else {
		avatarURL, err = store.SaveUserAvatar(r.Context(), profile.ID, "image/png", cleanPNG)
		if err != nil {
			slog.Error("Avatar persistence failed", "user_id", profile.ID, "error", err)
			writeJSONError(w, r, http.StatusInternalServerError, "failed persisting profile avatar", nil)
			return
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"avatarUrl": avatarURL,
		"sizeBytes": len(cleanPNG),
	})
}

func (c *UserController) handleGetAvatar(w http.ResponseWriter, r *http.Request) {
	rawID := strings.TrimSpace(chi.URLParam(r, "userId"))
	uid, err := uuid.Parse(rawID)
	if err != nil || uid == uuid.Nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid user id", nil)
		return
	}
	store, hasRepoAvatarStore := c.repo.(userAvatarStore)
	if c.avatarStore == nil && (!hasRepoAvatarStore || store == nil) {
		writeJSONError(w, r, http.StatusServiceUnavailable, "avatar service unavailable", nil)
		return
	}

	if c.avatarStore != nil {
		bucket := c.avatarBucket
		if bucket == "" {
			bucket = defaultAvatarBucket
		}
		if imgBytes, err := c.avatarStore.DownloadArtifact(r.Context(), bucket, avatarObjectKey(uid)); err == nil && len(imgBytes) > 0 {
			serveAvatarPNG(w, imgBytes)
			return
		}
	}

	if hasRepoAvatarStore && store != nil {
		rec, err := store.GetUserAvatar(r.Context(), uid)
		if err == nil && rec != nil && len(rec.ImageData) > 0 {
			serveAvatarPNG(w, rec.ImageData)
			return
		}
	}

	http.NotFound(w, r)
}

func (c *UserController) handleDeleteAvatar(w http.ResponseWriter, r *http.Request) {
	profile, ok := authenticatedProfile(w, r)
	if !ok {
		return
	}
	store, hasRepoAvatarStore := c.repo.(userAvatarStore)
	if c.avatarStore == nil && (!hasRepoAvatarStore || store == nil) {
		writeJSONError(w, r, http.StatusServiceUnavailable, "avatar storage unavailable", nil)
		return
	}

	if c.avatarStore != nil {
		bucket := c.avatarBucket
		if bucket == "" {
			bucket = defaultAvatarBucket
		}
		if err := c.avatarStore.DeleteArtifact(r.Context(), bucket, avatarObjectKey(profile.ID)); err != nil {
			slog.Error("Avatar storage delete failed", "user_id", profile.ID, "bucket", bucket, "error", err)
			writeJSONError(w, r, http.StatusInternalServerError, "failed removing profile avatar", nil)
			return
		}
	}

	if hasRepoAvatarStore && store != nil {
		if err := store.DeleteUserAvatar(r.Context(), profile.ID); err != nil {
			slog.Error("Avatar delete failed", "user_id", profile.ID, "error", err)
			writeJSONError(w, r, http.StatusInternalServerError, "failed removing profile avatar", nil)
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"removed": true})
}

func (c *UserController) handleGetReferral(w http.ResponseWriter, r *http.Request) {
	profile, ok := authenticatedProfile(w, r)
	if !ok {
		return
	}
	code := referralCodeForUser(profile.ID)
	baseURL := c.appBaseURL
	if baseURL == "" {
		baseURL = "https://app.scandrix.dev"
	}
	referralURL := fmt.Sprintf("%s/sign-up?ref=%s", baseURL, code)

	invites := []database.ReferralInviteRecord{}
	if store, ok := c.repo.(userReferralStore); ok && store != nil {
		if rows, err := store.ListUserReferrals(r.Context(), profile.ID); err == nil {
			invites = rows
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"referralCode": code,
		"referralUrl":  referralURL,
		"inviteCount":  len(invites),
		"invites":      invites,
	})
}

func (c *UserController) handleSendReferralInvite(w http.ResponseWriter, r *http.Request) {
	profile, ok := authenticatedProfile(w, r)
	if !ok {
		return
	}
	var req struct {
		Email string `json:"email"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid JSON request body", nil)
		return
	}
	rawEmail := strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(req.Email, "\r", ""), "\n", ""))
	parsed, err := mail.ParseAddress(rawEmail)
	if err != nil || parsed == nil || !strings.Contains(parsed.Address, "@") {
		writeJSONError(w, r, http.StatusBadRequest, "valid recipient email address is required", nil)
		return
	}
	recipient := strings.ToLower(strings.TrimSpace(parsed.Address))
	if profile.Email != "" && strings.EqualFold(recipient, strings.TrimSpace(profile.Email)) {
		writeJSONError(w, r, http.StatusBadRequest, "you cannot refer your own email address", nil)
		return
	}

	store, hasStore := c.repo.(userReferralStore)
	if hasStore && store != nil {
		if recent, err := store.CountRecentReferrals(r.Context(), profile.ID, time.Hour); err == nil && recent >= maxReferralsPerHour {
			writeJSONError(w, r, http.StatusTooManyRequests, "hourly referral invite limit reached; please try again later", nil)
			return
		}
	}

	if c.mailer == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "email delivery is not configured on this deployment", nil)
		return
	}

	code := referralCodeForUser(profile.ID)
	baseURL := c.appBaseURL
	if baseURL == "" {
		baseURL = "https://app.scandrix.dev"
	}
	referralURL := fmt.Sprintf("%s/sign-up?ref=%s", baseURL, code)
	referrerName := profile.DisplayName
	if referrerName == "" {
		referrerName = profile.Email
	}

	if err := c.mailer.SendReferralInviteEmail(r.Context(), recipient, referrerName, profile.Email, referralURL); err != nil {
		slog.Warn("Referral invite email dispatch failed", "user_id", profile.ID, "recipient", recipient, "error", err)
		writeJSONError(w, r, http.StatusBadGateway, "failed sending referral invitation email", nil)
		return
	}

	var rec *database.ReferralInviteRecord
	if hasStore && store != nil {
		var wsPtr *uuid.UUID
		if profile.WorkspaceID != uuid.Nil {
			wsCopy := profile.WorkspaceID
			wsPtr = &wsCopy
		}
		if saved, saveErr := store.RecordReferralInvite(r.Context(), profile.ID, wsPtr, code, recipient); saveErr == nil {
			rec = saved
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"sent":        true,
		"email":       recipient,
		"referralUrl": referralURL,
		"invite":      rec,
	})
}

func (c *UserController) handleGetInvitationToken(w http.ResponseWriter, r *http.Request) {
	profile, ok := authenticatedProfile(w, r)
	if !ok {
		return
	}
	if profile.Role != models.RoleOwner && profile.Role != models.RoleAdmin {
		writeJSONError(w, r, http.StatusForbidden, "forbidden: owner or admin permission required to access invitation tokens", nil)
		return
	}
	targetID, err := uuid.Parse(strings.TrimSpace(chi.URLParam(r, "targetUserId")))
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid targetUserId", nil)
		return
	}
	tokenStore, ok := c.repo.(interface {
		GetOrCreateInvitationTokenForUser(ctx context.Context, wsID, targetUserID uuid.UUID, inviterEmail string) (string, error)
	})
	if !ok || tokenStore == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "invitation token store unavailable", nil)
		return
	}
	token, err := tokenStore.GetOrCreateInvitationTokenForUser(r.Context(), profile.WorkspaceID, targetID, profile.Email)
	if err != nil || token == "" {
		writeJSONError(w, r, http.StatusNotFound, "pending workspace member not found", nil)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"statusCode": http.StatusOK,
		"data": map[string]any{
			"token": token,
		},
	})
}

// HandlePublicUnsubscribe verifies an HMAC-SHA256 one-click unsubscribe token
// (query param or JSON body per RFC 8058) and persists opt-out category for the user.
func (c *UserController) HandlePublicUnsubscribe(w http.ResponseWriter, r *http.Request) {
	token := strings.TrimSpace(r.URL.Query().Get("token"))
	if token == "" && r.Method == http.MethodPost {
		var body struct {
			Token string `json:"token"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body); err == nil {
			token = strings.TrimSpace(body.Token)
		}
	}
	if token == "" {
		writeJSONError(w, r, http.StatusBadRequest, "unsubscribe token is required", nil)
		return
	}

	secret := ""
	if c.authCtrl != nil {
		secret = c.authCtrl.jwtSecret
	}
	email, category, err := mailer.VerifyUnsubscribeToken(token, secret)
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "invalid or expired unsubscribe token", nil)
		return
	}

	store, ok := c.repo.(interface {
		UnsubscribeEmailCategory(ctx context.Context, email, category string) error
	})
	if !ok || store == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "email preferences repository unavailable", nil)
		return
	}
	if err := store.UnsubscribeEmailCategory(r.Context(), email, category); err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed saving unsubscribe preference", nil)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"unsubscribed": true,
		"category":     category,
		"message":      "You have been unsubscribed from this notification category.",
	})
}

func (c *UserController) handleGetEmailPreferences(w http.ResponseWriter, r *http.Request) {
	profile, ok := authenticatedProfile(w, r)
	if !ok {
		return
	}
	store, ok := c.repo.(interface {
		GetUserEmailPreferences(ctx context.Context, userID uuid.UUID) ([]string, error)
	})
	if !ok || store == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "email preferences repository unavailable", nil)
		return
	}
	unsub, err := store.GetUserEmailPreferences(r.Context(), profile.ID)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed loading email preferences", nil)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"unsubscribedCategories": unsub,
		"availableCategories":    mailer.NonEssentialCategories(),
	})
}

func (c *UserController) handleUpdateEmailPreferences(w http.ResponseWriter, r *http.Request) {
	profile, ok := authenticatedProfile(w, r)
	if !ok {
		return
	}
	var req struct {
		UnsubscribedCategories []string `json:"unsubscribedCategories"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 8192)).Decode(&req); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid request body", nil)
		return
	}
	for _, cat := range req.UnsubscribedCategories {
		if !mailer.IsValidUnsubscribeCategory(cat) {
			writeJSONError(w, r, http.StatusBadRequest, fmt.Sprintf("unsupported email preference category %q", cat), nil)
			return
		}
	}
	store, ok := c.repo.(interface {
		SetUserEmailPreferences(ctx context.Context, userID uuid.UUID, categories []string) error
	})
	if !ok || store == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "email preferences repository unavailable", nil)
		return
	}
	if err := store.SetUserEmailPreferences(r.Context(), profile.ID, req.UnsubscribedCategories); err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed updating email preferences", nil)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"unsubscribedCategories": req.UnsubscribedCategories,
	})
}

type emailChangeRepo interface {
	CreateEmailChangeToken(ctx context.Context, wsID, userID uuid.UUID, oldEmail, newEmail, canonicalNewEmail, rawToken string, ttl time.Duration) error
	ConsumeEmailChangeTokenAndUpdateEmail(ctx context.Context, wsID, userID uuid.UUID, rawToken string) (*database.UpdatedUserProfile, error)
}

func (c *UserController) handleConfirmEmailChange(w http.ResponseWriter, r *http.Request) {
	profile, ok := authenticatedProfile(w, r)
	if !ok {
		return
	}

	var req struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 8*1024)).Decode(&req); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid request body", nil)
		return
	}
	req.Token = strings.TrimSpace(req.Token)
	if req.Token == "" {
		writeJSONError(w, r, http.StatusBadRequest, "token is required", nil)
		return
	}

	signingSecret := c.authCtrl.emailChangeSigningSecret()
	if signingSecret == "" {
		writeJSONError(w, r, http.StatusServiceUnavailable, "email change verification is not configured", nil)
		return
	}

	claims, err := auth.VerifyEmailChangeToken(req.Token, signingSecret)
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid or expired email change token", nil)
		return
	}
	if claims.UserID != profile.ID || claims.WorkspaceID != profile.WorkspaceID {
		writeJSONError(w, r, http.StatusForbidden, "email change token does not match the authenticated account", nil)
		return
	}

	ecRepo, ok := c.repo.(emailChangeRepo)
	if !ok || ecRepo == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "email change repository unavailable", nil)
		return
	}

	updated, err := ecRepo.ConsumeEmailChangeTokenAndUpdateEmail(r.Context(), profile.WorkspaceID, profile.ID, req.Token)
	if err != nil {
		switch {
		case errors.Is(err, database.ErrEmailAlreadyInUse):
			writeJSONError(w, r, http.StatusConflict, "email address is already registered to another user", nil)
		case errors.Is(err, database.ErrEmailChangeTokenInvalid):
			writeJSONError(w, r, http.StatusBadRequest, "invalid, expired, or already used email change token", nil)
		case errors.Is(err, database.ErrUserNotFoundInWorkspace):
			writeJSONError(w, r, http.StatusNotFound, "user not found in workspace", nil)
		default:
			writeJSONError(w, r, http.StatusInternalServerError, "failed completing email change", nil)
		}
		return
	}

	if c.authCtrl != nil && c.authCtrl.repo != nil {
		_ = c.authCtrl.repo.RevokeAccessTokensUpTo(r.Context(), profile.ID, time.Now().Unix())
		_ = c.authCtrl.repo.InvalidateAllUserRefreshTokens(r.Context(), profile.ID)
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"user":           updated,
		"emailChanged":   true,
		"reauthRequired": true,
	})
}

type userGDPRStore interface {
	ExportUserGDPRData(ctx context.Context, userID, wsID uuid.UUID) (*database.GDPRUserExport, error)
	DeleteUserAccountGDPR(ctx context.Context, userID, wsID uuid.UUID) error
}

// handleExportUserData returns a machine-readable JSON archive of the authenticated user's personal data (GDPR Article 20).
func (c *UserController) handleExportUserData(w http.ResponseWriter, r *http.Request) {
	profile, ok := authenticatedProfile(w, r)
	if !ok {
		return
	}
	store, ok := c.repo.(userGDPRStore)
	if !ok || store == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "gdpr export service unavailable", nil)
		return
	}

	exported, err := store.ExportUserGDPRData(r.Context(), profile.ID, profile.WorkspaceID)
	if err != nil {
		if errors.Is(err, database.ErrUserNotFoundInWorkspace) {
			writeJSONError(w, r, http.StatusNotFound, "account record not found", nil)
			return
		}
		writeJSONError(w, r, http.StatusInternalServerError, "failed exporting personal data", nil)
		return
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="scandrix-personal-data-%s.json"`, profile.ID.String()))
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(exported)
}

// handleDeleteAccount executes self-serve GDPR Article 17 account erasure/anonymization for the authenticated caller.
func (c *UserController) handleDeleteAccount(w http.ResponseWriter, r *http.Request) {
	profile, ok := authenticatedProfile(w, r)
	if !ok {
		return
	}
	store, ok := c.repo.(userGDPRStore)
	if !ok || store == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "gdpr account deletion service unavailable", nil)
		return
	}

	if err := store.DeleteUserAccountGDPR(r.Context(), profile.ID, profile.WorkspaceID); err != nil {
		switch {
		case errors.Is(err, database.ErrSoleOwnerHasMembers):
			writeJSONError(w, r, http.StatusConflict, "Cannot delete account while you are the sole owner of a workspace with active members. Transfer workspace ownership or remove other members first.", nil)
		case errors.Is(err, database.ErrUserNotFoundInWorkspace):
			writeJSONError(w, r, http.StatusNotFound, "account record not found", nil)
		default:
			writeJSONError(w, r, http.StatusInternalServerError, "failed deleting account", nil)
		}
		return
	}

	revocationFailed := false
	if c.authCtrl != nil && c.authCtrl.repo != nil {
		if err := c.authCtrl.repo.RevokeAccessTokensUpTo(r.Context(), profile.ID, time.Now().Unix()); err != nil {
			slog.Error("user.delete.revoke_access_tokens_failed", "user_id", profile.ID, "workspace_id", profile.WorkspaceID, "error", err)
			revocationFailed = true
		}
		if err := c.authCtrl.repo.InvalidateAllUserRefreshTokens(r.Context(), profile.ID); err != nil {
			slog.Error("user.delete.invalidate_refresh_tokens_failed", "user_id", profile.ID, "workspace_id", profile.WorkspaceID, "error", err)
			revocationFailed = true
		}
	}
	avatarCleanupFailed := false
	if c.avatarStore != nil {
		bucket := c.avatarBucket
		if bucket == "" {
			bucket = defaultAvatarBucket
		}
		if err := c.avatarStore.DeleteArtifact(r.Context(), bucket, profile.ID.String()+".png"); err != nil {
			slog.Error("user.delete.avatar_cleanup_failed", "user_id", profile.ID, "workspace_id", profile.WorkspaceID, "bucket", bucket, "error", err)
			avatarCleanupFailed = true
		}
	}
	if revocationFailed {
		writeJSONError(w, r, http.StatusInternalServerError, "personal data erased, but session revocation failed; please contact support", nil)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	resp := map[string]any{
		"deleted":        true,
		"reauthRequired": true,
		"message":        "Your personal data has been erased and your account sessions have been revoked.",
	}
	if avatarCleanupFailed {
		resp["avatarCleanupPending"] = true
	}
	_ = json.NewEncoder(w).Encode(resp)
}

type userPrivacyComplianceStore interface {
	GetUserPrivacyPreferences(ctx context.Context, userID uuid.UUID) (*database.UserPrivacyPreferences, error)
	UpdateUserPrivacyPreferences(ctx context.Context, userID, wsID uuid.UUID, upd database.UserPrivacyPreferencesUpdate) (*database.UserPrivacyPreferences, error)
	CreatePrivacyGrievance(ctx context.Context, wsID, userID uuid.UUID, reporterEmail string, in database.PrivacyGrievanceInput) (*database.PrivacyGrievance, error)
	ListUserPrivacyGrievances(ctx context.Context, wsID, userID uuid.UUID) ([]database.PrivacyGrievance, error)
}

func resolvePrivacyOfficerMetadata() map[string]any {
	name := strings.TrimSpace(os.Getenv("PRIVACY_GRIEVANCE_OFFICER_NAME"))
	if name == "" {
		name = "Grievance & Data Protection Officer"
	}
	email := strings.TrimSpace(os.Getenv("PRIVACY_GRIEVANCE_OFFICER_EMAIL"))
	if email == "" {
		email = "privacy@scandrix.dev"
	}
	noticeVersion := strings.TrimSpace(os.Getenv("PRIVACY_NOTICE_VERSION"))
	if noticeVersion == "" {
		noticeVersion = "2026-12"
	}
	return map[string]any{
		"name":                name,
		"email":               email,
		"ackSlaDays":          7,
		"resolutionSlaDays":   30,
		"noticeVersion":       noticeVersion,
		"retentionWindowDays": 30,
		"dpdpEscalation":      "Data Protection Board of India (after internal grievance redressal)",
	}
}

func (c *UserController) handleGetPrivacyConsent(w http.ResponseWriter, r *http.Request) {
	profile, ok := authenticatedProfile(w, r)
	if !ok {
		return
	}
	store, ok := c.repo.(userPrivacyComplianceStore)
	if !ok || store == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "privacy compliance service unavailable", nil)
		return
	}

	prefs, err := store.GetUserPrivacyPreferences(r.Context(), profile.ID)
	if err != nil {
		if errors.Is(err, database.ErrUserNotFoundInWorkspace) {
			writeJSONError(w, r, http.StatusNotFound, "account record not found", nil)
			return
		}
		writeJSONError(w, r, http.StatusInternalServerError, "failed loading privacy preferences", nil)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"preferences":      prefs,
		"grievanceOfficer": resolvePrivacyOfficerMetadata(),
		"purposes": []map[string]any{
			{"id": "core_service", "label": "PR review execution & workspace authentication", "required": true, "legalBasis": "Contract / Legitimate Use"},
			{"id": "analytics", "label": "Optional product usage analytics", "required": false, "legalBasis": "Explicit Consent (GDPR Art. 6(1)(a) / DPDP Sec. 6)"},
			{"id": "marketing", "label": "Product announcements & promotional updates", "required": false, "legalBasis": "Explicit Consent (GDPR Art. 6(1)(a) / DPDP Sec. 6)"},
		},
	})
}

func (c *UserController) handleUpdatePrivacyConsent(w http.ResponseWriter, r *http.Request) {
	profile, ok := authenticatedProfile(w, r)
	if !ok {
		return
	}
	store, ok := c.repo.(userPrivacyComplianceStore)
	if !ok || store == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "privacy compliance service unavailable", nil)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, 16*1024)
	var req database.UserPrivacyPreferencesUpdate
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid JSON request body", nil)
		return
	}

	updated, err := store.UpdateUserPrivacyPreferences(r.Context(), profile.ID, profile.WorkspaceID, req)
	if err != nil {
		msg := strings.ToLower(err.Error())
		if strings.Contains(msg, "invalid") || strings.Contains(msg, "exceeds") || strings.Contains(msg, "required") {
			writeJSONError(w, r, http.StatusBadRequest, err.Error(), nil)
			return
		}
		writeJSONError(w, r, http.StatusInternalServerError, "failed updating privacy preferences", nil)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"preferences":      updated,
		"grievanceOfficer": resolvePrivacyOfficerMetadata(),
	})
}

func (c *UserController) handleWithdrawPrivacyConsent(w http.ResponseWriter, r *http.Request) {
	profile, ok := authenticatedProfile(w, r)
	if !ok {
		return
	}
	store, ok := c.repo.(userPrivacyComplianceStore)
	if !ok || store == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "privacy compliance service unavailable", nil)
		return
	}

	updated, err := store.UpdateUserPrivacyPreferences(r.Context(), profile.ID, profile.WorkspaceID, database.UserPrivacyPreferencesUpdate{
		WithdrawAll: true,
	})
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed withdrawing privacy consents", nil)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"withdrawn":        true,
		"preferences":      updated,
		"grievanceOfficer": resolvePrivacyOfficerMetadata(),
	})
}

func (c *UserController) handleListPrivacyGrievances(w http.ResponseWriter, r *http.Request) {
	profile, ok := authenticatedProfile(w, r)
	if !ok {
		return
	}
	store, ok := c.repo.(userPrivacyComplianceStore)
	if !ok || store == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "privacy compliance service unavailable", nil)
		return
	}

	items, err := store.ListUserPrivacyGrievances(r.Context(), profile.WorkspaceID, profile.ID)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed listing privacy grievances", nil)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"grievances":       items,
		"grievanceOfficer": resolvePrivacyOfficerMetadata(),
	})
}

func (c *UserController) handleCreatePrivacyGrievance(w http.ResponseWriter, r *http.Request) {
	profile, ok := authenticatedProfile(w, r)
	if !ok {
		return
	}
	store, ok := c.repo.(userPrivacyComplianceStore)
	if !ok || store == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "privacy compliance service unavailable", nil)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, 32*1024)
	var req database.PrivacyGrievanceInput
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid JSON request body", nil)
		return
	}

	created, err := store.CreatePrivacyGrievance(r.Context(), profile.WorkspaceID, profile.ID, profile.Email, req)
	if err != nil {
		msg := strings.ToLower(err.Error())
		if strings.Contains(msg, "required") || strings.Contains(msg, "exceeds") {
			writeJSONError(w, r, http.StatusBadRequest, err.Error(), nil)
			return
		}
		writeJSONError(w, r, http.StatusInternalServerError, "failed filing privacy grievance", nil)
		return
	}

	if c.mailer != nil && strings.TrimSpace(profile.Email) != "" {
		officer := resolvePrivacyOfficerMetadata()
		officerEmail, _ := officer["email"].(string)
		subj := fmt.Sprintf("ScanDrix Privacy Grievance Received (%s)", created.ID.String()[:8])
		htmlBody := fmt.Sprintf(
			"<p>Your %s privacy request has been logged under ticket <strong>%s</strong>.</p><p><strong>Category:</strong> %s<br><strong>Subject:</strong> %s</p><p>Our Grievance Officer (%s) aims to acknowledge within 7 days and resolve within 30 days.</p>",
			stdhtml.EscapeString(created.Jurisdiction),
			stdhtml.EscapeString(created.ID.String()),
			stdhtml.EscapeString(created.Category),
			stdhtml.EscapeString(created.Subject),
			stdhtml.EscapeString(officerEmail),
		)
		plainBody := fmt.Sprintf("Ticket %s (%s / %s): %s. Contact: %s", created.ID.String(), created.Jurisdiction, created.Category, created.Subject, officerEmail)
		if mailerRaw, ok := c.mailer.(interface {
			SendRawHTML(ctx context.Context, recipientEmail, subject, htmlBody, plainBody, category string) error
		}); ok {
			_ = mailerRaw.SendRawHTML(r.Context(), profile.Email, subj, htmlBody, plainBody, "privacy_grievance")
		}
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"grievance":        created,
		"grievanceOfficer": resolvePrivacyOfficerMetadata(),
	})
}
