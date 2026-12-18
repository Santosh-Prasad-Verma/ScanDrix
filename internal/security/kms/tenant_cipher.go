package kms

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/telemetry"
)

const (
	// EnvelopeFormatTenantKMSV1 marks AAD-bound 2-tier TenantKMSRouter envelopes.
	EnvelopeFormatTenantKMSV1 = "tenant_kms_v1"

	// PlatformFallbackKeyID is the logical KeyID when platform master key fallback seals a payload.
	PlatformFallbackKeyID = "scandrix-platform-master"

	// Canonical AAD purposes — prevent ciphertext transplantation across secret domains.
	PurposeBYOKSecret            = "byok_secret"
	PurposeIntegrationToken      = "integration_token"
	PurposeWebhookSecret         = "webhook_secret"
	PurposeSSOConfig             = "sso_config"
	PurposeWarehouseSecret       = "warehouse_secret"
	PurposeMCPIntegrationAuth    = "mcp_integration_auth"
	PurposeMCPIntegrationHeaders = "mcp_integration_headers"
	PurposeMCPOAuthState         = "mcp_oauth_state"
	PurposeVerifyEnvSecrets      = "verify_env_secrets"
	PurposeRepoReadOnlyClone     = "repo_ro_clone_token"
)

// ErrInvalidTenantEnvelope indicates malformed or non-canonical tenant KMS envelope data.
var ErrInvalidTenantEnvelope = errors.New("invalid tenant KMS envelope")

// CanonicalTenantAAD derives the deterministic authenticated data slice binding workspace ID and purpose.
func CanonicalTenantAAD(wsID uuid.UUID, purpose string) ([]byte, error) {
	if wsID == uuid.Nil {
		return nil, errors.New("workspace ID is required for tenant KMS AAD")
	}
	cleanPurpose := strings.TrimSpace(purpose)
	if cleanPurpose == "" {
		return nil, errors.New("purpose is required for tenant KMS AAD")
	}
	return []byte("scandrix:kms:v1:ws=" + wsID.String() + "|purpose=" + cleanPurpose), nil
}

// CanonicalTenantRepoAAD binds workspace_id, repository_id, and purpose into deterministic AAD
// for P0-08 per-repository credential isolation.
func CanonicalTenantRepoAAD(wsID, repoID uuid.UUID, purpose string) ([]byte, error) {
	if wsID == uuid.Nil {
		return nil, errors.New("workspace ID is required for tenant repo KMS AAD")
	}
	if repoID == uuid.Nil {
		return nil, errors.New("repository ID is required for tenant repo KMS AAD")
	}
	cleanPurpose := strings.TrimSpace(purpose)
	if cleanPurpose == "" {
		return nil, errors.New("purpose is required for tenant repo KMS AAD")
	}
	return []byte("scandrix:kms:v1:ws=" + wsID.String() + "|repo=" + repoID.String() + "|purpose=" + cleanPurpose), nil
}

func buildKMSEncryptionContext(wsID, repoID uuid.UUID, purpose string) map[string]string {
	ctxMap := map[string]string{
		"workspace_id": wsID.String(),
		"purpose":      strings.TrimSpace(purpose),
	}
	if repoID != uuid.Nil {
		ctxMap["repository_id"] = repoID.String()
	}
	return ctxMap
}

// IsTenantKMSEnvelope reports whether raw appears to be a tenant_kms_v1 envelope JSON document.
func IsTenantKMSEnvelope(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(trimmed, "{") {
		return false
	}
	var hdr struct {
		Format string `json:"format"`
	}
	if err := json.Unmarshal([]byte(trimmed), &hdr); err != nil {
		return false
	}
	return hdr.Format == EnvelopeFormatTenantKMSV1
}

// EncryptWithTenantKMS seals plaintext using the workspace's active CMEK binding (or platform master fallback
// if no external CMK binding exists) and cryptographically binds workspace_id + purpose into AES-GCM AAD
// and cloud KMS EncryptionContext.
func EncryptWithTenantKMS(ctx context.Context, router *TenantKMSRouter, wsID uuid.UUID, purpose, plaintext string) (string, error) {
	return encryptTenantKMSWithRepo(ctx, router, wsID, uuid.Nil, purpose, plaintext)
}

