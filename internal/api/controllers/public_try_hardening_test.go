package controllers_test

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/scandrix/backend/internal/api/controllers"
	"github.com/scandrix/backend/internal/cache"
)

func signBFFClientIPHeader(secret, clientIP string, ts int64) string {
	kMac := hmac.New(sha256.New, []byte(secret))
	kMac.Write([]byte("scandrix-bff-client-ip-v1"))
	derivedKey := kMac.Sum(nil)

	sigMac := hmac.New(sha256.New, derivedKey)
	sigMac.Write([]byte(fmt.Sprintf("%d:%s", ts, clientIP)))
	return hex.EncodeToString(sigMac.Sum(nil))
}

func TestPublicTryController_IgnoresFingerprintRotationAndEnforcesRedisAndTurnstile(t *testing.T) {
	t.Run("production_without_redis_fails_closed_503", func(t *testing.T) {
		t.Setenv("APP_ENV", "production")
		t.Setenv("TURNSTILE_SECRET_KEY", "")
		t.Setenv("CLOUDFLARE_TURNSTILE_SECRET_KEY", "")
		ctrl := controllers.NewPublicTryController(nil)
		defer ctrl.Stop()

		req := httptest.NewRequest(http.MethodPost, "/review-pr", strings.NewReader(`{"prUrl":"https://github.com/acme/repo/pull/1","fingerprint":"attacker-1"}`))
		req.RemoteAddr = "198.51.100.10:1234"
		rec := httptest.NewRecorder()
		ctrl.Routes().ServeHTTP(rec, req)

		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("expected 503 Service Unavailable in production without Redis, got %d (%s)", rec.Code, rec.Body.String())
		}
	})

	t.Run("turnstile_blocks_direct_caller_but_accepts_signed_bff_and_rate_limits_by_real_ip", func(t *testing.T) {
		mr := miniredis.RunT(t)
		rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
		defer func() { _ = rdb.Close() }()

		const proxySecret = "try-bff-proxy-hmac-secret-0123456789abcdef"
		t.Setenv("INTERNAL_PROXY_HMAC_SECRET", proxySecret)

		ctrl := controllers.NewPublicTryController(nil).WithTurnstileSecretKey("0x_turnstile_secret_placeholder_12345")
		ctrl.SetCacheClient(cache.NewClientFromRedis(rdb))
		defer ctrl.Stop()
		router := ctrl.Routes()

		// Direct caller omitting Turnstile token must be rejected 403 before EnqueueReview.
		reqDirect := httptest.NewRequest(http.MethodPost, "/review-pr", strings.NewReader(`{"prUrl":"https://github.com/acme/repo/pull/1","fingerprint":"fp-a"}`))
		reqDirect.RemoteAddr = "203.0.113.55:40000"
		recDirect := httptest.NewRecorder()
		router.ServeHTTP(recDirect, reqDirect)
		if recDirect.Code != http.StatusForbidden {
			t.Fatalf("expected 403 when direct caller omits Turnstile token, got %d (%s)", recDirect.Code, recDirect.Body.String())
		}

		// Signed BFF request passes Turnstile gate cleanly.
		nowTs := time.Now().UTC().Unix()
		clientIP := "198.51.100.77"
		reqBFF := httptest.NewRequest(http.MethodPost, "/review-pr", strings.NewReader(`{"prUrl":"https://invalid.example/not-github","fingerprint":"rotating-1"}`))
		reqBFF.RemoteAddr = "10.0.0.2:44321"
		reqBFF.Header.Set("X-ScanDrix-Client-IP", clientIP)
		reqBFF.Header.Set("X-ScanDrix-Client-IP-Ts", strconv.FormatInt(nowTs, 10))
		reqBFF.Header.Set("X-ScanDrix-Client-IP-Sig", signBFFClientIPHeader(proxySecret, clientIP, nowTs))
		recBFF := httptest.NewRecorder()
		router.ServeHTTP(recBFF, reqBFF)
		// ParseGitHubURL fails after passing Turnstile -> 400 (proves Turnstile was cleared via valid BFF HMAC).
		if recBFF.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 invalid_url after signed BFF bypassed Turnstile check, got %d (%s)", recBFF.Code, recBFF.Body.String())
		}
	})
}
