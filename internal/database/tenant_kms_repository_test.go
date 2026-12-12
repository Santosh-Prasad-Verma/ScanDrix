package database

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/security/kms"
	"github.com/scandrix/backend/pkg/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRepositorySecrets_TenantKMSFailClosedOnRevokedCMK(t *testing.T) {
	t.Setenv("INTEGRATION_ENCRYPTION_KEY", "test-db-platform-key-32bytes!!")
	ctx := context.Background()
	wsA := uuid.New()
	wsB := uuid.New()

	store := kms.NewMemKMSBindingStore()
	fallback := newPlatformFallbackKMS(true)
	require.NotNil(t, fallback)
	tenantMem, err := kms.NewLocalMemoryKMS("cmek-db-wsA")
	require.NoError(t, err)

	_, err = store.UpsertBinding(ctx, kms.TenantKMSBinding{
		WorkspaceID: wsA,
		Provider:    "gcp_kms",
		KeyURI:      "cmek-db-wsA",
		Active:      true,
	})
	require.NoError(t, err)

	router := kms.NewTenantKMSRouter(store, fallback, func(kms.TenantKMSBinding) (kms.MasterKeyProvider, error) {
		return tenantMem, nil
	})
	defer router.Stop()

	repo := NewRepository(nil)
	repo.SetTenantKMSRouter(router)

	// 1. Integration token sealed under workspace A CMK
	tokenCipher, err := repo.encryptStoredSecret(ctx, wsA, kms.PurposeIntegrationToken, "ghp_tenantA_secret")
	require.NoError(t, err)
	assert.True(t, kms.IsTenantKMSEnvelope(tokenCipher))

	plainTok, err := repo.decryptStoredSecretStrict(ctx, wsA, kms.PurposeIntegrationToken, tokenCipher)
	require.NoError(t, err)
	assert.Equal(t, "ghp_tenantA_secret", plainTok)

	// Cross-purpose and cross-workspace fail closed
	_, err = repo.decryptStoredSecretStrict(ctx, wsA, kms.PurposeWebhookSecret, tokenCipher)
	require.Error(t, err)
	_, err = repo.decryptStoredSecretStrict(ctx, wsB, kms.PurposeIntegrationToken, tokenCipher)
	require.Error(t, err)

	// 2. SSO & Warehouse secrets under workspace A CMK
	ssoSealed, err := sealSSOProviderConfigWithRouter(ctx, router, wsA, models.SSOProviderConfig{ClientID: "cid", ClientSecret: "sso-secret"})
	require.NoError(t, err)
	ssoPlain, err := decryptSSOProviderConfigWithRouter(ctx, router, wsA, ssoSealed)
	require.NoError(t, err)
	assert.Equal(t, "sso-secret", ssoPlain.ClientSecret)

	whSealed, err := sealWarehouseSecretWithRouter(ctx, router, wsA, "snowflake-pw")
	require.NoError(t, err)
	whPlain, err := unsealWarehouseSecretWithRouter(ctx, router, wsA, whSealed)
	require.NoError(t, err)
	assert.Equal(t, "snowflake-pw", whPlain)

	// 3. Revoke CMK binding -> ALL strict decryptions must fail closed & non-strict must withhold ciphertext
	_, err = store.UpsertBinding(ctx, kms.TenantKMSBinding{
		WorkspaceID: wsA,
		Provider:    "gcp_kms",
		KeyURI:      "cmek-db-wsA",
		KeyVersion:  2,
		Active:      false,
	})
	require.NoError(t, err)

	_, err = repo.decryptStoredSecretStrict(ctx, wsA, kms.PurposeIntegrationToken, tokenCipher)
	require.Error(t, err)
	assert.ErrorIs(t, err, kms.ErrTenantKMSRevoked)

	withheld := decryptStoredSecretForPurposeWithRouter(ctx, router, wsA, kms.PurposeIntegrationToken, tokenCipher)
	assert.Empty(t, withheld, "revoked CMK must never leak raw ciphertext envelope JSON")

	_, err = decryptSSOProviderConfigWithRouter(ctx, router, wsA, ssoSealed)
	require.Error(t, err)

	_, err = unsealWarehouseSecretWithRouter(ctx, router, wsA, whSealed)
	require.Error(t, err)
}