// EncryptRepoSecretWithTenantKMS seals plaintext bound to both workspace_id and repository_id
// in AES-GCM AAD and AWS KMS EncryptionContext (P0-08).
func EncryptRepoSecretWithTenantKMS(ctx context.Context, router *TenantKMSRouter, wsID, repoID uuid.UUID, purpose, plaintext string) (string, error) {
	if repoID == uuid.Nil {
		return "", errors.New("repository ID is required for repo-scoped KMS encryption")
	}
	return encryptTenantKMSWithRepo(ctx, router, wsID, repoID, purpose, plaintext)
}

func encryptTenantKMSWithRepo(ctx context.Context, router *TenantKMSRouter, wsID, repoID uuid.UUID, purpose, plaintext string) (string, error) {
	if plaintext == "" {
		return "", nil
	}
	if router == nil {
		return "", errors.New("TenantKMSRouter is required")
	}
	var aad []byte
	var err error
	if repoID != uuid.Nil {
		aad, err = CanonicalTenantRepoAAD(wsID, repoID, purpose)
	} else {
		aad, err = CanonicalTenantAAD(wsID, purpose)
	}
	if err != nil {
		return "", err
	}

	engine, keyID, providerName, _, err := router.resolveForWorkspace(ctx, wsID, PlatformFallbackKeyID)
	if err != nil {
		return "", fmt.Errorf("resolve tenant KMS engine: %w", err)
	}
	if engine == nil {
		return "", errors.New("resolved KMS envelope engine is nil")
	}

	encCtx := buildKMSEncryptionContext(wsID, repoID, purpose)
	env, err := engine.EncryptWithAADAndContext(ctx, keyID, []byte(plaintext), aad, encCtx)
	if err != nil {
		return "", fmt.Errorf("tenant KMS envelope encrypt: %w", err)
	}
	env.Format = EnvelopeFormatTenantKMSV1
	env.WorkspaceID = wsID.String()
	if repoID != uuid.Nil {
		env.RepositoryID = repoID.String()
	}
	env.Purpose = strings.TrimSpace(purpose)
	env.Provider = providerName

	encoded, err := json.Marshal(env)
	if err != nil {
		return "", fmt.Errorf("marshal tenant KMS envelope: %w", err)
	}
	return string(encoded), nil
}

// DecryptWithTenantKMS opens a tenant_kms_v1 envelope after verifying workspace_id, purpose,
// AAD integrity, and active CMEK binding continuity.
func DecryptWithTenantKMS(ctx context.Context, router *TenantKMSRouter, wsID uuid.UUID, purpose, cipherText string) (string, error) {
	return decryptTenantKMSWithRepo(ctx, router, wsID, uuid.Nil, purpose, cipherText)
}

// DecryptRepoSecretWithTenantKMS opens a repo-scoped tenant_kms_v1 envelope, enforcing matching
// workspace_id + repository_id in metadata, AES-GCM AAD, and KMS EncryptionContext (P0-08).
func DecryptRepoSecretWithTenantKMS(ctx context.Context, router *TenantKMSRouter, wsID, repoID uuid.UUID, purpose, cipherText string) (string, error) {
	if repoID == uuid.Nil {
		return "", errors.New("repository ID is required for repo-scoped KMS decryption")
	}
	return decryptTenantKMSWithRepo(ctx, router, wsID, repoID, purpose, cipherText)
}

