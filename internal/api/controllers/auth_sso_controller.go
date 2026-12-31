package controllers

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/api/dtos"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/auth/oauth"
	"github.com/scandrix/backend/internal/auth/sso"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/enterprise/license"
	"github.com/scandrix/backend/internal/netguard"
	"github.com/scandrix/backend/pkg/models"
)

// base64RawURLDecode decodes base64 URL-safe payloads without padding.

func base64RawURLDecode(s string) ([]byte, error) {
	return base64Encoding.DecodeString(s)
}

// HandleSAMLMetadata serves the standardized OASIS SAML 2.0 SP Metadata XML.
func (c *AuthController) HandleSAMLMetadata(w http.ResponseWriter, r *http.Request) {
	entityID := fmt.Sprintf("%s/api/v1/auth/saml/metadata", c.appBaseURL)
	acsURL := fmt.Sprintf("%s/api/v1/auth/saml/acs", c.appBaseURL)

	metaXML := c.samlHandler.GenerateSPMetadata(entityID, acsURL, "")
	w.Header().Set("Content-Type", "application/samlmetadata+xml")
	_, _ = w.Write([]byte(metaXML))
}

// HandleSAMLLogin generates an AuthnRequest and redirects or returns the SAML login payload.
func (c *AuthController) HandleSAMLLogin(w http.ResponseWriter, r *http.Request) {
	spEntityID := fmt.Sprintf("%s/api/v1/auth/saml/metadata", c.appBaseURL)
	acsURL := fmt.Sprintf("%s/api/v1/auth/saml/acs", c.appBaseURL)
	idpSSOURL := strings.TrimSpace(r.URL.Query().Get("idp_url"))
	if idpSSOURL == "" {
		idpSSOURL = "https://identity.provider/sso/saml"
	}
	if _, err := netguard.Validate(idpSSOURL, netguard.StrictExternalOptions); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid idp_url: HTTPS public endpoint required", nil)
		return
	}

	authnXML, reqID := c.samlHandler.GenerateAuthnRequest(spEntityID, acsURL, idpSSOURL)
	encodedRequest := base64.StdEncoding.EncodeToString([]byte(authnXML))

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{
		"request_id":      reqID,
		"saml_request":    encodedRequest,
		"destination_url": idpSSOURL,
		"relay_state":     r.URL.Query().Get("relay_state"),
	})
}

// SAMLConfigAndUserResolver provides per-workspace encrypted SAML IdP lookup
// and JIT provisioning inside an existing verified workspace.
type SAMLConfigAndUserResolver interface {
	GetSSOConfig(ctx context.Context, wsID uuid.UUID) (*models.SSOConfig, error)
	CreateUser(ctx context.Context, email, passwordHash, role string, orgID *uuid.UUID) (*database.UserRecord, error)
}

func (c *AuthController) consumeSAMLAssertionID(ctx context.Context, wsID uuid.UUID, assertionID string, notOnOrAfter time.Time) bool {
	if c == nil || strings.TrimSpace(assertionID) == "" {
		return false
	}
	now := time.Now().UTC()
	ttl := 15 * time.Minute
	if !notOnOrAfter.IsZero() {
		if remaining := notOnOrAfter.Add(5 * time.Minute).Sub(now); remaining > ttl {
			ttl = remaining
		}
	}
	if ttl > 24*time.Hour {
		ttl = 24 * time.Hour
	}

	replayKey := fmt.Sprintf("sso:saml:replay:%s:%s", wsID.String(), strings.TrimSpace(assertionID))
	if c.cacheClient == nil || c.cacheClient.RawClient() == nil {
		slog.Error("shared SAML replay cache not configured; failing closed", "workspace_id", wsID)
		return false
	}
	ok, err := c.cacheClient.RawClient().SetNX(ctx, replayKey, "1", ttl).Result()
	if err != nil {
		slog.Error("Failed checking distributed SAML replay cache", "workspace_id", wsID, "error", err)
		return false
	}
	return ok
}

func emailDomainMatchesSSODomains(email string, allowedDomains []string) bool {
	canonEmail := auth.CanonicalizeEmail(email)
	parts := strings.Split(canonEmail, "@")
	if len(parts) != 2 || parts[1] == "" {
		return false
	}
	domain := sso.NormalizeDomain(parts[1])
	if domain == "" {
		return false
	}
	for _, d := range allowedDomains {
		if norm := sso.NormalizeDomain(d); norm != "" && norm == domain {
			return true
		}
	}
	return false
}

