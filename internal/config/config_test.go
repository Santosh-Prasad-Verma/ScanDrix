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
	defer os.Unsetenv("APP_ENV")

	_, err := config.Load()
	if err == nil {
		t.Fatalf("expected validation error in production when secrets are missing")
	}
}

// F-63: Object storage backs review-artifact archival only, and every call site
// already degrades (nil-safe client, warning on upload failure). It must not be
// a startup requirement, because an optional archive feature crash-looping the
// whole production API is an availability bug.
//
// The other requirements in this block (JWT_SECRET, DATABASE_URL, SMTP_HOST) are
func clearDirectDBEnv(t *testing.T) {
	t.Helper()
	t.Setenv("DIRECT_URL", "")
	t.Setenv("MIGRATION_DATABASE_URL", "")
	t.Setenv("DATABASE_URL_UNPOOLED", "")
}

// genuinely load-bearing and are asserted separately.
func TestProductionBootsWithoutObjectStorage(t *testing.T) {
	clearDirectDBEnv(t)
	for k, v := range map[string]string{
		"APP_ENV":                 "production",
		"DATABASE_URL":            "postgres://localhost:5432/db?sslmode=require",
		"JWT_SECRET":              "a-sufficiently-long-test-secret-value",
		"SMTP_HOST":               "smtp.example.test",
		"RABBITMQ_URL":            "amqps://prod_user:secret_prod_pass@mq.prod.internal:5671/vhost",
		"ANTHROPIC_API_KEY":       "sk-test",
		"SCANDRIX_ENCRYPTION_KEY": "prod-test-encryption-key-32-bytes!!",
		"S3_BUCKET":               "",
		"S3_ACCESS_KEY_ID":        "",
		"S3_SECRET_ACCESS_KEY":    "",
	} {
		t.Setenv(k, v)
	}

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("production must boot without object storage credentials, got: %v", err)
	}
	if cfg.S3AccessKeyID != "" || cfg.S3SecretAccessKey != "" {
		t.Fatalf("expected empty S3 credentials, got accessKeySet=%v secretKeySet=%v",
			cfg.S3AccessKeyID != "", cfg.S3SecretAccessKey != "")
	}
}

