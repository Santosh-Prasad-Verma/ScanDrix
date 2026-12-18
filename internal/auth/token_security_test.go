package auth_test

import (
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/auth"
)

func TestAccessTokenRejectsInvalidSecurityClaims(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal("could not create test Ed25519 signing key")
	}
	kid := auth.ComputeEd25519KID(pub)
	a, err := auth.NewAuthenticatorWithConfig(auth.AuthenticatorConfig{
		PrivateKeyPEMOrRaw: base64.RawURLEncoding.EncodeToString(priv.Seed()),
		KeyID:              kid,
	})
	if err != nil {
		t.Fatalf("failed building authenticator: %v", err)
	}

	now := time.Now().Unix()
	baseline := map[string]any{
		"sub":  uuid.NewString(),
		"ws":   uuid.NewString(),
		"role": "OWNER",
		"iss":  auth.DefaultJWTIssuer,
		"aud":  auth.DefaultJWTAudience,
		"iat":  now,
		"exp":  now + 900,
	}
	sign := func(claims map[string]any) string {
		payload, err := json.Marshal(claims)
		if err != nil {
			t.Fatal("could not encode test claims")
		}
		headerJSON, _ := json.Marshal(map[string]string{"alg": "EdDSA", "typ": "JWT", "kid": kid})
		content := base64.RawURLEncoding.EncodeToString(headerJSON) + "." + base64.RawURLEncoding.EncodeToString(payload)
		sig := ed25519.Sign(priv, []byte(content))
		return content + "." + base64.RawURLEncoding.EncodeToString(sig)
	}
	if _, err := a.VerifyToken(sign(baseline)); err != nil {
		t.Fatalf("control: a valid EdDSA access token was rejected: %v", err)
	}

	// Reject missing or mismatched iss/aud claims (SEC-014).
	for _, badClaims := range []map[string]any{
		{"sub": baseline["sub"], "ws": baseline["ws"], "role": "OWNER", "aud": auth.DefaultJWTAudience, "iat": now, "exp": now + 900},
		{"sub": baseline["sub"], "ws": baseline["ws"], "role": "OWNER", "iss": "evil-issuer", "aud": auth.DefaultJWTAudience, "iat": now, "exp": now + 900},
		{"sub": baseline["sub"], "ws": baseline["ws"], "role": "OWNER", "iss": auth.DefaultJWTIssuer, "iat": now, "exp": now + 900},
		{"sub": baseline["sub"], "ws": baseline["ws"], "role": "OWNER", "iss": auth.DefaultJWTIssuer, "aud": "scandrix-helpdesk", "iat": now, "exp": now + 900},
	} {
		if _, err := a.VerifyToken(sign(badClaims)); err == nil {
			t.Fatalf("expected invalid iss/aud token to fail verification: %+v", badClaims)
		}
	}

	// Reject typed tokens (such as MFA challenge tokens) on the access-token path.
	if _, err := a.VerifyToken(sign(map[string]any{
		"sub":        baseline["sub"],
		"ws":         baseline["ws"],
		"role":       "OWNER",
		"iat":        now,
		"exp":        now + 900,
		"token_type": "mfa_challenge",
	})); err == nil {
		t.Fatal("typed challenge token must not pass access-token verification")
	}

	// Reject HS256 when legacy compatibility is disabled (default).
	hsSecret := make([]byte, 32)
	_, _ = rand.Read(hsSecret)
	hsAuth, err := auth.NewAuthenticatorWithConfig(auth.AuthenticatorConfig{JWTSecret: string(hsSecret)})
	if err != nil {
		t.Fatalf("failed creating HS fallback authenticator: %v", err)
	}
	payloadBytes, _ := json.Marshal(baseline)
	hsInput := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`)) + "." + base64.RawURLEncoding.EncodeToString(payloadBytes)
	mac := hmac.New(sha256.New, hsSecret)
	mac.Write([]byte(hsInput))
	hsTok := hsInput + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	if _, err := hsAuth.VerifyToken(hsTok); err == nil {
		t.Fatal("legacy HS256 token must be rejected when AllowLegacyHS256 is false")
	}

	for _, test := range []struct {
		name, field string
		value       any
	}{
		{"missing expiry", "exp", nil}, {"zero expiry", "exp", 0}, {"expiry boundary", "exp", now},
		{"missing issued at", "iat", nil}, {"future issued at", "iat", now + 60},
		{"future not before", "nbf", now + 60}, {"empty user", "sub", uuid.Nil.String()},
		{"empty workspace", "ws", uuid.Nil.String()}, {"unknown role", "role", "ROOT"},
	} {
		t.Run(test.name, func(t *testing.T) {
			claims := make(map[string]any, len(baseline))
			for key, value := range baseline {
				claims[key] = value
			}
			if test.value == nil {
				delete(claims, test.field)
			} else {
				claims[test.field] = test.value
			}
			if _, err := a.VerifyToken(sign(claims)); err == nil {
				t.Fatal("invalid security claims were accepted")
			}
		})
	}
}
