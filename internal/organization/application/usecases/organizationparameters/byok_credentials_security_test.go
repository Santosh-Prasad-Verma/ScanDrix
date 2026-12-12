package orgparamusecases_test

import (
	"testing"

	orgparamusecases "github.com/scandrix/backend/internal/organization/application/usecases/organizationparameters"
)

func TestEncryptSecretFailsClosedWithoutMasterKey(t *testing.T) {
	for _, k := range []string{
		"SCANDRIX_ENCRYPTION_KEY",
		"APP_ENCRYPTION_KEY",
		"SCANDRIX_MASTER_ENCRYPTION_KEY",
		"INTEGRATION_ENCRYPTION_KEY",
		"KMS_MASTER_KEY",
		"ALLOW_INSECURE_DEV_KEYS",
	} {
		t.Setenv(k, "")
	}

	if _, err := orgparamusecases.EncryptSecret("sk-ant-customer-secret"); err == nil {
		t.Fatal("expected EncryptSecret to fail closed when master encryption key is unset rather than falling back to hardcoded test seed")
	}
}
