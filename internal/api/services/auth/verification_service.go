package authsvc

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/auth/mailer"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/notifications/templates"
)

var (
	ErrInvalidWorkspaceName = errors.New("workspace name contains unsupported characters or exceeds allowed length")
	ErrInvalidDisplayName   = errors.New("display name contains unsupported characters or exceeds allowed length")
	ErrInvalidResetToken    = errors.New("invalid reset token")
)

// TrialStarter provisions complimentary workspace trials and idempotently records email dispatch.
type TrialStarter interface {
	HasWorkspaceVerifiedBYOK(ctx context.Context, wsID uuid.UUID) (bool, error)
	StartWorkspaceTrial(ctx context.Context, wsID uuid.UUID, planTier string, trialDays int, baseCredits float64, byok bool) (*database.WorkspaceTrialState, error)
	MarkWorkspaceTrialStartedEmailSent(ctx context.Context, wsID uuid.UUID) (bool, error)
}

// VerificationTokenWriter optionally persists email verification tokens before mailing.
type VerificationTokenWriter interface {
	CreateEmailVerificationToken(ctx context.Context, userID uuid.UUID, email, rawToken string, ttl time.Duration) error
}

// VerificationService encapsulates signup sanitization, verification tokens, reset token decoding, and trial notifications.
type VerificationService struct{}

// NewVerificationService constructs a VerificationService.
func NewVerificationService() *VerificationService {
	return &VerificationService{}
}

// EmailLocalPart extracts the portion of an email address before the '@' separator.
func EmailLocalPart(email string) string {
	trimmed := strings.TrimSpace(email)
	if idx := strings.IndexByte(trimmed, '@'); idx > 0 {
		return trimmed[:idx]
	}
	return trimmed
}

// NormalizeWorkspaceAndDisplayName sanitizes workspace and display names for signup provisioning.
func (s *VerificationService) NormalizeWorkspaceAndDisplayName(email, rawDisplayName, rawWorkspaceName string) (wsName, displayName string, err error) {
	wsName = "Primary Workspace"
	if strings.TrimSpace(rawWorkspaceName) != "" {
		cleanWS, wsErr := auth.SanitizeHumanName(rawWorkspaceName, 80)
		if wsErr != nil {
			return "", "", ErrInvalidWorkspaceName
		}
		wsName = cleanWS
	}

	displayName = EmailLocalPart(email)
	if strings.TrimSpace(rawDisplayName) != "" {
		cleanName, nameErr := auth.SanitizeHumanName(rawDisplayName, 80)
		if nameErr != nil {
			return "", "", ErrInvalidDisplayName
		}
		displayName = cleanName
	}
	return wsName, displayName, nil
}

// ExtractPasswordResetEmail parses the email address from a password reset token payload
// prior to cryptographic verification so the user's current password hash can be loaded.
func (s *VerificationService) ExtractPasswordResetEmail(rawToken string) (string, error) {
	tokenParts := strings.SplitN(rawToken, ".", 2)
	if len(tokenParts) != 2 {
		return "", errors.New("invalid reset token format")
	}
	payloadBytes, err := base64.RawURLEncoding.DecodeString(tokenParts[0])
	if err != nil {
		return "", ErrInvalidResetToken
	}

	var jsonPayload struct {
		UserID    uuid.UUID `json:"uid"`
		Email     string    `json:"email"`
		ExpiresAt int64     `json:"exp"`
	}
	if err := json.Unmarshal(payloadBytes, &jsonPayload); err == nil && jsonPayload.Email != "" {
		return jsonPayload.Email, nil
	}
	if payloadParts := strings.SplitN(string(payloadBytes), ":", 3); len(payloadParts) == 3 && payloadParts[1] != "" {
		return payloadParts[1], nil
	}
	return "", ErrInvalidResetToken
}

// IssueEmailConfirmation mints an email confirmation token, persists it when store supports
// durable verification tracking, and returns the confirmation URL for delivery.
func (s *VerificationService) IssueEmailConfirmation(
	ctx context.Context,
	userID uuid.UUID,
	email string,
	signingSecret string,
	appBaseURL string,
	store any,
) (string, error) {
	if signingSecret == "" {
		return "", errors.New("signing secret unavailable")
	}
	token, err := auth.CreateEmailConfirmationToken(userID, email, signingSecret, 24*time.Hour)
	if err != nil {
		return "", err
	}
	if vRepo, ok := store.(VerificationTokenWriter); ok && vRepo != nil {
		if storeErr := vRepo.CreateEmailVerificationToken(ctx, userID, email, token, 24*time.Hour); storeErr != nil {
			slog.Error("auth.email.verification_token_store_failed", "user_id", userID, "error", storeErr)
		}
	}
	return fmt.Sprintf("%s/confirm-email?token=%s", strings.TrimRight(appBaseURL, "/"), token), nil
}

// InitializeWorkspaceTrial starts the workspace's complimentary trial and dispatches at most one email.
func (s *VerificationService) InitializeWorkspaceTrial(
	ctx context.Context,
	starter TrialStarter,
	mailSender mailer.EmailSender,
	appBaseURL string,
	wsID uuid.UUID,
	recipientEmail string,
	recipientName string,
	orgName string,
	trialDays int,
	trialCredits float64,
) {
	if starter == nil || wsID == uuid.Nil {
		return
	}
	hasBYOK, bErr := starter.HasWorkspaceVerifiedBYOK(ctx, wsID)
	if bErr != nil {
		hasBYOK = false
	}
	state, err := starter.StartWorkspaceTrial(ctx, wsID, "teams_managed", trialDays, trialCredits, hasBYOK)
	if err != nil || state == nil {
		slog.Warn("auth.trial.auto_start_failed", "workspace_id", wsID, "error", err)
		return
	}
	if !state.Valid || state.SubscriptionStatus != "trial" {
		return
	}
	if mailSender == nil || strings.TrimSpace(recipientEmail) == "" {
		return
	}
	claimed, claimErr := starter.MarkWorkspaceTrialStartedEmailSent(ctx, wsID)
	if claimErr != nil || !claimed {
		return
	}
	if strings.TrimSpace(recipientName) == "" {
		recipientName = EmailLocalPart(recipientEmail)
	}
	if strings.TrimSpace(orgName) == "" {
		orgName = "Your Workspace"
	}
	var endDate time.Time
	if strings.TrimSpace(state.TrialEnd) != "" {
		if parsed, pErr := time.Parse(time.RFC3339, strings.TrimSpace(state.TrialEnd)); pErr == nil {
			endDate = parsed
		}
	}
	base := strings.TrimRight(strings.TrimSpace(appBaseURL), "/")
	if base == "" {
		base = "https://app.scandrix.dev"
	}
	dashURL := base + "/cockpit"
	if mailErr := mailSender.SendTrialStartedEmail(ctx, recipientEmail, templates.TrialStartedDetails{
		RecipientName:      recipientName,
		OrgName:            orgName,
		PlanTier:           "Teams Plan",
		TrialDays:          trialDays,
		TrialEndDate:       endDate,
		IncludedCreditsUSD: trialCredits,
		BYOK:               hasBYOK,
		DashboardURL:       dashURL,
	}); mailErr != nil {
		slog.Warn("auth.email.trial_started_failed", "workspace_id", wsID, "error", mailErr)
	}
}