// Fail-closed rule: if the envelope was sealed under a tenant CMK (provider != "platform"),
// decryption NEVER downgrades to the platform fallback key when the CMK binding is revoked,
// deleted, mismatched, or upstream KMS errors occur.
func decryptTenantKMSWithRepo(ctx context.Context, router *TenantKMSRouter, wsID, repoID uuid.UUID, purpose, cipherText string) (string, error) {
	trimmed := strings.TrimSpace(cipherText)
	if trimmed == "" {
		return "", nil
	}
	if router == nil {
		return "", errors.New("TenantKMSRouter is required")
	}
	var aad []byte
	var err error
	if repoID != uuid.Nil {
		aad, err = CanonicalTenantRepoAAD(wsID, repoID, purpose)
	} else {
		aad, err = CanonicalTenantAAD(wsID, purpose)
	}
	if err != nil {
		return "", err
	}

	var env EncryptedEnvelope
	if err := json.Unmarshal([]byte(trimmed), &env); err != nil {
		telemetry.GetMetrics().RecordKMSDecrypt(wsID.String(), purpose, "error")
		return "", fmt.Errorf("%w: %v", ErrInvalidTenantEnvelope, err)
	}
	if env.Format != EnvelopeFormatTenantKMSV1 {
		telemetry.GetMetrics().RecordKMSDecrypt(wsID.String(), purpose, "error")
		return "", fmt.Errorf("%w: unsupported envelope format %q", ErrInvalidTenantEnvelope, env.Format)
	}
	if env.WorkspaceID != wsID.String() {
		telemetry.GetMetrics().RecordKMSDecrypt(wsID.String(), purpose, "mismatch")
		return "", fmt.Errorf("%w: workspace mismatch", ErrTenantKMSMismatch)
	}
	if repoID != uuid.Nil {
		if env.RepositoryID != repoID.String() {
			telemetry.GetMetrics().RecordKMSDecrypt(wsID.String(), purpose, "mismatch")
			return "", fmt.Errorf("%w: repository mismatch", ErrTenantKMSMismatch)
		}
	} else if env.RepositoryID != "" {
		telemetry.GetMetrics().RecordKMSDecrypt(wsID.String(), purpose, "mismatch")
		return "", fmt.Errorf("%w: repository-scoped envelope cannot decrypt without repository_id", ErrTenantKMSMismatch)
	}
	if env.Purpose != strings.TrimSpace(purpose) {
		telemetry.GetMetrics().RecordKMSDecrypt(wsID.String(), purpose, "mismatch")
		return "", fmt.Errorf("%w: purpose mismatch", ErrTenantKMSMismatch)
	}

	encCtx := buildKMSEncryptionContext(wsID, repoID, purpose)
	engine, _, _, binding, resolveErr := router.resolveForWorkspace(ctx, wsID, PlatformFallbackKeyID)

	envProvider := strings.ToLower(strings.TrimSpace(env.Provider))
	if envProvider != "" && envProvider != "platform" {
		// Tenant CMK-sealed envelope: NEVER downgrade to platform fallback.
		if resolveErr != nil {
			if errors.Is(resolveErr, ErrTenantKMSRevoked) {
				telemetry.GetMetrics().RecordKMSDecrypt(wsID.String(), purpose, "revoked")
			} else {
				telemetry.GetMetrics().RecordKMSDecrypt(wsID.String(), purpose, "error")
			}
			return "", resolveErr
		}
		if binding == nil || !binding.Active || strings.EqualFold(binding.Provider, "local_env") {
			telemetry.GetMetrics().RecordKMSDecrypt(wsID.String(), purpose, "revoked")
			return "", ErrTenantKMSRevoked
		}
		if !strings.EqualFold(strings.TrimSpace(binding.Provider), envProvider) ||
			strings.TrimSpace(binding.KeyURI) != strings.TrimSpace(env.KeyID) {
			telemetry.GetMetrics().RecordKMSDecrypt(wsID.String(), purpose, "mismatch")
			return "", ErrTenantKMSMismatch
		}
		plain, err := engine.DecryptWithAADAndContext(ctx, &env, aad, encCtx)
		if err != nil {
			telemetry.GetMetrics().RecordKMSDecrypt(wsID.String(), purpose, "error")
			return "", fmt.Errorf("tenant CMEK decrypt failed: %w", err)
		}
		telemetry.GetMetrics().RecordKMSDecrypt(wsID.String(), purpose, "ok")
		return string(plain), nil
	}

	// Platform-sealed envelope inside tenant_kms_v1: still fail closed if workspace revoked an active CMK.
	if errors.Is(resolveErr, ErrTenantKMSRevoked) {
		telemetry.GetMetrics().RecordKMSDecrypt(wsID.String(), purpose, "revoked")
		return "", ErrTenantKMSRevoked
	}
	if router.fallback == nil {
		telemetry.GetMetrics().RecordKMSDecrypt(wsID.String(), purpose, "error")
		return "", errors.New("platform fallback MasterKeyProvider unavailable")
	}
	fallbackEngine := NewKMSEnvelopeEngine(router.fallback)
	plain, err := fallbackEngine.DecryptWithAADAndContext(ctx, &env, aad, encCtx)
	if err != nil {
		telemetry.GetMetrics().RecordKMSDecrypt(wsID.String(), purpose, "error")
		return "", fmt.Errorf("platform envelope decrypt failed: %w", err)
	}
	telemetry.GetMetrics().RecordKMSDecrypt(wsID.String(), purpose, "ok")
	return string(plain), nil
}