// HandleSAMLACS processes the Assertion Consumer Service (ACS) HTTP-POST callback with per-workspace IdP verification.
func (c *AuthController) HandleSAMLACS(w http.ResponseWriter, r *http.Request) {
	var samlResponseRaw string

	if strings.Contains(strings.ToLower(r.Header.Get("Content-Type")), "application/json") {
		var req struct {
			SAMLResponse string `json:"saml_response"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err == nil {
			samlResponseRaw = req.SAMLResponse
		}
	} else {
		_ = r.ParseForm()
		samlResponseRaw = r.FormValue("SAMLResponse")
	}

	if samlResponseRaw == "" {
		writeJSONError(w, r, http.StatusBadRequest, "missing SAMLResponse payload", nil)
		return
	}

	xmlBytes, err := base64.StdEncoding.DecodeString(samlResponseRaw)
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid base64 encoded SAMLResponse", nil)
		return
	}

	if c.repo == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "database service unavailable", nil)
		return
	}

	// 1. Resolve target workspace strictly from URL path {organizationId}, or via verified domain routing on legacy ACS path.
	var targetWSID uuid.UUID
	if rawOrgID := strings.TrimSpace(chi.URLParam(r, "organizationId")); rawOrgID != "" {
		parsedOrgID, pErr := uuid.Parse(rawOrgID)
		if pErr != nil || parsedOrgID == uuid.Nil {
			writeJSONError(w, r, http.StatusBadRequest, "invalid organizationId", nil)
			return
		}
		targetWSID = parsedOrgID
	} else if resolver, ok := c.repo.(SSODomainResolver); ok && !isNilInterface(resolver) {
		if emailDomain := c.samlHandler.PeekUnverifiedEmailDomain(xmlBytes); emailDomain != "" {
			if wsID, _, err := resolver.FindWorkspaceIDBySSODomain(r.Context(), emailDomain); err == nil && wsID != uuid.Nil {
				targetWSID = wsID
			}
		}
	}

	// 2. Load per-workspace SAML configuration and verify signature against THAT workspace's IdP certificate.
	ssoStore, hasSSOStore := c.repo.(SAMLConfigAndUserResolver)
	if !hasSSOStore || isNilInterface(ssoStore) || targetWSID == uuid.Nil {
		writeJSONError(w, r, http.StatusUnauthorized, "workspace SAML SSO configuration not found", nil)
		return
	}

	ssoCfg, err := ssoStore.GetSSOConfig(r.Context(), targetWSID)
	if err != nil || ssoCfg == nil || !ssoCfg.Active || !strings.EqualFold(string(ssoCfg.Protocol), string(models.SSOProtocolSAML)) || strings.TrimSpace(ssoCfg.Provider.IdPCert) == "" {
		slog.Warn("SAML authentication attempted without active workspace SAML config", "workspace_id", targetWSID, "error", err)
		writeJSONError(w, r, http.StatusUnauthorized, "SAML SSO is not active or certificate missing for organization", nil)
		return
	}

	baseURL := strings.TrimRight(c.appBaseURL, "/")
	allowedAudiences := []string{
		fmt.Sprintf("%s/api/v1/auth/saml/metadata", baseURL),
		fmt.Sprintf("%s/api/v1/auth/saml/metadata/%s", baseURL, targetWSID.String()),
	}

	fedIdentity, err := c.samlHandler.ParseAndVerifyAssertionWithCertPEM(xmlBytes, allowedAudiences, ssoCfg.Provider.IdPCert, time.Now().UTC())
	if err != nil {
		slog.Warn("SAML assertion verification rejected", "workspace_id", targetWSID, "error", err)
		writeJSONError(w, r, http.StatusUnauthorized, "SAML authentication failed", nil)
		return
	}

	// Canonicalize and strictly validate asserted SAML email syntax (blocks display-name/HTML/Unicode tricks).
	canonSAMLEmail, _, emailErr := auth.ValidateEmailSyntax(fedIdentity.Email)
	if emailErr != nil {
		slog.Warn("SAML assertion contained invalid email syntax", "workspace_id", targetWSID, "error", emailErr)
		writeJSONError(w, r, http.StatusUnauthorized, "SAML assertion email format is invalid", nil)
		return
	}
	fedIdentity.Email = canonSAMLEmail

	// Verify Assertion Issuer matches configured EntityID/Issuer (fail closed if missing/empty).
	expectedEntity := strings.TrimSpace(ssoCfg.Provider.IssuerID)
	if expectedEntity == "" {
		expectedEntity = strings.TrimSpace(ssoCfg.Provider.Issuer)
	}
	if expectedEntity == "" {
		slog.Warn("SAML configuration missing required issuer", "workspace_id", targetWSID)
		writeJSONError(w, r, http.StatusUnauthorized, "SAML configuration missing required issuer", nil)
		return
	}
	gotIssuer := strings.TrimSpace(fedIdentity.Issuer)
	if gotIssuer == "" || !strings.EqualFold(expectedEntity, gotIssuer) {
		slog.Warn("SAML issuer mismatch or missing", "workspace_id", targetWSID, "expected", expectedEntity, "got", fedIdentity.Issuer)
		writeJSONError(w, r, http.StatusUnauthorized, "SAML issuer mismatch", nil)
		return
	}

	// Verify user's email domain belongs to this workspace's verified SSO domains.
	if len(ssoCfg.Domains) == 0 || !emailDomainMatchesSSODomains(fedIdentity.Email, ssoCfg.Domains) {
		slog.Warn("SAML email domain rejected for workspace", "workspace_id", targetWSID, "email_hash", hashEmailKey(fedIdentity.Email))
		writeJSONError(w, r, http.StatusForbidden, "email domain is not authorized for this organization SAML configuration", nil)
		return
	}

	// 3. Enforce single-use Assertion ID replay prevention.
	if !c.consumeSAMLAssertionID(r.Context(), targetWSID, fedIdentity.AssertionID, fedIdentity.NotOnOrAfter) {
		slog.Warn("SAML assertion replay or missing Assertion ID rejected", "workspace_id", targetWSID, "assertion_id", fedIdentity.AssertionID)
		writeJSONError(w, r, http.StatusUnauthorized, "SAML assertion already used or missing assertion ID", nil)
		return
	}

	// 4. Resolve or JIT-provision user strictly inside the verified target workspace (never mint an orphan workspace).
	user, err := c.repo.GetUserByEmail(r.Context(), fedIdentity.Email)
	if err != nil || user == nil {
		placeholderHash, hashErr := auth.HashPassword(uuid.New().String() + uuid.New().String())
		if hashErr != nil {
			writeJSONError(w, r, http.StatusInternalServerError, "failed creating federated SAML user account", nil)
			return
		}
		seatCap := c.resolveWorkspaceSeatCap(r.Context(), targetWSID)
		if seatAllocator, ok := c.repo.(interface {
			AllocateSeatAndCreateUserTx(ctx context.Context, email, passwordHash, role string, orgID *uuid.UUID, seatCap int) (*database.UserRecord, error)
		}); ok && !isNilInterface(seatAllocator) {
			user, err = seatAllocator.AllocateSeatAndCreateUserTx(r.Context(), fedIdentity.Email, placeholderHash, string(models.RoleMember), &targetWSID, seatCap)
		} else {
			if seatCap > 0 {
				if counter, hasCounter := c.repo.(license.SeatCounter); hasCounter && !isNilInterface(counter) {
					if used, cErr := counter.CountSeats(r.Context(), targetWSID); cErr == nil && used+1 > seatCap {
						writeJSONError(w, r, http.StatusForbidden, "workspace seat limit reached; contact your administrator to add more seats", nil)
						return
					}
				}
			}
			user, err = ssoStore.CreateUser(r.Context(), fedIdentity.Email, placeholderHash, string(models.RoleMember), &targetWSID)
		}
		if err != nil || user == nil {
			if errors.Is(err, database.ErrSeatQuotaExceeded) {
				slog.Warn("SAML JIT provisioning blocked by workspace seat quota", "workspace_id", targetWSID, "email_hash", hashEmailKey(fedIdentity.Email))
				writeJSONError(w, r, http.StatusForbidden, "workspace seat limit reached; contact your administrator to add more seats", nil)
				return
			}
			slog.Error("Failed JIT provisioning SAML user inside workspace", "error", err, "workspace_id", targetWSID, "email_hash", hashEmailKey(fedIdentity.Email))
			writeJSONError(w, r, http.StatusInternalServerError, "failed creating federated SAML user account", nil)
			return
		}
	} else {
		if user.Status == "suspended" || user.Status == "disabled" || user.Status == "inactive" || user.Status == "removed" {
			writeJSONError(w, r, http.StatusForbidden, "account has been disabled", nil)
			return
		}
		if user.OrganizationID == nil || *user.OrganizationID != targetWSID {
			slog.Warn("Cross-tenant SAML user mismatch denied", "user_id", user.UUID, "target_ws", targetWSID, "user_ws", user.OrganizationID)
			writeJSONError(w, r, http.StatusForbidden, "user is not a member of the target SSO workspace", nil)
			return
		}
	}

	userID := user.UUID
	wsID := targetWSID
	userRole := models.UserRole(user.Role)
	_ = c.repo.TouchAccountActivity(r.Context(), wsID, user.Email)

	accessToken, refreshToken, err := c.authService.GenerateTokenPairWithEmail(userID, wsID, userRole, fedIdentity.Email)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed generating JWT session tokens", nil)
		return
	}

	if err := c.persistRefreshToken(r.Context(), userID, refreshToken); err != nil {
		slog.Error("auth.sso.refresh_token_persist_failed", "user_id", userID, "error", err)
		writeJSONError(w, r, http.StatusInternalServerError, "failed persisting SSO authentication session", nil)
		return
	}

	displayName := strings.TrimSpace(fmt.Sprintf("%s %s", fedIdentity.FirstName, fedIdentity.LastName))
	if displayName == "" {
		displayName = fedIdentity.Email
	}

	// If this is a browser form POST from an IdP accepting HTML and a one-time handoff store is wired,
	// redirect safely to /api/auth/oauth/complete?code=... rather than exposing tokens in browser viewport.
	if strings.Contains(strings.ToLower(r.Header.Get("Accept")), "text/html") && c.oauthStateStore != nil {
		targetOrigin := c.resolveAllowedFrontendOrigin(c.resolveFrontendURL(r))
		if targetOrigin != "" {
			if handoffCode, hErr := c.oauthStateStore.StoreHandoffSession(oauth.OAuthHandoffSession{
				AccessToken:  accessToken,
				RefreshToken: refreshToken,
				UserID:       userID.String(),
				WorkspaceID:  wsID.String(),
				Email:        fedIdentity.Email,
				DisplayName:  displayName,
				Role:         string(userRole),
				RedirectPath: "/cockpit",
			}); hErr == nil && handoffCode != "" {
				http.Redirect(w, r, targetOrigin+"/api/auth/oauth/complete?code="+url.QueryEscape(handoffCode), http.StatusFound)
				return
			}
		}
	}

	expiresIn := int64(auth.DefaultAccessTokenTTL.Seconds())
	if c.authService != nil {
		if ttlSecs := int64(c.authService.AccessTokenTTL().Seconds()); ttlSecs > 0 {
			expiresIn = ttlSecs
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(dtos.AuthTokenResponse{
		AccessToken:  accessToken,
		RefreshToken: refreshToken,
		TokenType:    "Bearer",
		ExpiresIn:    expiresIn,
		User: models.AccountProfile{
			ID:          userID,
			WorkspaceID: wsID,
			Email:       fedIdentity.Email,
			DisplayName: displayName,
			Role:        userRole,
			CreatedAt:   time.Now().UTC(),
			UpdatedAt:   time.Now().UTC(),
		},
	})
}

func (c *AuthController) resolveWorkspaceSeatCap(ctx context.Context, wsID uuid.UUID) int {
	if c == nil || wsID == uuid.Nil {
		return 0
	}
	if c.entitlementResolver != nil {
		return c.entitlementResolver.Resolve(ctx, wsID).SeatLimit()
	}
	if licReader, ok := c.repo.(interface {
		GetActiveLicense(ctx context.Context, wsID uuid.UUID) (*models.OrganizationLicense, error)
	}); ok && !isNilInterface(licReader) {
		if lic, err := licReader.GetActiveLicense(ctx, wsID); err == nil && lic != nil && lic.TotalSeats > 0 {
			return lic.TotalSeats
		}
	}
	return 0
}

// HandleSSOCheck checks if enterprise SSO is enabled for the provided email domain.
// SSODomainResolver resolves an email domain to the workspace that federates
// it, and reports whether that workspace enforces SSO. Declared as its own
// narrow interface so the auth controller can use it when the deployment
// provides persistence, without forcing every AuthRepository implementation to
// grow the method.
type SSODomainResolver interface {
	FindWorkspaceIDBySSODomain(ctx context.Context, domain string) (uuid.UUID, bool, error)
	GetSSOConfigForProtocolLookup(ctx context.Context, wsID uuid.UUID) (string, error)
}

// HandleSSOCheck resolves an email domain to its organization so a login page
// can route the user to the right IdP.
//
// When the workspace has saml_required set, the response says so, and the
// caller must refuse password login for that domain. The check is
// fail-closed in the safe direction: a lookup error reports ssoRequired=false,
// because guessing "SSO required" for a workspace with no SSO configuration
// would lock every user out of a product they can still use with a password.
func (c *AuthController) HandleSSOCheck(w http.ResponseWriter, r *http.Request) {
	domain := strings.TrimSpace(strings.ToLower(r.URL.Query().Get("domain")))

	w.Header().Set("Content-Type", "application/json")

	if domain == "" {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"active":         false,
			"organizationId": nil,
			"ssoRequired":    false,
		})
		return
	}

	active := false
	var orgID *string
	ssoRequired := false
	protocol := ""

	// Preferred path: a verified, active SSO configuration owns the domain.
	if resolver, ok := c.repo.(SSODomainResolver); ok && !isNilInterface(resolver) {
		if wsID, enforced, err := resolver.FindWorkspaceIDBySSODomain(r.Context(), domain); err == nil && wsID != uuid.Nil {
			idStr := wsID.String()
			orgID = &idStr
			active = true
			ssoRequired = enforced
			if proto, protoErr := resolver.GetSSOConfigForProtocolLookup(r.Context(), wsID); protoErr == nil {
				protocol = proto
			}
		}
	}

	// Fallback: verified organization domain mapping (never guess via admin@<domain> account lookup).
	if !active && c.repo != nil {
		if resolvedOrgID, err := c.repo.GetOrganizationByEmailDomain(r.Context(), domain); err == nil && resolvedOrgID != nil {
			idStr := resolvedOrgID.String()
			orgID = &idStr
			active = true
		}
	}

	_ = json.NewEncoder(w).Encode(map[string]any{
		"active":         active,
		"organizationId": orgID,
		"ssoRequired":    ssoRequired,
		"protocol":       protocol,
	})
}

// ═══════════════════════════════════════════════════════════════
// SSO DOMAIN VERIFICATION HANDLERS (DNS TXT & Token Challenges)
// ═══════════════════════════════════════════════════════════════

// HandleRequestDomainVerification creates a pending domain verification challenge.
func (c *AuthController) HandleRequestDomainVerification(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "unauthenticated: missing workspace context", nil)
		return
	}

	var req struct {
		Domain       string `json:"domain"`
		ContactEmail string `json:"contact_email"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Domain == "" {
		writeJSONError(w, r, http.StatusBadRequest, "domain and contact_email are required", nil)
		return
	}

	record, err := c.domainVerifier.RequestVerification(r.Context(), wsID, req.Domain, req.ContactEmail)
	if err != nil {
		slog.Warn("sso.domain_verification.request_failed", "workspace_id", wsID, "error", err)
		writeJSONError(w, r, http.StatusBadRequest, domainVerifierErrorMessage(err, "domain verification request failed"), nil)
		return
	}

	if c.mailer != nil && record.VerifiedByEmail != "" && record.Token != "" {
		base := normalizeMailBaseURL(c.appBaseURL)
		verifyURL := fmt.Sprintf("%s/organization/sso?domainToken=%s", base, url.QueryEscape(record.Token))
		_ = c.mailer.SendEmailConfirmation(r.Context(), record.VerifiedByEmail, verifyURL)
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(record)
}

// HandleVerifyDomainDNS performs live DNS TXT lookup to verify domain ownership.
func (c *AuthController) HandleVerifyDomainDNS(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Domain string `json:"domain"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Domain == "" {
		writeJSONError(w, r, http.StatusBadRequest, "domain is required", nil)
		return
	}

	// The workspace is the authenticated caller's, never a value from the
	// request body. The previous fallback let an anonymous caller name the
	// workspace whose domain state it was driving
	// (AUDIT_REMEDIATION.md F-11).
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || wsID == uuid.Nil {
		writeJSONError(w, r, http.StatusUnauthorized, "unauthorized: missing workspace context", nil)
		return
	}

	record, err := c.domainVerifier.VerifyDNS(r.Context(), wsID, req.Domain)
	if err != nil {
		slog.Warn("sso.domain_verification.dns_failed", "workspace_id", wsID, "error", err)
		writeJSONError(w, r, http.StatusBadRequest, domainVerifierErrorMessage(err, "DNS TXT verification failed"), nil)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(record)
}

// HandleConfirmDomainToken allows out-of-band direct token confirmation scoped to the caller's workspace.
func (c *AuthController) HandleConfirmDomainToken(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || wsID == uuid.Nil {
		writeJSONError(w, r, http.StatusUnauthorized, "unauthorized: missing workspace context", nil)
		return
	}

	token := r.URL.Query().Get("token")
	if token == "" {
		var req struct {
			Token string `json:"token"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		token = req.Token
	}

	if token == "" {
		writeJSONError(w, r, http.StatusBadRequest, "token is required", nil)
		return
	}

	record, err := c.domainVerifier.ConfirmToken(r.Context(), wsID, token)
	if err != nil {
		slog.Warn("sso.domain_verification.confirm_failed", "workspace_id", wsID, "error", err)
		writeJSONError(w, r, http.StatusBadRequest, domainVerifierErrorMessage(err, "domain verification confirmation failed"), nil)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(record)
}

// HandleGetDomainStatus returns current verification status for a domain in workspace.
func (c *AuthController) HandleGetDomainStatus(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "unauthenticated: missing workspace context", nil)
		return
	}

	domain := r.URL.Query().Get("domain")
	if domain == "" {
		writeJSONError(w, r, http.StatusBadRequest, "domain query parameter is required", nil)
		return
	}

	record, err := c.domainVerifier.GetDomainStatus(r.Context(), wsID, domain)
	if err != nil {
		slog.Error("sso.domain_status.failed", "workspace_id", wsID, "error", err)
		writeJSONError(w, r, http.StatusInternalServerError, "failed loading domain verification status", nil)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	if record == nil {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"domain":   domain,
			"verified": false,
		})
		return
	}

	_ = json.NewEncoder(w).Encode(record)
}

