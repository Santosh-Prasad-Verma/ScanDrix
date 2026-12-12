package database

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestIntegrationEncryptionFailsClosedWithoutConfiguredKey(t *testing.T) {
	for _, k := range []string{
		"INTEGRATION_ENCRYPTION_KEY",
		"KMS_MASTER_KEY",
		"SCANDRIX_MASTER_ENCRYPTION_KEY",
		"DATABASE_ENCRYPTION_KEY",
		"SCANDRIX_ENCRYPTION_KEY",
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
