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
	authsvc "github.com/scandrix/backend/internal/api/services/auth"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/auth/cliauth"
	"github.com/scandrix/backend/internal/auth/clitokens"
	"github.com/scandrix/backend/internal/auth/mailer"
	"github.com/scandrix/backend/internal/auth/oauth"
	"github.com/scandrix/backend/internal/auth/sso"
	"github.com/scandrix/backend/internal/cache"
	"github.com/scandrix/backend/internal/cache/limiter"
	"github.com/scandrix/backend/internal/database"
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
	SaveAPIKey(ctx context.Context, id, workspaceID uuid.UUID, name, keyHash, prefix string, expiresAt *time.Time) error
	UpsertIntegrationConnection(ctx context.Context, wsID uuid.UUID, provider models.SCMProvider, accountName, tokenPlain string, isConnected bool, repoCount int) error
	VerifyCLIToken(ctx context.Context, rawKey string) (workspaceID uuid.UUID, profile *models.AccountProfile, err error)
	GetWorkspaceByID(ctx context.Context, id uuid.UUID) (*models.Workspace, error)
	GetTeamByID(ctx context.Context, wsID, id uuid.UUID) (*models.Team, error)
	ListTeams(ctx context.Context, wsID uuid.UUID) ([]models.Team, error)
	GetOrganizationByEmailDomain(ctx context.Context, domain string) (*uuid.UUID, error)
	ListAPIKeys(ctx context.Context, workspaceID uuid.UUID) ([]*models.TeamCLIKey, error)
	RevokeAPIKey(ctx context.Context, workspaceID, keyID uuid.UUID) error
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

// AuthController handles identity, login, tokens, CLI API keys, OAuth, SAML, and device flows.
type AuthController struct {
	authService            *auth.Authenticator
	tokenService           *authsvc.TokenService
	verificationService    *authsvc.VerificationService
	rateLimiter            limiter.RateLimiter
	registerRateLimiter    limiter.RateLimiter
	accountLimiter         limiter.RateLimiter
	cacheClient            *cache.Client
	repo                   AuthRepository
	deviceFlow             *cliauth.DeviceFlowManager
	oauthService           *oauth.OAuthService
	oauthStateStore        *oauth.StateStore
	samlHandler            *sso.SAMLHandler
	mailer                 mailer.EmailSender
	appBaseURL             string
	jwtSecret              string
	cliTokenService        *clitokens.TokenService
	loopbackMgr            *cliauth.LoopbackManager
	helpdeskSvc            *auth.HelpdeskTokenService
	deviceQuota            *auth.DeviceManager
	domainVerifier         *sso.DomainVerifierService
	testWorkbench          *sso.SSOTestSessionWorkbench
	samlRequirementChecker func(ctx context.Context, email string, wsID uuid.UUID) (bool, error)
	trialStarter           AuthTrialStarter
	emailWG                sync.WaitGroup

	// Registration anti-abuse & security controls
	requireEmailVerification bool
	blockedEmailDomains      []string
	turnstileSecretKey       string
	allowedOrigins           []string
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
	tb := limiter.NewTokenBucketLimiter(authRateLimitConfig())
	regLimiter := limiter.NewTokenBucketLimiter(registerRateLimitConfig())
	acctLimiter := limiter.NewTokenBucketLimiter(limiter.RateLimitConfig{
		Capacity:          15,
		RefillRatePerSec:  0.25,
		ExpirationTimeout: 15 * time.Minute,
	})
	saml := sso.NewSAMLHandler()
	return &AuthController{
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
		loopbackMgr:              cliauth.NewLoopbackManager(defaultAppBaseURL()),
		deviceQuota:              auth.NewDeviceManager(nil, 10),
		requireEmailVerification: isProductionEnv(),
	}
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
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusForbidden)
	_ = json.NewEncoder(w).Encode(map[string]string{
		"error": "SAML SSO is required for this organization. Please sign in through your enterprise identity provider.",
		"code":  "SAML_REQUIRED",
	})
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

// SetDeviceFlowManager attaches the RFC 8628 device flow manager.
func (c *AuthController) SetDeviceFlowManager(dfm *cliauth.DeviceFlowManager) { c.deviceFlow = dfm }

// SetLoopbackManager attaches the RFC 8252 loopback authorization manager.
func (c *AuthController) SetLoopbackManager(mgr *cliauth.LoopbackManager) { c.loopbackMgr = mgr }

// SetHelpdeskTokenService attaches the RS256 single sign-on token minter for helpdesk iframe.
func (c *AuthController) SetHelpdeskTokenService(svc *auth.HelpdeskTokenService) { c.helpdeskSvc = svc }

