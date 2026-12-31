package controllers

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	scandrixMiddleware "github.com/scandrix/backend/internal/api/middleware"
	authsvc "github.com/scandrix/backend/internal/api/services/auth"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/auth/mailer"
	"github.com/scandrix/backend/internal/auth/oauth"
	"github.com/scandrix/backend/internal/auth/sso"
	"github.com/scandrix/backend/internal/cache"
	"github.com/scandrix/backend/internal/cache/limiter"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/enterprise/license"
	"github.com/scandrix/backend/internal/enterprise/rbac"
	"github.com/scandrix/backend/internal/platform/ipintel"
	"github.com/scandrix/backend/pkg/models"
)

// base64Encoding is the URL-safe, no-padding base64 decoder for reset tokens.
var base64Encoding = base64.RawURLEncoding

// AuthRepository defines the data access contract for user authentication, sessions, and tokens (Clean Architecture).
type AuthRepository interface {
	GetUserByEmail(ctx context.Context, email string) (*database.UserRecord, error)
	UpdateUserPassword(ctx context.Context, email, passwordHash string) error
	TouchAccountActivity(ctx context.Context, wsID uuid.UUID, email string) error
	CreateRefreshToken(ctx context.Context, userUUID uuid.UUID, token string, expiryDate time.Time) error
	CreateWorkspaceWithUser(ctx context.Context, ws *models.Workspace, userEmail, passwordHash, role, name string) (*database.UserRecord, error)
	UpdateUserStatus(ctx context.Context, userUUID uuid.UUID, status string) error
	ConfirmUserEmail(ctx context.Context, userID uuid.UUID, email string) error
	GetRefreshToken(ctx context.Context, token string) (*database.RefreshTokenRecord, error)
	InvalidateAllUserRefreshTokens(ctx context.Context, userUUID uuid.UUID) error
	MarkRefreshTokenUsed(ctx context.Context, token string) error
	GetUserByID(ctx context.Context, userUUID uuid.UUID) (*database.UserRecord, error)
	UpsertIntegrationConnection(ctx context.Context, wsID uuid.UUID, provider models.SCMProvider, accountName, tokenPlain string, isConnected bool, repoCount int) error
	GetWorkspaceByID(ctx context.Context, id uuid.UUID) (*models.Workspace, error)
	GetTeamByID(ctx context.Context, wsID, id uuid.UUID) (*models.Team, error)
	ListTeams(ctx context.Context, wsID uuid.UUID) ([]models.Team, error)
	GetOrganizationByEmailDomain(ctx context.Context, domain string) (*uuid.UUID, error)
	RevokeAccessTokensUpTo(ctx context.Context, userID uuid.UUID, cutoffIssuedAt int64) error
	IsAccessTokenRevoked(ctx context.Context, userID uuid.UUID, issuedAt int64) (bool, error)
	RotateRefreshTokenSession(ctx context.Context, oldToken, newToken string, expiry time.Time) (*database.UserRecord, error)
}

type atomicWorkspaceRegisterRepo interface {
	CreateWorkspaceWithUserAndStatus(ctx context.Context, ws *models.Workspace, email, passwordHash, role, displayName, initialStatus string) (*database.UserRecord, error)
}

type verificationTokenRepo interface {
	CreateEmailVerificationToken(ctx context.Context, userID uuid.UUID, email, rawToken string, ttl time.Duration) error
	ConsumeEmailVerificationTokenAndConfirm(ctx context.Context, rawToken string) (*database.UserRecord, error)
}

type atomicPasswordResetRepo interface {
	ResetUserPassword(ctx context.Context, userID uuid.UUID, expectedHash, newHash string) error
}

// AuthTrialStarter initializes complimentary workspace trials and idempotent start notifications upon account activation.
type AuthTrialStarter = authsvc.TrialStarter

// SignupIPInspector checks registering client IPs for Tor/abuse/hosting signals and geolocation.
type SignupIPInspector interface {
	IsEnabled() bool
	AssessIP(ctx context.Context, ip string) (*ipintel.Assessment, error)
}

