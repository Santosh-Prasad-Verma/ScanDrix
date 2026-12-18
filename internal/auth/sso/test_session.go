// Copyright (c) 2026 ScanDrix AI.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).

package sso

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

const (
	// DefaultTestSessionTTL is the maximum lifetime for an active SSO connection test (15 minutes).
	DefaultTestSessionTTL = 15 * time.Minute
)

// TestSessionStatus represents the lifecycle state of an SSO connection test.
type TestSessionStatus string

const (
	TestSessionStatusPending TestSessionStatus = "PENDING"
	TestSessionStatusSuccess TestSessionStatus = "SUCCESS"
	TestSessionStatusFailed  TestSessionStatus = "FAILED"
)

// Standard diagnostic error codes for SSO testing.
const (
	ErrCodeInvalidAssertion      = "INVALID_ASSERTION"
	ErrCodeSignatureFailed        = "SIGNATURE_VERIFICATION_FAILED"
	ErrCodeMissingEmailAttribute  = "MISSING_EMAIL_ATTRIBUTE"
	ErrCodeExpiredAssertion       = "EXPIRED_ASSERTION"
	ErrCodeAudienceMismatch       = "AUDIENCE_MISMATCH"
	ErrCodeDomainMismatch         = "DOMAIN_MISMATCH"
	ErrCodeSessionExpired         = "TEST_SESSION_EXPIRED"
	ErrCodeIdPConnectionTimeout   = "IDP_CONNECTION_TIMEOUT"
	ErrCodeInvalidOIDCIDToken     = "INVALID_OIDC_ID_TOKEN"
)

var (
	ErrTestSessionNotFound = errors.New("SSO test session not found or expired")
)

// ExtractedIdentityAttributes represents the identity claims received from the test assertion.
type ExtractedIdentityAttributes struct {
	Subject     string            `json:"subject"`
	Email       string            `json:"email"`
	DisplayName string            `json:"display_name,omitempty"`
	Issuer      string            `json:"issuer,omitempty"`
	Groups      []string          `json:"groups,omitempty"`
	RawClaims   map[string]string `json:"raw_claims,omitempty"`
}

// SSOTestConfig holds server-only verification parameters for an SSO test session.
// Never serialized to API responses so client secrets stay strictly server-side.
type SSOTestConfig struct {
	IdPCertPEM     string
	ExpectedIssuer string
	OIDCIssuer     string
	ClientID       string
	ClientSecret   string
	TokenURL       string
	JWKSURI        string
	RedirectURI    string
	PKCEVerifier   string
	Nonce          string
}

// SSOTestSession stores the state and diagnostics of an isolated connection test.
type SSOTestSession struct {
	SessionID         string                       `json:"session_id"`
	WorkspaceID       uuid.UUID                    `json:"workspace_id"`
	ProviderType      SSOProviderType              `json:"provider_type"`
	Status            TestSessionStatus            `json:"status"`
	ConfigFingerprint string                       `json:"config_fingerprint"`
	Domains           []string                     `json:"domains"`
	CreatedBy         string                       `json:"created_by,omitempty"`
	CreatedAt         time.Time                    `json:"created_at"`
	ExpiresAt         time.Time                    `json:"expires_at"`
	TestedAt          *time.Time                   `json:"tested_at,omitempty"`
	Attributes        *ExtractedIdentityAttributes `json:"attributes,omitempty"`
	FailureCode       string                       `json:"failure_code,omitempty"`
	FailureMessage    string                       `json:"failure_message,omitempty"`
	PKCEChallenge     string                       `json:"pkce_challenge,omitempty"`
	Nonce             string                       `json:"nonce,omitempty"`
	verifyCfg         SSOTestConfig                `json:"-"`
}

type persistedTestSession struct {
	Session   *SSOTestSession `json:"session"`
	VerifyCfg SSOTestConfig   `json:"verify_cfg"`
}

// SSOTestSessionWorkbench provides an isolated testing sandbox for validating IdP connections.
type SSOTestSessionWorkbench struct {
	mu          sync.RWMutex
	sessions    map[string]*SSOTestSession // sessionID -> session
	rdb         *redis.Client
	samlHandler *SAMLHandler
	oidcHandler *OIDCHandler
	ttl         time.Duration
}

func ssoTestSessionRedisKey(sessionID string) string {
	return "sso:test_session:" + sessionID
}

// AttachRedis attaches Redis persistence so SSO test sessions survive API pod hops and restarts.
func (w *SSOTestSessionWorkbench) AttachRedis(rdb *redis.Client) {
	if w == nil || rdb == nil {
		return
	}
	w.mu.Lock()
	w.rdb = rdb
	w.mu.Unlock()
}

