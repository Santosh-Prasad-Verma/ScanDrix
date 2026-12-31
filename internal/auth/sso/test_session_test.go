// Copyright (c) 2026 ScanDrix AI.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).

package sso_test

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/auth/sso"
)

func TestSSOTestSession_Lifecycle(t *testing.T) {
	samlHandler := sso.NewSAMLHandler()
	workbench := sso.NewSSOTestSessionWorkbench(samlHandler, nil)
	ctx := context.Background()
	wsID := uuid.New()

	// 1. Create test session
	domains := []string{"acme.corp", "subsidiary.acme.corp"}
	session, err := workbench.CreateSession(ctx, wsID, sso.ProviderTypeSAML2, "https://idp.acme.corp/sso", domains, "admin@acme.corp")
	if err != nil {
		t.Fatalf("CreateSession failed: %v", err)
	}

	if session.Status != sso.TestSessionStatusPending {
		t.Fatalf("Expected status PENDING, got %s", session.Status)
	}
	if session.ConfigFingerprint == "" {
		t.Fatal("Expected non-empty config fingerprint")
	}

	// 2. Fetch active session
	retrieved, err := workbench.GetSession(ctx, session.SessionID)
	if err != nil {
		t.Fatalf("GetSession failed: %v", err)
	}
	if retrieved.SessionID != session.SessionID {
		t.Fatalf("Session ID mismatch: %s vs %s", retrieved.SessionID, session.SessionID)
	}

	// 3. Mark Failed explicitly
	failed, err := workbench.MarkFailed(session.SessionID, sso.ErrCodeSignatureFailed, "Signature verification failed: expired certificate")
	if err != nil {
		t.Fatalf("MarkFailed error: %v", err)
	}
	if failed.Status != sso.TestSessionStatusFailed {
		t.Fatalf("Expected status FAILED, got %s", failed.Status)
	}
	if failed.FailureCode != sso.ErrCodeSignatureFailed {
		t.Fatalf("Expected failure code %s, got %s", sso.ErrCodeSignatureFailed, failed.FailureCode)
	}
}

func TestSSOTestSession_MissingOrExpired(t *testing.T) {
	workbench := sso.NewSSOTestSessionWorkbench(nil, nil)
	ctx := context.Background()

	// Non-existent session
	if _, err := workbench.GetSession(ctx, "non-existent-id"); !errors.Is(err, sso.ErrTestSessionNotFound) {
		t.Fatalf("Expected ErrTestSessionNotFound, got %v", err)
	}
}

func TestSSOTestSession_CleanupExpired(t *testing.T) {
	workbench := sso.NewSSOTestSessionWorkbench(nil, nil)
	ctx := context.Background()
	wsID := uuid.New()

	session, err := workbench.CreateSession(ctx, wsID, sso.ProviderTypeSAML2, "https://test.com", []string{"test.com"}, "admin@test.com")
	if err != nil {
		t.Fatalf("CreateSession failed: %v", err)
	}

	// Artificially expire the session
	session.ExpiresAt = time.Now().UTC().Add(-1 * time.Minute)

	purged := workbench.CleanupExpired()
	if purged != 1 {
		t.Fatalf("Expected 1 purged session, got %d", purged)
	}

	// Confirm retrieval fails
	if _, err := workbench.GetSession(ctx, session.SessionID); !errors.Is(err, sso.ErrTestSessionNotFound) {
		t.Fatalf("Expected ErrTestSessionNotFound after cleanup, got %v", err)
	}
}

func TestSSOTestSession_Concurrency(t *testing.T) {
	workbench := sso.NewSSOTestSessionWorkbench(nil, nil)
	ctx := context.Background()
	wsID := uuid.New()

	var wg sync.WaitGroup
	workers := 50

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			sess, err := workbench.CreateSession(ctx, wsID, sso.ProviderTypeSAML2, "https://idp.org/sso", []string{"idp.org"}, "admin@idp.org")
			if err != nil {
				t.Errorf("Worker %d create session failed: %v", id, err)
				return
			}
			_, _ = workbench.GetSession(ctx, sess.SessionID)
			_, _ = workbench.MarkFailed(sess.SessionID, sso.ErrCodeInvalidAssertion, "test error")
		}(i)
	}

	wg.Wait()
}

func TestSEC007_SAMLAuthnRequestXMLEscaping(t *testing.T) {
	h := sso.NewSAMLHandler()
	xmlOut, _ := h.GenerateAuthnRequest(`https://sp.test/meta?a=1&b="2"`, `https://acs.test/cb?x=1&y=<tag>`, `https://idp.test/sso?k=v&z="inj"`)
	if strings.Contains(xmlOut, `z="inj"`) || strings.Contains(xmlOut, `&b=`) || strings.Contains(xmlOut, `<tag>`) {
		t.Fatalf("AuthnRequest failed to XML-escape interpolated attributes/elements: %s", xmlOut)
	}
	if !strings.Contains(xmlOut, `&amp;`) || !strings.Contains(xmlOut, `&#34;`) {
		t.Fatalf("expected standard XML entity escaping in AuthnRequest, got: %s", xmlOut)
	}
}

