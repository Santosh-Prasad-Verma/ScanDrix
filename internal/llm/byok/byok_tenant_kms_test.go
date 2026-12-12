package byok_test

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/llm/byok"
	"github.com/scandrix/backend/internal/security/kms"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type revocableProvider struct {
	inner *kms.LocalMemoryKMS
	err   error
}

func (p *revocableProvider) Encrypt(ctx context.Context, keyID string, pt []byte) ([]byte, int, error) {
	if p.err != nil {
		return nil, 0, p.err
	}
	return p.inner.Encrypt(ctx, keyID, pt)
}
func (p *revocableProvider) Decrypt(ctx context.Context, keyID string, v int, ct []byte) ([]byte, error) {
	if p.err != nil {
		return nil, p.err
	}
	return p.inner.Decrypt(ctx, keyID, v, ct)
}
func (p *revocableProvider) Rotate(ctx context.Context, keyID string) (int, error) {
	return p.inner.Rotate(ctx, keyID)
}
func (p *revocableProvider) GetActiveVersion(ctx context.Context, keyID string) (int, error) {
	return p.inner.GetActiveVersion(ctx, keyID)
}

func TestWorkspaceBYOKEncryption_EnforcesTenantCMEKAndBlocksRevocation(t *testing.T) {
	t.Setenv("SCANDRIX_ENCRYPTION_KEY", "test-byok-platform-fallback-key-32b!!")

	ctx := context.Background()
	wsA := uuid.New()
	wsB := uuid.New()
	store := kms.NewMemKMSBindingStore()
	fallback, err := kms.NewFallbackMasterKeyFromEnv("test")
	require.NoError(t, err)
	tenantMem, err := kms.NewLocalMemoryKMS("arn:aws:kms:us-east-1:111:key/tenant-a")
	require.NoError(t, err)
	prov := &revocableProvider{inner: tenantMem}

	_, err = store.UpsertBinding(ctx, kms.TenantKMSBinding{
		WorkspaceID: wsA,
		Provider:    "aws_kms",
		KeyURI:      "arn:aws:kms:us-east-1:111:key/tenant-a",
		Active:      true,
	})
	require.NoError(t, err)

	router := kms.NewTenantKMSRouter(store, fallback, func(kms.TenantKMSBinding) (kms.MasterKeyProvider, error) {
		return prov, nil
	})
	defer router.Stop()

	rawSecret := "sk-ant-customer-cmek-protected-999"
	cipherText, err := byok.EncryptKeyForWorkspace(ctx, router, wsA, rawSecret)
	require.NoError(t, err)
	assert.True(t, kms.IsTenantKMSEnvelope(cipherText))

	// Valid decryption
	dec, err := byok.DecryptKeyForWorkspace(ctx, router, wsA, cipherText)
	require.NoError(t, err)
	assert.Equal(t, rawSecret, dec)

	// Cross-workspace decryption must fail closed
	_, err = byok.DecryptKeyForWorkspace(ctx, router, wsB, cipherText)
	require.Error(t, err)

	// ResolveModelSlot decrypts when workspace & router match
	cfg := &byok.BYOKConfig{
		Version:     2,
		WorkspaceID: wsA,
		KMSRouter:   router,
		Credentials: []byok.BYOKCredential{
			{ID: "cred-1", Provider: "anthropic", APIKey: cipherText},
		},
		Models: []byok.BYOKModelConfig{
			{ID: "m1", CredentialID: "cred-1", Model: "claude-3-7-sonnet"},
		},
	}
	slot := byok.ResolveModelSlot(cfg, "m1")
	require.NotNil(t, slot)
	assert.Equal(t, rawSecret, slot.APIKey)

	// Corrupted upstream CMK fails closed (never falls back to platform master key)
	prov.err = errors.New("KMS key pending deletion")
	_, err = byok.DecryptKeyForWorkspace(ctx, router, wsA, cipherText)
	require.Error(t, err)
	assert.Nil(t, byok.ResolveModelSlot(cfg, "m1"), "corrupted CMK must fail closed instead of returning ciphertext in slot.APIKey")
	prov.err = nil

	// Revoked binding fails closed immediately (no downgrade to platform fallback)
	_, err = store.UpsertBinding(ctx, kms.TenantKMSBinding{
		WorkspaceID: wsA,
		Provider:    "aws_kms",
		KeyURI:      "arn:aws:kms:us-east-1:111:key/tenant-a",
		KeyVersion:  2,
		Active:      false,
	})
	require.NoError(t, err)

	_, err = byok.DecryptKeyForWorkspace(ctx, router, wsA, cipherText)
	require.Error(t, err)
	assert.ErrorIs(t, err, kms.ErrTenantKMSRevoked)
	assert.Nil(t, byok.ResolveModelSlot(cfg, "m1"), "revoked CMK must prevent BYOK slot materialization")

	// Read-only legacy adapter still supports non-envelope legacy ciphertexts for unbound workspaces
	legacyCipher, err := byok.EncryptKey("sk-legacy-compat-key")
	require.NoError(t, err)
	legacyPlain, err := byok.DecryptKeyForWorkspace(ctx, router, wsB, legacyCipher)
	require.NoError(t, err)
	assert.Equal(t, "sk-legacy-compat-key", legacyPlain)
}
