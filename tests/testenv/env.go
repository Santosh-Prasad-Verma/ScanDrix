// ScanDrix AI - Enterprise Multi-Agent Code Review Platform
// Copyright (c) 2026 ScanDrix Authors. All rights reserved.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).
// Domain: scandrix.dev

package testenv

import (
	"os"
	"strings"

	"github.com/joho/godotenv"
	"github.com/scandrix/backend/internal/database"
)

// Load loads an explicit test env file only when SCANDRIX_ENV_FILE is configured.
// Tests never silently read .env so running `go test ./...` locally cannot target
// live or production databases.
func Load() {
	if envFile := strings.TrimSpace(os.Getenv("SCANDRIX_ENV_FILE")); envFile != "" {
		_ = godotenv.Load(envFile)
	}
}

// WebhookSecret retrieves GITHUB_WEBHOOK_SECRET from the environment or returns a
// deterministic test-only fixture for local httptest suites.
func WebhookSecret() string {
	if sec := os.Getenv("GITHUB_WEBHOOK_SECRET"); sec != "" {
		return sec
	}
	if sec := os.Getenv("WEBHOOK_SECRET"); sec != "" {
		return sec
	}
	return "scandrix-test-webhook-secret-fixture"
}

// JWTSecret retrieves JWT_SECRET from the environment or returns a deterministic
// test-only signing key for local integration suites.
func JWTSecret() string {
	if sec := os.Getenv("JWT_SECRET"); sec != "" {
		return sec
	}
	if sec := os.Getenv("API_JWT_SECRET"); sec != "" {
		return sec
	}
	return "scandrix-test-jwt-secret-fixture-32b"
}

func firstSafeTestDSN(keys []string) string {
	for _, key := range keys {
		if v := strings.TrimSpace(os.Getenv(key)); v != "" {
			if database.ValidateSafeTestDSN(v) == nil {
				return v
			}
		}
	}
	return ""
}

// DatabaseURL retrieves an explicit, validated test database connection string.
// Non-local/non-test DSNs are refused unless SCANDRIX_ALLOW_LIVE_TEST_DDL=true.
func DatabaseURL() string {
	return firstSafeTestDSN([]string{
		"SCANDRIX_TEST_DATABASE_URL",
		"SCANDRIX_ANALYTICS_TEST_DATABASE_URL",
		"NEON_TEST_DIRECT_URL",
		"NEON_TEST_DATABASE_URL",
		"DATABASE_URL",
	})
}

// DirectURL retrieves an explicit, validated direct test database connection string.
func DirectURL() string {
	return firstSafeTestDSN([]string{
		"SCANDRIX_TEST_DATABASE_URL",
		"SCANDRIX_ANALYTICS_TEST_DATABASE_URL",
		"NEON_TEST_DIRECT_URL",
		"DATABASE_URL_UNPOOLED",
		"DATABASE_URL",
	})
}

// PoolerURL retrieves an explicit, validated pooled test database connection string.
func PoolerURL() string {
	return firstSafeTestDSN([]string{
		"SCANDRIX_TEST_DATABASE_URL",
		"SCANDRIX_ANALYTICS_TEST_DATABASE_URL",
		"NEON_TEST_DATABASE_URL",
		"DATABASE_URL",
	})
}

// RazorpayKeyID retrieves RAZORPAY_KEY_ID from env or returns a deterministic test fixture.
func RazorpayKeyID() string {
	if id := os.Getenv("RAZORPAY_KEY_ID"); id != "" {
		return id
	}
	return "rzp_test_suite_m"
}

// RazorpayKeySecret retrieves RAZORPAY_KEY_SECRET from env or returns a deterministic test fixture.
func RazorpayKeySecret() string {
	if sec := os.Getenv("RAZORPAY_KEY_SECRET"); sec != "" {
		return sec
	}
	return "rzp_sec_key_fixture_suite_m"
}

// RazorpayWebhookSecret retrieves RAZORPAY_WEBHOOK_SECRET from env or returns a deterministic test fixture.
func RazorpayWebhookSecret() string {
	if sec := os.Getenv("RAZORPAY_WEBHOOK_SECRET"); sec != "" {
		return sec
	}
	return "rzp_sec_wh_fixture_suite_m"
}
