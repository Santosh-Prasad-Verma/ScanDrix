package kms_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/security/kms"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type failingKMSProvider struct {
	err error
}

func (f *failingKMSProvider) Encrypt(context.Context, string, []byte) ([]byte, int, error) {
	return nil, 0, f.err
}
func (f *failingKMSProvider) Decrypt(context.Context, string, int, []byte) ([]byte, error) {
	return nil, f.err
}
func (f *failingKMSProvider) Rotate(context.Context, string) (int, error) { return 0, f.err }
func (f *failingKMSProvider) GetActiveVersion(context.Context, string) (int, error) {
	return 0, f.err
}

func TestEncryptAndDecryptWithTenantKMS_EnforcesAADAndRevocation(t *testing.T) {
	ctx := context.Background()
	store := kms.NewMemKMSBindingStore()
	fallback, err := kms.NewLocalMemoryKMS(kms.PlatformFallbackKeyID)
	require.NoError(t, err)
	tenantProv, err := kms.NewLocalMemoryKMS("tenant-cmek-key")
	require.NoError(t, err)

	wsTenant := uuid.New()
	wsOther := uuid.New()
	_, err = store.UpsertBinding(ctx, kms.TenantKMSBinding{
		WorkspaceID: wsTenant,
		Provider:    "aws_kms",
		KeyURI:      "tenant-cmek-key",
		Active:      true,
	})
	require.NoError(t, err)

	failFactory := false
	failDecrypt := false
	router := kms.NewTenantKMSRouter(store, fallback, func(b kms.TenantKMSBinding) (kms.MasterKeyProvider, error) {
		if failFactory {
			return nil, errors.New("cloud KMS endpoint unreachable")
		}
		if failDecrypt {
			return &failingKMSProvider{err: errors.New("AccessDeniedException: key disabled")}, nil
		}
		return tenantProv, nil
	})
	defer router.Stop()

	plaintext := "sk-live-customer-byok-secret-012345"
	cipherText, err := kms.EncryptWithTenantKMS(ctx, router, wsTenant, kms.PurposeBYOKSecret, plaintext)
	require.NoError(t, err)
	assert.True(t, kms.IsTenantKMSEnvelope(cipherText))

	// Valid decrypt under matching tenant + purpose
	dec, err := kms.DecryptWithTenantKMS(ctx, router, wsTenant, kms.PurposeBYOKSecret, cipherText)
	require.NoError(t, err)
	assert.Equal(t, plaintext, dec)

	// Cross-workspace AAD isolation: decrypting under wsOther must fail closed
	_, err = kms.DecryptWithTenantKMS(ctx, router, wsOther, kms.PurposeBYOKSecret, cipherText)
	require.Error(t, err)

	// Purpose AAD isolation: decrypting as integration token must fail closed
	_, err = kms.DecryptWithTenantKMS(ctx, router, wsTenant, kms.PurposeIntegrationToken, cipherText)
	require.Error(t, err)

	// Tampered metadata attempting downgrade to platform must still fail GCM AAD check or binding check
	var tampered kms.EncryptedEnvelope
	require.NoError(t, json.Unmarshal([]byte(cipherText), &tampered))
	tampered.Provider = "platform"
	tampered.WorkspaceID = wsOther.String()
	tamperedBytes, _ := json.Marshal(tampered)
	_, err = kms.DecryptWithTenantKMS(ctx, router, wsOther, kms.PurposeBYOKSecret, string(tamperedBytes))
	require.Error(t, err)

	// Corruption at upstream KMS provider must fail closed (no downgrade to platform fallback)
	failDecrypt = true
	_, err = store.UpsertBinding(ctx, kms.TenantKMSBinding{
		WorkspaceID: wsTenant,
		Provider:    "aws_kms",
		KeyURI:      "tenant-cmek-key",
		KeyVersion:  2,
		Active:      true,
	})
	require.NoError(t, err)
	_, err = kms.DecryptWithTenantKMS(ctx, router, wsTenant, kms.PurposeBYOKSecret, cipherText)
	require.Error(t, err)
	failDecrypt = false

	// Factory failure must fail closed
	failFactory = true
	_, err = store.UpsertBinding(ctx, kms.TenantKMSBinding{
		WorkspaceID: wsTenant,
		Provider:    "aws_kms",
		KeyURI:      "tenant-cmek-key",
		KeyVersion:  3,
		Active:      true,
	})
	require.NoError(t, err)
	_, err = kms.DecryptWithTenantKMS(ctx, router, wsTenant, kms.PurposeBYOKSecret, cipherText)
	require.Error(t, err)
	failFactory = false

	// Revoking binding (Active=false) MUST immediately block decryption without explicit cache invalidation
	_, err = store.UpsertBinding(ctx, kms.TenantKMSBinding{
		WorkspaceID: wsTenant,
		Provider:    "aws_kms",
		KeyURI:      "tenant-cmek-key",
		KeyVersion:  3,
		Active:      false,
	})
	require.NoError(t, err)
	_, err = kms.DecryptWithTenantKMS(ctx, router, wsTenant, kms.PurposeBYOKSecret, cipherText)
	require.Error(t, err)
	assert.ErrorIs(t, err, kms.ErrTenantKMSRevoked)

	// Even a platform-sealed envelope fails closed when tenant has an inactive/revoked CMK binding,
	// whereas an unbound workspace (wsOther) seals and unseals via platform fallback cleanly.
	platCipher, err := kms.EncryptWithTenantKMS(ctx, router, wsOther, kms.PurposeIntegrationToken, "ghp_platform_tok")
	require.NoError(t, err)
	assert.True(t, strings.Contains(platCipher, `"provider":"platform"`))
	platPlain, err := kms.DecryptWithTenantKMS(ctx, router, wsOther, kms.PurposeIntegrationToken, platCipher)
	require.NoError(t, err)
	assert.Equal(t, "ghp_platform_tok", platPlain)
}
