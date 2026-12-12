package crypto_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/mcp/manager/crypto"
	"github.com/scandrix/backend/internal/mcp/manager/models"
	"github.com/scandrix/backend/internal/security/kms"
)

func TestMCPManagerEncryptor_WorkspaceAADAndCMKRevocation(t *testing.T) {
	ctx := context.Background()
	wsA := uuid.New()
	wsB := uuid.New()

	enc, err := crypto.NewEncryptor("mcp-platform-master-secret-32b!!")
	if err != nil {
		t.Fatalf("NewEncryptor: %v", err)
	}
	fallback, err := enc.MasterKeyProvider()
	if err != nil {
		t.Fatalf("MasterKeyProvider: %v", err)
	}
	store := kms.NewMemKMSBindingStore()
	tenantProv, err := kms.NewLocalMemoryKMS("vault-transit-wsA")
	if err != nil {
		t.Fatalf("NewLocalMemoryKMS: %v", err)
	}
	if _, err := store.UpsertBinding(ctx, kms.TenantKMSBinding{
		WorkspaceID: wsA,
		Provider:    "vault_transit",
		KeyURI:      "vault-transit-wsA",
		Active:      true,
	}); err != nil {
		t.Fatalf("UpsertBinding: %v", err)
	}

	router := kms.NewTenantKMSRouter(store, fallback, func(kms.TenantKMSBinding) (kms.MasterKeyProvider, error) {
		return tenantProv, nil
	})
	defer router.Stop()
	enc.WithTenantKMSRouter(router)

	authCipher, err := enc.EncryptForWorkspace(ctx, wsA.String(), kms.PurposeMCPIntegrationAuth, `{"bearerToken":"mcp-cmek-tok"}`)
	if err != nil {
		t.Fatalf("EncryptForWorkspace auth: %v", err)
	}
	hdrCipher, err := enc.EncryptForWorkspace(ctx, wsA.String(), kms.PurposeMCPIntegrationHeaders, `{"X-Tenant-Env":"prod"}`)
	if err != nil {
		t.Fatalf("EncryptForWorkspace headers: %v", err)
	}
	if !kms.IsTenantKMSEnvelope(authCipher) || !kms.IsTenantKMSEnvelope(hdrCipher) {
		t.Fatalf("expected tenant_kms_v1 ciphertexts")
	}

	resolved, err := crypto.BuildCustomConnectionHeadersWithDecrypters(
		func(c string) (string, error) {
			return enc.DecryptForWorkspace(ctx, wsA.String(), kms.PurposeMCPIntegrationAuth, c)
		},
		func(c string) (string, error) {
			return enc.DecryptForWorkspace(ctx, wsA.String(), kms.PurposeMCPIntegrationHeaders, c)
		},
		string(models.AuthTypeBearerToken),
		&authCipher,
		&hdrCipher,
	)
	if err != nil {
		t.Fatalf("BuildCustomConnectionHeadersWithDecrypters: %v", err)
	}
	if resolved["Authorization"] != "Bearer mcp-cmek-tok" || resolved["X-Tenant-Env"] != "prod" {
		t.Fatalf("unexpected headers: %#v", resolved)
	}

	// Purpose mismatch & workspace mismatch fail closed
	if _, err := enc.DecryptForWorkspace(ctx, wsA.String(), kms.PurposeMCPIntegrationHeaders, authCipher); err == nil {
		t.Fatalf("expected cross-purpose decryption to fail")
	}
	if _, err := enc.DecryptForWorkspace(ctx, wsB.String(), kms.PurposeMCPIntegrationAuth, authCipher); err == nil {
		t.Fatalf("expected cross-workspace decryption to fail")
	}

	// Revoking tenant CMK binding blocks decryption without falling back to platform secret
	if _, err := store.UpsertBinding(ctx, kms.TenantKMSBinding{
		WorkspaceID: wsA,
		Provider:    "vault_transit",
		KeyURI:      "vault-transit-wsA",
		KeyVersion:  2,
		Active:      false,
	}); err != nil {
		t.Fatalf("revoke binding: %v", err)
	}
	if _, err := enc.DecryptForWorkspace(ctx, wsA.String(), kms.PurposeMCPIntegrationAuth, authCipher); err == nil {
		t.Fatalf("expected revoked CMK decryption to fail closed")
	}

	// Legacy format still works via read-only adapter
	legacyCipher, err := enc.Encrypt("legacy-oauth-secret")
	if err != nil {
		t.Fatalf("legacy Encrypt: %v", err)
	}
	legacyPlain, err := enc.DecryptForWorkspace(ctx, wsB.String(), kms.PurposeMCPOAuthState, legacyCipher)
	if err != nil || legacyPlain != "legacy-oauth-secret" {
		t.Fatalf("expected legacy read-only decryption to succeed, got %q err=%v", legacyPlain, err)
	}
}
