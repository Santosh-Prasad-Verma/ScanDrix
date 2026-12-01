package sso_test

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/auth/sso"
	"github.com/scandrix/backend/internal/enterprise/license"
	"github.com/scandrix/backend/internal/enterprise/scim"
	"github.com/scandrix/backend/pkg/models"
	"github.com/stretchr/testify/require"
)

type e2eQuotaStore struct {
	maxSeats int
}

func (q e2eQuotaStore) GetActiveLicense(_ context.Context, _ uuid.UUID) (*license.StoredLicense, error) {
	return &license.StoredLicense{
		Tier:      "ENTERPRISE",
		MaxSeats:  q.maxSeats,
		ExpiresAt: time.Now().UTC().Add(24 * time.Hour),
	}, nil
}

type e2eSeatCounter struct {
	used int
}

func (c e2eSeatCounter) CountSeats(_ context.Context, _ uuid.UUID) (int, error) {
	return c.used, nil
}

func signTestRS256JWT(t *testing.T, priv *rsa.PrivateKey, claims map[string]any) string {
	t.Helper()
	hdrBytes, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT"})
	claimBytes, _ := json.Marshal(claims)
	signingInput := base64.RawURLEncoding.EncodeToString(hdrBytes) + "." + base64.RawURLEncoding.EncodeToString(claimBytes)
	sum := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, priv, crypto.SHA256, sum[:])
	require.NoError(t, err)
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func TestSSOOIDCAndSCIMEndToEndFlow(t *testing.T) {
	ctx := context.Background()
	privKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	wsID := uuid.New()
	oidcHandler := sso.NewOIDCHandler()
	oidcHandler.SetSigningKey(&privKey.PublicKey)

	idpCfg := sso.IdPConfiguration{
		ID:             uuid.New(),
		WorkspaceID:    wsID,
		ProviderType:   sso.ProviderTypeOIDC,
		Issuer:         "https://idp.acme.dev",
		ClientID:       "scandrix-client",
		AllowedDomains: []string{"acme.dev"},
		RoleMapping:    map[string]string{"SecOps": "ADMIN"},
		Active:         true,
	}

	now := time.Now().UTC()
	idToken := signTestRS256JWT(t, privKey, map[string]any{
		"iss":            "https://idp.acme.dev",
		"aud":            "scandrix-client",
		"sub":            "idp-user-9",
		"email":          "seclead@acme.dev",
		"email_verified": true,
		"given_name":     "Sam",
		"family_name":    "Lee",
		"groups":         []string{"SecOps"},
		"iat":            now.Unix(),
		"exp":            now.Add(15 * time.Minute).Unix(),
	})

	ident, err := oidcHandler.ParseAndVerifyIDToken(ctx, idToken, idpCfg.Issuer, idpCfg.ClientID, now)
	require.NoError(t, err)
	require.Equal(t, "seclead@acme.dev", ident.Email)

	provisioner := sso.NewJITProvisioner()
	profile, created, err := provisioner.ProvisionUser(ctx, idpCfg, ident)
	require.NoError(t, err)
	require.True(t, created)
	require.Equal(t, models.RoleAdmin, profile.Role)
	require.Equal(t, wsID, profile.WorkspaceID)

	// Unlisted external domain must fail closed.
	badToken := signTestRS256JWT(t, privKey, map[string]any{
		"iss":            "https://idp.acme.dev",
		"aud":            "scandrix-client",
		"sub":            "outsider",
		"email":          "attacker@evil.example",
		"email_verified": true,
		"iat":            now.Unix(),
		"exp":            now.Add(15 * time.Minute).Unix(),
	})
	badIdent, err := oidcHandler.ParseAndVerifyIDToken(ctx, badToken, idpCfg.Issuer, idpCfg.ClientID, now)
	require.NoError(t, err)
	_, _, err = provisioner.ProvisionUser(ctx, idpCfg, badIdent)
	require.Error(t, err)

	// SCIM user + seat quota check bound to same workspace.
	scimSvc := scim.NewSCIMService()
	scimSvc.SetBearerToken("scim-e2e-token")
	scimSvc.SetEntitlement(wsID, license.NewResolver(nil, e2eQuotaStore{maxSeats: 5}, e2eSeatCounter{used: 1}))

	router := scimSvc.Routes()
	newUser := scim.NewSCIMUser(uuid.New(), "dev2@acme.dev", "Dana", "Ng", true)
	payload, _ := json.Marshal(newUser)

	req := httptest.NewRequest(http.MethodPost, "/Users", bytes.NewReader(payload))
	req.Header.Set("Authorization", "Bearer scim-e2e-token")
	req.Header.Set("Content-Type", "application/scim+json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

	// Missing/wrong SCIM bearer token fails closed with 401.
	reqBad := httptest.NewRequest(http.MethodGet, "/Users", nil)
	reqBad.Header.Set("Authorization", "Bearer wrong-token")
	recBad := httptest.NewRecorder()
	router.ServeHTTP(recBad, reqBad)
	require.Equal(t, http.StatusUnauthorized, recBad.Code)
}
