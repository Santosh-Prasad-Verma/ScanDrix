package config_test

import (
	"os"
	"testing"

	"github.com/scandrix/backend/internal/config"
)

func TestConfigLoadDevelopment(t *testing.T) {
	os.Setenv("APP_ENV", "development")
	os.Setenv("PORT", "9090")
	os.Setenv("DATABASE_URL", "postgres://test:test@localhost:5432/testdb")
	os.Setenv("DEEPSEEK_API_KEY", "test_ds_key")
	defer func() {
		os.Unsetenv("APP_ENV")
		os.Unsetenv("PORT")
		os.Unsetenv("DATABASE_URL")
		os.Unsetenv("DEEPSEEK_API_KEY")
	}()

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("unexpected error loading dev config: %v", err)
	}

	if cfg.Environment != config.EnvDevelopment || cfg.APIPort != 9090 {
		t.Fatalf("unexpected config values: %+v", cfg)
	}

	if cfg.DeepSeekAPIKey != "test_ds_key" {
		t.Fatalf("expected DeepSeekAPIKey to be loaded from environment")
	}
}

func TestConfigLoadProductionValidation(t *testing.T) {
	os.Setenv("APP_ENV", "production")
	os.Unsetenv("DATABASE_URL")
	os.Unsetenv("JWT_SECRET")
	os.Unsetenv("APPWRITE_PROJECT_ID")
	os.Unsetenv("APPWRITE_API_KEY")
	defer os.Unsetenv("APP_ENV")

	_, err := config.Load()
	if err == nil {
		t.Fatalf("expected validation error in production when secrets are missing")
	}
}

// F-63: Appwrite backs review-artifact archival only, and every call site
// already degrades (nil-safe client, warning on upload failure). It must not be
// a startup requirement, because an optional archive feature crash-looping the
// whole production API is an availability bug.
//
// The other requirements in this block (JWT_SECRET, DATABASE_URL, SMTP_HOST) are
// genuinely load-bearing and are asserted separately.
func TestProductionBootsWithoutAppwrite(t *testing.T) {
	for k, v := range map[string]string{
		"APP_ENV":                 "production",
		"DATABASE_URL":            "postgres://localhost:5432/db",
		"JWT_SECRET":              "a-sufficiently-long-test-secret-value",
		"SMTP_HOST":               "smtp.example.test",
		"RABBITMQ_URL":            "amqps://prod_user:secret_prod_pass@mq.prod.internal:5671/vhost",
		"ANTHROPIC_API_KEY":       "sk-test",
		"SCANDRIX_ENCRYPTION_KEY": "prod-test-encryption-key-32-bytes!!",
		"APPWRITE_PROJECT_ID":     "",
		"APPWRITE_API_KEY":        "",
	} {
		t.Setenv(k, v)
	}
	t.Setenv("APPWRITE_ENDPOINT", "")

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("production must boot without Appwrite credentials, got: %v", err)
	}
	if cfg.AppwriteProjectID != "" || cfg.AppwriteAPIKey != "" {
		t.Fatalf("expected empty Appwrite credentials, got project=%q key set=%v",
			cfg.AppwriteProjectID, cfg.AppwriteAPIKey != "")
	}
}

// Guard the other half: dropping a genuinely required secret must still fail,
// so demoting Appwrite did not weaken the block it lives in.
func TestProductionStillRequiresJWTAndDatabaseAndSMTP(t *testing.T) {
	base := map[string]string{
		"APP_ENV":                 "production",
		"DATABASE_URL":            "postgres://localhost:5432/db",
		"JWT_SECRET":              "a-sufficiently-long-test-secret-value",
		"SMTP_HOST":               "smtp.example.test",
		"RABBITMQ_URL":            "amqps://prod_user:secret_prod_pass@mq.prod.internal:5671/vhost",
		"ANTHROPIC_API_KEY":       "sk-test",
		"SCANDRIX_ENCRYPTION_KEY": "prod-test-encryption-key-32-bytes!!",
	}
	for _, missing := range []string{"DATABASE_URL", "JWT_SECRET", "SMTP_HOST", "RABBITMQ_URL", "SCANDRIX_ENCRYPTION_KEY"} {
		t.Run("missing "+missing, func(t *testing.T) {
			for k, v := range base {
				t.Setenv(k, v)
			}
			t.Setenv(missing, "")

			if _, err := config.Load(); err == nil {
				t.Fatalf("production must still fail without %s", missing)
			}
		})
	}

	t.Run("rejects guest credentials in production", func(t *testing.T) {
		for k, v := range base {
			t.Setenv(k, v)
		}
		t.Setenv("RABBITMQ_URL", "amqp://guest:guest@localhost:5672/")
		if _, err := config.Load(); err == nil {
			t.Fatal("production must reject default guest credentials for RabbitMQ")
		}
	})
}

