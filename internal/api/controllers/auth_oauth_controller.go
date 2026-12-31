package controllers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/api/dtos"
	scandrixMiddleware "github.com/scandrix/backend/internal/api/middleware"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/auth/oauth"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/pkg/models"
)

// ============================================================================
// OAuth 2.0 Social Logins (GitHub, GitLab, Bitbucket & Google)
// ============================================================================

type pendingOAuthActivationRepo interface {
	ActivatePendingOAuthUser(ctx context.Context, userID uuid.UUID, email, replacementPasswordHash string) error
}

// activatePendingOAuthAccount prevents pre-account takeover by replacing any
// attacker-set pre-registration password hash before activating a pending_email account.
func (c *AuthController) activatePendingOAuthAccount(ctx context.Context, user *database.UserRecord) bool {
	if c == nil || c.repo == nil || user == nil {
		return false
	}
	replacementHash, err := auth.HashPassword(uuid.NewString() + ":" + uuid.NewString())
	if err != nil {
		return false
	}
	if actRepo, ok := c.repo.(pendingOAuthActivationRepo); ok {
		if err := actRepo.ActivatePendingOAuthUser(ctx, user.UUID, user.Email, replacementHash); err != nil {
			return false
		}
		user.Password = replacementHash
		user.Status = "active"
		return true
	}
	if err := c.repo.UpdateUserPassword(ctx, user.Email, replacementHash); err != nil {
		return false
	}
	if err := c.repo.ConfirmUserEmail(ctx, user.UUID, user.Email); err != nil {
		return false
	}
	user.Password = replacementHash
	user.Status = "active"
	return true
}

