package kms

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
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
// if no external CMK binding exists) and cryptographically binds workspace_id + purpose into AES-GCM AAD.
func EncryptWithTenantKMS(ctx context.Context, router *TenantKMSRouter, wsID uuid.UUID, purpose, plaintext string) (string, error) {
	if plaintext == "" {
		return "", nil
	}
	if router == nil {
		return "", errors.New("TenantKMSRouter is required")
	}
	aad, err := CanonicalTenantAAD(wsID, purpose)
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

	env, err := engine.EncryptWithAAD(ctx, keyID, []byte(plaintext), aad)
	if err != nil {
		return "", fmt.Errorf("tenant KMS envelope encrypt: %w", err)
	}
	env.Format = EnvelopeFormatTenantKMSV1
	env.WorkspaceID = wsID.String()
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
//
// Fail-closed rule: if the envelope was sealed under a tenant CMK (provider != "platform"),
// decryption NEVER downgrades to the platform fallback key when the CMK binding is revoked,
// deleted, mismatched, or upstream KMS errors occur.
func DecryptWithTenantKMS(ctx context.Context, router *TenantKMSRouter, wsID uuid.UUID, purpose, cipherText string) (string, error) {
	trimmed := strings.TrimSpace(cipherText)
	if trimmed == "" {
		return "", nil
	}
	if router == nil {
		return "", errors.New("TenantKMSRouter is required")
	}
	aad, err := CanonicalTenantAAD(wsID, purpose)
	if err != nil {
		return "", err
	}

	var env EncryptedEnvelope
	if err := json.Unmarshal([]byte(trimmed), &env); err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidTenantEnvelope, err)
	}
	if env.Format != EnvelopeFormatTenantKMSV1 {
		return "", fmt.Errorf("%w: unsupported envelope format %q", ErrInvalidTenantEnvelope, env.Format)
	}
	if env.WorkspaceID != wsID.String() {
		return "", fmt.Errorf("%w: workspace mismatch", ErrTenantKMSMismatch)
	}
	if env.Purpose != strings.TrimSpace(purpose) {
		return "", fmt.Errorf("%w: purpose mismatch", ErrTenantKMSMismatch)
	}

	engine, _, _, binding, resolveErr := router.resolveForWorkspace(ctx, wsID, PlatformFallbackKeyID)

	envProvider := strings.ToLower(strings.TrimSpace(env.Provider))
	if envProvider != "" && envProvider != "platform" {
		// Tenant CMK-sealed envelope: NEVER downgrade to platform fallback.
		if resolveErr != nil {
			return "", resolveErr
		}
		if binding == nil || !binding.Active || strings.EqualFold(binding.Provider, "local_env") {
			return "", ErrTenantKMSRevoked
		}
		if !strings.EqualFold(strings.TrimSpace(binding.Provider), envProvider) ||
			strings.TrimSpace(binding.KeyURI) != strings.TrimSpace(env.KeyID) {
			return "", ErrTenantKMSMismatch
		}
		plain, err := engine.DecryptWithAAD(ctx, &env, aad)
		if err != nil {
			return "", fmt.Errorf("tenant CMEK decrypt failed: %w", err)
		}
		return string(plain), nil
	}

	// Platform-sealed envelope inside tenant_kms_v1: still fail closed if workspace revoked an active CMK.
	if errors.Is(resolveErr, ErrTenantKMSRevoked) {
		return "", ErrTenantKMSRevoked
	}
	if router.fallback == nil {
		return "", errors.New("platform fallback MasterKeyProvider unavailable")
	}
	fallbackEngine := NewKMSEnvelopeEngine(router.fallback)
	plain, err := fallbackEngine.DecryptWithAAD(ctx, &env, aad)
	if err != nil {
		return "", fmt.Errorf("platform envelope decrypt failed: %w", err)
	}
	return string(plain), nil
}
