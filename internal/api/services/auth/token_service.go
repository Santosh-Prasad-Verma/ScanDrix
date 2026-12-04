package authsvc

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/pkg/models"
)

var (
	ErrRepositoryUnavailable = errors.New("database repository unavailable")
	ErrRefreshTokenReuse     = errors.New("refresh token reuse detected")
	ErrInvalidRefreshToken   = errors.New("invalid or expired refresh token")
	ErrRevokeRefreshToken    = errors.New("failed marking refresh token used")
	ErrRevokeAccessTokens    = errors.New("failed revoking access tokens")
)

// RefreshStore abstracts refresh-token rotation and logout revocation persistence.
type RefreshStore interface {
	RotateRefreshTokenSession(ctx context.Context, oldToken, newToken string, expiry time.Time) (*database.UserRecord, error)
	MarkRefreshTokenUsed(ctx context.Context, token string) error
	GetRefreshToken(ctx context.Context, token string) (*database.RefreshTokenRecord, error)
	RevokeAccessTokensUpTo(ctx context.Context, userID uuid.UUID, cutoffIssuedAt int64) error
}

// TokenService coordinates session response formatting, refresh rotation, and session revocation.
type TokenService struct {
	authService *auth.Authenticator
}

// NewTokenService initializes the auth session token application service.
func NewTokenService(authService *auth.Authenticator) *TokenService {
	return &TokenService{authService: authService}
}

// BuildSessionResponse formats the canonical login, signup, and refresh JSON payload.
func BuildSessionResponse(
	statusCode int,
	accessToken string,
	refreshToken string,
	expiresIn int64,
	userID uuid.UUID,
	wsID uuid.UUID,
	email string,
	displayName string,
	role models.UserRole,
) map[string]any {
	if expiresIn <= 0 {
		expiresIn = int64(auth.DefaultAccessTokenTTL.Seconds())
	}
	now := time.Now().UTC()
	dataUser := map[string]any{
		"id":             userID,
		"organizationId": wsID,
		"role":           role,
	}
	if email != "" {
		dataUser["email"] = email
	}
	if displayName != "" {
		dataUser["name"] = displayName
	}

	dataBlock := map[string]any{
		"accessToken":  accessToken,
		"refreshToken": refreshToken,
		"tokenType":    "Bearer",
		"expiresIn":    expiresIn,
		"user":         dataUser,
	}
	if statusCode == http.StatusCreated {
		dataBlock["statusCode"] = statusCode
	}

	return map[string]any{
		"statusCode":   statusCode,
		"accessToken":  accessToken,
		"refreshToken": refreshToken,
		"tokenType":    "Bearer",
		"expiresIn":    expiresIn,
		"user": models.AccountProfile{
			ID:          userID,
			WorkspaceID: wsID,
			Email:       email,
			DisplayName: displayName,
			Role:        role,
			CreatedAt:   now,
			UpdatedAt:   now,
		},
		"data": dataBlock,
	}
}

// RotateRefreshSession atomically consumes oldRefreshToken and issues a fresh 32-byte random replacement.
func (s *TokenService) RotateRefreshSession(
	ctx context.Context,
	store RefreshStore,
	oldRefreshToken string,
	ttl time.Duration,
) (*database.UserRecord, string, error) {
	if store == nil {
		return nil, "", ErrRepositoryUnavailable
	}
	randomBytes := make([]byte, 32)
	if _, err := rand.Read(randomBytes); err != nil {
		return nil, "", err
	}
	newRefresh := hex.EncodeToString(randomBytes)

	user, err := store.RotateRefreshTokenSession(ctx, oldRefreshToken, newRefresh, time.Now().Add(ttl))
	if err != nil {
		if errors.Is(err, database.ErrRefreshTokenReuse) {
			return nil, "", ErrRefreshTokenReuse
		}
		return nil, "", ErrInvalidRefreshToken
	}
	return user, newRefresh, nil
}

// RevokeSession invalidates a refresh token and revokes previously issued access tokens up to now.
// Returns (userID, error) where ErrRevokeRefreshToken or ErrRevokeAccessTokens indicates fail-closed storage errors.
func (s *TokenService) RevokeSession(ctx context.Context, store RefreshStore, refreshToken string) (uuid.UUID, error) {
	if store == nil {
		return uuid.Nil, ErrRepositoryUnavailable
	}
	if refreshToken == "" {
		return uuid.Nil, nil
	}
	if err := store.MarkRefreshTokenUsed(ctx, refreshToken); err != nil {
		return uuid.Nil, errors.Join(ErrRevokeRefreshToken, err)
	}
	rec, err := store.GetRefreshToken(ctx, refreshToken)
	if err != nil || rec == nil || rec.UserUUID == uuid.Nil {
		// Unknown or already spent refresh token: cookies are cleared, return benign completion.
		return uuid.Nil, err
	}
	if err := store.RevokeAccessTokensUpTo(ctx, rec.UserUUID, time.Now().UTC().Unix()); err != nil {
		return rec.UserUUID, errors.Join(ErrRevokeAccessTokens, err)
	}
	return rec.UserUUID, nil
}
