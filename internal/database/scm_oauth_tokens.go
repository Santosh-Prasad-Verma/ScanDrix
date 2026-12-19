package database

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// EncryptWorkspaceSecret encrypts a sensitive workspace/user credential using the tenant KMS router.
func (r *Repository) EncryptWorkspaceSecret(ctx context.Context, wsID uuid.UUID, purpose, plaintext string) (string, error) {
	if r == nil {
		return "", errors.New("repository unavailable")
	}
	return r.encryptStoredSecret(ctx, wsID, purpose, plaintext)
}

// DecryptWorkspaceSecret decrypts a tenant-KMS-encrypted credential strictly under workspace AAD binding.
func (r *Repository) DecryptWorkspaceSecret(ctx context.Context, wsID uuid.UUID, purpose, cipherText string) (string, error) {
	if r == nil {
		return "", errors.New("repository unavailable")
	}
	return decryptStoredSecretStrictWithRouter(ctx, r.TenantKMSRouter(), wsID, purpose, cipherText)
}

// UpsertUserSCMOAuthToken stores the acting user's encrypted personal SCM OAuth token under tenant RLS.
func (r *Repository) UpsertUserSCMOAuthToken(
	ctx context.Context,
	wsID, userID uuid.UUID,
	provider, login, externalUserID, plaintextToken, scopes string,
	expiresAt *time.Time,
) error {
	if r == nil || r.client == nil || wsID == uuid.Nil || userID == uuid.Nil || strings.TrimSpace(plaintextToken) == "" {
		return nil
	}
	enc, err := r.encryptStoredSecret(ctx, wsID, "user_scm_oauth_token", plaintextToken)
	if err != nil {
		return err
	}
	return r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		_, execErr := tx.Exec(ctx, `
			INSERT INTO public.user_scm_oauth_tokens (
				workspace_id, user_id, provider, account_login, external_user_id,
				access_token_enc, scopes, expires_at, created_at, updated_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, now(), now())
			ON CONFLICT (workspace_id, user_id, provider) DO UPDATE SET
				account_login = CASE WHEN EXCLUDED.account_login <> '' THEN EXCLUDED.account_login ELSE user_scm_oauth_tokens.account_login END,
				external_user_id = CASE WHEN EXCLUDED.external_user_id <> '' THEN EXCLUDED.external_user_id ELSE user_scm_oauth_tokens.external_user_id END,
				access_token_enc = EXCLUDED.access_token_enc,
				scopes = EXCLUDED.scopes,
				expires_at = EXCLUDED.expires_at,
				updated_at = now()
		`, wsID, userID, strings.ToLower(strings.TrimSpace(provider)), login, externalUserID, enc, scopes, expiresAt)
		return execErr
	})
}

// GetUserSCMOAuthToken decrypts and returns the acting user's personal SCM OAuth token.
// Never falls back to workspace/org installation tokens.
func (r *Repository) GetUserSCMOAuthToken(
	ctx context.Context,
	wsID, userID uuid.UUID,
	provider string,
) (tokenPlain string, login string, err error) {
	if r == nil || r.client == nil || wsID == uuid.Nil || userID == uuid.Nil {
		return "", "", nil
	}
	var enc string
	err = r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		qErr := tx.QueryRow(ctx, `
			SELECT access_token_enc, account_login
			FROM public.user_scm_oauth_tokens
			WHERE workspace_id = $1 AND user_id = $2 AND provider = $3
			  AND (expires_at IS NULL OR expires_at > now())
		`, wsID, userID, strings.ToLower(strings.TrimSpace(provider))).Scan(&enc, &login)
		if errors.Is(qErr, pgx.ErrNoRows) {
			return nil
		}
		return qErr
	})
	if err != nil || enc == "" {
		return "", login, err
	}
	tokenPlain, err = r.DecryptWorkspaceSecret(ctx, wsID, "user_scm_oauth_token", enc)
	return tokenPlain, login, err
}