func TestSEC008_SAMLMissingIssuerAndNotOnOrAfterRejected(t *testing.T) {
	h := sso.NewSAMLHandler()
	now := time.Now().UTC()
	missingIssuer := fmt.Sprintf(`<samlp:Response xmlns:samlp="urn:oasis:names:tc:SAML:2.0:protocol" xmlns:saml="urn:oasis:names:tc:SAML:2.0:assertion" ID="_r1">
		<saml:Assertion ID="_a1">
			<saml:Subject><saml:NameID>user@acme.com</saml:NameID></saml:Subject>
			<saml:Conditions NotBefore="%s" NotOnOrAfter="%s"><saml:AudienceRestriction><saml:Audience>https://sp.test</saml:Audience></saml:AudienceRestriction></saml:Conditions>
		</saml:Assertion>
	</samlp:Response>`, now.Add(-time.Minute).Format(time.RFC3339), now.Add(time.Minute).Format(time.RFC3339))
	if _, err := h.ParseAssertionWithoutSignature([]byte(missingIssuer), "https://sp.test", now); err == nil || !strings.Contains(err.Error(), "Issuer") {
		t.Fatalf("expected missing Issuer rejection, got %v", err)
	}

	missingExpiry := fmt.Sprintf(`<samlp:Response xmlns:samlp="urn:oasis:names:tc:SAML:2.0:protocol" xmlns:saml="urn:oasis:names:tc:SAML:2.0:assertion" ID="_r2">
		<saml:Assertion ID="_a2">
			<saml:Issuer>https://idp.acme.test</saml:Issuer>
			<saml:Subject><saml:NameID>user@acme.com</saml:NameID></saml:Subject>
			<saml:Conditions NotBefore="%s"><saml:AudienceRestriction><saml:Audience>https://sp.test</saml:Audience></saml:AudienceRestriction></saml:Conditions>
		</saml:Assertion>
	</samlp:Response>`, now.Add(-time.Minute).Format(time.RFC3339))
	if _, err := h.ParseAssertionWithoutSignature([]byte(missingExpiry), "https://sp.test", now); err == nil || !strings.Contains(err.Error(), "NotOnOrAfter") {
		t.Fatalf("expected missing NotOnOrAfter rejection, got %v", err)
	}
}