// Guard the other half: dropping a genuinely required secret must still fail,
// so keeping object storage optional did not weaken the block it lives in.
func TestProductionStillRequiresJWTAndDatabaseAndSMTP(t *testing.T) {
	base := map[string]string{
		"APP_ENV":                 "production",
		"DATABASE_URL":            "postgres://localhost:5432/db?sslmode=require",
		"JWT_SECRET":              "a-sufficiently-long-test-secret-value",
		"SMTP_HOST":               "smtp.example.test",
		"RABBITMQ_URL":            "amqps://prod_user:secret_prod_pass@mq.prod.internal:5671/vhost",
		"ANTHROPIC_API_KEY":       "sk-test",
		"SCANDRIX_ENCRYPTION_KEY": "prod-test-encryption-key-32-bytes!!",
		"KMS_MASTER_KEY":          "",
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

	t.Run("rejects insecure database sslmode in production and staging", func(t *testing.T) {
		for _, env := range []string{"production", "staging"} {
			for _, badDSN := range []string{
				"postgres://db.internal:5432/scandrix?sslmode=disable",
				"postgres://db.internal:5432/scandrix?sslmode=allow",
				"postgres://db.internal:5432/scandrix?sslmode=prefer",
				"postgres://db.internal:5432/scandrix",
				"host=db.internal dbname=scandrix sslmode=disable",
			} {
				for k, v := range base {
					t.Setenv(k, v)
				}
				t.Setenv("APP_ENV", env)
				t.Setenv("DATABASE_URL", badDSN)
				t.Setenv("DIRECT_URL", "")
				t.Setenv("MIGRATION_DATABASE_URL", "")
				t.Setenv("DATABASE_URL_UNPOOLED", "")
				if _, err := config.Load(); err == nil {
					t.Fatalf("%s must reject DATABASE_URL=%q", env, badDSN)
				}
			}
			for _, badDirect := range []string{
				"postgres://db.internal:5432/scandrix?sslmode=disable",
				"postgres://db.internal:5432/scandrix?sslmode=prefer",
			} {
				for k, v := range base {
					t.Setenv(k, v)
				}
				t.Setenv("APP_ENV", env)
				t.Setenv("DIRECT_URL", badDirect)
				t.Setenv("MIGRATION_DATABASE_URL", "")
				if _, err := config.Load(); err == nil {
					t.Fatalf("%s must reject DIRECT_URL=%q", env, badDirect)
				}
			}
			for _, goodMode := range []string{"require", "verify-ca", "verify-full"} {
				for k, v := range base {
					t.Setenv(k, v)
				}
				t.Setenv("APP_ENV", env)
				t.Setenv("DATABASE_URL", "postgres://db.internal:5432/scandrix?sslmode="+goodMode)
				t.Setenv("DIRECT_URL", "postgres://db.internal:5432/scandrix?sslmode="+goodMode)
				if _, err := config.Load(); err != nil {
					t.Fatalf("%s must allow sslmode=%s, got: %v", env, goodMode, err)
				}
			}
		}
	})
}

func TestResendAPIKeyFallbackForSMTP(t *testing.T) {
	clearDirectDBEnv(t)
	t.Setenv("APP_ENV", "production")
	t.Setenv("DATABASE_URL", "postgres://localhost:5432/db?sslmode=require")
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
	clearDirectDBEnv(t)
	t.Setenv("APP_ENV", "production")
	t.Setenv("DATABASE_URL", "postgres://localhost:5432/db?sslmode=require")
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

func TestNotificationEmailProviderChainSatifiesProdValidationWithoutSMTP(t *testing.T) {
	clearDirectDBEnv(t)
	t.Setenv("APP_ENV", "production")
	t.Setenv("DATABASE_URL", "postgres://localhost:5432/db?sslmode=require")
	t.Setenv("JWT_SECRET", "a-sufficiently-long-test-secret-value")
	t.Setenv("SMTP_HOST", "")
	t.Setenv("RESEND_API_KEY", "")
	t.Setenv("BREVO_API_KEY", "")
	t.Setenv("BREVO_SMTP_USERNAME", "")
	t.Setenv("BREVO_SMTP_PASSWORD", "")
	t.Setenv("MAILERSEND_API_KEY", "mlsn.test_primary_key")
	t.Setenv("MAILGUN_API_KEY", "key-fallback")
	t.Setenv("MAILGUN_DOMAIN", "mg.scandrix.dev")
	t.Setenv("RABBITMQ_URL", "amqps://prod_user:secret_prod_pass@mq.prod.internal:5671/vhost")
	t.Setenv("ANTHROPIC_API_KEY", "sk-test")
	t.Setenv("SCANDRIX_ENCRYPTION_KEY", "prod-test-encryption-key-32-bytes!!")

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("expected config to load with MAILERSEND_API_KEY, got error: %v", err)
	}
	if !cfg.HasNotificationEmailProvider() {
		t.Fatalf("expected HasNotificationEmailProvider to be true")
	}
	if cfg.MailerSendAPIKey != "mlsn.test_primary_key" || cfg.MailgunDomain != "mg.scandrix.dev" {
		t.Fatalf("unexpected loaded email stack fields: %+v", cfg)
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

func TestConfigS3PrimaryAndAvatarBucket(t *testing.T) {
	t.Setenv("S3_ACCESS_KEY_ID", "b2-key-id")
	t.Setenv("AWS_ACCESS_KEY_ID", "legacy-aws-key")
	t.Setenv("S3_SECRET_ACCESS_KEY", "b2-secret")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "legacy-aws-secret")
	t.Setenv("AVATAR_BUCKET", "custom-avatars")

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load failed: %v", err)
	}
	if cfg.S3AccessKeyID != "b2-key-id" || cfg.S3SecretAccessKey != "b2-secret" {
		t.Fatalf("expected S3_* keys to override AWS_* fallbacks, got accessKey=%q", cfg.S3AccessKeyID)
	}
	if cfg.AvatarBucket != "custom-avatars" {
		t.Fatalf("expected AVATAR_BUCKET=custom-avatars, got %q", cfg.AvatarBucket)
	}
}

func TestConfigRequireEmailVerificationDefaultsTrueInProduction(t *testing.T) {
	clearDirectDBEnv(t)
	t.Setenv("APP_ENV", "production")
	t.Setenv("DATABASE_URL", "postgres://localhost:5432/db?sslmode=require")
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
	clearDirectDBEnv(t)
	t.Setenv("APP_ENV", "production")
	t.Setenv("DATABASE_URL", "postgres://localhost:5432/db?sslmode=require")
	t.Setenv("JWT_SECRET", "a-sufficiently-long-test-secret-value")
	t.Setenv("SMTP_HOST", "smtp.example.test")
	t.Setenv("RABBITMQ_URL", "amqps://prod_user:secret_prod_pass@mq.prod.internal:5671/vhost")
	t.Setenv("ANTHROPIC_API_KEY", "sk-test")
	t.Setenv("SCANDRIX_ENCRYPTION_KEY", "prod-test-encryption-key-32-bytes!!")
	t.Setenv("REDIS_URL", "")

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("unexpected error loading production config: %v", err)
	}
	if cfg.RedisURL != "" {
		t.Fatalf("production must not fall back to %q when REDIS_URL is unset", cfg.RedisURL)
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

func TestConfigQueueFailoverHierarchy(t *testing.T) {
	t.Setenv("RABBITMQ_URL", "amqps://primary:pass@cloudamqp.example.com/vhost")
	t.Setenv("RABBITMQ_FALLBACK_URL", "amqp://scandrix_admin:strongpass@localhost:5672/")
	t.Setenv("SQS_FALLBACK_QUEUE_URL", "https://sqs.ap-south-1.amazonaws.com/123456789012/scandrix-jobs.fifo")
	t.Setenv("SQS_REGION", "ap-south-1")
	t.Setenv("SQS_ACCESS_KEY_ID", "AKIATESTKEY")
	t.Setenv("SQS_SECRET_ACCESS_KEY", "sqs-secret-value")
	t.Setenv("CLOUDFLARE_ACCOUNT_ID", "cf-account-123")
	t.Setenv("CLOUDFLARE_QUEUE_ID", "cf-queue-456")
	t.Setenv("CLOUDFLARE_QUEUES_API_TOKEN", "cf-queue-token")
	t.Setenv("CLOUDFLARE_API_TOKEN", "cf-general-token")
	t.Setenv("QSTASH_TOKEN", "qstash-tok")
	t.Setenv("QSTASH_CALLBACK_URL", "https://hooks.scandrix.dev/webhooks/qstash")
	t.Setenv("QSTASH_CURRENT_SIGNING_KEY", "sig_cur")
	t.Setenv("QSTASH_NEXT_SIGNING_KEY", "sig_next")

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load failed: %v", err)
	}
	if cfg.RabbitMQFallbackURL != "amqp://scandrix_admin:strongpass@localhost:5672/" {
		t.Fatalf("unexpected RabbitMQFallbackURL: %q", cfg.RabbitMQFallbackURL)
	}
	if cfg.SQSFallbackQueueURL == "" || cfg.SQSAccessKeyID != "AKIATESTKEY" || cfg.SQSRegion != "ap-south-1" {
		t.Fatalf("unexpected SQS fallback config: %+v", cfg)
	}
	if cfg.CloudflareQueueID != "cf-queue-456" || cfg.CloudflareQueuesToken != "cf-queue-token" {
		t.Fatalf("expected CLOUDFLARE_QUEUES_API_TOKEN override, got %q", cfg.CloudflareQueuesToken)
	}
	if cfg.QStashToken != "qstash-tok" || cfg.QStashCurrentSigningKey != "sig_cur" {
		t.Fatalf("unexpected QStash config: %+v", cfg)
	}
}

func TestProductionBootsWithQueueFallbackOnly(t *testing.T) {
	clearDirectDBEnv(t)
	t.Setenv("APP_ENV", "production")
	t.Setenv("DATABASE_URL", "postgres://localhost:5432/db?sslmode=require")
	t.Setenv("JWT_SECRET", "a-sufficiently-long-test-secret-value")
	t.Setenv("SMTP_HOST", "smtp.example.test")
	t.Setenv("RABBITMQ_URL", "")
	t.Setenv("RABBITMQ_FALLBACK_URL", "amqp://scandrix_admin:prod_pass@rabbitmq:5672/")
	t.Setenv("ANTHROPIC_API_KEY", "sk-test")
	t.Setenv("SCANDRIX_ENCRYPTION_KEY", "prod-test-encryption-key-32-bytes!!")

	if _, err := config.Load(); err != nil {
		t.Fatalf("production should boot when RABBITMQ_FALLBACK_URL is set, got: %v", err)
	}

	t.Setenv("RABBITMQ_FALLBACK_URL", "amqp://guest:guest@rabbitmq:5672/")
	if _, err := config.Load(); err == nil {
		t.Fatal("production must reject guest:guest in RABBITMQ_FALLBACK_URL")
	}
}

func TestConfigProductionFailClosedVLLMAndURLs(t *testing.T) {
	clearDirectDBEnv(t)
	base := map[string]string{
		"APP_ENV":                 "production",
		"DATABASE_URL":            "postgres://localhost:5432/db?sslmode=require",
		"JWT_SECRET":              "a-sufficiently-long-test-secret-value",
		"SMTP_HOST":               "smtp.example.test",
		"RABBITMQ_URL":            "amqps://prod_user:secret_prod_pass@mq.prod.internal:5671/vhost",
		"ANTHROPIC_API_KEY":       "sk-test",
		"SCANDRIX_ENCRYPTION_KEY": "prod-test-encryption-key-32-bytes!!",
		"KMS_MASTER_KEY":          "",
	}

	t.Run("fails closed when all AI keys and VLLM_ENDPOINT are unset in production", func(t *testing.T) {
		for k, v := range base {
			t.Setenv(k, v)
		}
		t.Setenv("ANTHROPIC_API_KEY", "")
		t.Setenv("OPENAI_API_KEY", "")
		t.Setenv("GEMINI_API_KEY", "")
		t.Setenv("DEEPSEEK_API_KEY", "")
		t.Setenv("OPENROUTER_API_KEY", "")
		t.Setenv("BEDROCK_BEARER_TOKEN", "")
		t.Setenv("VERTEX_ACCESS_TOKEN", "")
		t.Setenv("MISTRAL_API_KEY", "")
		t.Setenv("GROQ_API_KEY", "")
		t.Setenv("COHERE_API_KEY", "")
		t.Setenv("VLLM_ENDPOINT", "")

		if _, err := config.Load(); err == nil {
			t.Fatal("expected production validation failure when VLLM_ENDPOINT and all AI provider keys are unset")
		}
	})

	t.Run("rejects localhost and http:// APP_BASE_URL or API_PUBLIC_URL in production", func(t *testing.T) {
		for _, bad := range []struct {
			key string
			val string
		}{
			{key: "APP_BASE_URL", val: "http://localhost:3001"},
			{key: "APP_BASE_URL", val: "http://app.scandrix.dev"},
			{key: "APP_BASE_URL", val: "https://localhost:3001"},
			{key: "API_PUBLIC_URL", val: "http://api.scandrix.dev"},
			{key: "API_PUBLIC_URL", val: "https://127.0.0.1:8080"},
		} {
			for k, v := range base {
				t.Setenv(k, v)
			}
			t.Setenv("APP_BASE_URL", "")
			t.Setenv("API_PUBLIC_URL", "")
			t.Setenv("API_URL", "")
			t.Setenv(bad.key, bad.val)

			if _, err := config.Load(); err == nil {
				t.Fatalf("expected production validation failure for %s=%q", bad.key, bad.val)
			}
		}

		for k, v := range base {
			t.Setenv(k, v)
		}
		t.Setenv("APP_BASE_URL", "https://app.scandrix.dev")
		t.Setenv("API_PUBLIC_URL", "https://api.scandrix.dev")
		if _, err := config.Load(); err != nil {
			t.Fatalf("expected valid https production URLs to succeed, got: %v", err)
		}
	})
}

func TestNeonPrimaryDatabasePrecedence(t *testing.T) {
	t.Setenv("APP_ENV", "development")
	t.Setenv("NEON_DATABASE_URL", "postgres://neon-fallback:pw@ep-fallback-pooler.aws.neon.tech/neondb?sslmode=require")
	t.Setenv("DATABASE_URL_UNPOOLED", "postgres://neon-unpooled:pw@ep-unpooled.aws.neon.tech/neondb?sslmode=require")
	t.Setenv("DATABASE_URL", "postgres://neon:pw@ep-main-pooler.aws.neon.tech/neondb?sslmode=require")
	t.Setenv("MIGRATION_DATABASE_URL", "postgres://neon:pw@ep-main.aws.neon.tech/neondb?sslmode=require")

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load failed: %v", err)
	}
	if cfg.DatabaseURL != "postgres://neon:pw@ep-main-pooler.aws.neon.tech/neondb?sslmode=require" {
		t.Fatalf("expected DATABASE_URL (Neon primary) to take precedence over NEON_DATABASE_URL, got %q", cfg.DatabaseURL)
	}
	if cfg.DatabaseDirectURL != "postgres://neon:pw@ep-main.aws.neon.tech/neondb?sslmode=require" {
		t.Fatalf("expected MIGRATION_DATABASE_URL (Neon unpooled) to take precedence over DATABASE_URL_UNPOOLED, got %q", cfg.DatabaseDirectURL)
	}
}