func sanitizeRelativeRedirectPath(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "/"
	}
	if strings.HasPrefix(trimmed, "http://") || strings.HasPrefix(trimmed, "https://") {
		if u, err := url.Parse(trimmed); err == nil {
			path := u.Path
			if u.RawQuery != "" {
				path += "?" + u.RawQuery
			}
			trimmed = path
		}
	}
	if !strings.HasPrefix(trimmed, "/") || strings.HasPrefix(trimmed, "//") || strings.Contains(trimmed, `\`) || strings.Contains(trimmed, ":") {
		return "/"
	}
	return trimmed
}

func (c *AuthController) resolveAllowedFrontendOrigin(candidate string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(candidate), "/")
	if trimmed == "" {
		return ""
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return ""
	}
	normCandidate := strings.ToLower(parsed.Scheme + "://" + parsed.Host)

	allowed := make([]string, 0, len(c.allowedOrigins)+8)
	allowed = append(allowed, c.allowedOrigins...)
	if c.appBaseURL != "" {
		allowed = append(allowed, c.appBaseURL)
	}
	if fe := strings.TrimSpace(os.Getenv("FRONTEND_URL")); fe != "" {
		allowed = append(allowed, fe)
	}
	if fe := strings.TrimSpace(os.Getenv("NEXT_PUBLIC_APP_URL")); fe != "" {
		allowed = append(allowed, fe)
	}
	allowed = append(allowed,
		"https://app.scandrix.dev",
		"https://www.scandrix.dev",
		"https://scandrix.dev",
		"https://dashboard.scandrix.dev",
	)
	env := strings.ToLower(strings.TrimSpace(firstNonEmptyOAuthEnv("APP_ENV", "API_NODE_ENV", "ENV")))
	if env != "production" {
		allowed = append(allowed, "http://localhost:3001", "http://localhost:3000")
	}
	for _, entry := range allowed {
		u, err := url.Parse(strings.TrimRight(strings.TrimSpace(entry), "/"))
		if err != nil || u.Scheme == "" || u.Host == "" {
			continue
		}
		if strings.ToLower(u.Scheme+"://"+u.Host) == normCandidate {
			return parsed.Scheme + "://" + parsed.Host
		}
	}
	return ""
}

func firstNonEmptyOAuthEnv(keys ...string) string {
	for _, k := range keys {
		if val := strings.TrimSpace(os.Getenv(k)); val != "" {
			return val
		}
	}
	return ""
}

func isBrowserNavigationRequest(r *http.Request) bool {
	if r == nil {
		return false
	}
	accept := strings.ToLower(r.Header.Get("Accept"))
	if strings.Contains(accept, "text/html") || strings.Contains(accept, "application/xhtml+xml") {
		return true
	}
	if r.URL.Query().Get("redirect") == "true" || r.URL.Query().Get("origin") != "" {
		return true
	}
	return false
}

func formatOAuthProviderLabel(provider oauth.OAuthProvider) string {
	switch provider {
	case oauth.ProviderGitHub:
		return "GitHub"
	case oauth.ProviderGitLab:
		return "GitLab"
	case oauth.ProviderBitbucket:
		return "Bitbucket"
	case oauth.ProviderGoogle:
		return "Google"
	default:
		return "OAuth"
	}
}

func (c *AuthController) respondOAuthError(w http.ResponseWriter, r *http.Request, frontendOrigin, linkWorkspaceID string, status int, msg string) {
	if isBrowserNavigationRequest(r) {
		targetOrigin := c.resolveAllowedFrontendOrigin(frontendOrigin)
		if targetOrigin == "" {
			targetOrigin = c.resolveAllowedFrontendOrigin(r.URL.Query().Get("origin"))
		}
		if targetOrigin == "" {
			targetOrigin = c.resolveAllowedFrontendOrigin(c.appBaseURL)
		}
		if targetOrigin != "" {
			destPath := "/sign-in"
			queryKey := "error"
			if linkWorkspaceID != "" {
				destPath = "/settings/git"
				queryKey = "oauth_error"
			}
			u, err := url.Parse(targetOrigin + destPath)
			if err == nil {
				q := u.Query()
				q.Set(queryKey, msg)
				if redirectParam := sanitizeRelativeRedirectPath(r.URL.Query().Get("redirect_uri")); redirectParam != "/" && destPath == "/sign-in" {
					q.Set("redirect", redirectParam)
				}
				u.RawQuery = q.Encode()
				http.Redirect(w, r, u.String(), http.StatusFound)
				return
			}
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

func (c *AuthController) handleOAuthProviders(w http.ResponseWriter, r *http.Request) {
	providers := map[string]bool{
		"google":    false,
		"github":    false,
		"gitlab":    false,
		"bitbucket": false,
	}
	if c.oauthService != nil {
		providers = c.oauthService.ConfiguredProviders()
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"providers": providers,
	})
}

func (c *AuthController) handleCreateOAuthLinkIntent(w http.ResponseWriter, r *http.Request) {
	if c.oauthService == nil || c.oauthStateStore == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "OAuth not configured", nil)
		return
	}

	if auth.IsAPIKeyRequest(r.Context()) {
		writeJSONError(w, r, http.StatusForbidden, "API keys cannot initiate workspace OAuth integration links", nil)
		return
	}
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || wsID == uuid.Nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}
	profile, ok := auth.AccountProfileFromContext(r.Context())
	if !ok || profile == nil || profile.ID == uuid.Nil {
		writeJSONError(w, r, http.StatusUnauthorized, "authenticated user context required", nil)
		return
	}
	if profile.Role != models.RoleOwner && profile.Role != models.RoleAdmin {
		writeJSONError(w, r, http.StatusForbidden, "only workspace owners or admins can link SCM integrations", nil)
		return
	}

	providerStr := strings.ToLower(strings.TrimSpace(chi.URLParam(r, "provider")))
	provider := oauth.OAuthProvider(providerStr)
	switch provider {
	case oauth.ProviderGitHub, oauth.ProviderGitLab, oauth.ProviderBitbucket:
	default:
		writeJSONError(w, r, http.StatusBadRequest, "provider cannot be linked as an SCM integration", nil)
		return
	}

	var req struct {
		Origin      string `json:"origin"`
		RedirectURI string `json:"redirect_uri"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)

	frontendOrigin := c.resolveAllowedFrontendOrigin(req.Origin)
	if frontendOrigin == "" {
		frontendOrigin = c.resolveAllowedFrontendOrigin(c.appBaseURL)
	}
	redirectPath := sanitizeRelativeRedirectPath(req.RedirectURI)

	ticket, err := c.oauthStateStore.StoreLinkIntent(oauth.OAuthLinkIntent{
		Provider:       provider,
		WorkspaceID:    wsID.String(),
		UserID:         profile.ID.String(),
		FrontendOrigin: frontendOrigin,
		RedirectPath:   redirectPath,
	})
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed issuing OAuth link ticket", nil)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{
		"ticket": ticket,
	})
}

