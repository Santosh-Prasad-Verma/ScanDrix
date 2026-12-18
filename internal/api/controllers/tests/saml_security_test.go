package controllers_test

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/beevik/etree"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	dsig "github.com/russellhaering/goxmldsig"
	"github.com/scandrix/backend/internal/api/controllers"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/cache"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/pkg/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubSAMLAuthRepo struct {
	controllers.AuthRepository
	ssoConfigs     map[uuid.UUID]*models.SSOConfig
	usersByEmail   map[string]*database.UserRecord
	createdUsers   []*database.UserRecord
	domainToOrg    map[string]uuid.UUID
	refreshCreated int
}

func newStubSAMLAuthRepo() *stubSAMLAuthRepo {
	return &stubSAMLAuthRepo{
		ssoConfigs:   make(map[uuid.UUID]*models.SSOConfig),
		usersByEmail: make(map[string]*database.UserRecord),
		domainToOrg:  make(map[string]uuid.UUID),
	}
}

func (s *stubSAMLAuthRepo) GetSSOConfig(_ context.Context, wsID uuid.UUID) (*models.SSOConfig, error) {
	cfg, ok := s.ssoConfigs[wsID]
	if !ok {
		return nil, nil
	}
	return cfg, nil
}

func (s *stubSAMLAuthRepo) GetUserByEmail(_ context.Context, email string) (*database.UserRecord, error) {
	u, ok := s.usersByEmail[strings.ToLower(strings.TrimSpace(email))]
	if !ok {
		return nil, fmt.Errorf("not found")
	}
	return u, nil
}

func (s *stubSAMLAuthRepo) CreateUser(_ context.Context, email, passwordHash, role string, orgID *uuid.UUID) (*database.UserRecord, error) {
	u := &database.UserRecord{
		UUID:           uuid.New(),
		Email:          strings.ToLower(strings.TrimSpace(email)),
		Password:       passwordHash,
		Role:           role,
		Status:         "active",
		OrganizationID: orgID,
	}
	s.usersByEmail[u.Email] = u
	s.createdUsers = append(s.createdUsers, u)
	return u, nil
}

func (s *stubSAMLAuthRepo) TouchAccountActivity(_ context.Context, _ uuid.UUID, _ string) error {
	return nil
}

func (s *stubSAMLAuthRepo) CreateRefreshToken(_ context.Context, _ uuid.UUID, _ string, _ time.Time) error {
	s.refreshCreated++
	return nil
}

func (s *stubSAMLAuthRepo) FindWorkspaceIDBySSODomain(_ context.Context, domain string) (uuid.UUID, bool, error) {
	id, ok := s.domainToOrg[strings.ToLower(strings.TrimSpace(domain))]
	return id, ok, nil
}

func (s *stubSAMLAuthRepo) GetSSOConfigForProtocolLookup(_ context.Context, wsID uuid.UUID) (string, error) {
	if cfg, ok := s.ssoConfigs[wsID]; ok {
		return string(cfg.Protocol), nil
	}
	return "", nil
}

func (s *stubSAMLAuthRepo) GetOrganizationByEmailDomain(_ context.Context, _ string) (*uuid.UUID, error) {
	return nil, nil
}

func signTestSAMLResponse(t *testing.T, assertionID, issuer, email, audience string, now time.Time) (b64Resp, certPEM string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: issuer},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(24 * time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	certPEM = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))

	raw := fmt.Sprintf(`<Response xmlns="urn:oasis:names:tc:SAML:2.0:protocol" ID="_resp_%s">
  <Assertion xmlns="urn:oasis:names:tc:SAML:2.0:assertion" ID="%s">
    <Issuer>%s</Issuer>
    <Subject><NameID>%s</NameID></Subject>
    <Conditions NotBefore="%s" NotOnOrAfter="%s">
      <AudienceRestriction><Audience>%s</Audience></AudienceRestriction>
    </Conditions>
    <AttributeStatement>
      <Attribute Name="FirstName"><AttributeValue>Ada</AttributeValue></Attribute>
      <Attribute Name="LastName"><AttributeValue>Lovelace</AttributeValue></Attribute>
    </AttributeStatement>
  </Assertion>
</Response>`,
		assertionID, assertionID, issuer, email,
		now.Add(-5*time.Minute).Format(time.RFC3339),
		now.Add(15*time.Minute).Format(time.RFC3339),
		audience)

	doc := etree.NewDocument()
	require.NoError(t, doc.ReadFromString(raw))
	assertion := doc.FindElement("//Assertion")
	require.NotNil(t, assertion)

	signCtx, err := dsig.NewSigningContext(key, [][]byte{der})
	require.NoError(t, err)
	signCtx.IdAttribute = "ID"
	require.NoError(t, signCtx.SetSignatureMethod(dsig.RSASHA256SignatureMethod))
	signedAssertion, err := signCtx.SignEnveloped(assertion)
	require.NoError(t, err)
	if sigEl := signedAssertion.FindElement("./Signature"); sigEl != nil {
		for _, child := range sigEl.ChildElements() {
			if child.Tag == "KeyInfo" {
				sigEl.RemoveChild(child)
			}
		}
	}
	parent := assertion.Parent()
	parent.RemoveChild(assertion)
	parent.AddChild(signedAssertion)

	xmlOut, err := doc.WriteToString()
	require.NoError(t, err)
	return base64.StdEncoding.EncodeToString([]byte(xmlOut)), certPEM
}

