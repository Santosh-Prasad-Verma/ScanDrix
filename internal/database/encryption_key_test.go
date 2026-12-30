package database

import (
	"context"
	"crypto/sha256"
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/llm/byok"
	"github.com/scandrix/backend/internal/security/kms"
	"github.com/stretchr/testify/require"
)

func TestIntegrationEncryptionFailsClosedWithoutConfiguredKey(t *testing.T) {
	for _, k := range []string{
		"INTEGRATION_ENCRYPTION_KEY",
		"KMS_MASTER_KEY",
		"SCANDRIX_MASTER_ENCRYPTION_KEY",
		"DATABASE_ENCRYPTION_KEY",
		"SCANDRIX_ENCRYPTION_KEY",
		"APP_ENCRYPTION_KEY",
		"ALLOW_INSECURE_DEV_KEYS",
		"APP_ENV",
		"ENVIRONMENT",
		"SCANDRIX_ENV",
	} {
		t.Setenv(k, "")
	}

	require.Error(t, ValidateIntegrationEncryptionConfig(), "ValidateIntegrationEncryptionConfig must fail closed when no key is set")

	wsID := uuid.New()
	_, err := deriveTenantIntegrationKeyStrict(wsID)
	require.Error(t, err, "deriveTenantIntegrationKeyStrict must fail rather than deriving from [32]byte{}")

	_, err = sealWarehouseSecret(context.Background(), wsID, "snowflake-pass")
	require.Error(t, err, "sealWarehouseSecret must refuse sealing when encryption key is unconfigured")
}

func TestResolveMasterIntegrationKey_MatchesCanonicalKMSPrecedence(t *testing.T) {
	t.Setenv("KMS_MASTER_KEY", "canonical-kms-master-key-test-value")
	t.Setenv("INTEGRATION_ENCRYPTION_KEY", "secondary-integration-key-test-value")
	t.Setenv("SCANDRIX_MASTER_ENCRYPTION_KEY", "")
	t.Setenv("SCANDRIX_ENCRYPTION_KEY", "")
	t.Setenv("DATABASE_ENCRYPTION_KEY", "")
	t.Setenv("APP_ENCRYPTION_KEY", "")
	t.Setenv("VAULT_ADDR", "")

	repoKey, err := resolveMasterIntegrationKey(false)
	require.NoError(t, err)
	expected := sha256.Sum256([]byte("canonical-kms-master-key-test-value"))
	require.Equal(t, expected, repoKey)

	byokKey, err := byok.ResolveEncryptionKey()
	require.NoError(t, err)
	require.Equal(t, expected[:], byokKey)

	// Confirm the repository fallback KMS decrypts envelopes sealed by kms.NewFallbackMasterKeyFromEnv.
	apiFallback, err := kms.NewFallbackMasterKeyFromEnv("production")
	require.NoError(t, err)
	wsID := uuid.New()
	apiRouter := kms.NewTenantKMSRouter(nil, apiFallback, nil)
	sealed, err := kms.EncryptWithTenantKMS(context.Background(), apiRouter, wsID, kms.PurposeIntegrationToken, "tok-value")
	require.NoError(t, err)

	workerRepo := NewRepository(nil)
	plain, err := decryptStoredSecretStrictWithRouter(context.Background(), workerRepo.TenantKMSRouter(), wsID, kms.PurposeIntegrationToken, sealed)
	require.NoError(t, err)
	require.Equal(t, "tok-value", plain)
}
