package byok_test

import (
	"crypto/sha256"
	"testing"

	"github.com/scandrix/backend/internal/llm/byok"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func clearBYOKEncryptionEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"SCANDRIX_ENCRYPTION_KEY",
		"SCANDRIX_MASTER_ENCRYPTION_KEY",
		"DATABASE_ENCRYPTION_KEY",
		"INTEGRATION_ENCRYPTION_KEY",
		"KMS_MASTER_KEY",
		"ALLOW_INSECURE_DEV_KEYS",
		"APP_ENV",
		"ENVIRONMENT",
		"SCANDRIX_ENV",
		"GO_ENV",
	} {
		t.Setenv(k, "")
	}
}

func TestEncryptionFailsClosedWithoutConfiguredKey(t *testing.T) {
	legacyHardcodedHash := sha256.Sum256([]byte("scandrix-dev-only-insecure-key-never-use-in-prod"))

	for _, tc := range []struct {
		name string
		env  map[string]string
	}{
		{name: "unset env vars"},
		{name: "ENVIRONMENT=production without APP_ENV", env: map[string]string{"ENVIRONMENT": "production"}},
		{name: "SCANDRIX_ENV=production without APP_ENV", env: map[string]string{"SCANDRIX_ENV": "production"}},
		{name: "production refuses ALLOW_INSECURE_DEV_KEYS=true", env: map[string]string{"ENVIRONMENT": "production", "ALLOW_INSECURE_DEV_KEYS": "true"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearBYOKEncryptionEnv(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}

			key, err := byok.ResolveEncryptionKey()
			require.Error(t, err, "ResolveEncryptionKey must fail closed when no key is configured")
			assert.Empty(t, key)
			assert.NotEqual(t, legacyHardcodedHash[:], key)

			_, encErr := byok.EncryptKey("sk-live-customer-key")
			require.Error(t, encErr, "EncryptKey must refuse to encrypt without configured master key")
		})
	}
}

func TestDecryptKeyFallsBackAcrossConfiguredLegacyMasterKeys(t *testing.T) {
	clearBYOKEncryptionEnv(t)
	t.Setenv("SCANDRIX_ENCRYPTION_KEY", "legacy-scandrix-key-32-bytes-fixture")
	legacyCipher, err := byok.EncryptKey("AQ.legacy-gemini-fixture-key")
	require.NoError(t, err)

	// Introduce a distinct higher-precedence KMS_MASTER_KEY; new encrypts use it,
	// while decrypt still recovers the legacy ciphertext encrypted under SCANDRIX_ENCRYPTION_KEY.
	t.Setenv("KMS_MASTER_KEY", "rotated-primary-kms-key-32-bytes-fixture")
	dec, err := byok.DecryptKey(legacyCipher)
	require.NoError(t, err)
	assert.Equal(t, "AQ.legacy-gemini-fixture-key", dec)

	// Unrelated key material must still fail closed.
	t.Setenv("SCANDRIX_ENCRYPTION_KEY", "different-unrelated-key-32-bytes-fixture")
	_, failErr := byok.DecryptKey(legacyCipher)
	require.Error(t, failErr)
}
