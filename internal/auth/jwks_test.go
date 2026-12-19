package auth_test

import (
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/pkg/models"
)

func encodeEd25519PKCS8PEM(t *testing.T, priv ed25519.PrivateKey) string {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatalf("marshal pkcs8: %v", err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

func TestAuthenticatorEdDSAAndKeyRotationJWKS(t *testing.T) {
	pubOld, privOld, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pubNew, privNew, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	oldAuth, err := auth.NewAuthenticatorWithConfig(auth.AuthenticatorConfig{
		PrivateKeyPEMOrRaw: encodeEd25519PKCS8PEM(t, privOld),
		KeyID:              "key-2026-old",
	})
	if err != nil {
		t.Fatalf("init old authenticator: %v", err)
	}

	userID := uuid.New()
	wsID := uuid.New()
	oldToken, err := oldAuth.GenerateTokenWithEmail(userID, wsID, models.RoleAdmin, "dev@scandrix.io")
	if err != nil {
		t.Fatalf("sign old token: %v", err)
	}

	// Verify header uses EdDSA and expected kid
	parts := strings.Split(oldToken, ".")
	if len(parts) != 3 {
		t.Fatalf("expected 3 JWT segments, got %d", len(parts))
	}
	hdrJSON, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		t.Fatalf("decode header: %v", err)
	}
	var hdr map[string]string
	if err := json.Unmarshal(hdrJSON, &hdr); err != nil {
		t.Fatalf("unmarshal header: %v", err)
	}
	if hdr["alg"] != "EdDSA" || hdr["kid"] != "key-2026-old" {
		t.Fatalf("unexpected header: %+v", hdr)
	}

	// Rotate to new active key while trusting pubOld via JWKS JSON in PublicKeysRaw
	rotatedJWKS := auth.JWKSet{
		Keys: []auth.JWK{
			auth.PublicKeyToJWK("key-2026-old", pubOld),
		},
	}
	rotatedJSON, _ := json.Marshal(rotatedJWKS)

	newAuth, err := auth.NewAuthenticatorWithConfig(auth.AuthenticatorConfig{
		PrivateKeyPEMOrRaw: encodeEd25519PKCS8PEM(t, privNew),
		KeyID:              "key-2026-new",
		PublicKeysRaw:      string(rotatedJSON),
	})
	if err != nil {
		t.Fatalf("init rotated authenticator: %v", err)
	}

	// Old token must still verify via rotated public key lookup by kid
	claims, err := newAuth.VerifyToken(oldToken)
	if err != nil {
		t.Fatalf("rotated authenticator failed verifying previous kid token: %v", err)
	}
	if claims.UserID != userID || claims.WorkspaceID != wsID {
		t.Fatalf("unexpected claims after rotation: %+v", claims)
	}

	// New tokens use key-2026-new
	newToken, err := newAuth.GenerateTokenWithEmail(userID, wsID, models.RoleOwner, "dev@scandrix.io")
	if err != nil {
		t.Fatalf("sign new token: %v", err)
	}
	if _, err := newAuth.VerifyToken(newToken); err != nil {
		t.Fatalf("verify new token: %v", err)
	}

	// HandleJWKS exposes both public keys cleanly without private material
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/.well-known/jwks.json", nil)
	newAuth.HandleJWKS(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK from HandleJWKS, got %d", rec.Code)
	}
	var set auth.JWKSet
	if err := json.Unmarshal(rec.Body.Bytes(), &set); err != nil {
		t.Fatalf("decode JWKS response: %v", err)
	}
	if len(set.Keys) != 2 {
		t.Fatalf("expected 2 public keys in JWKS, got %d", len(set.Keys))
	}
	if set.Keys[0].Kid != "key-2026-new" || set.Keys[0].X != base64.RawURLEncoding.EncodeToString(pubNew) {
		t.Fatalf("expected active key first in JWKS, got %+v", set.Keys[0])
	}
	if set.Keys[1].Kid != "key-2026-old" || set.Keys[1].X != base64.RawURLEncoding.EncodeToString(pubOld) {
		t.Fatalf("expected rotated public key second in JWKS, got %+v", set.Keys[1])
	}
}

func TestAuthenticatorLegacyHS256MigrationOptIn(t *testing.T) {
	secret := "migration-hs256-secret-32-bytes-minimum"
	a, err := auth.NewAuthenticatorWithConfig(auth.AuthenticatorConfig{
		JWTSecret:        secret,
		AllowLegacyHS256: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now().Unix()
	payload, _ := json.Marshal(auth.TokenClaims{
		UserID:      uuid.New(),
		WorkspaceID: uuid.New(),
		Role:        models.RoleMember,
		Issuer:      auth.DefaultJWTIssuer,
		Audience:    auth.DefaultJWTAudience,
		IssuedAt:    now,
		ExpiresAt:   now + 600,
	})
	input := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`)) + "." + base64.RawURLEncoding.EncodeToString(payload)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(input))
	tok := input + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))

	if _, err := a.VerifyToken(tok); err != nil {
		t.Fatalf("expected legacy HS256 opt-in to accept valid HS256 token during migration: %v", err)
	}
}
