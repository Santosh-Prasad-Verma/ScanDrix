package config

import (
	"errors"
	"os"
	"strings"
	"testing"
)

func TestLoadEnvironmentConfig(t *testing.T) {
	os.Setenv("PORT", "9090")
	os.Setenv("COMPONENT_TYPE", "scandrix-api")
	defer func() {
		os.Unsetenv("PORT")
		os.Unsetenv("COMPONENT_TYPE")
	}()

	cfg, err := LoadEnvironmentConfig()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Port != 9090 {
		t.Fatalf("expected port 9090, got %d", cfg.Port)
	}
	if cfg.ComponentType != "scandrix-api" {
		t.Fatalf("expected component scandrix-api, got %s", cfg.ComponentType)
	}
}

func TestLoadJWTConfig(t *testing.T) {
	os.Setenv("JWT_SECRET", "super-secret-key-12345")
	os.Setenv("JWT_REFRESH_SECRET", "super-refresh-secret-123456")
	os.Setenv("JWT_ISSUER", "scandrix-test")
	defer func() {
		os.Unsetenv("JWT_SECRET")
		os.Unsetenv("JWT_REFRESH_SECRET")
		os.Unsetenv("JWT_ISSUER")
	}()

	cfg, err := LoadJWTConfig()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Secret != "super-secret-key-12345" {
		t.Fatalf("expected secret, got %s", cfg.Secret)
	}
	if cfg.Issuer != "scandrix-test" {
		t.Fatalf("expected issuer, got %s", cfg.Issuer)
	}
	// The refresh secret must be its own value, never derived from the access
	// secret: deriving it means leaking one immediately leaks the other
	// (AUDIT_REMEDIATION.md F-14).
	if cfg.RefreshSecret != "super-refresh-secret-123456" {
		t.Fatalf("expected the supplied refresh secret, got %s", cfg.RefreshSecret)
	}
	if cfg.RefreshSecret == cfg.Secret || strings.HasPrefix(cfg.RefreshSecret, cfg.Secret) {
		t.Fatalf("refresh secret must not be derived from the access secret")
	}
}

// TestLoadJWTConfigRequiresSecrets pins the removal of the hardcoded dev
// fallback. Setting only JWT_SECRET must fail rather than silently signing with
// a committed string.
func TestLoadJWTConfigRequiresSecrets(t *testing.T) {
	t.Run("missing JWT_SECRET", func(t *testing.T) {
		t.Setenv("JWT_SECRET", "")
		t.Setenv("JWT_REFRESH_SECRET", "refresh-value-123456")
		if _, err := LoadJWTConfig(); err == nil {
			t.Fatalf("expected an error when JWT_SECRET is empty")
		}
	})

	t.Run("missing JWT_REFRESH_SECRET", func(t *testing.T) {
		t.Setenv("JWT_SECRET", "access-value-12345678")
		t.Setenv("JWT_REFRESH_SECRET", "")
		if _, err := LoadJWTConfig(); err == nil {
			t.Fatalf("expected an error when JWT_REFRESH_SECRET is empty")
		}
	})
}

func TestLoadPostgresConfig(t *testing.T) {
	os.Setenv("DB_HOST", "postgres.example.com")
	os.Setenv("DB_PORT", "5433")
	os.Setenv("DB_USER", "scandrix_user")
	os.Setenv("DB_NAME", "scandrix_db")
	defer func() {
		os.Unsetenv("DB_HOST")
		os.Unsetenv("DB_PORT")
		os.Unsetenv("DB_USER")
		os.Unsetenv("DB_NAME")
	}()

	cfg, err := LoadPostgresConfig()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Host != "postgres.example.com" {
		t.Fatalf("expected host, got %s", cfg.Host)
	}
	if cfg.Port != 5433 {
		t.Fatalf("expected port 5433, got %d", cfg.Port)
	}
	dsn := cfg.DSN()
	if dsn == "" {
		t.Fatalf("expected valid DSN")
	}
}

func TestLoadRabbitMQAndQueueConfig(t *testing.T) {
	t.Run("development default", func(t *testing.T) {
		t.Setenv("APP_ENV", "development")
		t.Setenv("RABBITMQ_URI", "")
		rmq, err := LoadRabbitMQConfig()
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if rmq.ExchangeName == "" {
			t.Fatalf("expected exchange name")
		}
	})

	t.Run("production requires URI", func(t *testing.T) {
		t.Setenv("APP_ENV", "production")
		t.Setenv("RABBITMQ_URI", "")
		if _, err := LoadRabbitMQConfig(); err == nil {
			t.Fatal("expected error when RABBITMQ_URI is empty in production")
		}
	})

	t.Run("production rejects guest credentials", func(t *testing.T) {
		t.Setenv("APP_ENV", "production")
		t.Setenv("RABBITMQ_URI", "amqp://guest:guest@localhost:5672/")
		if _, err := LoadRabbitMQConfig(); err == nil {
			t.Fatal("expected error when RABBITMQ_URI uses guest:guest in production")
		}
	})

	t.Run("production valid URI", func(t *testing.T) {
		t.Setenv("APP_ENV", "production")
		t.Setenv("RABBITMQ_URI", "amqps://secure_user:vault_pass@rmq.prod:5671/")
		rmq, err := LoadRabbitMQConfig()
		if err != nil {
			t.Fatalf("unexpected error with valid production URI: %v", err)
		}
		if rmq.URI != "amqps://secure_user:vault_pass@rmq.prod:5671/" {
			t.Fatalf("unexpected URI loaded: %s", rmq.URI)
		}
	})

	wq, err := LoadWorkflowQueueConfig()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if wq.QueueName == "" {
		t.Fatalf("expected workflow queue name")
	}
}

func TestLoadServerConfig(t *testing.T) {
	srv, err := LoadServerConfig()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if srv.Port <= 0 {
		t.Fatalf("expected valid server port")
	}
}

func TestSentryAndPyroscope(t *testing.T) {
	_ = SetupSentry("test-comp")
	ReportExceptionToSentry(errors.New("test sentry error"), "TestContext", map[string]string{"env": "test"}, map[string]interface{}{"code": 1})

	_ = InitPyroscope(PyroscopeConfig{
		AppName: "test-app",
	})
	StopPyroscope()
}