// AuthController handles identity, login, tokens, OAuth, SAML, and MFA flows.
type AuthController struct {
	authService            *auth.Authenticator
	tokenService           *authsvc.TokenService
	verificationService    *authsvc.VerificationService
	rateLimiter            limiter.RateLimiter
	registerRateLimiter    limiter.RateLimiter
	accountLimiter         limiter.RateLimiter
	cacheClient            *cache.Client
	repo                   AuthRepository
	oauthService           *oauth.OAuthService
	oauthStateStore        *oauth.StateStore
	samlHandler            *sso.SAMLHandler
	mailer                 mailer.EmailSender
	appBaseURL             string
	jwtSecret              string
	helpdeskSvc            *auth.HelpdeskTokenService
	domainVerifier         *sso.DomainVerifierService
	testWorkbench          *sso.SSOTestSessionWorkbench
	samlRequirementChecker func(ctx context.Context, email string, wsID uuid.UUID) (bool, error)
	trialStarter           AuthTrialStarter
	emailWG                sync.WaitGroup

	// Registration anti-abuse & security controls
	requireEmailVerification bool
	blockedEmailDomains      []string
	turnstileSecretKey       string
	turnstileVerifyFn        func(ctx context.Context, secret, token, remoteIP string) error
	ipInspector              SignupIPInspector
	allowedOrigins           []string
	entitlementResolver      *license.Resolver
	policyEngine             *rbac.PolicyEngine
	stepUpMaxAge             time.Duration
	requireSSOFeatureGate    bool
}

func authRateLimitConfig() limiter.RateLimitConfig {
	capacity := 10
	refill := 0.1
	if s := os.Getenv("AUTH_RATE_LIMIT_CAPACITY"); s != "" {
		if v, err := strconv.Atoi(s); err == nil && v > 0 {
			capacity = v
			refill = float64(v)
		}
	} else if os.Getenv("APP_ENV") == "development" || os.Getenv("API_NODE_ENV") == "development" || os.Getenv("ENV") == "development" {
		capacity = 250
		refill = 50.0
	}
	return limiter.RateLimitConfig{
		Capacity:          float64(capacity),
		RefillRatePerSec:  refill,
		ExpirationTimeout: 15 * time.Minute,
	}
}

func registerRateLimitConfig() limiter.RateLimitConfig {
	capacity := 3
	refill := 0.001
	if s := os.Getenv("REGISTER_RATE_LIMIT_CAPACITY"); s != "" {
		if v, err := strconv.Atoi(s); err == nil && v > 0 {
			capacity = v
			refill = float64(v)
		}
	} else if os.Getenv("APP_ENV") == "development" || os.Getenv("API_NODE_ENV") == "development" || os.Getenv("ENV") == "development" {
		capacity = 100
		refill = 25.0
	}
	return limiter.RateLimitConfig{
		Capacity:          float64(capacity),
		RefillRatePerSec:  refill,
		ExpirationTimeout: 2 * time.Hour,
	}
}

// NewAuthController initializes the auth controller with token bucket rate limiting and DB access.
func NewAuthController(authService *auth.Authenticator, repo AuthRepository) *AuthController {
	if isNilInterface(repo) {
		repo = nil
	}
	tb := limiter.RedisTokenBucket(nil, authRateLimitConfig())
	regLimiter := limiter.RedisTokenBucket(nil, registerRateLimitConfig())
	acctLimiter := limiter.RedisTokenBucket(nil, limiter.RateLimitConfig{
		Capacity:          15,
		RefillRatePerSec:  0.25,
		ExpirationTimeout: 15 * time.Minute,
	})
	saml := sso.NewSAMLHandler()
	ctrl := &AuthController{
		authService:              authService,
		tokenService:             authsvc.NewTokenService(authService),
		verificationService:      authsvc.NewVerificationService(),
		rateLimiter:              tb,
		registerRateLimiter:      regLimiter,
		accountLimiter:           acctLimiter,
		repo:                     repo,
		samlHandler:              saml,
		domainVerifier:           sso.NewDomainVerifierService(nil, domainVerificationCloudMode()),
		testWorkbench:            sso.NewSSOTestSessionWorkbench(saml, nil),
		appBaseURL:               defaultAppBaseURL(),
		requireEmailVerification: isProductionEnv(),
		policyEngine:             rbac.NewPolicyEngine(),
		stepUpMaxAge:             scandrixMiddleware.LoadStepUpMaxAgeFromEnv(),
	}
	if ts, ok := any(repo).(AuthTrialStarter); ok && !isNilInterface(ts) {
		ctrl.trialStarter = ts
	}
	return ctrl
}