// SetDeviceManager attaches the hardware tracking and device quota manager.
func (c *AuthController) SetDeviceManager(dm *auth.DeviceManager) { c.deviceQuota = dm }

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

// SetAllowedOrigins sets explicit allowed frontend redirect base URLs.
func (c *AuthController) SetAllowedOrigins(origins []string) { c.allowedOrigins = origins }

// SetCLITokenService injects durable CLI token lifecycle management.
func (c *AuthController) SetCLITokenService(svc *clitokens.TokenService) { c.cliTokenService = svc }

// SSOTestWorkbench returns the live SSO verification test session manager.
func (c *AuthController) SSOTestWorkbench() *sso.SSOTestSessionWorkbench { return c.testWorkbench }

// DomainVerifier returns the DNS TXT / token domain ownership verifier service.
func (c *AuthController) DomainVerifier() *sso.DomainVerifierService { return c.domainVerifier }

// Routes registers all authentication, SSO, MFA, OAuth, and CLI auth endpoints.
func (c *AuthController) Routes() chi.Router {
	r := chi.NewRouter()

	r.Group(func(rl chi.Router) {
		rl.Use(c.rateLimitMiddleware)
		rl.Get("/cli/validate-key", c.HandleValidateCLIKey)
		rl.Post("/cli/validate-key", c.HandleValidateCLIKey)
		rl.Get("/cli/auth/login-info", c.HandleCLILoginInfo)
		rl.Get("/cli/login-info", c.HandleCLILoginInfo)
		rl.Get("/sso/check", c.HandleSSOCheck)
		rl.Get("/auth/sso/check", c.HandleSSOCheck)
		rl.Get("/sso/login/{organizationId}", c.HandleSAMLLogin)
		rl.Post("/sso/saml/callback/{organizationId}", c.HandleSAMLACS)
		rl.Post("/sso/test-connection/callback", c.HandleSSOConnectionTestCallback)
		rl.Post("/cli/device/initiate", c.handleDeviceInitiate)
		rl.Get("/cli/device/poll", c.handleDevicePoll)
		rl.Get("/cli/authorize", c.HandleCLIAuthorizePage)
		rl.Post("/cli/authorize/approve", c.HandleCLIAuthorizeApprove)
		rl.Post("/cli/loopback/initiate", c.handleLoopbackInitiate)
		rl.Get("/cli/loopback/poll", c.handleLoopbackPoll)
		rl.Post("/cli/auth/login-init", c.handleLoopbackInitiate)
		rl.Post("/cli/auth/device-init", c.HandleCLIDeviceInit)
		rl.Get("/cli/auth/login-poll", c.HandleCLILoginPoll)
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
		pr.Get("/me", c.handleMe)
		pr.Get("/mfa/status", c.handleMFAStatus)
		pr.Post("/mfa/enroll", c.handleMFAEnroll)
		pr.Post("/mfa/setup", c.handleMFAEnroll)
		pr.Post("/mfa/verify-setup", c.handleMFAVerifySetup)
		pr.Post("/mfa/disable", c.handleMFADisable)
		pr.Post("/mfa/backup-codes", c.handleMFARegenerateBackupCodes)
		pr.Get("/cli-keys", c.handleListCLIKeys)
		pr.Post("/cli-keys", c.handleCreateCLIKey)
		pr.Delete("/cli-keys/{keyId}", c.handleRevokeCLIKey)
		pr.Post("/cli/device/complete", c.handleDeviceComplete)
		pr.Post("/cli/auth/login-complete", c.HandleCLILoginComplete)
		pr.Post("/oauth/{provider}/link-intent", c.handleCreateOAuthLinkIntent)
		pr.Get("/helpdesk-token", c.handleGenerateHelpdeskToken)
		pr.Post("/helpdesk-token", c.handleGenerateHelpdeskToken)
		pr.Post("/api/v1/auth/helpdesk-token", c.handleGenerateHelpdeskToken)
		pr.Post("/sso/domains/request-verification", c.HandleRequestDomainVerification)
		pr.Get("/sso/domains/status", c.HandleGetDomainStatus)
		pr.Post("/sso/domains/verify-dns", c.HandleVerifyDomainDNS)
		pr.Post("/sso/domains/confirm-token", c.HandleConfirmDomainToken)
		pr.Post("/sso/test-connection/start", c.HandleStartSSOConnectionTest)
		pr.Get("/sso/test-connection/result", c.HandleGetSSOConnectionTestResult)
	})

	return r
}

func (c *AuthController) handleMe(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}
	profile, ok := auth.AccountProfileFromContext(r.Context())
	if !ok || profile == nil {
		http.Error(w, `{"error":"missing user context"}`, http.StatusUnauthorized)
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