func TestResendAPIKeyFallbackForSMTP(t *testing.T) {
	t.Setenv("APP_ENV", "production")
	t.Setenv("DATABASE_URL", "postgres://localhost:5432/db")
	t.Setenv("JWT_SECRET", "a-sufficiently-long-test-secret-value")
	t.Setenv("SMTP_HOST", "")
	t.Setenv("RESEND_API_KEY", "re_test_key_12345")
	t.Setenv("RABBITMQ_URL", "amqps://prod_user:secret_prod_pass@mq.prod.internal:5671/vhost")
	t.Setenv("ANTHROPIC_API_KEY", "sk-test")
	t.Setenv("SCANDRIX_ENCRYPTION_KEY", "prod-test-encryption-key-32-bytes!!")

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("expected config to load with RESEND_API_KEY fallback, got error: %v", err)
	}
	if cfg.SMTPHost != "smtp.resend.com" {
		t.Fatalf("expected SMTPHost to be smtp.resend.com, got %s", cfg.SMTPHost)
	}
	if cfg.SMTPUsername != "resend" {
		t.Fatalf("expected SMTPUsername to be resend, got %s", cfg.SMTPUsername)
	}
	if cfg.SMTPPassword != "re_test_key_12345" {
		t.Fatalf("expected SMTPPassword to be re_test_key_12345, got %s", cfg.SMTPPassword)
	}
}

func TestBrevoFallbackForSMTP(t *testing.T) {
	t.Setenv("APP_ENV", "production")
	t.Setenv("DATABASE_URL", "postgres://localhost:5432/db")
	t.Setenv("JWT_SECRET", "a-sufficiently-long-test-secret-value")
	t.Setenv("SMTP_HOST", "")
	t.Setenv("RESEND_API_KEY", "")
	t.Setenv("BREVO_SMTP_USERNAME", "brevo-user@acme.io")
	t.Setenv("BREVO_SMTP_PASSWORD", "brevo_master_key_999")
	t.Setenv("RABBITMQ_URL", "amqps://prod_user:secret_prod_pass@mq.prod.internal:5671/vhost")
	t.Setenv("ANTHROPIC_API_KEY", "sk-test")
	t.Setenv("SCANDRIX_ENCRYPTION_KEY", "prod-test-encryption-key-32-bytes!!")

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("expected config to load with Brevo fallback, got error: %v", err)
	}
	if cfg.SMTPHost != "smtp-relay.brevo.com" {
		t.Fatalf("expected SMTPHost to be smtp-relay.brevo.com, got %s", cfg.SMTPHost)
	}
	if cfg.SMTPUsername != "brevo-user@acme.io" {
		t.Fatalf("expected SMTPUsername to be brevo-user@acme.io, got %s", cfg.SMTPUsername)
	}
	if cfg.SMTPPassword != "brevo_master_key_999" {
		t.Fatalf("expected SMTPPassword to be brevo_master_key_999, got %s", cfg.SMTPPassword)
	}
}