// SetSAMLRequirementChecker overrides SSO domain/workspace enforcement lookups (primarily for tests).
func (c *AuthController) SetSAMLRequirementChecker(fn func(ctx context.Context, email string, wsID uuid.UUID) (bool, error)) {
	c.samlRequirementChecker = fn
}

func (c *AuthController) isSAMLRequired(ctx context.Context, email string, wsID uuid.UUID) bool {
	if c == nil {
		return false
	}
	if c.samlRequirementChecker != nil {
		req, err := c.samlRequirementChecker(ctx, email, wsID)
		return err == nil && req
	}
	if c.repo == nil {
		return false
	}
	if checker, ok := c.repo.(interface {
		IsSAMLRequired(ctx context.Context, email string, wsID uuid.UUID) (bool, error)
	}); ok {
		req, err := checker.IsSAMLRequired(ctx, email, wsID)
		return err == nil && req
	}
	if at := strings.LastIndex(strings.TrimSpace(email), "@"); at != -1 && at+1 < len(email) {
		domain := strings.ToLower(strings.TrimSpace(email[at+1:]))
		if ssoLookup, ok := c.repo.(interface {
			FindWorkspaceIDBySSODomain(ctx context.Context, domain string) (uuid.UUID, bool, error)
		}); ok {
			_, req, err := ssoLookup.FindWorkspaceIDBySSODomain(ctx, domain)
			return err == nil && req
		}
	}
	return false
}

func writeSAMLRequiredError(w http.ResponseWriter) {
	writeJSONErrorWithCode(w, nil, http.StatusForbidden, "SAML_REQUIRED",
		"SAML SSO is required for this organization. Please sign in through your enterprise identity provider.", nil)
}

func defaultAppBaseURL() string {
	if u := os.Getenv("APP_BASE_URL"); u != "" {
		return strings.TrimRight(u, "/")
	}
	return "http://localhost:3000"
}

func domainVerificationCloudMode() bool {
	for _, k := range []string{"CLOUD_MODE", "API_CLOUD_MODE"} {
		v := strings.ToLower(strings.TrimSpace(os.Getenv(k)))
		if v == "false" || v == "0" || v == "no" {
			return false
		}
	}
	return true
}

// SetTrialStarter attaches optional trial lifecycle provisioning on registration/activation.
func (c *AuthController) SetTrialStarter(starter AuthTrialStarter) {
	if c != nil {
		c.trialStarter = starter
	}
}

func (c *AuthController) initializeWorkspaceTrialOnActivation(ctx context.Context, wsID uuid.UUID, recipientEmail, recipientName, orgName string) {
	if c == nil || c.verificationService == nil {
		return
	}
	days, credits := resolveTrialConfigDefaults()
	c.verificationService.InitializeWorkspaceTrial(
		ctx,
		c.trialStarter,
		c.mailer,
		normalizeMailBaseURL(c.appBaseURL),
		wsID,
		recipientEmail,
		recipientName,
		orgName,
		days,
		credits,
	)
}

// WaitPendingEmails blocks until in-flight asynchronous auth emails settle (used by tests).
func (c *AuthController) WaitPendingEmails() {
	if c == nil {
		return
	}
	c.emailWG.Wait()
}

func (c *AuthController) dispatchEmailConfirmationAsync(recipientEmail, confirmURL, failureEvent string) {
	if c == nil || c.mailer == nil {
		return
	}
	c.emailWG.Add(1)
	go func() {
		defer c.emailWG.Done()
		defer func() {
			if rec := recover(); rec != nil {
				slog.Error("auth.email.confirmation_panic", "event", failureEvent, "panic", rec)
			}
		}()
		sendCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if mailErr := c.mailer.SendEmailConfirmation(sendCtx, recipientEmail, confirmURL); mailErr != nil {
			slog.Error(failureEvent,
				"event", failureEvent,
				"email_hash", hashEmailKey(recipientEmail),
				"error", mailErr,
			)
		}
	}()
}

// SetSAMLHandler configures the SAML 2.0 Identity Provider handler.
func (c *AuthController) SetSAMLHandler(handler *sso.SAMLHandler) { c.samlHandler = handler }

// SetEntitlementResolver configures the authoritative license/seat resolver for SSO JIT provisioning.
func (c *AuthController) SetEntitlementResolver(resolver *license.Resolver) {
	c.entitlementResolver = resolver
}