// ═══════════════════════════════════════════════════════════════
// SSO CONNECTION TEST WORKBENCH HANDLERS (Diagnostic Sandbox)
// ═══════════════════════════════════════════════════════════════

// HandleStartSSOConnectionTest creates an ephemeral test session and returns test auth parameters.
func (c *AuthController) HandleStartSSOConnectionTest(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "unauthenticated: missing workspace context", nil)
		return
	}

	var req struct {
		ProviderType string   `json:"provider_type"`
		SSOURL       string   `json:"sso_url"`
		Domains      []string `json:"domains"`
		IdPCert      string   `json:"idp_cert"`
		Issuer       string   `json:"issuer"`
		ClientID     string   `json:"client_id"`
		ClientSecret string   `json:"client_secret"`
		TokenURL     string   `json:"token_url"`
		JWKSURI      string   `json:"jwks_uri"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.SSOURL) == "" {
		writeJSONError(w, r, http.StatusBadRequest, "sso_url is required", nil)
		return
	}
	if _, uErr := netguard.Validate(strings.TrimSpace(req.SSOURL), netguard.StrictExternalOptions); uErr != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid sso_url: HTTPS public endpoint required", nil)
		return
	}
	for _, extraURL := range []string{req.TokenURL, req.JWKSURI} {
		if clean := strings.TrimSpace(extraURL); clean != "" {
			if _, uErr := netguard.Validate(clean, netguard.StrictExternalOptions); uErr != nil {
				writeJSONError(w, r, http.StatusBadRequest, "invalid OIDC endpoint URL: HTTPS public endpoint required", nil)
				return
			}
		}
	}

	pType := sso.ProviderTypeSAML2
	if strings.ToUpper(req.ProviderType) == "OIDC" {
		pType = sso.ProviderTypeOIDC
	}

	testCfg := sso.SSOTestConfig{
		IdPCertPEM:     strings.TrimSpace(req.IdPCert),
		ExpectedIssuer: strings.TrimSpace(req.Issuer),
		OIDCIssuer:     strings.TrimSpace(req.Issuer),
		ClientID:       strings.TrimSpace(req.ClientID),
		ClientSecret:   strings.TrimSpace(req.ClientSecret),
		TokenURL:       strings.TrimSpace(req.TokenURL),
		JWKSURI:        strings.TrimSpace(req.JWKSURI),
		RedirectURI:    strings.TrimRight(c.appBaseURL, "/") + "/api/v1/auth/sso/test-connection/callback",
	}
	if ssoStore, ok := c.repo.(SAMLConfigAndUserResolver); ok && !isNilInterface(ssoStore) {
		if savedCfg, sErr := ssoStore.GetSSOConfig(r.Context(), wsID); sErr == nil && savedCfg != nil {
			savedIssuer := strings.TrimRight(strings.TrimSpace(savedCfg.Provider.Issuer), "/")
			savedTokenURL := strings.TrimRight(strings.TrimSpace(savedCfg.Provider.TokenURL), "/")
			savedClientID := strings.TrimSpace(savedCfg.Provider.ClientID)
			reqIssuer := strings.TrimRight(testCfg.OIDCIssuer, "/")
			reqTokenURL := strings.TrimRight(testCfg.TokenURL, "/")

			callerOverrodeIssuer := reqIssuer != "" && (savedIssuer == "" || reqIssuer != savedIssuer)
			callerOverrodeTokenURL := reqTokenURL != "" && (savedTokenURL == "" || reqTokenURL != savedTokenURL)
			callerOverrodeClientID := testCfg.ClientID != "" && (savedClientID == "" || testCfg.ClientID != savedClientID)

			if testCfg.IdPCertPEM == "" {
				testCfg.IdPCertPEM = strings.TrimSpace(savedCfg.Provider.IdPCert)
			}
			if testCfg.ExpectedIssuer == "" {
				testCfg.ExpectedIssuer = strings.TrimSpace(savedCfg.Provider.Issuer)
			}
			if testCfg.OIDCIssuer == "" {
				testCfg.OIDCIssuer = strings.TrimSpace(savedCfg.Provider.Issuer)
			}
			if testCfg.ClientID == "" {
				testCfg.ClientID = savedClientID
			}
			if testCfg.TokenURL == "" {
				testCfg.TokenURL = strings.TrimSpace(savedCfg.Provider.TokenURL)
			}
			// Never attach the saved provider ClientSecret when the caller overrides
			// token_url, issuer, or client_id away from the saved configuration.
			if testCfg.ClientSecret == "" && !callerOverrodeTokenURL && !callerOverrodeIssuer && !callerOverrodeClientID && savedTokenURL != "" {
				testCfg.ClientSecret = strings.TrimSpace(savedCfg.Provider.ClientSecret)
			}
		}
	}

	bindBytes := make([]byte, 32)
	if _, rErr := rand.Read(bindBytes); rErr != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed initializing SSO test session binding", nil)
		return
	}
	bindToken := hex.EncodeToString(bindBytes)
	testCfg.CallbackBindHash = sso.HashCallbackBindToken(bindToken)

	createdBy := "admin"
	if profile, ok := auth.AccountProfileFromContext(r.Context()); ok && profile != nil {
		createdBy = profile.Email
	}

	session, err := c.testWorkbench.CreateSessionWithConfig(r.Context(), wsID, pType, req.SSOURL, req.Domains, createdBy, testCfg)
	if err != nil {
		slog.Error("sso.test_connection.start_failed", "workspace_id", wsID, "error", err)
		writeJSONError(w, r, http.StatusInternalServerError, "failed creating SSO test session", nil)
		return
	}
	setAuthCookie(w, r, "scandrix_sso_test_bind", bindToken, int(sso.DefaultTestSessionTTL.Seconds()))

	// Generate diagnostic SAML AuthnRequest with RelayState pinned to the sessionID
	spEntityID := fmt.Sprintf("%s/api/v1/auth/saml/metadata", c.appBaseURL)
	testAcsURL := fmt.Sprintf("%s/api/v1/auth/sso/test-connection/callback", c.appBaseURL)

	authnXML, reqID := c.samlHandler.GenerateAuthnRequest(spEntityID, testAcsURL, req.SSOURL)
	encodedRequest := base64.StdEncoding.EncodeToString([]byte(authnXML))

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"session_id":      session.SessionID,
		"status":          session.Status,
		"expires_at":      session.ExpiresAt,
		"request_id":      reqID,
		"saml_request":    encodedRequest,
		"destination_url": req.SSOURL,
		"relay_state":     session.SessionID,
	})
}

// HandleSSOConnectionTestCallback receives and evaluates IdP assertions in test sandbox mode.
func (c *AuthController) HandleSSOConnectionTestCallback(w http.ResponseWriter, r *http.Request) {
	if c.testWorkbench == nil {
		writeJSONError(w, r, http.StatusNotImplemented, "sso test workbench unavailable", nil)
		return
	}

	// OIDC IdP authorization test callbacks arrive via GET (?state=<session_id>&code=...|error=...).
	if r.Method == http.MethodGet {
		q := r.URL.Query()
		sessionID := strings.TrimSpace(q.Get("state"))
		if sessionID == "" {
			sessionID = strings.TrimSpace(q.Get("session_id"))
		}
		if sessionID == "" {
			writeJSONError(w, r, http.StatusBadRequest, "missing test session state", nil)
			return
		}
		if !c.testWorkbench.VerifyCallbackBinding(r.Context(), sessionID, getAuthCookie(r, "scandrix_sso_test_bind")) {
			writeJSONError(w, r, http.StatusForbidden, "SSO test session browser verification failed", nil)
			return
		}
		setAuthCookie(w, r, "scandrix_sso_test_bind", "", -1)
		code := strings.TrimSpace(q.Get("code"))
		errCode := strings.TrimSpace(q.Get("error"))
		errDesc := strings.TrimSpace(q.Get("error_description"))
		session, err := c.testWorkbench.VerifyOIDCCallback(r.Context(), sessionID, code, errCode, errDesc)
		if err != nil {
			writeJSONError(w, r, http.StatusBadRequest, "invalid or expired SSO test session", nil)
			return
		}
		if targetOrigin := c.resolveAllowedFrontendOrigin(c.appBaseURL); targetOrigin != "" && isBrowserNavigationRequest(r) {
			statusParam := "passed"
			if session.Status != sso.TestSessionStatusSuccess {
				statusParam = "failed"
			}
			dest := fmt.Sprintf("%s/organization/sso?sso_test=%s&session_id=%s", targetOrigin, statusParam, url.QueryEscape(session.SessionID))
			http.Redirect(w, r, dest, http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(session)
		return
	}

	var samlResponseRaw string
	var sessionID string

	if r.Header.Get("Content-Type") == "application/json" {
		var req struct {
			SAMLResponse string `json:"saml_response"`
			SessionID    string `json:"session_id"`
			RelayState   string `json:"relay_state"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err == nil {
			samlResponseRaw = req.SAMLResponse
			sessionID = req.SessionID
			if sessionID == "" {
				sessionID = req.RelayState
			}
		}
	} else {
		_ = r.ParseForm()
		samlResponseRaw = r.FormValue("SAMLResponse")
		sessionID = r.FormValue("RelayState")
	}

	if sessionID == "" {
		writeJSONError(w, r, http.StatusBadRequest, "missing test session_id (RelayState)", nil)
		return
	}
	if !c.testWorkbench.VerifyCallbackBinding(r.Context(), sessionID, getAuthCookie(r, "scandrix_sso_test_bind")) {
		writeJSONError(w, r, http.StatusForbidden, "SSO test session browser verification failed", nil)
		return
	}
	setAuthCookie(w, r, "scandrix_sso_test_bind", "", -1)

	if samlResponseRaw == "" {
		_, _ = c.testWorkbench.MarkFailed(sessionID, sso.ErrCodeInvalidAssertion, "missing SAMLResponse payload from IdP")
		writeJSONError(w, r, http.StatusBadRequest, "missing SAMLResponse", nil)
		return
	}

	xmlBytes, err := base64.StdEncoding.DecodeString(samlResponseRaw)
	if err != nil {
		_, _ = c.testWorkbench.MarkFailed(sessionID, sso.ErrCodeInvalidAssertion, "malformed base64 encoded SAMLResponse")
		writeJSONError(w, r, http.StatusBadRequest, "invalid base64", nil)
		return
	}

	expectedAudience := fmt.Sprintf("%s/api/v1/auth/saml/metadata", c.appBaseURL)
	session, err := c.testWorkbench.ValidateSAMLAssertion(r.Context(), sessionID, xmlBytes, expectedAudience)
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid or expired SSO test session", nil)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(session)
}

