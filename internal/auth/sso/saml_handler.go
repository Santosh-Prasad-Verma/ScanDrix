package sso

import (
	"bytes"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"encoding/xml"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/beevik/etree"
	dsig "github.com/russellhaering/goxmldsig"

	"github.com/scandrix/backend/pkg/models"
)

// SAMLHandler manages SAML 2.0 metadata generation and assertion parsing.
type SAMLHandler struct {
	idpCert *x509.Certificate
}

// NewSAMLHandler initializes the SAML handler.
func NewSAMLHandler() *SAMLHandler {
	return &SAMLHandler{}
}

func parseCertificatePEM(certPEM string) (*x509.Certificate, error) {
	block, _ := pem.Decode([]byte(certPEM))
	if block == nil {
		// Try raw base64 DER
		clean := strings.ReplaceAll(certPEM, "-----BEGIN CERTIFICATE-----", "")
		clean = strings.ReplaceAll(clean, "-----END CERTIFICATE-----", "")
		clean = strings.ReplaceAll(clean, "\n", "")
		clean = strings.ReplaceAll(clean, "\r", "")
		der, err := base64.StdEncoding.DecodeString(strings.TrimSpace(clean))
		if err != nil {
			return nil, fmt.Errorf("invalid PEM or DER certificate: %w", err)
		}
		cert, err := x509.ParseCertificate(der)
		if err != nil {
			return nil, fmt.Errorf("failed parsing x509 certificate: %w", err)
		}
		return cert, nil
	}

	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("failed parsing x509 certificate from PEM: %w", err)
	}
	return cert, nil
}

// SetIdPCertificate loads an Identity Provider X.509 certificate for signature verification.
func (h *SAMLHandler) SetIdPCertificate(certPEM string) error {
	cert, err := parseCertificatePEM(certPEM)
	if err != nil {
		return err
	}
	h.idpCert = cert
	return nil
}