func (c *AuthController) handleOAuthAuthorize(w http.ResponseWriter, r *http.Request) {
	providerStr := strings.ToLower(chi.URLParam(r, "provider"))
	provider := oauth.OAuthProvider(providerStr)
	reqOrigin := c.resolveAllowedFrontendOrigin(r.URL.Query().Get("origin"))

	if c.oauthService == nil {
		c.respondOAuthError(w, r, reqOrigin, "", http.StatusServiceUnavailable, "OAuth sign-in is currently unavailable.")
		return
	}

	// Save CLI code in cookie if passed in query
	if cliCode := r.URL.Query().Get("code"); cliCode != "" {
		setAuthCookie(w, r, "scandrix_cli_code", cliCode, 600)
	}

	var linkWorkspaceID, linkUserID string
	var frontendOrigin, redirectPath string
	linkTicket := strings.TrimSpace(r.URL.Query().Get("link_ticket"))
	if linkTicket != "" {
		if c.oauthStateStore == nil {
			c.respondOAuthError(w, r, reqOrigin, "", http.StatusServiceUnavailable, "OAuth state store is unavailable.")
			return
		}
		intent, ok := c.oauthStateStore.ConsumeLinkIntent(linkTicket, provider)
		if !ok || intent == nil || intent.WorkspaceID == "" || intent.UserID == "" {
			c.respondOAuthError(w, r, reqOrigin, "", http.StatusForbidden, "Invalid or expired OAuth link ticket. Please try again.")
			return
		}
		linkWorkspaceID = intent.WorkspaceID
		linkUserID = intent.UserID
		frontendOrigin = intent.FrontendOrigin
		redirectPath = intent.RedirectPath
	} else {
		rawRedirect := r.URL.Query().Get("redirect_uri")
		if rawRedirect == "" {
			rawRedirect = r.URL.Query().Get("redirect")
		}
		frontendOrigin = reqOrigin
		if frontendOrigin == "" && (strings.HasPrefix(rawRedirect, "http://") || strings.HasPrefix(rawRedirect, "https://")) {
			frontendOrigin = c.resolveAllowedFrontendOrigin(rawRedirect)
		}
		if frontendOrigin == "" {
			frontendOrigin = c.resolveAllowedFrontendOrigin(c.appBaseURL)
		}
		redirectPath = sanitizeRelativeRedirectPath(rawRedirect)
	}

	// Verify both client ID and secret before redirecting users off-site so
	// unconfigured providers (e.g., missing GitLab/Bitbucket OAuth app keys)
	// return a clean sign-in error instead of crashing mid-callback.
	if !c.oauthService.IsProviderConfigured(provider) {
		msg := fmt.Sprintf("%s OAuth is not configured on this server yet. Please sign in with another provider or your email.", formatOAuthProviderLabel(provider))
		c.respondOAuthError(w, r, frontendOrigin, linkWorkspaceID, http.StatusBadRequest, msg)
		return
	}

	// Generate CSRF state via server-side store (one-time-use, 10-min TTL)
	// State + PKCE verifier + ID-token nonce are minted together and held
	// server-side. The verifier never reaches the browser: only its S256
	// challenge does. AUDIT_REMEDIATION.md.
	handoffBindHash := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("handoff_bind_hash")))
	if len(handoffBindHash) != 64 || strings.Trim(handoffBindHash, "0123456789abcdef") != "" {
		handoffBindHash = ""
	}
	state, codeVerifier, nonce, err := c.oauthStateStore.GeneratePKCEWithLinkAndBind(provider, frontendOrigin, redirectPath, linkWorkspaceID, linkUserID, handoffBindHash)
	if err != nil {
		c.respondOAuthError(w, r, frontendOrigin, linkWorkspaceID, http.StatusInternalServerError, "Failed initializing OAuth sign-in state.")
		return
	}

	// Bind the state to this browser (AUDIT_REMEDIATION.md F-16). The state
	// store proves the token is unused and unexpired; this cookie proves the
	// callback arrives in the same browser that started the flow. Lax (not
	// Strict) is required: the provider returns here with a top-level GET.
	setAuthCookie(w, r, "scandrix_oauth_state", c.oauthStateStore.Bind(state), 600)

	scopeOverride := ""
	if provider == oauth.ProviderGitLab && linkWorkspaceID != "" {
		scopeOverride = "api read_user read_repository write_repository"
	}
	authURL, err := c.oauthService.GetAuthorizationURLWithPKCEAndScope(provider, state, oauth.S256Challenge(codeVerifier), nonce, scopeOverride)
	if err != nil {
		slog.Warn("Failed generating OAuth authorization URL", "provider", provider, "error", err)
		c.respondOAuthError(w, r, frontendOrigin, linkWorkspaceID, http.StatusBadRequest, fmt.Sprintf("Could not start %s OAuth sign-in.", formatOAuthProviderLabel(provider)))
		return
	}

	// If browser directly navigated, redirect directly to provider
	if strings.Contains(r.Header.Get("Accept"), "text/html") || r.URL.Query().Get("redirect") == "true" || r.URL.Query().Get("origin") != "" || linkTicket != "" {
		http.Redirect(w, r, authURL, http.StatusFound)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{
		"authorization_url": authURL,
		"state":             state,
	})
}

func (c *AuthController) respondOAuthSAMLRequired(w http.ResponseWriter, r *http.Request, frontendOrigin string) {
	if r.Method == http.MethodGet || strings.Contains(r.Header.Get("Accept"), "text/html") {
		targetOrigin := c.resolveAllowedFrontendOrigin(frontendOrigin)
		if targetOrigin == "" {
			targetOrigin = c.resolveAllowedFrontendOrigin(c.appBaseURL)
		}
		if targetOrigin != "" {
			http.Redirect(w, r, targetOrigin+"/login?error=saml_required", http.StatusFound)
			return
		}
	}
	writeSAMLRequiredError(w)
}