// WithSSOGuards attaches Owner RBAC, step-up authentication max-age, and FeatureSSOSAML gating for SSO admin routes.
func (c *AuthController) WithSSOGuards(pe *rbac.PolicyEngine, resolver *license.Resolver, stepUpMaxAge time.Duration) *AuthController {
	if c == nil {
		return nil
	}
	if pe != nil {
		c.policyEngine = pe
	}
	c.entitlementResolver = resolver
	c.stepUpMaxAge = stepUpMaxAge
	c.requireSSOFeatureGate = true
	return c
}

// SetDomainVerificationStore attaches PostgreSQL persistence to the SSO domain verifier.
func (c *AuthController) SetDomainVerificationStore(store sso.DomainVerificationStore) {
	if c != nil && c.domainVerifier != nil && !isNilInterface(store) {
		c.domainVerifier.WithStore(store)
	}
}

// WithRedis attaches shared Redis state to the SSO workbench across API replicas.
func (c *AuthController) WithRedis(rdb *redis.Client) *AuthController {
	if c != nil && c.testWorkbench != nil && rdb != nil {
		c.testWorkbench.AttachRedis(rdb)
	}
	return c
}

// SetHelpdeskTokenService attaches the RS256 single sign-on token minter for helpdesk iframe.
func (c *AuthController) SetHelpdeskTokenService(svc *auth.HelpdeskTokenService) { c.helpdeskSvc = svc }

// SetOAuthService attaches the OAuth 2.0 social login provider with a CSRF state store.
func (c *AuthController) SetOAuthService(svc *oauth.OAuthService) {
	c.oauthService = svc
	if c.oauthStateStore == nil {
		c.oauthStateStore = oauth.NewStateStore(10 * time.Minute)
	}
}

// SetOAuthStateStore attaches a custom or distributed Redis-backed OAuth state store.
func (c *AuthController) SetOAuthStateStore(store *oauth.StateStore) { c.oauthStateStore = store }

// SetMailer attaches the transactional email sender for password reset links.
func (c *AuthController) SetMailer(m mailer.EmailSender) { c.mailer = m }

// SetAppBaseURL configures the frontend web app URL for email link generation.
func (c *AuthController) SetAppBaseURL(url string) {
	if strings.TrimSpace(url) != "" {
		c.appBaseURL = strings.TrimRight(url, "/")
	}
}

// SetJWTSecret stores the signing secret for password reset & verification tokens.
func (c *AuthController) SetJWTSecret(secret string) { c.jwtSecret = secret }

func (c *AuthController) emailChangeSigningSecret() string {
	if c == nil {
		return ""
	}
	if s := auth.DerivePurposeSecret(c.jwtSecret, "scandrix:email-change:v1"); s != "" {
		return s
	}
	if c.authService != nil {
		return c.authService.EmailChangeSecret()
	}
	return ""
}

// SetRateLimiter allows customizing or injecting a test rate limiter.
func (c *AuthController) SetRateLimiter(tb limiter.RateLimiter) { c.rateLimiter = tb }

// SetRegisterRateLimiter allows customizing or injecting a test registration rate limiter.
func (c *AuthController) SetRegisterRateLimiter(tb limiter.RateLimiter) {
	c.registerRateLimiter = tb
}

// SetAccountLimiter allows customizing or injecting a test account-targeted rate limiter.
func (c *AuthController) SetAccountLimiter(tb limiter.RateLimiter) { c.accountLimiter = tb }

// SetCacheClient attaches the Redis cache client and activates distributed rate limiting across API pods.
func (c *AuthController) SetCacheClient(client *cache.Client) {
	c.cacheClient = client
	var rdb *redis.Client
	if client != nil {
		rdb = client.RawClient()
	}
	c.rateLimiter = limiter.RedisTokenBucket(rdb, authRateLimitConfig())
	c.registerRateLimiter = limiter.RedisTokenBucket(rdb, registerRateLimitConfig())
	c.accountLimiter = limiter.RedisTokenBucket(rdb, limiter.RateLimitConfig{
		Capacity:          15,
		RefillRatePerSec:  0.25,
		ExpirationTimeout: 15 * time.Minute,
	})
}

// SetRequireEmailVerification toggles email confirmation requirement before issuing access tokens.
func (c *AuthController) SetRequireEmailVerification(require bool) {
	c.requireEmailVerification = require
}