func (w *SSOTestSessionWorkbench) persistSession(ctx context.Context, sess *SSOTestSession) {
	if w == nil || sess == nil {
		return
	}
	w.mu.RLock()
	rdb := w.rdb
	w.mu.RUnlock()
	if rdb == nil {
		return
	}
	ttl := time.Until(sess.ExpiresAt)
	if ttl <= 0 {
		return
	}
	payload, err := json.Marshal(persistedTestSession{
		Session:   sess,
		VerifyCfg: sess.verifyCfg,
	})
	if err != nil {
		return
	}
	pCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	_ = rdb.Set(pCtx, ssoTestSessionRedisKey(sess.SessionID), payload, ttl).Err()
}

func (w *SSOTestSessionWorkbench) loadSessionLocked(ctx context.Context, sessionID string) (*SSOTestSession, bool) {
	if sess, ok := w.sessions[sessionID]; ok && sess != nil {
		return sess, true
	}
	if w.rdb == nil {
		return nil, false
	}
	gCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	raw, err := w.rdb.Get(gCtx, ssoTestSessionRedisKey(sessionID)).Bytes()
	cancel()
	if err != nil {
		return nil, false
	}
	var env persistedTestSession
	if err := json.Unmarshal(raw, &env); err != nil || env.Session == nil {
		return nil, false
	}
	env.Session.verifyCfg = env.VerifyCfg
	w.sessions[sessionID] = env.Session
	return env.Session, true
}

// NewSSOTestSessionWorkbench initializes the SSO test session manager.
func NewSSOTestSessionWorkbench(saml *SAMLHandler, oidc *OIDCHandler) *SSOTestSessionWorkbench {
	return &SSOTestSessionWorkbench{
		sessions:    make(map[string]*SSOTestSession),
		samlHandler: saml,
		oidcHandler: oidc,
		ttl:         DefaultTestSessionTTL,
	}
}

// SetOIDCHandler attaches an OIDCHandler (used e.g. to configure an isolated HTTP client in tests).
func (w *SSOTestSessionWorkbench) SetOIDCHandler(oidc *OIDCHandler) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.oidcHandler = oidc
}