func (c *AuthController) handleOAuthCallback(w http.ResponseWriter, r *http.Request) {
	providerStr := strings.ToLower(chi.URLParam(r, "provider"))
	provider := oauth.OAuthProvider(providerStr)

	if c.oauthService == nil {
		c.respondOAuthError(w, r, "", "", http.StatusServiceUnavailable, "OAuth sign-in is not configured.")
		return
	}

	var code, state, oauthErrCode, oauthErrDesc string
	if r.Method == http.MethodGet {
		code = r.URL.Query().Get("code")
		state = r.URL.Query().Get("state")
		oauthErrCode = r.URL.Query().Get("error")
		oauthErrDesc = r.URL.Query().Get("error_description")
	} else {
		var req dtos.OAuthCallbackRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err == nil {
			code = req.Code
			state = req.State
		}
	}

	if oauthErrCode != "" {
		msg := fmt.Sprintf("%s sign-in was cancelled or denied.", formatOAuthProviderLabel(provider))
		if strings.TrimSpace(oauthErrDesc) != "" {
			msg = fmt.Sprintf("%s OAuth error: %s", formatOAuthProviderLabel(provider), strings.TrimSpace(oauthErrDesc))
		}
		c.respondOAuthError(w, r, "", "", http.StatusBadRequest, msg)
		return
	}

	if code == "" {
		c.respondOAuthError(w, r, "", "", http.StatusBadRequest, "Authorization code is missing. Please try signing in again.")
		return
	}

	// The state token must be presented by the same browser that requested it.
	// Without this an attacker can complete their own OAuth flow and then send
	// a victim straight to the callback with the attacker's code and state.
	// AUDIT_REMEDIATION.md F-16.
	if c.oauthStateStore == nil || !c.oauthStateStore.VerifyBinding(state, getAuthCookie(r, "scandrix_oauth_state")) {
		c.respondOAuthError(w, r, "", "", http.StatusForbidden, "OAuth session verification failed. Please retry signing in from this browser.")
		return
	}

	// Consume the state and recover the PKCE verifier and optional link target bound to it.
	stateData, ok := c.oauthStateStore.ConsumeStatePayload(state, provider)
	if !ok || stateData == nil {
		c.respondOAuthError(w, r, "", "", http.StatusForbidden, "Your sign-in state expired. Please try again.")
		return
	}
	codeVerifier := stateData.CodeVerifier
	nonce := stateData.Nonce
	frontendOrigin := stateData.FrontendOrigin
	redirectPath := stateData.RedirectPath

	oauthProfile, err := c.oauthService.ExchangeCodeWithPKCE(r.Context(), provider, code, codeVerifier)
	if err != nil {
		slog.Warn("OAuth code exchange failed", "provider", provider, "error", err)
		c.respondOAuthError(w, r, frontendOrigin, stateData.LinkWorkspaceID, http.StatusUnauthorized, fmt.Sprintf("%s authentication failed. Please try again.", formatOAuthProviderLabel(provider)))
		return
	}
	if strings.TrimSpace(oauthProfile.IDToken) != "" {
		if nErr := oauth.VerifyOIDCIDTokenNonce(oauthProfile.IDToken, nonce); nErr != nil {
			slog.Warn("OIDC id_token nonce verification failed", "provider", provider, "error", nErr)
			c.respondOAuthError(w, r, frontendOrigin, stateData.LinkWorkspaceID, http.StatusUnauthorized, fmt.Sprintf("%s identity token verification failed. Please try signing in again.", formatOAuthProviderLabel(provider)))
			return
		}
	}

	// Resolve user & workspace in database: either attach onto an explicitly
	// linked signed-in workspace (keeping the existing user/workspace even when
	// SCM account email differs), or find/create workspace by OAuth email.
	var userID uuid.UUID
	var wsID uuid.UUID
	var userRole models.UserRole
	var sessionEmail string
	sessionDisplayName := oauthProfile.DisplayName

	if c.repo != nil {
		if stateData.LinkWorkspaceID != "" && stateData.LinkUserID != "" {
			linkWsID, wsErr := uuid.Parse(stateData.LinkWorkspaceID)
			linkUserID, usrErr := uuid.Parse(stateData.LinkUserID)
			if wsErr != nil || usrErr != nil || linkWsID == uuid.Nil || linkUserID == uuid.Nil {
				c.respondOAuthError(w, r, frontendOrigin, stateData.LinkWorkspaceID, http.StatusForbidden, "Invalid workspace link context.")
				return
			}
			linkedUser, err := c.repo.GetUserByID(r.Context(), linkUserID)
			if err != nil || linkedUser == nil || linkedUser.OrganizationID == nil || *linkedUser.OrganizationID != linkWsID {
				c.respondOAuthError(w, r, frontendOrigin, stateData.LinkWorkspaceID, http.StatusForbidden, "Authenticated user does not belong to target workspace.")
				return
			}
			linkedRole := models.UserRole(strings.ToUpper(strings.TrimSpace(linkedUser.Role)))
			if linkedRole != models.RoleOwner && linkedRole != models.RoleAdmin {
				c.respondOAuthError(w, r, frontendOrigin, stateData.LinkWorkspaceID, http.StatusForbidden, "Only workspace owners or admins can link SCM integrations.")
				return
			}
			ws, wsLookupErr := c.repo.GetWorkspaceByID(r.Context(), linkWsID)
			if wsLookupErr != nil || ws == nil {
				c.respondOAuthError(w, r, frontendOrigin, stateData.LinkWorkspaceID, http.StatusForbidden, "Target workspace not found.")
				return
			}
			userID = linkedUser.UUID
			wsID = linkWsID
			userRole = models.UserRole(linkedUser.Role)
			sessionEmail = linkedUser.Email
			if at := strings.Index(linkedUser.Email, "@"); at > 0 {
				sessionDisplayName = linkedUser.Email[:at]
			} else {
				sessionDisplayName = linkedUser.Email
			}
			if err := c.repo.TouchAccountActivity(r.Context(), wsID, linkedUser.Email); err != nil {
				slog.Warn("Failed touching user last_active_at on OAuth link", "workspace_id", wsID, "email_hash", hashEmailKey(linkedUser.Email), "error", err)
			}
		} else {
			cleanEmail, emailErr := auth.ValidateRegistrationEmail(oauthProfile.Email, c.blockedEmailDomains)
			if emailErr != nil {
				c.respondOAuthError(w, r, frontendOrigin, "", http.StatusForbidden, "Your OAuth account email is not permitted or not verified.")
				return
			}
			if c.isSAMLRequired(r.Context(), cleanEmail, uuid.Nil) {
				c.respondOAuthSAMLRequired(w, r, frontendOrigin)
				return
			}
			user, err := c.repo.GetUserByEmail(r.Context(), cleanEmail)
			createdNewOAuthWorkspace := false
			var createdWorkspaceName, createdDisplayName string
			if err != nil {
				if c.registerRateLimiter != nil {
					clientIP := scandrixMiddleware.ExtractClientIP(r)
					if rlRes, rlErr := c.registerRateLimiter.Allow(r.Context(), "oauth_signup:"+clientIP, 1); rlErr != nil {
						w.Header().Set("Retry-After", "5")
						c.respondOAuthError(w, r, frontendOrigin, "", http.StatusServiceUnavailable, "Sign-up service is temporarily busy. Please retry shortly.")
						return
					} else if rlRes != nil && !rlRes.Allowed {
						sec := max(int(rlRes.RetryAfter.Seconds()), 1)
						w.Header().Set("Retry-After", strconv.Itoa(sec))
						c.respondOAuthError(w, r, frontendOrigin, "", http.StatusTooManyRequests, "Too many new account registrations from this IP, please retry later.")
						return
					}
				}
				// New OAuth user: atomically create personal workspace and user account
				newWsID := uuid.New()
				rawName, nameErr := auth.SanitizeHumanName(oauthProfile.DisplayName, 60)
				if nameErr != nil || rawName == "" {
					rawName = auth.NormalizeHeaderSafeText(oauthProfile.DisplayName, 60)
				}
				if rawName == "" {
					rawName, nameErr = auth.SanitizeHumanName(oauthProfile.Username, 60)
					if nameErr != nil || rawName == "" {
						rawName = auth.NormalizeHeaderSafeText(oauthProfile.Username, 60)
					}
				}
				wsName := "Personal Workspace"
				if rawName != "" {
					wsName = rawName + "'s Workspace"
				}
				slugBase := auth.SlugifyWorkspaceName(oauthProfile.Username)
				if slugBase == "" {
					slugBase = auth.SlugifyWorkspaceName(wsName)
				}
				slug := slugBase + "-" + newWsID.String()[:8]
				ws := &models.Workspace{
					ID:        newWsID,
					Slug:      slug,
					Name:      wsName,
					Status:    models.TenantStatusActive,
					CreatedAt: time.Now().UTC(),
					UpdatedAt: time.Now().UTC(),
				}

				placeholderHash, _ := auth.HashPassword(uuid.New().String())
				displayName := rawName
				if displayName == "" {
					displayName = emailLocalPart(cleanEmail)
				}
				if atomicRepo, ok := c.repo.(atomicWorkspaceRegisterRepo); ok {
					user, err = atomicRepo.CreateWorkspaceWithUserAndStatus(r.Context(), ws, cleanEmail, placeholderHash, "owner", displayName, "active")
				} else {
					user, err = c.repo.CreateWorkspaceWithUser(r.Context(), ws, cleanEmail, placeholderHash, "owner", displayName)
				}
				if err != nil {
					if errors.Is(err, database.ErrDuplicateEmail) {
						user, err = c.repo.GetUserByEmail(r.Context(), cleanEmail)
					}
				} else {
					createdNewOAuthWorkspace = true
					createdWorkspaceName = wsName
					createdDisplayName = displayName
				}
				if err != nil || user == nil {
					slog.Error("Failed creating user account from OAuth", "error", err, "email_hash", hashEmailKey(cleanEmail))
					c.respondOAuthError(w, r, frontendOrigin, "", http.StatusInternalServerError, "Failed creating user account from OAuth.")
					return
				}
			}
			activatedPending := false
			if user.Status == "pending_email" {
				if !c.activatePendingOAuthAccount(r.Context(), user) {
					c.respondOAuthError(w, r, frontendOrigin, "", http.StatusForbidden, "Account email confirmation failed.")
					return
				}
				activatedPending = true
			} else if user.Status != "active" {
				c.respondOAuthError(w, r, frontendOrigin, "", http.StatusForbidden, "Account is inactive or unavailable.")
				return
			}
			userID = user.UUID
			if user.OrganizationID != nil && *user.OrganizationID != uuid.Nil {
				wsID = *user.OrganizationID
			} else {
				c.respondOAuthError(w, r, frontendOrigin, "", http.StatusForbidden, "User is not assigned to an active workspace.")
				return
			}
			userRole = models.UserRole(user.Role)
			sessionEmail = user.Email
			if c.isSAMLRequired(r.Context(), sessionEmail, wsID) {
				c.respondOAuthSAMLRequired(w, r, frontendOrigin)
				return
			}
			c.claimOAuthTrialSCMIdentities(r.Context(), wsID, provider, oauthProfile.ProviderID)
			if createdNewOAuthWorkspace || activatedPending {
				trialDisplayName := createdDisplayName
				if trialDisplayName == "" {
					trialDisplayName = strings.TrimSpace(oauthProfile.DisplayName)
				}
				if trialDisplayName == "" {
					trialDisplayName = strings.TrimSpace(oauthProfile.Username)
				}
				if trialDisplayName == "" {
					trialDisplayName = emailLocalPart(sessionEmail)
				}
				trialOrgName := createdWorkspaceName
				if trialOrgName == "" {
					if ws, wsErr := c.repo.GetWorkspaceByID(r.Context(), wsID); wsErr == nil && ws != nil && ws.Name != "" {
						trialOrgName = ws.Name
					}
				}
				mailCtx, cancelMail := context.WithTimeout(context.WithoutCancel(r.Context()), 20*time.Second)
				defer cancelMail()
				if c.mailer != nil && strings.TrimSpace(sessionEmail) != "" {
					dashURL := normalizeMailBaseURL(c.appBaseURL) + "/dashboard"
					if mailErr := c.mailer.SendNewUserWelcomeEmail(mailCtx, sessionEmail, trialDisplayName, dashURL); mailErr != nil {
						slog.Error("auth.email.welcome_send_failed",
							"event", "auth.email.welcome_send_failed",
							"provider", provider,
							"email_hash", hashEmailKey(sessionEmail),
							"user_id", userID,
							"error", mailErr,
						)
					}
				}
				c.initializeWorkspaceTrialOnActivation(mailCtx, wsID, sessionEmail, trialDisplayName, trialOrgName)
			}
			if err := c.repo.TouchAccountActivity(r.Context(), wsID, user.Email); err != nil {
				slog.Warn("Failed touching user last_active_at on OAuth", "workspace_id", wsID, "email_hash", hashEmailKey(user.Email), "error", err)
			}
		}
	} else {
		c.respondOAuthError(w, r, frontendOrigin, stateData.LinkWorkspaceID, http.StatusInternalServerError, "Authentication database is unavailable.")
		return
	}

	// Account linking also enforces SAML check.
	if c.isSAMLRequired(r.Context(), sessionEmail, wsID) {
		c.respondOAuthSAMLRequired(w, r, frontendOrigin)
		return
	}

	// Security (SEC-002): OAuth logins for MFA-enabled accounts must pass MFA challenge
	// BEFORE minting session/refresh tokens, persisting SCM tokens, or setting auth cookies.
	if stateData.LinkWorkspaceID == "" {
		if mfaEnabled, mfaErr := c.userHasMFAEnabled(r.Context(), userID); mfaErr != nil {
			slog.Error("Failed checking MFA status on OAuth login", "user_id", userID, "error", mfaErr)
			c.respondOAuthError(w, r, frontendOrigin, "", http.StatusInternalServerError, "Failed checking account security policy.")
			return
		} else if mfaEnabled {
			challengeTok, chErr := c.authService.GenerateMFAChallengeToken(userID, wsID, userRole, sessionEmail)
			if chErr != nil {
				c.respondOAuthError(w, r, frontendOrigin, "", http.StatusInternalServerError, "Failed generating MFA challenge.")
				return
			}
			displayName := sessionDisplayName
			if displayName == "" {
				displayName = oauthProfile.Username
			}
			if r.Method == http.MethodGet {
				targetOrigin := c.resolveAllowedFrontendOrigin(frontendOrigin)
				if targetOrigin == "" {
					targetOrigin = c.resolveAllowedFrontendOrigin(c.appBaseURL)
				}
				if targetOrigin != "" && c.oauthStateStore != nil {
					if handoffCode, hErr := c.oauthStateStore.StoreHandoffSession(oauth.OAuthHandoffSession{
						MFARequired:       true,
						MFAChallengeToken: challengeTok,
						UserID:            userID.String(),
						WorkspaceID:       wsID.String(),
						Email:             sessionEmail,
						DisplayName:       displayName,
						Role:              string(userRole),
						RedirectPath:      redirectPath,
						HandoffBindHash:   stateData.HandoffBindHash,
					}); hErr == nil && handoffCode != "" {
						http.Redirect(w, r, targetOrigin+"/api/auth/oauth/complete?code="+url.QueryEscape(handoffCode), http.StatusFound)
						return
					}
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"statusCode":          http.StatusUnauthorized,
					"mfaRequired":         true,
					"mfa_required":        true,
					"mfaChallengeToken":   challengeTok,
					"mfa_challenge_token": challengeTok,
				})
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"statusCode":          http.StatusOK,
				"mfaRequired":         true,
				"mfa_required":        true,
				"mfaChallengeToken":   challengeTok,
				"mfa_challenge_token": challengeTok,
				"user": models.AccountProfile{
					ID:          userID,
					WorkspaceID: wsID,
					Email:       sessionEmail,
					DisplayName: displayName,
					Role:        userRole,
				},
			})
			return
		} else if c.workspaceEnforcesMFA(r.Context(), wsID) {
			if r.Method == http.MethodGet {
				c.respondOAuthError(w, r, frontendOrigin, "", http.StatusForbidden, "Your workspace requires multi-factor authentication (TOTP) enrollment before signing in.")
				return
			}
			writeMFAEnrollmentRequiredError(w)
			return
		}
	}

	accessToken, refreshToken, err := c.authService.GenerateTokenPairWithEmail(userID, wsID, userRole, sessionEmail)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed generating tokens", nil)
		return
	}

	if c.repo != nil {
		if err := c.persistRefreshToken(r.Context(), userID, refreshToken); err != nil {
			slog.Error("auth.oauth.refresh_token_persist_failed", "user_id", userID, "error", err)
			c.respondOAuthError(w, r, frontendOrigin, stateData.LinkWorkspaceID, http.StatusInternalServerError, "Failed persisting OAuth authentication session.")
			return
		}
		if oauthProfile.AccessToken != "" && provider != oauth.ProviderGoogle {
			accountName := oauthProfile.Username
			if accountName == "" {
				accountName = oauthProfile.DisplayName
			}
			var providerModel models.SCMProvider
			switch provider {
			case oauth.ProviderGitHub:
				providerModel = models.ProviderGitHub
			case oauth.ProviderGitLab:
				providerModel = models.ProviderGitLab
			case oauth.ProviderBitbucket:
				providerModel = models.ProviderBitbucket
			}
			if providerModel != "" {
				normRole := models.UserRole(strings.ToUpper(strings.TrimSpace(string(userRole))))
				canManageWorkspaceIntegration := stateData.LinkWorkspaceID != "" || normRole == models.RoleOwner || normRole == models.RoleAdmin
				if canManageWorkspaceIntegration {
					type scmAccountConnectionRepo interface {
						UpsertIntegrationConnectionWithAccount(ctx context.Context, wsID uuid.UUID, provider models.SCMProvider, accountName, externalAccountID, tokenPlain, secretPlain string, isConnected bool, repoCount int) error
					}
					var linkErr error
					if acctRepo, ok := c.repo.(scmAccountConnectionRepo); ok && strings.TrimSpace(oauthProfile.ProviderID) != "" {
						linkErr = acctRepo.UpsertIntegrationConnectionWithAccount(r.Context(), wsID, providerModel, accountName, oauthProfile.ProviderID, oauthProfile.AccessToken, "", true, 0)
					} else {
						linkErr = c.repo.UpsertIntegrationConnection(r.Context(), wsID, providerModel, accountName, oauthProfile.AccessToken, true, 0)
					}
					if linkErr != nil && errors.Is(linkErr, database.ErrSCMAlreadyConnectedOtherWorkspace) {
						if stateData.LinkWorkspaceID != "" {
							writeJSONErrorWithCode(w, r, http.StatusConflict, "SCM_ALREADY_CONNECTED", linkErr.Error(), nil)
							return
						}
						slog.Warn("OAuth workspace login skipped duplicate SCM connection", "provider", providerModel, "workspace_id", wsID, "error", linkErr)
					}
				}
				// Persist acting user's personal OAuth token separately for Explain live writes.
				if userTokenRepo, ok := c.repo.(interface {
					UpsertUserSCMOAuthToken(ctx context.Context, wsID, userID uuid.UUID, provider, login, externalUserID, plaintextToken, scopes string, expiresAt *time.Time) error
				}); ok {
					_ = userTokenRepo.UpsertUserSCMOAuthToken(r.Context(), wsID, userID, string(providerModel), accountName, oauthProfile.ProviderID, oauthProfile.AccessToken, "", nil)
				}
			}
		}
		if stateData.LinkWorkspaceID != "" {
			c.claimOAuthTrialSCMIdentities(r.Context(), wsID, provider, oauthProfile.ProviderID)
		}
	}

	// Set session cookie for same-origin API callers
	setAuthCookie(w, r, "scandrix_token", accessToken, int(auth.DefaultAccessTokenTTL.Seconds()))

	if r.Method == http.MethodGet {
		targetOrigin := c.resolveAllowedFrontendOrigin(frontendOrigin)
		if targetOrigin == "" {
			targetOrigin = c.resolveAllowedFrontendOrigin(c.appBaseURL)
		}
		if targetOrigin != "" && c.oauthStateStore != nil {
			displayName := sessionDisplayName
			if displayName == "" {
				displayName = oauthProfile.Username
			}
			if handoffCode, hErr := c.oauthStateStore.StoreHandoffSession(oauth.OAuthHandoffSession{
				AccessToken:  accessToken,
				RefreshToken: refreshToken,
				UserID:       userID.String(),
				WorkspaceID:  wsID.String(),
				Email:        sessionEmail,
				DisplayName:  displayName,
				Role:            string(userRole),
				RedirectPath:    redirectPath,
				HandoffBindHash: stateData.HandoffBindHash,
			}); hErr == nil && handoffCode != "" {
				http.Redirect(w, r, targetOrigin+"/api/auth/oauth/complete?code="+url.QueryEscape(handoffCode), http.StatusFound)
				return
			}
		}
		redirectURL := c.appBaseURL
		if redirectURL == "" {
			redirectURL = "/"
		}
		http.Redirect(w, r, redirectURL, http.StatusFound)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(dtos.AuthTokenResponse{
		AccessToken:  accessToken,
		RefreshToken: refreshToken,
		TokenType:    "Bearer",
		ExpiresIn:    c.accessTokenExpiresInSeconds(),
		User: models.AccountProfile{
			ID:          userID,
			WorkspaceID: wsID,
			Email:       sessionEmail,
			DisplayName: sessionDisplayName,
			Role:        userRole,
			CreatedAt:   time.Now().UTC(),
			UpdatedAt:   time.Now().UTC(),
		},
	})
}

