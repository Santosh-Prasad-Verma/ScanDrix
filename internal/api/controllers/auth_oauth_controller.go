package controllers

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/api/dtos"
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

func (c *AuthController) handleCreateOAuthLinkIntent(w http.ResponseWriter, r *http.Request) {
	if c.oauthService == nil || c.oauthStateStore == nil {
		http.Error(w, `{"error":"OAuth not configured"}`, http.StatusServiceUnavailable)
		return
	}

	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || wsID == uuid.Nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}
	profile, ok := auth.AccountProfileFromContext(r.Context())
	if !ok || profile == nil || profile.ID == uuid.Nil {
		http.Error(w, `{"error":"authenticated user context required"}`, http.StatusUnauthorized)
		return
	}

	providerStr := strings.ToLower(strings.TrimSpace(chi.URLParam(r, "provider")))
	provider := oauth.OAuthProvider(providerStr)
	switch provider {
	case oauth.ProviderGitHub, oauth.ProviderGitLab, oauth.ProviderBitbucket:
	default:
		http.Error(w, `{"error":"provider cannot be linked as an SCM integration"}`, http.StatusBadRequest)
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
		http.Error(w, `{"error":"failed issuing OAuth link ticket"}`, http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{
		"ticket": ticket,
	})
}

func (c *AuthController) handleOAuthAuthorize(w http.ResponseWriter, r *http.Request) {
	if c.oauthService == nil {
		http.Error(w, `{"error":"OAuth not configured"}`, http.StatusServiceUnavailable)
		return
	}

	providerStr := strings.ToLower(chi.URLParam(r, "provider"))
	provider := oauth.OAuthProvider(providerStr)

	// Save CLI code in cookie if passed in query
	if cliCode := r.URL.Query().Get("code"); cliCode != "" {
		setAuthCookie(w, r, "scandrix_cli_code", cliCode, 600)
	}

	var linkWorkspaceID, linkUserID string
	var frontendOrigin, redirectPath string
	linkTicket := strings.TrimSpace(r.URL.Query().Get("link_ticket"))
	if linkTicket != "" {
		if c.oauthStateStore == nil {
			http.Error(w, `{"error":"OAuth state store unavailable"}`, http.StatusServiceUnavailable)
			return
		}
		intent, ok := c.oauthStateStore.ConsumeLinkIntent(linkTicket, provider)
		if !ok || intent == nil || intent.WorkspaceID == "" || intent.UserID == "" {
			http.Error(w, `{"error":"invalid or expired OAuth link ticket"}`, http.StatusForbidden)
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
		frontendOrigin = c.resolveAllowedFrontendOrigin(r.URL.Query().Get("origin"))
		if frontendOrigin == "" && (strings.HasPrefix(rawRedirect, "http://") || strings.HasPrefix(rawRedirect, "https://")) {
			frontendOrigin = c.resolveAllowedFrontendOrigin(rawRedirect)
		}
		if frontendOrigin == "" {
			frontendOrigin = c.resolveAllowedFrontendOrigin(c.appBaseURL)
		}
		redirectPath = sanitizeRelativeRedirectPath(rawRedirect)
	}

	// Generate CSRF state via server-side store (one-time-use, 10-min TTL)
	// State + PKCE verifier + ID-token nonce are minted together and held
	// server-side. The verifier never reaches the browser: only its S256
	// challenge does. AUDIT_REMEDIATION.md.
	state, codeVerifier, nonce, err := c.oauthStateStore.GeneratePKCEWithLink(provider, frontendOrigin, redirectPath, linkWorkspaceID, linkUserID)
	if err != nil {
		http.Error(w, `{"error":"failed generating CSRF state"}`, http.StatusInternalServerError)
		return
	}

	// Bind the state to this browser (AUDIT_REMEDIATION.md F-16). The state
	// store proves the token is unused and unexpired; this cookie proves the
	// callback arrives in the same browser that started the flow. Lax (not
	// Strict) is required: the provider returns here with a top-level GET.
	setAuthCookie(w, r, "scandrix_oauth_state", c.oauthStateStore.Bind(state), 600)

	authURL, err := c.oauthService.GetAuthorizationURLWithPKCE(provider, state, oauth.S256Challenge(codeVerifier), nonce)
	if err != nil {
		slog.Warn("Failed generating OAuth authorization URL", "provider", provider, "error", err)
		http.Error(w, `{"error":"failed generating OAuth authorization URL"}`, http.StatusBadRequest)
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
	if c.oauthService == nil {
		http.Error(w, `{"error":"OAuth not configured"}`, http.StatusServiceUnavailable)
		return
	}

	providerStr := strings.ToLower(chi.URLParam(r, "provider"))
	provider := oauth.OAuthProvider(providerStr)

	var code, state string
	if r.Method == http.MethodGet {
		code = r.URL.Query().Get("code")
		state = r.URL.Query().Get("state")
	} else {
		var req dtos.OAuthCallbackRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err == nil {
			code = req.Code
			state = req.State
		}
	}

	if code == "" {
		http.Error(w, `{"error":"authorization code is required"}`, http.StatusBadRequest)
		return
	}

	// The state token must be presented by the same browser that requested it.
	// Without this an attacker can complete their own OAuth flow and then send
	// a victim straight to the callback with the attacker's code and state.
	// AUDIT_REMEDIATION.md F-16.
	if c.oauthStateStore == nil || !c.oauthStateStore.VerifyBinding(state, getAuthCookie(r, "scandrix_oauth_state")) {
		http.Error(w, `{"error":"OAuth state does not match this browser session"}`, http.StatusForbidden)
		return
	}

	// Consume the state and recover the PKCE verifier and optional link target bound to it.
	stateData, ok := c.oauthStateStore.ConsumeStatePayload(state, provider)
	if !ok || stateData == nil {
		http.Error(w, `{"error":"invalid or expired OAuth state parameter"}`, http.StatusForbidden)
		return
	}
	codeVerifier := stateData.CodeVerifier
	nonce := stateData.Nonce
	frontendOrigin := stateData.FrontendOrigin
	redirectPath := stateData.RedirectPath

	oauthProfile, err := c.oauthService.ExchangeCodeWithPKCE(r.Context(), provider, code, codeVerifier)
	if err != nil {
		slog.Warn("OAuth code exchange failed", "provider", provider, "error", err)
		http.Error(w, `{"error":"OAuth authentication failed"}`, http.StatusUnauthorized)
		return
	}
	_ = nonce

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
				http.Error(w, `{"error":"invalid workspace link context"}`, http.StatusForbidden)
				return
			}
			linkedUser, err := c.repo.GetUserByID(r.Context(), linkUserID)
			if err != nil || linkedUser == nil || linkedUser.OrganizationID == nil || *linkedUser.OrganizationID != linkWsID {
				http.Error(w, `{"error":"authenticated user does not belong to target workspace"}`, http.StatusForbidden)
				return
			}
			ws, wsLookupErr := c.repo.GetWorkspaceByID(r.Context(), linkWsID)
			if wsLookupErr != nil || ws == nil {
				http.Error(w, `{"error":"target workspace not found"}`, http.StatusForbidden)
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
				http.Error(w, `{"error":"OAuth account email is not permitted"}`, http.StatusForbidden)
				return
			}
			if c.isSAMLRequired(r.Context(), cleanEmail, uuid.Nil) {
				c.respondOAuthSAMLRequired(w, r, frontendOrigin)
				return
			}
			user, err := c.repo.GetUserByEmail(r.Context(), cleanEmail)
			if err != nil {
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
				}
				if err != nil || user == nil {
					slog.Error("Failed creating user account from OAuth", "error", err, "email_hash", hashEmailKey(cleanEmail))
					http.Error(w, `{"error":"failed creating user account from OAuth"}`, http.StatusInternalServerError)
					return
				}
			}
			if user.Status == "pending_email" {
				if !c.activatePendingOAuthAccount(r.Context(), user) {
					http.Error(w, `{"error":"account email confirmation failed"}`, http.StatusForbidden)
					return
				}
			} else if user.Status != "active" {
				http.Error(w, `{"error":"account is inactive or unavailable"}`, http.StatusForbidden)
				return
			}
			userID = user.UUID
			if user.OrganizationID != nil && *user.OrganizationID != uuid.Nil {
				wsID = *user.OrganizationID
			} else {
				http.Error(w, `{"error":"user is not assigned to an active workspace"}`, http.StatusForbidden)
				return
			}
			userRole = models.UserRole(user.Role)
			sessionEmail = user.Email
			if err := c.repo.TouchAccountActivity(r.Context(), wsID, user.Email); err != nil {
				slog.Warn("Failed touching user last_active_at on OAuth", "workspace_id", wsID, "email_hash", hashEmailKey(user.Email), "error", err)
			}
		}
	} else {
		http.Error(w, `{"error":"internal: database not available for OAuth flow"}`, http.StatusInternalServerError)
		return
	}

	if c.isSAMLRequired(r.Context(), sessionEmail, wsID) {
		c.respondOAuthSAMLRequired(w, r, frontendOrigin)
		return
	}

	accessToken, refreshToken, err := c.authService.GenerateTokenPairWithEmail(userID, wsID, userRole, sessionEmail)
	if err != nil {
		http.Error(w, `{"error":"failed generating tokens"}`, http.StatusInternalServerError)
		return
	}

	if c.repo != nil {
		_ = c.repo.CreateRefreshToken(r.Context(), userID, refreshToken, time.Now().Add(30*24*time.Hour))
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
				_ = c.repo.UpsertIntegrationConnection(r.Context(), wsID, providerModel, accountName, oauthProfile.AccessToken, true, 0)
			}
		}
	}

	// Complete CLI device login if session cookie exists
	if cliCode := getAuthCookie(r, "scandrix_cli_code"); cliCode != "" && c.deviceFlow != nil {
		profile := &models.AccountProfile{
			ID:          userID,
			WorkspaceID: wsID,
			Email:       sessionEmail,
			Role:        userRole,
		}
		_ = c.deviceFlow.CompleteDeviceLogin(r.Context(), cliCode, accessToken, refreshToken, profile)
	}

	// Set session cookie for same-origin API callers
	setAuthCookie(w, r, "scandrix_token", accessToken, int(auth.DefaultAccessTokenTTL.Seconds()))

	if r.Method == http.MethodGet {
		if getAuthCookie(r, "scandrix_cli_code") != "" {
			cliBase := c.resolveAllowedFrontendOrigin(frontendOrigin)
			if cliBase == "" {
				cliBase = strings.TrimRight(c.appBaseURL, "/")
			}
			http.Redirect(w, r, cliBase+"/cli/authorize?status=approved", http.StatusFound)
			return
		}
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
				Role:         string(userRole),
				RedirectPath: redirectPath,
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
		ExpiresIn:    86400,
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
		http.Error(w, `{"error":"OAuth state store unavailable"}`, http.StatusServiceUnavailable)
		return
	}

	var req struct {
		Code string `json:"code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Code) == "" {
		http.Error(w, `{"error":"handoff code is required"}`, http.StatusBadRequest)
		return
	}

	session, ok := c.oauthStateStore.ConsumeHandoffSession(strings.TrimSpace(req.Code))
	if !ok || session == nil {
		http.Error(w, `{"error":"invalid or expired OAuth handoff code"}`, http.StatusUnauthorized)
		return
	}

	userUUID, _ := uuid.Parse(session.UserID)
	wsUUID, _ := uuid.Parse(session.WorkspaceID)

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"accessToken":  session.AccessToken,
		"refreshToken": session.RefreshToken,
		"tokenType":    "Bearer",
		"expiresIn":    86400,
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
