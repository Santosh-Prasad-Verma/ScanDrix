package controllers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/cache"
)

// All multi-replica security state (account lockout, MFA JTI replay guard, SAML
// assertion replay cache) lives solely in Redis and fails closed everywhere when
// no shared store is configured or reachable.
func TestAccountLockoutRequiresSharedStoreAllEnvironments(t *testing.T) {
	ctrl := NewAuthController(auth.NewAuthenticator("test-jwt-secret-key-123456789012"), nil)
	ctx := context.Background()

	for _, env := range []string{"production", "staging", "development"} {
		t.Run(env+" denies", func(t *testing.T) {
			t.Setenv("APP_ENV", env)
			locked, ttl := ctrl.IsAccountLocked(ctx, "victim@scandrix.internal")
			if !locked {
				t.Fatalf("%s with no shared lockout store must fail closed", env)
			}
			if ttl <= 0 {
				t.Error("a denial must carry a retry-after duration")
			}
		})

		t.Run(env+" locks rather than discarding a failed attempt", func(t *testing.T) {
			t.Setenv("APP_ENV", env)
			locked, _ := ctrl.RecordFailedLogin(ctx, "victim@scandrix.internal")
			if !locked {
				t.Fatalf("%s: a failed attempt that cannot be counted in Redis must fail closed", env)
			}
		})
	}

	t.Run("MFA and SAML replay guards fail closed without Redis", func(t *testing.T) {
		if consumed, err := ctrl.isMFAChallengeConsumed(ctx, "jti-123"); !consumed || err == nil {
			t.Fatalf("expected isMFAChallengeConsumed to fail closed without Redis, got consumed=%v err=%v", consumed, err)
		}
		if ok, err := ctrl.consumeMFAChallengeJTI(ctx, "jti-123", time.Now().Add(time.Minute).Unix()); ok || err == nil {
			t.Fatalf("expected consumeMFAChallengeJTI to fail closed without Redis, got ok=%v err=%v", ok, err)
		}
		if ok := ctrl.consumeSAMLAssertionID(ctx, uuid.New(), "assert-123", time.Now().Add(time.Minute)); ok {
			t.Fatal("expected consumeSAMLAssertionID to fail closed without Redis")
		}
	})

	t.Run("shared Redis state synchronizes lockout and replay guards across replicas", func(t *testing.T) {
		mr := miniredis.RunT(t)
		rdb1 := redis.NewClient(&redis.Options{Addr: mr.Addr()})
		rdb2 := redis.NewClient(&redis.Options{Addr: mr.Addr()})
		t.Cleanup(func() {
			_ = rdb1.Close()
			_ = rdb2.Close()
		})

		ctrl1 := NewAuthController(auth.NewAuthenticator("test-jwt-secret-key-123456789012"), nil)
		ctrl1.SetCacheClient(cache.NewClientFromRedis(rdb1))
		ctrl2 := NewAuthController(auth.NewAuthenticator("test-jwt-secret-key-123456789012"), nil)
		ctrl2.SetCacheClient(cache.NewClientFromRedis(rdb2))

		// Lockout increments recorded on replica 1 must immediately lock out replica 2.
		for i := 0; i < MaxFailedLoginAttempts-1; i++ {
			if locked, _ := ctrl1.RecordFailedLogin(ctx, "shared@scandrix.internal"); locked {
				t.Fatalf("attempt %d locked too early", i)
			}
		}
		if locked, _ := ctrl2.RecordFailedLogin(ctx, "shared@scandrix.internal"); !locked {
			t.Fatal("5th failed attempt split across two replicas must trigger shared Redis lockout")
		}
		if locked, _ := ctrl1.IsAccountLocked(ctx, "shared@scandrix.internal"); !locked {
			t.Fatal("replica 1 must observe lockout recorded by replica 2")
		}

		// SAML assertion consumed on replica 1 must be rejected by replica 2.
		wsID := uuid.New()
		if ok := ctrl1.consumeSAMLAssertionID(ctx, wsID, "saml-once", time.Now().Add(time.Minute)); !ok {
			t.Fatal("first SAML consumption on replica 1 must succeed")
		}
		if ok := ctrl2.consumeSAMLAssertionID(ctx, wsID, "saml-once", time.Now().Add(time.Minute)); ok {
			t.Fatal("SAML replay on replica 2 must be rejected")
		}
	})
}

// The login route must not succeed while the brute-force control is unavailable.
func TestLoginDeniedWithoutRateLimitStoreInProduction(t *testing.T) {
	t.Setenv("APP_ENV", "production")
	ctrl := NewAuthController(auth.NewAuthenticator("test-jwt-secret-key-123456789012"), nil)

	rec := performLogin(t, ctrl, "nobody@scandrix.internal")
	if rec.Code == 200 {
		t.Fatalf("login must not succeed while rate limiting is unavailable, got 200: %s", rec.Body.String())
	}
	if rec.Code != 429 && rec.Code != 503 {
		t.Errorf("expected 429 or 503 while the limiter is unavailable, got %d: %s",
			rec.Code, rec.Body.String())
	}
}

func performLogin(t *testing.T, ctrl *AuthController, email string) *httptest.ResponseRecorder {
	t.Helper()
	body := `{"email":"` + email + `","password":"Zq7-Kv4-Mn9-Tb2-Xc6-Rp8"}`
	req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	ctrl.Routes().ServeHTTP(rec, req)
	return rec
}
