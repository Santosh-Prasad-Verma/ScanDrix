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
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/scandrix/backend/internal/auth/sso"
)

func TestSAMLHandler_RejectsPrefixedAndDuplicateReferenceXSW(t *testing.T) {
	now := time.Now().UTC()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate rsa key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "idp.acme.test"},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(24 * time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse cert: %v", err)
	}
	certPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))

	raw := fmt.Sprintf(`<Response xmlns="urn:oasis:names:tc:SAML:2.0:protocol" ID="_resp1">
  <Assertion xmlns="urn:oasis:names:tc:SAML:2.0:assertion" ID="_assert1">
    <Issuer>https://idp.acme.test</Issuer>
    <Subject><NameID>alice@acme.test</NameID></Subject>
    <Conditions NotBefore="%s" NotOnOrAfter="%s">
      <AudienceRestriction><Audience>https://api.scandrix.dev/saml</Audience></AudienceRestriction>
    </Conditions>
  </Assertion>
</Response>`,
		now.Add(-5*time.Minute).Format(time.RFC3339),
		now.Add(15*time.Minute).Format(time.RFC3339))

	validXML := signAssertionEnveloped(t, raw, priv, certPEM)

	h := sso.NewSAMLHandler()
	if err := h.SetIdPCertificate(certPEM); err != nil {
		t.Fatalf("set idp cert: %v", err)
	}
	if _, err := h.ParseAndVerifyAssertion([]byte(validXML), "https://api.scandrix.dev/saml", now); err != nil {
		t.Fatalf("expected clean signed assertion to verify, got: %v", err)
	}

	t.Run("rejects custom namespace prefix shadow assertion", func(t *testing.T) {
		prefixedXSW := strings.Replace(
			validXML,
			"</Response>",
			`<ns0:Assertion xmlns:ns0="urn:oasis:names:tc:SAML:2.0:assertion" ID="_evil"><ns0:Subject><ns0:NameID>admin@acme.test</ns0:NameID></ns0:Subject></ns0:Assertion></Response>`,
			1,
		)
		if _, err := h.ParseAndVerifyAssertion([]byte(prefixedXSW), "https://api.scandrix.dev/saml", now); err == nil || !strings.Contains(err.Error(), "XML Signature Wrapping (XSW)") {
			t.Fatalf("expected XSW error for <ns0:Assertion>, got: %v", err)
		}
	})

	t.Run("rejects duplicate ID decoy reference wrapper", func(t *testing.T) {
		dupID := strings.Replace(
			validXML,
			"</Response>",
			`<Extensions><Wrapper ID="_assert1">decoy</Wrapper></Extensions></Response>`,
			1,
		)
		if err := h.VerifySignature([]byte(dupID), cert); err == nil || !strings.Contains(err.Error(), "XSW") {
			t.Fatalf("expected XSW duplicate ID error, got: %v", err)
		}
	})
}

func TestOIDCHandler_RejectsUnverifiedEmailClaim(t *testing.T) {
	now := time.Now().UTC()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate rsa key: %v", err)
	}
	h := sso.NewOIDCHandler()
	h.SetSigningKey(&priv.PublicKey)

	claims := sso.OIDCClaims{
		Issuer:        "https://idp.example.com",
		Subject:       "sub-123",
		Audience:      "scandrix-client",
		ExpiresAt:     now.Add(time.Hour).Unix(),
		Email:         "spoofed-victim@acme.com",
		EmailVerified: false,
	}
	hdrJSON := `{"alg":"RS256","typ":"JWT"}`
	clmJSON, _ := json.Marshal(claims)
	signingInput := base64.RawURLEncoding.EncodeToString([]byte(hdrJSON)) + "." + base64.RawURLEncoding.EncodeToString(clmJSON)
	sum := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, priv, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatalf("sign jwt: %v", err)
	}
	rawJWT := signingInput + "." + base64.RawURLEncoding.EncodeToString(sig)

	if _, err := h.ParseAndVerifyIDToken(context.Background(), rawJWT, "https://idp.example.com", "scandrix-client", now); err == nil || !strings.Contains(err.Error(), "not verified") {
		t.Fatalf("expected unverified OIDC email rejection (nOAuth defense), got: %v", err)
	}
}

func TestNormalizeDomain_UnicodeAndFullwidth(t *testing.T) {
	cases := map[string]string{
		"ａｃｍｅ.com":             "acme.com",
		"https://ａｃｍｅ.com:443": "acme.com",
		"EXÄMPLE.com.":         "xn--exmple-cua.com",
	}
	for input, want := range cases {
		if got := sso.NormalizeDomain(input); got != want {
			t.Fatalf("NormalizeDomain(%q) = %q, want %q", input, got, want)
		}
	}
}