func (c *AuthController) handleExchangeOAuthHandoff(w http.ResponseWriter, r *http.Request) {
	if c.oauthStateStore == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "OAuth state store unavailable", nil)
		return
	}

	var req struct {
		Code string `json:"code"`
		Bind string `json:"bind"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Code) == "" {
		writeJSONError(w, r, http.StatusBadRequest, "handoff code is required", nil)
		return
	}

	session, ok := c.oauthStateStore.ConsumeHandoffSession(strings.TrimSpace(req.Code))
	if !ok || session == nil {
		writeJSONError(w, r, http.StatusUnauthorized, "invalid or expired OAuth handoff code", nil)
		return
	}
	if !oauth.VerifyHandoffBind(session.HandoffBindHash, strings.TrimSpace(req.Bind)) {
		writeJSONError(w, r, http.StatusForbidden, "OAuth browser binding verification failed", nil)
		return
	}

	userUUID, _ := uuid.Parse(session.UserID)
	wsUUID, _ := uuid.Parse(session.WorkspaceID)

	w.Header().Set("Content-Type", "application/json")
	if session.MFARequired {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"statusCode":          http.StatusOK,
			"mfaRequired":         true,
			"mfa_required":        true,
			"mfaChallengeToken":   session.MFAChallengeToken,
			"mfa_challenge_token": session.MFAChallengeToken,
			"redirectUrl":         sanitizeRelativeRedirectPath(session.RedirectPath),
			"user": models.AccountProfile{
				ID:          userUUID,
				WorkspaceID: wsUUID,
				Email:       session.Email,
				DisplayName: session.DisplayName,
				Role:        models.UserRole(session.Role),
			},
		})
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"accessToken":  session.AccessToken,
		"refreshToken": session.RefreshToken,
		"tokenType":    "Bearer",
		"expiresIn":    c.accessTokenExpiresInSeconds(),
		"redirectUrl":  sanitizeRelativeRedirectPath(session.RedirectPath),
		"user": models.AccountProfile{
			ID:          userUUID,
			WorkspaceID: wsUUID,
			Email:       session.Email,
			DisplayName: session.DisplayName,
			Role:        models.UserRole(session.Role),
			CreatedAt:   time.Now().UTC(),
			UpdatedAt:   time.Now().UTC(),
		},
	})
}

func (c *AuthController) claimOAuthTrialSCMIdentities(ctx context.Context, wsID uuid.UUID, provider oauth.OAuthProvider, providerID string) {
	if c == nil || c.repo == nil || wsID == uuid.Nil || strings.TrimSpace(providerID) == "" {
		return
	}
	claimRepo, ok := c.repo.(interface {
		ClaimTrialSCMIdentities(ctx context.Context, wsID uuid.UUID, claims []database.SCMIdentityClaim) (bool, uuid.UUID, error)
	})
	if !ok || claimRepo == nil {
		return
	}
	claims := []database.SCMIdentityClaim{
		{Provider: string(provider), IdentityType: "oauth_user", ExternalID: providerID},
	}
	if provider != oauth.ProviderGoogle {
		claims = append(claims, database.SCMIdentityClaim{
			Provider: string(provider), IdentityType: "account", ExternalID: providerID,
		})
	}
	_, _, _ = claimRepo.ClaimTrialSCMIdentities(ctx, wsID, claims)
}
