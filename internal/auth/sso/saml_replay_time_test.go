package sso

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"testing"
	"time"

	"github.com/beevik/etree"
)

func TestParseAssertionRejectsMalformedTimestamps(t *testing.T) {
	now := time.Now().UTC()
	xmlDoc, certPEM, _ := buildSignedSAMLResponse(t, now, func(a *etree.Element) {
		if cond := a.FindElement("./Conditions"); cond != nil {
			cond.RemoveAttr("NotOnOrAfter")
			cond.CreateAttr("NotOnOrAfter", "not-a-valid-timestamp")
		}
	})

	h := NewSAMLHandler()
	if _, err := h.ParseAndVerifyAssertionWithCertPEM([]byte(xmlDoc), []string{"https://api.scandrix.io/auth/saml/metadata"}, certPEM, now); err == nil {
		t.Fatal("malformed NotOnOrAfter timestamp must fail closed")
	}
}

func TestParseAndVerifyAssertionWithCertPEMIsolatesTenants(t *testing.T) {
	now := time.Now().UTC()
	xmlDoc, certA, _ := buildSignedSAMLResponse(t, now, nil)

	// Mint an unrelated cert B
	keyB, _ := rsa.GenerateKey(rand.Reader, 2048)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(99),
		Subject:      pkix.Name{CommonName: "org-b-idp"},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(24 * time.Hour),
	}
	derB, _ := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &keyB.PublicKey, keyB)
	certB := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: derB}))

	h := NewSAMLHandler()
	id, err := h.ParseAndVerifyAssertionWithCertPEM([]byte(xmlDoc), []string{"https://api.scandrix.io/auth/saml/metadata"}, certA, now)
	if err != nil {
		t.Fatalf("expected valid assertion under certA: %v", err)
	}
	if id.AssertionID != "_assert456" {
		t.Fatalf("expected AssertionID=_assert456, got %q", id.AssertionID)
	}

	// Shared handler must NOT have mutated idpCert, and certB must reject certA's signature
	if h.idpCert != nil {
		t.Fatal("ParseAndVerifyAssertionWithCertPEM must not mutate shared h.idpCert")
	}
	if _, err := h.ParseAndVerifyAssertionWithCertPEM([]byte(xmlDoc), []string{"https://api.scandrix.io/auth/saml/metadata"}, certB, now); err == nil {
		t.Fatal("certB must reject XML signed by certA")
	}

	// Wrong audience fails closed
	if _, err := h.ParseAndVerifyAssertionWithCertPEM([]byte(xmlDoc), []string{fmt.Sprintf("https://wrong.example/%d", 1)}, certA, now); err == nil {
		t.Fatal("wrong audience must fail closed")
	}
}
