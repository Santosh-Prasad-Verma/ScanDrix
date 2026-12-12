package auth

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

var (
	// ErrEmailTokenExpired is returned when the email verification token has expired.
	ErrEmailTokenExpired = errors.New("email verification token has expired")
	// ErrEmailTokenInvalid is returned when the token is forged, malformed, or exceeds size limits.
	ErrEmailTokenInvalid = errors.New("invalid or tampered email verification token")
)

// EmailConfirmationClaims contains verified metadata from an email confirmation token.
type EmailConfirmationClaims struct {
	TokenID   uuid.UUID
	UserID    uuid.UUID
	Email     string
	ExpiresAt time.Time
}

type emailConfirmationPayload struct {
	TokenID   uuid.UUID `json:"tid"`
	UserID    uuid.UUID `json:"uid"`
	Email     string    `json:"email"`
	ExpiresAt int64     `json:"exp"`
	Purpose   string    `json:"pur"`
}

// CreateEmailConfirmationToken generates a cryptographically signed, JSON-encoded email confirmation token.
// Guarantees ttl > 0 to prevent issuing expired or invalid tokens.
func CreateEmailConfirmationToken(userID uuid.UUID, email, signingSecret string, ttl time.Duration) (string, error) {
	cleanEmail := strings.ToLower(strings.TrimSpace(email))
	if cleanEmail == "" || signingSecret == "" {
		return "", errors.New("email and signingSecret are required")
	}
	if ttl <= 0 {
		return "", errors.New("ttl must be positive")
	}

	expiresAt := time.Now().UTC().Add(ttl).Unix()
	payload := emailConfirmationPayload{
		TokenID:   uuid.New(),
		UserID:    userID,
		Email:     cleanEmail,
		ExpiresAt: expiresAt,
		Purpose:   "confirm",
	}

	payloadJSON, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("failed marshaling email confirmation payload: %w", err)
	}

	b64Payload := base64.RawURLEncoding.EncodeToString(payloadJSON)

	mac := hmac.New(sha256.New, []byte(signingSecret+":email-confirmation"))
	mac.Write([]byte(b64Payload))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))

	return fmt.Sprintf("%s.%s", b64Payload, sig), nil
}

// VerifyEmailConfirmationToken validates the HMAC-SHA256 signature and expiry of an email confirmation token.
// Enforces a 1024-byte maximum size limit to prevent memory DoS attacks before decoding.
func VerifyEmailConfirmationToken(tokenStr, signingSecret string) (*EmailConfirmationClaims, error) {
	// Guard against unbounded/pathological token strings
	if len(tokenStr) == 0 || len(tokenStr) > 1024 {
		return nil, ErrEmailTokenInvalid
	}

	parts := strings.Split(tokenStr, ".")
	if len(parts) != 2 {
		return nil, ErrEmailTokenInvalid
	}

	b64Payload, receivedSig := parts[0], parts[1]

	mac := hmac.New(sha256.New, []byte(signingSecret+":email-confirmation"))
	mac.Write([]byte(b64Payload))
	expectedSig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))

	if subtle.ConstantTimeCompare([]byte(receivedSig), []byte(expectedSig)) != 1 {
		return nil, ErrEmailTokenInvalid
	}

	payloadBytes, err := base64.RawURLEncoding.DecodeString(b64Payload)
	if err != nil {
		return nil, ErrEmailTokenInvalid
	}

	var payload emailConfirmationPayload
	if err := json.Unmarshal(payloadBytes, &payload); err != nil {
		return nil, ErrEmailTokenInvalid
	}

	if payload.Purpose != "confirm" || payload.UserID == uuid.Nil || payload.Email == "" {
		return nil, ErrEmailTokenInvalid
	}

	expiresAt := time.Unix(payload.ExpiresAt, 0).UTC()
	if time.Now().UTC().After(expiresAt) {
		return nil, ErrEmailTokenExpired
	}

	return &EmailConfirmationClaims{
		TokenID:   payload.TokenID,
		UserID:    payload.UserID,
		Email:     payload.Email,
		ExpiresAt: expiresAt,
	}, nil
}