// GenerateSPMetadata produces standardized OASIS SAML 2.0 SP metadata XML.
func (h *SAMLHandler) GenerateSPMetadata(entityID, acsURL, certPEM string) string {
	cleanCert := strings.ReplaceAll(certPEM, "-----BEGIN CERTIFICATE-----", "")
	cleanCert = strings.ReplaceAll(cleanCert, "-----END CERTIFICATE-----", "")
	cleanCert = strings.ReplaceAll(cleanCert, "\n", "")
	cleanCert = strings.TrimSpace(cleanCert)

	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<md:EntityDescriptor xmlns:md="urn:oasis:names:tc:SAML:2.0:metadata" entityID="%s">
  <md:SPSSODescriptor AuthnRequestsSigned="true" WantAssertionsSigned="true" protocolSupportEnumeration="urn:oasis:names:tc:SAML:2.0:protocol">
    <md:KeyDescriptor use="signing">
      <ds:KeyInfo xmlns:ds="http://www.w3.org/2000/09/xmldsig#">
        <ds:X509Data>
          <ds:X509Certificate>%s</ds:X509Certificate>
        </ds:X509Data>
      </ds:KeyInfo>
    </md:KeyDescriptor>
    <md:NameIDFormat>urn:oasis:names:tc:SAML:1.1:nameid-format:emailAddress</md:NameIDFormat>
    <md:AssertionConsumerService Binding="urn:oasis:names:tc:SAML:2.0:bindings:HTTP-POST" Location="%s" index="1" isDefault="true"/>
  </md:SPSSODescriptor>
</md:EntityDescriptor>`, entityID, cleanCert, acsURL)
}

// XML structures for assertion unmarshaling
type rawSAMLResponse struct {
	XMLName   xml.Name         `xml:"Response"`
	ID        string           `xml:"ID,attr"`
	Assertion rawSAMLAssertion `xml:"Assertion"`
	Signature *rawXMLSignature `xml:"Signature"`
}

type rawSAMLAssertion struct {
	ID                 string             `xml:"ID,attr"`
	Issuer             string             `xml:"Issuer"`
	Subject            rawSAMLSubject     `xml:"Subject"`
	Conditions         rawSAMLConditions  `xml:"Conditions"`
	AttributeStatement rawSAMLAttributeSt `xml:"AttributeStatement"`
	Signature          *rawXMLSignature   `xml:"Signature"`
}

type rawXMLSignature struct {
	XMLName        xml.Name      `xml:"Signature"`
	SignedInfo     rawSignedInfo `xml:"SignedInfo"`
	SignatureValue string        `xml:"SignatureValue"`
	KeyInfo        rawKeyInfo    `xml:"KeyInfo"`
}

type rawSignedInfo struct {
	CanonicalizationMethod rawAlgorithm  `xml:"CanonicalizationMethod"`
	SignatureMethod        rawAlgorithm  `xml:"SignatureMethod"`
	Reference              *rawReference `xml:"Reference"`
}

type rawReference struct {
	URI          string       `xml:"URI,attr"`
	DigestMethod rawAlgorithm `xml:"DigestMethod"`
	DigestValue  string       `xml:"DigestValue"`
}

type rawAlgorithm struct {
	Algorithm string `xml:"Algorithm,attr"`
}

type rawKeyInfo struct {
	Certificate string `xml:"X509Data>X509Certificate"`
}

type rawSAMLSubject struct {
	NameID string `xml:"NameID"`
}

type rawSAMLConditions struct {
	NotBefore           string                  `xml:"NotBefore,attr"`
	NotOnOrAfter        string                  `xml:"NotOnOrAfter,attr"`
	AudienceRestriction rawSAMLAudienceRestrict `xml:"AudienceRestriction"`
}

type rawSAMLAudienceRestrict struct {
	Audience string `xml:"Audience"`
}

type rawSAMLAttributeSt struct {
	Attributes []rawSAMLAttribute `xml:"Attribute"`
}

type rawSAMLAttribute struct {
	Name   string   `xml:"Name,attr"`
	Values []string `xml:"AttributeValue"`
}

// VerifySignature validates the XMLDSig signature on a SAML payload.
//
// This previously hashed a hand-rolled set of candidate canonicalizations and
// compared them, then fell back to hashing the document with the <Signature>
// element removed. That is not XMLDSig: it never verified <DigestValue>, so
// nothing tied the signature to the content it claimed to cover, and the
// fallback matched only documents signed the way this package's own test
// fixture was signed. A conforming IdP signature would have failed.
//
// Verification is now delegated to goxmldsig, which performs exclusive
// canonicalisation, resolves the <Reference>, checks <DigestValue> over the
// referenced element, and verifies the signature over canonicalised
// <SignedInfo>. The XSW and algorithm guards are retained because goxmldsig
// does not enforce them on its own.
//
// AUDIT_REMEDIATION.md F-24.
func (h *SAMLHandler) VerifySignature(xmlData []byte, cert *x509.Certificate) error {
	if cert == nil {
		return errors.New("cannot verify signature: no IdP certificate configured")
	}
	if _, ok := cert.PublicKey.(*rsa.PublicKey); !ok {
		return errors.New("unsupported public key type: expected RSA")
	}

	doc := etree.NewDocument()
	if err := doc.ReadFromBytes(xmlData); err != nil {
		return errors.New("XML Signature Wrapping (XSW) vulnerability detected: malformed XML document (CWE-347)")
	}
	responseEl, assertionEl, err := validateSingleSAMLStructure(doc)
	if err != nil {
		return err
	}

	var resp rawSAMLResponse
	if err := xml.Unmarshal(xmlData, &resp); err != nil {
		return fmt.Errorf("failed unmarshaling XML: %w", err)
	}

	sig := resp.Signature
	if sig == nil && resp.Assertion.Signature != nil {
		sig = resp.Assertion.Signature
	}
	if sig == nil {
		return errors.New("missing XMLDSig signature in SAML payload")
	}

	// 2. Algorithm enforcement. goxmldsig will verify SHA-1, so the rejection
	//    is kept here (CWE-327).
	if sig.SignedInfo.Reference == nil {
		return errors.New("XMLDSig has no <Reference>: signature is not bound to any content (CWE-347)")
	}
	if !isAcceptedHash(sig.SignedInfo.SignatureMethod.Algorithm) {
		return fmt.Errorf("insecure or unsupported signature algorithm '%s': only RSA-SHA256/384/512 are accepted (CWE-327)", sig.SignedInfo.SignatureMethod.Algorithm)
	}
	if !isAcceptedHash(sig.SignedInfo.Reference.DigestMethod.Algorithm) {
		return fmt.Errorf("insecure or unsupported digest algorithm '%s': only SHA-256/384/512 are accepted (CWE-327)", sig.SignedInfo.Reference.DigestMethod.Algorithm)
	}

	// 3. The reference must uniquely resolve to the root Response or single Assertion.
	refURI := strings.TrimPrefix(strings.TrimSpace(sig.SignedInfo.Reference.URI), "#")
	if refURI == "" {
		return errors.New("XMLDSig <Reference> has an empty URI: signature is not bound to any content (CWE-347)")
	}
	if refURI != resp.ID && refURI != resp.Assertion.ID {
		return fmt.Errorf("XMLDSig reference mismatch: signature references '%s', but assertion ID is '%s'", refURI, resp.Assertion.ID)
	}

	// 4. Real XMLDSig validation: exclusive canonicalisation, unique <Reference>
	//    resolution, <DigestValue> over the referenced element, and signature
	//    verification over canonicalised <SignedInfo>.
	store := &dsig.MemoryX509CertificateStore{Roots: []*x509.Certificate{cert}}
	ctx := dsig.NewDefaultValidationContext(store)
	ctx.IdAttribute = "ID"

	var refMatches []*etree.Element
	for _, el := range doc.FindElements("//*") {
		if el.SelectAttrValue("ID", "") == refURI {
			refMatches = append(refMatches, el)
		}
	}
	if len(refMatches) == 0 {
		return fmt.Errorf("XMLDSig <Reference> URI '#%s' does not resolve to any element in the document (CWE-347)", refURI)
	}
	if len(refMatches) > 1 {
		return fmt.Errorf("XML Signature Wrapping (XSW) vulnerability detected: duplicate ID '#%s' referenced in document (CWE-347)", refURI)
	}
	target := refMatches[0]
	if target != responseEl && target != assertionEl {
		return errors.New("XML Signature Wrapping (XSW) vulnerability detected: signature reference does not target root Response or primary Assertion (CWE-347)")
	}

	if _, err := ctx.Validate(target); err != nil {
		return fmt.Errorf("XMLDSig validation failed: %w", err)
	}
	return nil
}

// validateSingleSAMLStructure inspects the DOM via namespace-prefix-agnostic local
// tag names so attacker-injected prefixes (e.g. <ns0:Assertion>) or nested shadow
// assertions are caught before signature or claim evaluation (CWE-347).
func validateSingleSAMLStructure(doc *etree.Document) (*etree.Element, *etree.Element, error) {
	root := doc.Root()
	if root == nil || root.Tag != "Response" {
		return nil, nil, errors.New("XML Signature Wrapping (XSW) vulnerability detected: document root must be a SAML Response (CWE-347)")
	}
	var responses, assertions []*etree.Element
	for _, el := range doc.FindElements("//*") {
		switch el.Tag {
		case "Response":
			responses = append(responses, el)
		case "Assertion":
			assertions = append(assertions, el)
		}
	}
	if len(responses) != 1 {
		return nil, nil, errors.New("XML Signature Wrapping (XSW) vulnerability detected: multiple response elements present (CWE-347)")
	}
	if len(assertions) != 1 {
		return nil, nil, errors.New("XML Signature Wrapping (XSW) vulnerability detected: expected exactly one assertion element (CWE-347)")
	}
	assertionEl := assertions[0]
	if assertionEl.Parent() != root {
		return nil, nil, errors.New("XML Signature Wrapping (XSW) vulnerability detected: assertion is not a direct child of root Response (CWE-347)")
	}
	return root, assertionEl, nil
}

// isAcceptedHash reports whether an algorithm identifier names an RSA-SHA2
// signature or digest method. MD5 and SHA-1 are rejected outright.
func isAcceptedHash(algo string) bool {
	a := strings.ToLower(algo)
	if strings.Contains(a, "md5") || strings.Contains(a, "sha1") {
		return false
	}
	return strings.Contains(a, "sha256") || strings.Contains(a, "sha384") || strings.Contains(a, "sha512")
}

// HasIdPCertificate reports whether an IdP X.509 certificate has been loaded.
func (h *SAMLHandler) HasIdPCertificate() bool {
	return h.idpCert != nil
}

func parseSAMLTimestamp(raw string) (time.Time, error) {
	trimmed := strings.TrimSpace(raw)
	if t, err := time.Parse(time.RFC3339, trimmed); err == nil {
		return t, nil
	}
	return time.Parse(time.RFC3339Nano, trimmed)
}

func extractEmailFromSAMLAssertion(assertion rawSAMLAssertion) (email, firstName, lastName string, groups []string, attrs map[string]string) {
	attrs = make(map[string]string)
	email = strings.TrimSpace(assertion.Subject.NameID)

	for _, a := range assertion.AttributeStatement.Attributes {
		lowerName := strings.ToLower(a.Name)
		if len(a.Values) > 0 {
			attrs[lowerName] = a.Values[0]
			if strings.Contains(lowerName, "email") || strings.Contains(lowerName, "mail") {
				email = strings.TrimSpace(a.Values[0])
			} else if strings.Contains(lowerName, "firstname") || strings.Contains(lowerName, "givenname") {
				firstName = a.Values[0]
			} else if strings.Contains(lowerName, "lastname") || strings.Contains(lowerName, "surname") {
				lastName = a.Values[0]
			} else if strings.Contains(lowerName, "group") || strings.Contains(lowerName, "role") {
				groups = append(groups, a.Values...)
			}
		}
	}
	return email, firstName, lastName, groups, attrs
}

// PeekUnverifiedEmailDomain reads only the asserted email domain before cryptographic signature
// verification so legacy org-less ACS endpoints can locate the candidate workspace's IdP certificate.
func (h *SAMLHandler) PeekUnverifiedEmailDomain(xmlData []byte) string {
	var resp rawSAMLResponse
	if err := xml.NewDecoder(bytes.NewReader(xmlData)).Decode(&resp); err != nil {
		return ""
	}
	email, _, _, _, _ := extractEmailFromSAMLAssertion(resp.Assertion)
	parts := strings.Split(strings.ToLower(strings.TrimSpace(email)), "@")
	if len(parts) != 2 {
		return ""
	}
	return parts[1]
}

// ParseAssertionWithoutSignature parses SAML claims, audience, and temporal validity without cryptographic signature verification (used for sandbox diagnostic claim inspection).
func (h *SAMLHandler) ParseAssertionWithoutSignature(xmlData []byte, expectedAudience string, now time.Time) (*FederatedIdentity, error) {
	var expected []string
	if strings.TrimSpace(expectedAudience) != "" {
		expected = []string{strings.TrimSpace(expectedAudience)}
	}
	return h.parseAssertionWithoutSignatureWithAudiences(xmlData, expected, now)
}

func (h *SAMLHandler) parseAssertionWithoutSignatureWithAudiences(xmlData []byte, allowedAudiences []string, now time.Time) (*FederatedIdentity, error) {
	doc := etree.NewDocument()
	if err := doc.ReadFromBytes(xmlData); err != nil {
		return nil, fmt.Errorf("malformed SAML XML: %w", err)
	}
	if _, _, err := validateSingleSAMLStructure(doc); err != nil {
		return nil, err
	}

	var resp rawSAMLResponse
	decoder := xml.NewDecoder(bytes.NewReader(xmlData))
	if err := decoder.Decode(&resp); err != nil {
		return nil, fmt.Errorf("malformed SAML XML: %w", err)
	}

	assertion := resp.Assertion
	if assertion.Subject.NameID == "" {
		return nil, fmt.Errorf("SAML assertion missing NameID")
	}
	if strings.TrimSpace(assertion.Issuer) == "" {
		return nil, fmt.Errorf("SAML assertion missing mandatory Issuer")
	}

	// 1. Validate Audience against strict allowlist
	if len(allowedAudiences) > 0 {
		matched := false
		gotAud := strings.TrimSpace(assertion.Conditions.AudienceRestriction.Audience)
		for _, allowed := range allowedAudiences {
			if gotAud != "" && gotAud == strings.TrimSpace(allowed) {
				matched = true
				break
			}
		}
		if !matched {
			return nil, fmt.Errorf("audience mismatch: got '%s'", assertion.Conditions.AudienceRestriction.Audience)
		}
	}

	// 2. Validate Timestamps (fail closed on malformed RFC3339 timestamps, 5-minute clock skew)
	const clockSkew = 5 * time.Minute
	if strings.TrimSpace(assertion.Conditions.NotBefore) != "" {
		nb, err := parseSAMLTimestamp(assertion.Conditions.NotBefore)
		if err != nil {
			return nil, fmt.Errorf("invalid SAML NotBefore timestamp '%s': %w", assertion.Conditions.NotBefore, err)
		}
		if now.Add(clockSkew).Before(nb) {
			return nil, fmt.Errorf("assertion is not yet valid (NotBefore: %s)", assertion.Conditions.NotBefore)
		}
	}
	var notOnOrAfter time.Time
	if strings.TrimSpace(assertion.Conditions.NotOnOrAfter) == "" {
		return nil, fmt.Errorf("SAML assertion missing mandatory Conditions NotOnOrAfter")
	}
	noa, err := parseSAMLTimestamp(assertion.Conditions.NotOnOrAfter)
	if err != nil {
		return nil, fmt.Errorf("invalid SAML NotOnOrAfter timestamp '%s': %w", assertion.Conditions.NotOnOrAfter, err)
	}
	if now.Add(-clockSkew).After(noa) {
		return nil, fmt.Errorf("assertion has expired (NotOnOrAfter: %s)", assertion.Conditions.NotOnOrAfter)
	}
	notOnOrAfter = noa

	// 3. Extract attributes
	email, firstName, lastName, groups, attrs := extractEmailFromSAMLAssertion(assertion)
	assertionID := strings.TrimSpace(assertion.ID)
	if assertionID == "" {
		assertionID = strings.TrimSpace(resp.ID)
	}

	return &FederatedIdentity{
		AssertionID:  assertionID,
		Issuer:       strings.TrimSpace(assertion.Issuer),
		NotOnOrAfter: notOnOrAfter,
		ExternalID:   assertion.Subject.NameID,
		Email:        email,
		FirstName:    firstName,
		LastName:     lastName,
		Groups:       groups,
		MappedRole:   models.RoleMember,
		Provider:     ProviderTypeSAML2,
		RawClaims:    attrs,
	}, nil
}

// ParseAndVerifyAssertion parses SAML response XML, validates audience, temporal validity, and mandatory cryptographic signature.
func (h *SAMLHandler) ParseAndVerifyAssertion(xmlData []byte, expectedAudience string, now time.Time) (*FederatedIdentity, error) {
	identity, err := h.ParseAssertionWithoutSignature(xmlData, expectedAudience, now)
	if err != nil {
		return nil, err
	}

	// Cryptographic Signature Verification (IdP certificate is mandatory, Master Rule 5.1 & CWE-1390)
	if h.idpCert == nil {
		return nil, errors.New("cannot verify SAML assertion: IdP certificate is not configured (refusing unsigned authentication)")
	}
	if err := h.VerifySignature(xmlData, h.idpCert); err != nil {
		return nil, err
	}

	return identity, nil
}

// ParseAndVerifyAssertionWithCertPEM verifies a SAML response strictly against the caller-provided
// workspace IdP certificate without mutating shared handler state across concurrent tenants.
func (h *SAMLHandler) ParseAndVerifyAssertionWithCertPEM(xmlData []byte, allowedAudiences []string, certPEM string, now time.Time) (*FederatedIdentity, error) {
	cert, err := parseCertificatePEM(certPEM)
	if err != nil {
		return nil, fmt.Errorf("invalid workspace IdP certificate: %w", err)
	}
	identity, err := h.parseAssertionWithoutSignatureWithAudiences(xmlData, allowedAudiences, now)
	if err != nil {
		return nil, err
	}
	if err := h.VerifySignature(xmlData, cert); err != nil {
		return nil, err
	}
	return identity, nil
}

// IdPMetadata represents parsed Identity Provider XML metadata.
type IdPMetadata struct {
	EntityID    string
	SSOURL      string
	Certificate string
}

// ParseIdPMetadataXML extracts EntityID, SingleSignOnService HTTP-POST/Redirect URL, and X.509 Certificate from IdP metadata XML.
func ParseIdPMetadataXML(metadataXML []byte) (*IdPMetadata, error) {
	var raw struct {
		EntityID         string `xml:"entityID,attr"`
		IDPSSODescriptor struct {
			KeyDescriptor []struct {
				Use     string `xml:"use,attr"`
				KeyInfo struct {
					X509Certificate string `xml:"X509Data>X509Certificate"`
				} `xml:"KeyInfo"`
			} `xml:"KeyDescriptor"`
			SingleSignOnService []struct {
				Binding  string `xml:"Binding,attr"`
				Location string `xml:"Location,attr"`
			} `xml:"SingleSignOnService"`
		} `xml:"IDPSSODescriptor"`
	}

	if err := xml.Unmarshal(metadataXML, &raw); err != nil {
		return nil, fmt.Errorf("failed parsing IdP metadata XML: %w", err)
	}

	meta := &IdPMetadata{EntityID: raw.EntityID}
	for _, sso := range raw.IDPSSODescriptor.SingleSignOnService {
		if strings.Contains(sso.Binding, "HTTP-POST") || strings.Contains(sso.Binding, "HTTP-Redirect") {
			meta.SSOURL = sso.Location
			if strings.Contains(sso.Binding, "HTTP-POST") {
				break
			}
		}
	}

	for _, kd := range raw.IDPSSODescriptor.KeyDescriptor {
		if kd.Use == "signing" || kd.Use == "" {
			cert := strings.TrimSpace(kd.KeyInfo.X509Certificate)
			if cert != "" {
				meta.Certificate = cert
				break
			}
		}
	}

	if meta.SSOURL == "" && len(raw.IDPSSODescriptor.SingleSignOnService) > 0 {
		meta.SSOURL = raw.IDPSSODescriptor.SingleSignOnService[0].Location
	}

	return meta, nil
}

func xmlEscape(v string) string {
	var buf strings.Builder
	_ = xml.EscapeText(&buf, []byte(v))
	return buf.String()
}

// GenerateAuthnRequest constructs an RFC compliant SAML 2.0 AuthnRequest XML with proper XML attribute/text escaping.
func (h *SAMLHandler) GenerateAuthnRequest(spEntityID, acsURL, idpSSOURL string) (string, string) {
	reqID := fmt.Sprintf("_%s", strings.ReplaceAll(time.Now().UTC().Format("20060102150405.000000"), ".", ""))
	issueInstant := time.Now().UTC().Format(time.RFC3339)

	xmlStr := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<samlp:AuthnRequest xmlns:samlp="urn:oasis:names:tc:SAML:2.0:protocol"
                    xmlns:saml="urn:oasis:names:tc:SAML:2.0:assertion"
                    ID="%s"
                    Version="2.0"
                    IssueInstant="%s"
                    Destination="%s"
                    ProtocolBinding="urn:oasis:names:tc:SAML:2.0:bindings:HTTP-POST"
                    AssertionConsumerServiceURL="%s">
    <saml:Issuer>%s</saml:Issuer>
    <samlp:NameIDPolicy Format="urn:oasis:names:tc:SAML:1.1:nameid-format:emailAddress" AllowCreate="true"/>
</samlp:AuthnRequest>`,
		xmlEscape(reqID),
		xmlEscape(issueInstant),
		xmlEscape(idpSSOURL),
		xmlEscape(acsURL),
		xmlEscape(spEntityID),
	)

	return xmlStr, reqID
}