// SetBlockedEmailDomains sets custom blacklisted email domains for registration.
func (c *AuthController) SetBlockedEmailDomains(domains []string) {
	c.blockedEmailDomains = domains
}

// SetTurnstileSecretKey configures Cloudflare Turnstile secret key for bot verification.
func (c *AuthController) SetTurnstileSecretKey(key string) { c.turnstileSecretKey = key }

// SetTurnstileVerifier overrides the Turnstile verification HTTP call (e.g., for offline unit tests).
func (c *AuthController) SetTurnstileVerifier(fn func(ctx context.Context, secret, token, remoteIP string) error) {
	c.turnstileVerifyFn = fn
}

// SetIPInspector attaches a BigDataCloud (or compatible) signup IP intelligence checker.
func (c *AuthController) SetIPInspector(inspector SignupIPInspector) {
	if c != nil && !isNilInterface(inspector) {
		c.ipInspector = inspector
	} else if c != nil {
		c.ipInspector = nil
	}
}

// SetAllowedOrigins sets explicit allowed frontend redirect base URLs.
func (c *AuthController) SetAllowedOrigins(origins []string) { c.allowedOrigins = origins }

// SSOTestWorkbench returns the live SSO verification test session manager.
func (c *AuthController) SSOTestWorkbench() *sso.SSOTestSessionWorkbench { return c.testWorkbench }

// DomainVerifier returns the DNS TXT / token domain ownership verifier service.
func (c *AuthController) DomainVerifier() *sso.DomainVerifierService { return c.domainVerifier }

// Routes registers all authentication, SSO, MFA, and OAuth endpoints.
func (c *AuthController) Routes() chi.Router {
	r := chi.NewRouter()

	r.Group(func(rl chi.Router) {
		rl.Use(c.rateLimitMiddleware)
		rl.Get("/sso/check", c.HandleSSOCheck)
		rl.Get("/auth/sso/check", c.HandleSSOCheck)
		rl.Get("/sso/login/{organizationId}", c.HandleSAMLLogin)
		rl.Post("/sso/saml/callback/{organizationId}", c.HandleSAMLACS)
		rl.Get("/sso/test-connection/callback", c.HandleSSOConnectionTestCallback)
		rl.Post("/sso/test-connection/callback", c.HandleSSOConnectionTestCallback)
	})

	r.Group(func(public chi.Router) {
		public.Use(c.rateLimitMiddleware)
		public.Post("/login", c.handleLogin)
		public.Post("/mfa/challenge", c.handleMFAChallenge)
		public.Post("/mfa/verify", c.handleMFAChallenge)
		public.Post("/refresh", c.handleRefreshToken)
		public.Post("/logout", c.handleLogout)

		public.Group(func(reg chi.Router) {
			reg.Use(c.registerRateLimitMiddleware)
			reg.Post("/register", c.handleRegister)
			reg.Post("/signup", c.handleRegister)
		})

		public.Post("/confirm-email", c.handleConfirmEmail)
		public.Post("/resend-email", c.handleResendEmail)
		public.Post("/password/forgot", c.handleForgotPassword)
		public.Post("/password/reset", c.handleResetPassword)
		public.Post("/forgot-password", c.handleForgotPassword)
		public.Post("/reset-password", c.handleResetPassword)
		public.Get("/oauth/providers", c.handleOAuthProviders)
		public.Get("/oauth/{provider}/authorize", c.handleOAuthAuthorize)
		public.Get("/oauth/{provider}/callback", c.handleOAuthCallback)
		public.Post("/oauth/{provider}/callback", c.handleOAuthCallback)
		public.Post("/oauth/session", c.handleExchangeOAuthHandoff)
		public.Get("/saml/metadata", c.HandleSAMLMetadata)
		public.Get("/saml/login", c.HandleSAMLLogin)
		public.Post("/saml/acs", c.HandleSAMLACS)
	})

	r.Group(func(pr chi.Router) {
		pr.Use(c.authService.Middleware)
		pr.Use(auth.EnforceTokenScopes)
		pr.Get("/me", c.handleMe)
		pr.Get("/mfa/status", c.handleMFAStatus)
		pr.Post("/mfa/enroll", c.handleMFAEnroll)
		pr.Post("/mfa/setup", c.handleMFAEnroll)
		pr.Post("/mfa/verify-setup", c.handleMFAVerifySetup)
		pr.Post("/mfa/disable", c.handleMFADisable)
		pr.Post("/mfa/backup-codes", c.handleMFARegenerateBackupCodes)
		pe := c.policyEngine
		if pe == nil {
			pe = rbac.NewPolicyEngine()
		}
		pr.With(rbac.RequirePolicy(pe, rbac.ActionManage, rbac.ResourceIntegrations)).
			Post("/oauth/{provider}/link-intent", c.handleCreateOAuthLinkIntent)
		pr.Get("/helpdesk-token", c.handleGenerateHelpdeskToken)
		pr.Post("/helpdesk-token", c.handleGenerateHelpdeskToken)
		pr.Post("/api/v1/auth/helpdesk-token", c.handleGenerateHelpdeskToken)
		pr.Group(func(ssoAdmin chi.Router) {
			// Security (SEC-001): SSO domain ownership and test workbench require workspace Owner
			// authority (ActionManage on ResourceWorkspace), fresh step-up auth, and FeatureSSOSAML.
			ssoAdmin.Use(rbac.RequirePolicy(pe, rbac.ActionManage, rbac.ResourceWorkspace))
			ssoAdmin.Use(scandrixMiddleware.RequireStepUpAuth(c.stepUpMaxAge))
			if c.requireSSOFeatureGate || c.entitlementResolver != nil {
				ssoAdmin.Use(scandrixMiddleware.RequireFeature(c.entitlementResolver, license.FeatureSSOSAML))
			}
			ssoAdmin.Post("/sso/domains/request-verification", c.HandleRequestDomainVerification)
			ssoAdmin.Get("/sso/domains/status", c.HandleGetDomainStatus)
			ssoAdmin.Post("/sso/domains/verify-dns", c.HandleVerifyDomainDNS)
			ssoAdmin.Post("/sso/domains/confirm-token", c.HandleConfirmDomainToken)
			ssoAdmin.Post("/sso/test-connection/start", c.HandleStartSSOConnectionTest)
			ssoAdmin.Get("/sso/test-connection/result", c.HandleGetSSOConnectionTestResult)
		})
	})

	return r
}