func TestConfigS3Storage(t *testing.T) {
	t.Setenv("S3_ENDPOINT", "http://localhost:4566")
	t.Setenv("S3_REGION", "ap-south-1")
	t.Setenv("S3_BUCKET", "scandrix-test-artifacts")
	t.Setenv("AWS_ACCESS_KEY_ID", "test-key-id")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test-secret-key")
	t.Setenv("S3_FORCE_PATH_STYLE", "true")

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("expected config to load cleanly, got error: %v", err)
	}

	if cfg.S3Endpoint != "http://localhost:4566" {
		t.Errorf("expected S3Endpoint http://localhost:4566, got %s", cfg.S3Endpoint)
	}
	if cfg.S3Region != "ap-south-1" {
		t.Errorf("expected S3Region ap-south-1, got %s", cfg.S3Region)
	}
	if cfg.S3Bucket != "scandrix-test-artifacts" {
		t.Errorf("expected S3Bucket scandrix-test-artifacts, got %s", cfg.S3Bucket)
	}
	if cfg.S3AccessKeyID != "test-key-id" {
		t.Errorf("expected S3AccessKeyID test-key-id, got %s", cfg.S3AccessKeyID)
	}
	if cfg.S3SecretAccessKey != "test-secret-key" {
		t.Errorf("expected S3SecretAccessKey test-secret-key, got %s", cfg.S3SecretAccessKey)
	}
	if !cfg.S3ForcePathStyle {
		t.Errorf("expected S3ForcePathStyle true")
	}
}

func TestConfigRequireEmailVerificationDefaultsTrueInProduction(t *testing.T) {
	t.Setenv("APP_ENV", "production")
	t.Setenv("DATABASE_URL", "postgres://localhost:5432/db")
	t.Setenv("JWT_SECRET", "a-sufficiently-long-test-secret-value")
	t.Setenv("SMTP_HOST", "smtp.example.com")
	t.Setenv("RABBITMQ_URL", "amqps://prod_user:secret_prod_pass@mq.prod.internal:5671/vhost")
	t.Setenv("ANTHROPIC_API_KEY", "sk-test")
	t.Setenv("SCANDRIX_ENCRYPTION_KEY", "prod-test-encryption-key-32-bytes!!")
	t.Setenv("REQUIRE_EMAIL_VERIFICATION", "")

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load failed: %v", err)
	}
	if !cfg.RequireEmailVerification {
		t.Fatal("expected RequireEmailVerification to default to true in production when unset")
	}

	// Production must also fail closed even if someone sets REQUIRE_EMAIL_VERIFICATION=false.
	t.Setenv("REQUIRE_EMAIL_VERIFICATION", "false")
	cfg2, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load failed: %v", err)
	}
	if !cfg2.RequireEmailVerification {
		t.Fatal("expected RequireEmailVerification to stay true in production even when env is false")
	}

	// Non-production honors explicit false default.
	t.Setenv("APP_ENV", "development")
	t.Setenv("REQUIRE_EMAIL_VERIFICATION", "")
	cfgDev, err := config.Load()
	if err != nil {
		t.Fatalf("dev config.Load failed: %v", err)
	}
	if cfgDev.RequireEmailVerification {
		t.Fatal("expected RequireEmailVerification to default to false in development")
	}
}

func TestConfigNoUnsafeProductionFallbacks(t *testing.T) {
	t.Setenv("APP_ENV", "production")
	t.Setenv("DATABASE_URL", "postgres://localhost:5432/db")
	t.Setenv("JWT_SECRET", "a-sufficiently-long-test-secret-value")
	t.Setenv("SMTP_HOST", "smtp.example.test")
	t.Setenv("RABBITMQ_URL", "amqps://prod_user:secret_prod_pass@mq.prod.internal:5671/vhost")
	t.Setenv("ANTHROPIC_API_KEY", "sk-test")
	t.Setenv("SCANDRIX_ENCRYPTION_KEY", "prod-test-encryption-key-32-bytes!!")
	t.Setenv("REDIS_URL", "")
	t.Setenv("SUPABASE_SERVICE_ROLE_KEY", "")
	t.Setenv("SUPABASE_SECRET_KEY", "")
	t.Setenv("SUPABASE_ANON_KEY", "public-anon-key-must-never-become-service-key")

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("unexpected error loading production config: %v", err)
	}
	if cfg.RedisURL != "" {
		t.Fatalf("production must not fall back to %q when REDIS_URL is unset", cfg.RedisURL)
	}
	if cfg.SupabaseServiceKey != "" {
		t.Fatalf("SupabaseServiceKey must not fall back to SUPABASE_ANON_KEY")
	}

	t.Setenv("APP_ENV", "development")
	cfgDev, err := config.Load()
	if err != nil {
		t.Fatalf("unexpected error loading development config: %v", err)
	}
	if cfgDev.RedisURL != "redis://localhost:6379" {
		t.Fatalf("expected development default redis://localhost:6379, got %q", cfgDev.RedisURL)
	}
}