// EmailChangeClaims contains verified metadata from a single-use email-change confirmation token.
type EmailChangeClaims struct {
	TokenID     uuid.UUID
	UserID      uuid.UUID
	WorkspaceID uuid.UUID
	OldEmail    string
	NewEmail    string
	ExpiresAt   time.Time
}

type emailChangePayload struct {
	TokenID     uuid.UUID `json:"tid"`
	UserID      uuid.UUID `json:"uid"`
	WorkspaceID uuid.UUID `json:"wid"`
	OldEmail    string    `json:"old"`
	NewEmail    string    `json:"new"`
	ExpiresAt   int64     `json:"exp"`
	Purpose     string    `json:"pur"`
}

// CreateEmailChangeToken generates an HMAC-SHA256 signed email-change confirmation token.
func CreateEmailChangeToken(userID, wsID uuid.UUID, oldEmail, newEmail, signingSecret string, ttl time.Duration) (string, error) {
	cleanOld := strings.ToLower(strings.TrimSpace(oldEmail))
	cleanNew := strings.ToLower(strings.TrimSpace(newEmail))
	if userID == uuid.Nil || wsID == uuid.Nil || cleanOld == "" || cleanNew == "" || signingSecret == "" {
		return "", errors.New("userID, workspaceID, oldEmail, newEmail, and signingSecret are required")
	}
	if ttl <= 0 {
		return "", errors.New("ttl must be positive")
	}

	expiresAt := time.Now().UTC().Add(ttl).Unix()
	payload := emailChangePayload{
		TokenID:     uuid.New(),
		UserID:      userID,
		WorkspaceID: wsID,
		OldEmail:    cleanOld,
		NewEmail:    cleanNew,
		ExpiresAt:   expiresAt,
		Purpose:     "email-change",
	}
	payloadJSON, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("failed marshaling email change payload: %w", err)
	}
	b64Payload := base64.RawURLEncoding.EncodeToString(payloadJSON)
	mac := hmac.New(sha256.New, []byte(signingSecret+":email-change"))
	mac.Write([]byte(b64Payload))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return fmt.Sprintf("%s.%s", b64Payload, sig), nil
}

// VerifyEmailChangeToken verifies the signature and expiry of an email-change token.
func VerifyEmailChangeToken(tokenStr, signingSecret string) (*EmailChangeClaims, error) {
	if len(tokenStr) == 0 || len(tokenStr) > 1536 || signingSecret == "" {
		return nil, ErrEmailTokenInvalid
	}
	parts := strings.Split(tokenStr, ".")
	if len(parts) != 2 {
		return nil, ErrEmailTokenInvalid
	}
	b64Payload, receivedSig := parts[0], parts[1]

	mac := hmac.New(sha256.New, []byte(signingSecret+":email-change"))
	mac.Write([]byte(b64Payload))
	expectedSig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	if subtle.ConstantTimeCompare([]byte(receivedSig), []byte(expectedSig)) != 1 {
		return nil, ErrEmailTokenInvalid
	}

	payloadBytes, err := base64.RawURLEncoding.DecodeString(b64Payload)
	if err != nil {
		return nil, ErrEmailTokenInvalid
	}
	var payload emailChangePayload
	if err := json.Unmarshal(payloadBytes, &payload); err != nil {
		return nil, ErrEmailTokenInvalid
	}
	if payload.Purpose != "email-change" || payload.TokenID == uuid.Nil || payload.UserID == uuid.Nil ||
		payload.WorkspaceID == uuid.Nil || payload.OldEmail == "" || payload.NewEmail == "" {
		return nil, ErrEmailTokenInvalid
	}
	expiresAt := time.Unix(payload.ExpiresAt, 0).UTC()
	if time.Now().UTC().After(expiresAt) {
		return nil, ErrEmailTokenExpired
	}
	return &EmailChangeClaims{
		TokenID:     payload.TokenID,
		UserID:      payload.UserID,
		WorkspaceID: payload.WorkspaceID,
		OldEmail:    payload.OldEmail,
		NewEmail:    payload.NewEmail,
		ExpiresAt:   expiresAt,
	}, nil
}
