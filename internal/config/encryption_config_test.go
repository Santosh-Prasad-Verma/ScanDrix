package config_test

import (
	"testing"

	"github.com/scandrix/backend/internal/config"
)

func TestConfigDetectsProductionAcrossEnvAliasesAndRequiresEncryptionKeys(t *testing.T) {
	base := map[string]string{
		"APP_ENV":                    "",
		"ENVIRONMENT":                "",
		"SCANDRIX_ENV":               "",
		"GO_ENV":                     "",
		"DATABASE_URL":               "postgres://localhost:5432/db?sslmode=require",
		"DIRECT_URL":                 "",
		"MIGRATION_DATABASE_URL":     "",
		"DATABASE_URL_UNPOOLED":      "",
		"JWT_SECRET":                 "a-sufficiently-long-test-secret-value",
		"SMTP_HOST":                  "smtp.example.test",
		"RABBITMQ_URL":               "amqps://prod_user:secret_prod_pass@mq.prod.internal:5671/vhost",
		"ANTHROPIC_API_KEY":          "sk-test",
		"SCANDRIX_ENCRYPTION_KEY":    "",
		"INTEGRATION_ENCRYPTION_KEY": "",
		"KMS_MASTER_KEY":             "",
		"ALLOW_INSECURE_DEV_KEYS":    "",
	}

	t.Run("ENVIRONMENT=production with unset APP_ENV is treated as production and fails without encryption key", func(t *testing.T) {
		for k, v := range base {
			t.Setenv(k, v)
		}
		t.Setenv("ENVIRONMENT", "production")
		t.Setenv("DATABASE_URL", "") // should fail production DATABASE_URL + encryption checks
		if _, err := config.Load(); err == nil {
			t.Fatal("expected config.Load() to treat ENVIRONMENT=production as production and fail on missing DATABASE_URL/keys")
		}
	})

	t.Run("SCANDRIX_ENV=production fails when encryption keys are unset even if ALLOW_INSECURE_DEV_KEYS=true", func(t *testing.T) {
		for k, v := range base {
			t.Setenv(k, v)
		}
		t.Setenv("SCANDRIX_ENV", "production")
		t.Setenv("ALLOW_INSECURE_DEV_KEYS", "true")
		if _, err := config.Load(); err == nil {
			t.Fatal("expected config.Load() in SCANDRIX_ENV=production to fail when encryption keys are unset")
		}
	})

	t.Run("production succeeds when required secrets and encryption key are configured", func(t *testing.T) {
		for k, v := range base {
			t.Setenv(k, v)
		}
		t.Setenv("ENVIRONMENT", "production")
		t.Setenv("SCANDRIX_ENCRYPTION_KEY", "prod-test-encryption-key-at-least-32-bytes")
		t.Setenv("INTEGRATION_ENCRYPTION_KEY", "prod-test-integration-key-32-bytes!!")
		cfg, err := config.Load()
		if err != nil {
			t.Fatalf("expected production config with encryption keys to load, got: %v", err)
		}
		if cfg.Environment != config.EnvProduction {
			t.Fatalf("expected EnvProduction, got %q", cfg.Environment)
		}
	})
}