func TestSAMLACSMultiTenantVerificationReplayAndIsolation(t *testing.T) {
	t.Setenv("APP_ENV", "test") // Ensure test env NEVER bypasses audience restriction anymore

	orgA := uuid.New()
	orgB := uuid.New()
	now := time.Now().UTC()
	appBase := "https://api.scandrix.dev"
	audience := appBase + "/api/v1/auth/saml/metadata"

	samlRespA, certA := signTestSAMLResponse(t, "_assert_org_a_1", "https://idp.orga.com", "ada@orga.com", audience, now)
	_, certB := signTestSAMLResponse(t, "_assert_org_b_1", "https://idp.orgb.com", "bob@orgb.com", audience, now)

	repo := newStubSAMLAuthRepo()
	repo.ssoConfigs[orgA] = &models.SSOConfig{
		WorkspaceID: orgA,
		Protocol:    models.SSOProtocolSAML,
		Active:      true,
		Domains:     []string{"orga.com"},
		Provider: models.SSOProviderConfig{
			Issuer:  "https://idp.orga.com",
			IdPCert: certA,
		},
	}
	repo.ssoConfigs[orgB] = &models.SSOConfig{
		WorkspaceID: orgB,
		Protocol:    models.SSOProtocolSAML,
		Active:      true,
		Domains:     []string{"orgb.com"},
		Provider: models.SSOProviderConfig{
			Issuer:  "https://idp.orgb.com",
			IdPCert: certB,
		},
	}
	// Existing OrgB user that must NOT be reachable via OrgA assertion
	repo.usersByEmail["bob@orgb.com"] = &database.UserRecord{
		UUID:           uuid.New(),
		Email:          "bob@orgb.com",
		Role:           "member",
		Status:         "active",
		OrganizationID: &orgB,
	}

	authSvc := auth.NewAuthenticator("saml-test-jwt-secret-key-at-least-32-bytes")
	ctrl := controllers.NewAuthController(authSvc, repo)
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	ctrl.SetCacheClient(cache.NewClientFromRedis(rdb))
	ctrl.SetAppBaseURL(appBase)
	router := ctrl.Routes()

	postSAML := func(path, b64 string) *httptest.ResponseRecorder {
		form := url.Values{}
		form.Set("SAMLResponse", b64)
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	// 1. Valid OrgA assertion against /sso/saml/callback/{orgA} provisions user into orgA
	recOK := postSAML("/sso/saml/callback/"+orgA.String(), samlRespA)
	require.Equal(t, http.StatusOK, recOK.Code, "expected 200 on first valid SAML ACS, got %s", recOK.Body.String())
	var tokResp map[string]any
	require.NoError(t, json.Unmarshal(recOK.Body.Bytes(), &tokResp))
	userMap := tokResp["user"].(map[string]any)
	assert.Equal(t, orgA.String(), userMap["workspace_id"], "JIT provisioned user MUST belong to orgA, never an orphan workspace")
	require.Len(t, repo.createdUsers, 1)
	assert.Equal(t, orgA, *repo.createdUsers[0].OrganizationID)

	// 2. Replaying the exact same Assertion ID must be rejected
	recReplay := postSAML("/sso/saml/callback/"+orgA.String(), samlRespA)
	assert.Equal(t, http.StatusUnauthorized, recReplay.Code, "replayed Assertion ID must be rejected")

	// 3. Cross-tenant: OrgA-signed assertion posted to OrgB callback must fail signature check
	recCross := postSAML("/sso/saml/callback/"+orgB.String(), samlRespA)
	assert.Equal(t, http.StatusUnauthorized, recCross.Code, "OrgA signature must fail against OrgB certificate")

	// 4. OrgA IdP asserting email from unauthorized domain (bob@orgb.com) must fail domain validation
	samlCrossEmail, certA2 := signTestSAMLResponse(t, "_assert_org_a_2", "https://idp.orga.com", "bob@orgb.com", audience, now)
	repo.ssoConfigs[orgA].Provider.IdPCert = certA2
	recCrossDomain := postSAML("/sso/saml/callback/"+orgA.String(), samlCrossEmail)
	assert.Equal(t, http.StatusForbidden, recCrossDomain.Code, "OrgA must not assert emails belonging to OrgB")

	// 5. Wrong audience must fail closed even with APP_ENV=test
	samlBadAud, certA3 := signTestSAMLResponse(t, "_assert_org_a_3", "https://idp.orga.com", "carol@orga.com", "https://evil.example/metadata", now)
	repo.ssoConfigs[orgA].Provider.IdPCert = certA3
	recBadAud := postSAML("/sso/saml/callback/"+orgA.String(), samlBadAud)
	assert.Equal(t, http.StatusUnauthorized, recBadAud.Code, "wrong audience must be rejected even when APP_ENV=test")

	// 6. /sso/check must not guess or disclose admin@<domain> accounts
	repo.usersByEmail["admin@secret-tenant.example"] = &database.UserRecord{
		UUID:           uuid.New(),
		Email:          "admin@secret-tenant.example",
		Role:           "owner",
		Status:         "active",
		OrganizationID: &orgB,
	}
	chkReq := httptest.NewRequest(http.MethodGet, "/sso/check?domain=secret-tenant.example", nil)
	chkRec := httptest.NewRecorder()
	router.ServeHTTP(chkRec, chkReq)
	require.Equal(t, http.StatusOK, chkRec.Code)
	var chkResp map[string]any
	require.NoError(t, json.Unmarshal(chkRec.Body.Bytes(), &chkResp))
	assert.Equal(t, false, chkResp["active"], "/sso/check must not probe admin@<domain>")
	assert.Nil(t, chkResp["organizationId"])

	// 7. Signed assertion with empty <Issuer> must be rejected when workspace Issuer is configured.
	samlEmptyIssuer, certA4 := signTestSAMLResponse(t, "_assert_org_a_4", "", "ada@orga.com", audience, now)
	repo.ssoConfigs[orgA].Provider.IdPCert = certA4
	recEmptyIssuer := postSAML("/sso/saml/callback/"+orgA.String(), samlEmptyIssuer)
	assert.Equal(t, http.StatusUnauthorized, recEmptyIssuer.Code, "missing SAML Issuer must be rejected when workspace Issuer is configured")

	// 8. Signed assertion carrying display-name wrapper email must be rejected by syntax validation.
	samlSmuggledEmail, certA5 := signTestSAMLResponse(t, "_assert_org_a_5", "https://idp.orga.com", "Attacker &lt;ada@orga.com&gt;", audience, now)
	repo.ssoConfigs[orgA].Provider.IdPCert = certA5
	recSmuggledEmail := postSAML("/sso/saml/callback/"+orgA.String(), samlSmuggledEmail)
	assert.Equal(t, http.StatusUnauthorized, recSmuggledEmail.Code, "malformed SAML display-name email must be rejected")

	// 9. Config missing expected IssuerID/Issuer must fail closed rather than skipping issuer check.
	orgNoIssuer := uuid.New()
	samlNoCfgIssuer, certNoCfgIssuer := signTestSAMLResponse(t, "_assert_no_cfg_issuer", "https://attacker.idp", "ada@orga.com", audience, now)
	repo.ssoConfigs[orgNoIssuer] = &models.SSOConfig{
		WorkspaceID: orgNoIssuer,
		Protocol:    models.SSOProtocolSAML,
		Active:      true,
		Domains:     []string{"orga.com"},
		Provider: models.SSOProviderConfig{
			IdPCert: certNoCfgIssuer,
		},
	}
	recNoCfgIssuer := postSAML("/sso/saml/callback/"+orgNoIssuer.String(), samlNoCfgIssuer)
	assert.Equal(t, http.StatusUnauthorized, recNoCfgIssuer.Code, "SAML ACS must fail closed when configured Issuer/IssuerID is empty")
}