func (c *AuthController) handleMe(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}
	profile, ok := auth.AccountProfileFromContext(r.Context())
	if !ok || profile == nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing user context", nil)
		return
	}

	if c.repo != nil {
		if profile.Email == "" {
			if user, err := c.repo.GetUserByID(r.Context(), profile.ID); err == nil && user != nil {
				profile.Email = user.Email
				profile.DisplayName = user.Email
				profile.Role = models.UserRole(user.Role)
				profile.CreatedAt = user.CreatedAt
				profile.UpdatedAt = user.UpdatedAt
			}
		}
		if avatarLookup, ok := c.repo.(interface {
			GetUserAvatarURL(ctx context.Context, userID uuid.UUID) string
		}); ok {
			if avatarURL := avatarLookup.GetUserAvatarURL(r.Context(), profile.ID); avatarURL != "" {
				profile.AvatarURL = avatarURL
			}
		}
	}
	profile.WorkspaceID = wsID

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(profile)
}

func (c *AuthController) accessTokenExpiresInSeconds() int64 {
	if c != nil && c.authService != nil {
		return c.authService.AccessTokenExpiresIn()
	}
	return 900
}

// handleGenerateHelpdeskToken mints a short-lived RS256 single sign-on token for the helpdesk iframe.
func (c *AuthController) handleGenerateHelpdeskToken(w http.ResponseWriter, r *http.Request) {
	if c.helpdeskSvc == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "helpdesk SSO service not configured", nil)
		return
	}

	profile, ok := auth.AccountProfileFromContext(r.Context())
	if !ok || profile == nil {
		writeJSONError(w, r, http.StatusUnauthorized, "authenticated user required", nil)
		return
	}
	if profile.Email == "" && c.repo != nil {
		if u, err := c.repo.GetUserByID(r.Context(), profile.ID); err == nil && u != nil {
			profile.Email = u.Email
			profile.Role = models.UserRole(u.Role)
		}
	}

	token, err := c.helpdeskSvc.GenerateHelpdeskToken(profile)
	if err != nil {
		slog.Error("Failed generating helpdesk token", "error", err, "user_id", profile.ID)
		writeJSONError(w, r, http.StatusInternalServerError, "failed generating helpdesk SSO token", nil)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"token":      token,
		"token_type": "Bearer",
		"expires_in": 300,
	})
}