func TestSEC009_WorkbenchRejectsUnsignedSAMLAndFakeOIDCCode(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()

	// 1. Unsigned SAML assertion & missing IdP cert MUST FAIL CLOSED
	wbNoCert := sso.NewSSOTestSessionWorkbench(sso.NewSAMLHandler(), nil)
	sNoCert, err := wbNoCert.CreateSession(ctx, uuid.New(), sso.ProviderTypeSAML2, "https://idp.acme.test/sso", []string{"acme.test"}, "owner@acme.test")
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	unsignedXML := fmt.Sprintf(`<samlp:Response xmlns:samlp="urn:oasis:names:tc:SAML:2.0:protocol" xmlns:saml="urn:oasis:names:tc:SAML:2.0:assertion" ID="_r">
		<saml:Assertion ID="_a">
			<saml:Issuer>https://idp.acme.test</saml:Issuer>
			<saml:Subject><saml:NameID>admin@acme.test</saml:NameID></saml:Subject>
			<saml:Conditions NotBefore="%s" NotOnOrAfter="%s"><saml:AudienceRestriction><saml:Audience>https://sp.test</saml:Audience></saml:AudienceRestriction></saml:Conditions>
		</saml:Assertion>
	</samlp:Response>`, now.Add(-time.Minute).Format(time.RFC3339), now.Add(time.Minute).Format(time.RFC3339))

	resNoCert, err := wbNoCert.ValidateSAMLAssertion(ctx, sNoCert.SessionID, []byte(unsignedXML), "https://sp.test")
	if err != nil || resNoCert.Status != sso.TestSessionStatusFailed || resNoCert.FailureCode != sso.ErrCodeSignatureFailed {
		t.Fatalf("expected missing-cert SAML test to fail closed with SIGNATURE_VERIFICATION_FAILED, got status=%v code=%v err=%v", resNoCert.Status, resNoCert.FailureCode, err)
	}

	// Even WITH a configured session certificate, unsigned XML must fail closed
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa key: %v", err)
	}
	der, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "idp"},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(24 * time.Hour),
	}, &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "idp"},
	}, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("cert: %v", err)
	}
	certPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	sWithCert, err := wbNoCert.CreateSessionWithConfig(ctx, uuid.New(), sso.ProviderTypeSAML2, "https://idp.acme.test/sso", []string{"acme.test"}, "owner@acme.test", sso.SSOTestConfig{IdPCertPEM: certPEM})
	if err != nil {
		t.Fatalf("CreateSessionWithConfig: %v", err)
	}
	resUnsigned, err := wbNoCert.ValidateSAMLAssertion(ctx, sWithCert.SessionID, []byte(unsignedXML), "https://sp.test")
	if err != nil || resUnsigned.Status != sso.TestSessionStatusFailed || resUnsigned.FailureCode != sso.ErrCodeSignatureFailed {
		t.Fatalf("expected unsigned SAML XML to fail closed with SIGNATURE_VERIFICATION_FAILED, got status=%v code=%v err=%v", resUnsigned.Status, resUnsigned.FailureCode, err)
	}

	// 2. OIDC fake ?code= MUST FAIL unless verified against token + JWKS + nonce + email domain
	oidcKey, _ := rsa.GenerateKey(rand.Reader, 2048)
	var idpURL string
	mux := http.NewServeMux()
	var nonceToSign string
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, r *http.Request) {
		n := base64.RawURLEncoding.EncodeToString(oidcKey.N.Bytes())
		e := base64.RawURLEncoding.EncodeToString(big.NewInt(int64(oidcKey.E)).Bytes())
		_ = json.NewEncoder(w).Encode(map[string]any{
			"keys": []map[string]any{{"kty": "RSA", "kid": "k1", "use": "sig", "alg": "RS256", "n": n, "e": e}},
		})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		hdrB, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT", "kid": "k1"})
		clmB, _ := json.Marshal(map[string]any{
			"iss":            idpURL,
			"sub":            "sub-123",
			"aud":            "cid-1",
			"exp":            now.Add(10 * time.Minute).Unix(),
			"email":          "alice@acme.test",
			"email_verified": true,
			"nonce":          nonceToSign,
		})
		signingInput := base64.RawURLEncoding.EncodeToString(hdrB) + "." + base64.RawURLEncoding.EncodeToString(clmB)
		sum := sha256.Sum256([]byte(signingInput))
		sig, _ := rsa.SignPKCS1v15(rand.Reader, oidcKey, crypto.SHA256, sum[:])
		tok := signingInput + "." + base64.RawURLEncoding.EncodeToString(sig)
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "at", "id_token": tok, "token_type": "Bearer"})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	idpURL = srv.URL

	oidcHandler := sso.NewOIDCHandler()
	oidcHandler.SetHTTPClient(srv.Client())
	oidcWB := sso.NewSSOTestSessionWorkbench(nil, oidcHandler)

	unconfOIDC, _ := oidcWB.CreateSession(ctx, uuid.New(), sso.ProviderTypeOIDC, idpURL+"/authorize", []string{"acme.test"}, "owner@acme.test")
	resUnconf, err := oidcWB.VerifyOIDCCallback(ctx, unconfOIDC.SessionID, "fake_code_123", "", "")
	if err != nil || resUnconf.Status != sso.TestSessionStatusFailed {
		t.Fatalf("expected unconfigured OIDC ?code= to fail closed, got %+v err=%v", resUnconf, err)
	}

	confOIDC, _ := oidcWB.CreateSessionWithConfig(ctx, uuid.New(), sso.ProviderTypeOIDC, idpURL+"/authorize", []string{"acme.test"}, "owner@acme.test", sso.SSOTestConfig{
		OIDCIssuer:  idpURL,
		ClientID:    "cid-1",
		TokenURL:    idpURL + "/token",
		JWKSURI:     idpURL + "/jwks",
		RedirectURI: "https://app.scandrix.dev/api/v1/auth/sso/test-connection/callback",
	})
	nonceToSign = "wrong-nonce"
	resBadNonce, err := oidcWB.VerifyOIDCCallback(ctx, confOIDC.SessionID, "auth_code_ok", "", "")
	if err != nil || resBadNonce.Status != sso.TestSessionStatusFailed {
		t.Fatalf("expected nonce mismatch to fail closed, got %+v err=%v", resBadNonce, err)
	}

	// Single-use session: replaying the consumed session must be rejected.
	if _, replayErr := oidcWB.VerifyOIDCCallback(ctx, confOIDC.SessionID, "auth_code_ok", "", ""); replayErr == nil {
		t.Fatal("expected replayed SSO test session callback to be rejected")
	}

	confOIDCGood, _ := oidcWB.CreateSessionWithConfig(ctx, uuid.New(), sso.ProviderTypeOIDC, idpURL+"/authorize", []string{"acme.test"}, "owner@acme.test", sso.SSOTestConfig{
		OIDCIssuer:  idpURL,
		ClientID:    "cid-1",
		TokenURL:    idpURL + "/token",
		JWKSURI:     idpURL + "/jwks",
		RedirectURI: "https://app.scandrix.dev/api/v1/auth/sso/test-connection/callback",
	})
	nonceToSign = confOIDCGood.Nonce
	resGood, err := oidcWB.VerifyOIDCCallback(ctx, confOIDCGood.SessionID, "auth_code_ok", "", "")
	if err != nil || resGood.Status != sso.TestSessionStatusSuccess || resGood.Attributes == nil || resGood.Attributes.Email != "alice@acme.test" {
		t.Fatalf("expected verified OIDC ID token callback to succeed with email claim, got %+v err=%v", resGood, err)
	}
}