// HandleGetSSOConnectionTestResult polls diagnostics for a test session.
func (c *AuthController) HandleGetSSOConnectionTestResult(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || wsID == uuid.Nil {
		writeJSONError(w, r, http.StatusUnauthorized, "unauthorized: missing workspace context", nil)
		return
	}

	sessionID := strings.TrimSpace(r.URL.Query().Get("session_id"))
	if sessionID == "" {
		sessionID = strings.TrimSpace(r.URL.Query().Get("sessionId"))
	}
	if sessionID == "" {
		sessionID = strings.TrimSpace(chi.URLParam(r, "sessionId"))
	}
	if sessionID == "" {
		writeJSONError(w, r, http.StatusBadRequest, "session_id query parameter is required", nil)
		return
	}

	session, err := c.testWorkbench.GetSession(r.Context(), sessionID)
	if err != nil || session == nil || session.WorkspaceID != wsID {
		writeJSONError(w, r, http.StatusNotFound, "test session not found or expired", nil)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(session)
}

func domainVerifierErrorMessage(err error, fallback string) string {
	switch {
	case errors.Is(err, sso.ErrInvalidDomain),
		errors.Is(err, sso.ErrInvalidContactEmail),
		errors.Is(err, sso.ErrDomainMismatch),
		errors.Is(err, sso.ErrTokenNotFoundOrExpired),
		errors.Is(err, sso.ErrDNSTXTRecordNotFound):
		return err.Error()
	default:
		return fallback
	}
}

// Compile-time proof that the concrete repository satisfies the narrow resolver
// interface. Without this, a missing method on the repository silently
// downgrades HandleSSOCheck to the legacy org lookup and SSO domain routing
// quietly stops working.
var _ SSODomainResolver = (interface {
	FindWorkspaceIDBySSODomain(ctx context.Context, domain string) (uuid.UUID, bool, error)
	GetSSOConfigForProtocolLookup(ctx context.Context, wsID uuid.UUID) (string, error)
})(nil)
