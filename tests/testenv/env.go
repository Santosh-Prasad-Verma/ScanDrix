// ScanDrix AI - Enterprise Multi-Agent Code Review Platform
// Copyright (c) 2026 ScanDrix Authors. All rights reserved.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).
// Domain: scandrix.dev

package testenv

import (
	"os"
	"path/filepath"

	"github.com/joho/godotenv"
)

func init() {
	Load()
}

// Load searches parent directories to locate and load .env into the process environment.
func Load() {
	dir, err := os.Getwd()
	if err != nil {
		return
	}
	for i := 0; i < 6; i++ {
		candidate := filepath.Join(dir, ".env")
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			_ = godotenv.Load(candidate)
			return
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
}

// WebhookSecret retrieves GITHUB_WEBHOOK_SECRET from .env in compliance with Master Rule 1.1.
func WebhookSecret() string {
	Load()
	sec := os.Getenv("GITHUB_WEBHOOK_SECRET")
	if sec == "" {
		sec = os.Getenv("WEBHOOK_SECRET")
	}
	if sec == "" {
		panic("GITHUB_WEBHOOK_SECRET must be set in .env (Master Rule 1.1)")
	}
	return sec
}

// JWTSecret retrieves JWT_SECRET from .env in compliance with Master Rule 1.1.
func JWTSecret() string {
	Load()
	sec := os.Getenv("JWT_SECRET")
	if sec == "" {
		sec = os.Getenv("API_JWT_SECRET")
	}
	if sec == "" {
		panic("JWT_SECRET must be set in .env (Master Rule 1.1)")
	}
	return sec
}

// DatabaseURL retrieves the database connection string, prioritizing isolated test
// targets (SCANDRIX_*_TEST_DATABASE_URL / Neon test branch) over main DB vars.
func DatabaseURL() string {
	Load()
	for _, key := range []string{
		"SCANDRIX_TEST_DATABASE_URL",
		"SCANDRIX_ANALYTICS_TEST_DATABASE_URL",
		"NEON_TEST_DIRECT_URL",
		"NEON_TEST_DATABASE_URL",
		"DATABASE_URL",
		"SUPABASE_POOLER_URL",
		"DIRECT_URL",
		"MIGRATION_DATABASE_URL",
	} {
		if v := os.Getenv(key); v != "" {
			return v
		}
	}
	return ""
}

// DirectURL retrieves the direct session connection string, prioritizing isolated
// test targets before direct/migration URLs.
func DirectURL() string {
	Load()
	for _, key := range []string{
		"SCANDRIX_TEST_DATABASE_URL",
		"SCANDRIX_ANALYTICS_TEST_DATABASE_URL",
		"NEON_TEST_DIRECT_URL",
		"DATABASE_URL_UNPOOLED",
		"DIRECT_URL",
		"SUPABASE_DIRECT_URL",
		"MIGRATION_DATABASE_URL",
		"DATABASE_URL",
	} {
		if v := os.Getenv(key); v != "" {
			return v
		}
	}
	return ""
}

// PoolerURL retrieves the pooled test or runtime connection string from .env.
func PoolerURL() string {
	Load()
	for _, key := range []string{
		"SCANDRIX_TEST_DATABASE_URL",
		"SCANDRIX_ANALYTICS_TEST_DATABASE_URL",
		"NEON_TEST_DATABASE_URL",
		"NEON_DATABASE_URL",
		"SUPABASE_POOLER_URL",
		"DATABASE_URL",
	} {
		if v := os.Getenv(key); v != "" {
			return v
		}
	}
	return ""
}

// RazorpayKeyID retrieves RAZORPAY_KEY_ID from .env or returns a deterministic test fixture.
func RazorpayKeyID() string {
	Load()
	id := os.Getenv("RAZORPAY_KEY_ID")
	if id == "" {
		id = "rzp_test_suite_m"
	}
	return id
}

// RazorpayKeySecret retrieves RAZORPAY_KEY_SECRET from .env or returns a deterministic test fixture.
func RazorpayKeySecret() string {
	Load()
	sec := os.Getenv("RAZORPAY_KEY_SECRET")
	if sec == "" {
		sec = "rzp_sec_key_fixture_suite_m"
	}
	return sec
}

// RazorpayWebhookSecret retrieves RAZORPAY_WEBHOOK_SECRET from .env or returns a deterministic test fixture.
func RazorpayWebhookSecret() string {
	Load()
	sec := os.Getenv("RAZORPAY_WEBHOOK_SECRET")
	if sec == "" {
		sec = "rzp_sec_wh_fixture_suite_m"
	}
	return sec
}
