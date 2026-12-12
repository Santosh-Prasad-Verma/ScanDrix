package oauth_test

import (
	"encoding/base64"
	"encoding/json"
	"testing"
)

import "github.com/scandrix/backend/internal/auth/oauth"

func makeTestIDToken(claims map[string]any) string {
	hdrBytes, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT"})
	payBytes, _ := json.Marshal(claims)
	return base64.RawURLEncoding.EncodeToString(hdrBytes) + "." +
		base64.RawURLEncoding.EncodeToString(payBytes) + ".fakesignature"
}

func TestVerifyOIDCIDTokenNonce(t *testing.T) {
	validToken := makeTestIDToken(map[string]any{
		"sub":   "user-123",
		"email": "dev@example.com",
		"nonce": "expected-nonce-xyz",
	})

	if err := oauth.VerifyOIDCIDTokenNonce(validToken, "expected-nonce-xyz"); err != nil {
		t.Fatalf("expected matching nonce to pass, got %v", err)
	}
	if err := oauth.VerifyOIDCIDTokenNonce(validToken, "wrong-nonce"); err == nil {
		t.Fatal("expected mismatched nonce to fail closed")
	}
	if err := oauth.VerifyOIDCIDTokenNonce(validToken, ""); err == nil {
		t.Fatal("expected empty expected nonce to fail closed")
	}
	missingClaimToken := makeTestIDToken(map[string]any{"sub": "user-123"})
	if err := oauth.VerifyOIDCIDTokenNonce(missingClaimToken, "expected-nonce-xyz"); err == nil {
		t.Fatal("expected id_token without nonce claim to fail closed")
	}
	if err := oauth.VerifyOIDCIDTokenNonce("not-a-jwt", "expected-nonce-xyz"); err == nil {
		t.Fatal("expected malformed id_token to fail closed")
	}
	if err := oauth.VerifyOIDCIDTokenNonce("", "expected-nonce-xyz"); err == nil {
		t.Fatal("expected empty id_token to fail closed")
	}
}