// BuildConfigFingerprint generates a reproducible SHA-256 fingerprint of the SSO config under test.
func BuildConfigFingerprint(providerType SSOProviderType, endpoint string, domains []string) string {
	h := sha256.New()
	h.Write([]byte(string(providerType)))
	h.Write([]byte(strings.ToLower(strings.TrimSpace(endpoint))))
	for _, d := range domains {
		h.Write([]byte(NormalizeDomain(d)))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// CreateSession initiates a new isolated test session.
func (w *SSOTestSessionWorkbench) CreateSession(
	ctx context.Context,
	wsID uuid.UUID,
	providerType SSOProviderType,
	endpoint string,
	domains []string,
	createdBy string,
) (*SSOTestSession, error) {
	tokenBytes := make([]byte, 16)
	if _, err := rand.Read(tokenBytes); err != nil {
		return nil, fmt.Errorf("failed generating test session id: %w", err)
	}
	sessionID := hex.EncodeToString(tokenBytes)

	now := time.Now().UTC()
	normalizedDomains := make([]string, len(domains))
	for i, d := range domains {
		normalizedDomains[i] = NormalizeDomain(d)
	}

	session := &SSOTestSession{
		SessionID:         sessionID,
		WorkspaceID:       wsID,
		ProviderType:      providerType,
		Status:            TestSessionStatusPending,
		ConfigFingerprint: BuildConfigFingerprint(providerType, endpoint, normalizedDomains),
		Domains:           normalizedDomains,
		CreatedBy:         createdBy,
		CreatedAt:         now,
		ExpiresAt:         now.Add(w.ttl),
	}

	w.mu.Lock()
	if len(w.sessions) >= 2048 {
		for id, s := range w.sessions {
			if s == nil || now.After(s.ExpiresAt) {
				delete(w.sessions, id)
			}
		}
	}
	w.sessions[sessionID] = session
	w.mu.Unlock()

	w.persistSession(ctx, session)
	return session, nil
}

// CreateSessionWithConfig generates an isolated test session bound to server-side SAML/OIDC verification parameters.
func (w *SSOTestSessionWorkbench) CreateSessionWithConfig(
	ctx context.Context,
	wsID uuid.UUID,
	providerType SSOProviderType,
	endpoint string,
	domains []string,
	createdBy string,
	cfg SSOTestConfig,
) (*SSOTestSession, error) {
	sess, err := w.CreateSession(ctx, wsID, providerType, endpoint, domains, createdBy)
	if err != nil {
		return nil, err
	}
	if providerType == ProviderTypeOIDC {
		if strings.TrimSpace(cfg.PKCEVerifier) == "" {
			vb := make([]byte, 32)
			_, _ = rand.Read(vb)
			cfg.PKCEVerifier = base64.RawURLEncoding.EncodeToString(vb)
		}
		if strings.TrimSpace(cfg.Nonce) == "" {
			nb := make([]byte, 16)
			_, _ = rand.Read(nb)
			cfg.Nonce = base64.RawURLEncoding.EncodeToString(nb)
		}
		sum := sha256.Sum256([]byte(cfg.PKCEVerifier))
		w.mu.Lock()
		sess.PKCEChallenge = base64.RawURLEncoding.EncodeToString(sum[:])
		sess.Nonce = cfg.Nonce
		sess.verifyCfg = cfg
		w.mu.Unlock()
		w.persistSession(ctx, sess)
		return sess, nil
	}
	w.mu.Lock()
	sess.verifyCfg = cfg
	w.mu.Unlock()
	w.persistSession(ctx, sess)
	return sess, nil
}

// GetSession retrieves an active test session, returning ErrTestSessionNotFound if missing or expired.
func (w *SSOTestSessionWorkbench) GetSession(ctx context.Context, sessionID string) (*SSOTestSession, error) {
	w.mu.Lock()
	session, exists := w.loadSessionLocked(ctx, sessionID)
	w.mu.Unlock()

	if !exists || session == nil {
		return nil, ErrTestSessionNotFound
	}

	if time.Now().UTC().After(session.ExpiresAt) {
		return nil, ErrTestSessionNotFound
	}

	return session, nil
}

// ValidateSAMLAssertion evaluates an incoming SAML response within the test sandbox.
// Security (SEC-009): Always enforces cryptographic XMLDSig signature verification;
// unsigned SAML test evaluation is rejected fail-closed.
func (w *SSOTestSessionWorkbench) ValidateSAMLAssertion(
	ctx context.Context,
	sessionID string,
	samlXML []byte,
	expectedAudience string,
) (*SSOTestSession, error) {
	w.mu.Lock()
	session, exists := w.loadSessionLocked(ctx, sessionID)
	if !exists || session == nil || time.Now().UTC().After(session.ExpiresAt) {
		w.mu.Unlock()
		return nil, ErrTestSessionNotFound
	}
	defer func() {
		w.mu.Unlock()
		w.persistSession(ctx, session)
	}()

	now := time.Now().UTC()
	session.TestedAt = &now

	if w.samlHandler == nil {
		session.Status = TestSessionStatusFailed
		session.FailureCode = ErrCodeInvalidAssertion
		session.FailureMessage = "SAML handler is not configured on the test workbench"
		return session, nil
	}

	var identity *FederatedIdentity
	var err error
	if certPEM := strings.TrimSpace(session.verifyCfg.IdPCertPEM); certPEM != "" {
		identity, err = w.samlHandler.ParseAndVerifyAssertionWithCertPEM(samlXML, []string{expectedAudience}, certPEM, now)
	} else if w.samlHandler.HasIdPCertificate() {
		identity, err = w.samlHandler.ParseAndVerifyAssertion(samlXML, expectedAudience, now)
	} else {
		session.Status = TestSessionStatusFailed
		session.FailureCode = ErrCodeSignatureFailed
		session.FailureMessage = "SAML IdP X.509 certificate is required to validate test assertion"
		return session, nil
	}

	if err != nil {
		session.Status = TestSessionStatusFailed
		errStr := strings.ToLower(err.Error())
		switch {
		case strings.Contains(errStr, "malformed") || strings.Contains(errStr, "missing nameid") || strings.Contains(errStr, "missing mandatory"):
			session.FailureCode = ErrCodeInvalidAssertion
		case strings.Contains(errStr, "expired") || strings.Contains(errStr, "not yet valid"):
			session.FailureCode = ErrCodeExpiredAssertion
		case strings.Contains(errStr, "audience mismatch"):
			session.FailureCode = ErrCodeAudienceMismatch
		default:
			session.FailureCode = ErrCodeSignatureFailed
		}
		session.FailureMessage = fmt.Sprintf("SAML verification failed: %s", err.Error())
		return session, nil
	}

	if expectedIssuer := strings.TrimSpace(session.verifyCfg.ExpectedIssuer); expectedIssuer != "" {
		if !strings.EqualFold(strings.TrimSpace(identity.Issuer), expectedIssuer) {
			session.Status = TestSessionStatusFailed
			session.FailureCode = ErrCodeInvalidAssertion
			session.FailureMessage = fmt.Sprintf("SAML assertion issuer %q does not match expected issuer %q", identity.Issuer, expectedIssuer)
			return session, nil
		}
	}

	if identity == nil || identity.Email == "" || !strings.Contains(identity.Email, "@") {
		session.Status = TestSessionStatusFailed
		session.FailureCode = ErrCodeMissingEmailAttribute
		session.FailureMessage = "IdP SAML assertion did not contain a valid email address attribute (checked email, emailAddress, NameID)"
		return session, nil
	}

	// Validate allowed domain boundaries if configured
	if !emailMatchesSessionDomains(identity.Email, session.Domains) {
		session.Status = TestSessionStatusFailed
		session.FailureCode = ErrCodeDomainMismatch
		session.FailureMessage = fmt.Sprintf("User identity domain %q does not match configured test domains (%s)", identity.Email, strings.Join(session.Domains, ", "))
		return session, nil
	}

	displayName := strings.TrimSpace(identity.FirstName + " " + identity.LastName)
	if displayName == "" {
		displayName = identity.Email
	}

	session.Status = TestSessionStatusSuccess
	session.FailureCode = ""
	session.FailureMessage = ""
	session.Attributes = &ExtractedIdentityAttributes{
		Subject:     identity.ExternalID,
		Email:       identity.Email,
		DisplayName: displayName,
		Issuer:      identity.Issuer,
		Groups:      identity.Groups,
		RawClaims:   identity.RawClaims,
	}

	return session, nil
}

func emailMatchesSessionDomains(email string, domains []string) bool {
	if len(domains) == 0 {
		return true
	}
	userDomain := ""
	if atIdx := strings.LastIndex(email, "@"); atIdx != -1 {
		userDomain = NormalizeDomain(email[atIdx+1:])
	}
	for _, d := range domains {
		normD := NormalizeDomain(d)
		if normD != "" && (userDomain == normD || strings.HasSuffix(userDomain, "."+normD)) {
			return true
		}
	}
	return false
}

// MarkFailed manually registers a test failure with diagnostics.
func (w *SSOTestSessionWorkbench) MarkFailed(sessionID string, code, message string) (*SSOTestSession, error) {
	w.mu.Lock()
	session, exists := w.loadSessionLocked(context.Background(), sessionID)
	if !exists || session == nil || time.Now().UTC().After(session.ExpiresAt) {
		w.mu.Unlock()
		return nil, ErrTestSessionNotFound
	}

	now := time.Now().UTC()
	session.TestedAt = &now
	session.Status = TestSessionStatusFailed
	session.FailureCode = code
	session.FailureMessage = message
	w.mu.Unlock()

	w.persistSession(context.Background(), session)
	return session, nil
}

// VerifyOIDCCallback exchanges an OIDC authorization code for an ID token, cryptographically validates
// the JWT signature (via JWKS / static key) and standard claims (iss, aud, exp, nonce, email domain), and records results.
// Security (SEC-009): Replaces the previous ?code= presence mock-pass.
func (w *SSOTestSessionWorkbench) VerifyOIDCCallback(ctx context.Context, sessionID, code, errCode, errMsg string) (*SSOTestSession, error) {
	w.mu.Lock()
	session, exists := w.loadSessionLocked(ctx, sessionID)
	if !exists || session == nil || time.Now().UTC().After(session.ExpiresAt) {
		w.mu.Unlock()
		return nil, ErrTestSessionNotFound
	}
	if session.ProviderType != ProviderTypeOIDC {
		w.mu.Unlock()
		return nil, fmt.Errorf("test session %s is not an OIDC session", sessionID)
	}
	cfg := session.verifyCfg
	domains := append([]string(nil), session.Domains...)
	w.mu.Unlock()

	failSession := func(failCode, failMessage string) *SSOTestSession {
		w.mu.Lock()
		now := time.Now().UTC()
		session.TestedAt = &now
		session.Status = TestSessionStatusFailed
		session.FailureCode = failCode
		session.FailureMessage = failMessage
		w.mu.Unlock()
		w.persistSession(ctx, session)
		return session
	}

	if strings.TrimSpace(errCode) != "" || strings.TrimSpace(code) == "" {
		fc := ErrCodeInvalidOIDCIDToken
		if strings.TrimSpace(errCode) != "" {
			fc = strings.ToUpper(strings.TrimSpace(errCode))
		}
		fm := strings.TrimSpace(errMsg)
		if fm == "" {
			fm = "OIDC provider did not return an authorization code"
		}
		return failSession(fc, fm), nil
	}

	if strings.TrimSpace(cfg.TokenURL) == "" || strings.TrimSpace(cfg.ClientID) == "" || strings.TrimSpace(cfg.OIDCIssuer) == "" {
		return failSession(ErrCodeInvalidOIDCIDToken, "OIDC issuer, clientId, and tokenUrl must be configured to validate callback"), nil
	}

	handler := NewOIDCHandler()
	if w.oidcHandler != nil {
		if w.oidcHandler.httpClient != nil {
			handler.SetHTTPClient(w.oidcHandler.httpClient)
		}
		if key := w.oidcHandler.currentSigningKey(); key != nil {
			handler.SetSigningKey(key)
		}
	}

	tokResp, err := handler.ExchangeAuthorizationCode(ctx, cfg.TokenURL, cfg.ClientID, cfg.ClientSecret, cfg.RedirectURI, code, cfg.PKCEVerifier)
	if err != nil {
		return failSession(ErrCodeInvalidOIDCIDToken, err.Error()), nil
	}

	jwksURI := strings.TrimSpace(cfg.JWKSURI)
	if jwksURI == "" && strings.TrimSpace(cfg.OIDCIssuer) != "" {
		if meta, dErr := handler.DiscoverProvider(ctx, cfg.OIDCIssuer); dErr == nil && meta != nil {
			jwksURI = strings.TrimSpace(meta.JwksURI)
		}
	}
	if jwksURI != "" {
		if jErr := handler.FetchAndCacheJWKS(ctx, jwksURI); jErr != nil && handler.currentSigningKey() == nil {
			return failSession(ErrCodeSignatureFailed, fmt.Sprintf("failed fetching OIDC JWKS: %v", jErr)), nil
		}
	}

	identity, err := handler.ParseAndVerifyIDToken(ctx, tokResp.IDToken, cfg.OIDCIssuer, cfg.ClientID, time.Now().UTC())
	if err != nil {
		fc := ErrCodeInvalidOIDCIDToken
		if strings.Contains(strings.ToLower(err.Error()), "expired") {
			fc = ErrCodeExpiredAssertion
		} else if strings.Contains(strings.ToLower(err.Error()), "signature") || errors.Is(err, ErrUnsignedToken) || errors.Is(err, ErrAlgorithmNone) || errors.Is(err, ErrAlgorithmMismatch) {
			fc = ErrCodeSignatureFailed
		}
		return failSession(fc, fmt.Sprintf("OIDC ID token verification failed: %v", err)), nil
	}

	if cfg.Nonce != "" {
		gotNonce := ""
		if identity.RawClaims != nil {
			gotNonce = identity.RawClaims["nonce"]
		}
		if subtle.ConstantTimeCompare([]byte(gotNonce), []byte(cfg.Nonce)) != 1 {
			return failSession(ErrCodeInvalidOIDCIDToken, "OIDC ID token nonce mismatch"), nil
		}
	}

	if !emailMatchesSessionDomains(identity.Email, domains) {
		return failSession(ErrCodeDomainMismatch, fmt.Sprintf("User identity email %q does not match configured test domains (%s)", identity.Email, strings.Join(domains, ", "))), nil
	}

	displayName := strings.TrimSpace(identity.FirstName + " " + identity.LastName)
	if displayName == "" {
		displayName = identity.Email
	}

	w.mu.Lock()
	now := time.Now().UTC()
	session.TestedAt = &now
	session.Status = TestSessionStatusSuccess
	session.FailureCode = ""
	session.FailureMessage = ""
	session.Attributes = &ExtractedIdentityAttributes{
		Subject:     identity.ExternalID,
		Email:       identity.Email,
		DisplayName: displayName,
		Issuer:      identity.RawClaims["iss"],
		Groups:      identity.Groups,
		RawClaims:   identity.RawClaims,
	}
	w.mu.Unlock()
	w.persistSession(ctx, session)
	return session, nil
}

// CleanupExpired purges test sessions that have exceeded their TTL.
func (w *SSOTestSessionWorkbench) CleanupExpired() int {
	w.mu.Lock()
	defer w.mu.Unlock()

	now := time.Now().UTC()
	purged := 0
	for id, s := range w.sessions {
		if now.After(s.ExpiresAt) {
			delete(w.sessions, id)
			purged++
		}
	}
	return purged
}
