package controllers

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/redis/go-redis/v9"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/api/dtos"
	scandrixMiddleware "github.com/scandrix/backend/internal/api/middleware"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/auth/cliauth"
	"github.com/scandrix/backend/internal/auth/clitokens"
	"github.com/scandrix/backend/internal/auth/mailer"
	"github.com/scandrix/backend/internal/auth/oauth"
	"github.com/scandrix/backend/internal/auth/sso"
	"github.com/scandrix/backend/internal/cache"
	"github.com/scandrix/backend/internal/cache/limiter"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/notifications/templates"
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
	// RevokeAccessTokensUpTo invalidates every outstanding access token for the
	// user up to a cutoff. Used by logout so a copied bearer token stops working
	// immediately instead of surviving for its full lifetime (F-18).
	RevokeAccessTokensUpTo(ctx context.Context, userID uuid.UUID, cutoffIssuedAt int64) error
	// IsAccessTokenRevoked backs the middleware's revocation check (F-18).
	// A returned error is not "not revoked": the caller rejects the request.
	IsAccessTokenRevoked(ctx context.Context, userID uuid.UUID, issuedAt int64) (bool, error)
	// RotateRefreshTokenSession atomically rotates the refresh token and detects reuse.
	RotateRefreshTokenSession(ctx context.Context, oldToken, newToken string, expiry time.Time) (*database.UserRecord, error)
}

// atomicWorkspaceRegisterRepo is optionally implemented by *database.Repository
// to provision a workspace and user with an explicit initial status in one TX.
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

// AuthController handles identity, login, tokens, CLI API keys, OAuth, SAML, and device flows.
type AuthController struct {
	authService            *auth.Authenticator
	rateLimiter            limiter.RateLimiter
	registerRateLimiter    limiter.RateLimiter
	accountLimiter         limiter.RateLimiter
	cacheClient            *cache.Client
	failedLock             sync.Mutex
	failedLogins           map[string]*failedLoginEntry
	mfaChallengeLock       sync.Mutex
	mfaChallengeUsed       map[string]int64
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
	samlReplayLock         sync.Mutex
	samlReplayCache        map[string]time.Time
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
		Capacity:          15,   // Max burst of 15 attempts against same account
		RefillRatePerSec:  0.25, // Refill 1 every 4 seconds
		ExpirationTimeout: 15 * time.Minute,
	})
	saml := sso.NewSAMLHandler()
	return &AuthController{
		authService:              authService,
		rateLimiter:              tb,
		registerRateLimiter:      regLimiter,
		accountLimiter:           acctLimiter,
		failedLogins:             make(map[string]*failedLoginEntry),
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

// isSAMLRequired checks if an email domain or workspace mandates active SAML SSO.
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

// domainVerificationCloudMode reports whether the deployment runs as a hosted
// multi-tenant service, which additionally requires the contact email to belong
// to the domain being verified.
//
// This was previously hardcoded to false at the construction site, so the
// hosted-only tightening silently never applied anywhere
// (AUDIT_REMEDIATION.md F-11). It now follows the same environment convention
// already used by SystemController.
func domainVerificationCloudMode() bool {
	return strings.EqualFold(os.Getenv("SCANDRIX_CLOUD_MODE"), "true") ||
		strings.EqualFold(os.Getenv("API_CLOUD_MODE"), "true")
}

// AuthTrialStarter initializes complimentary workspace trials and idempotent start notifications upon account activation.
type AuthTrialStarter interface {
	HasWorkspaceVerifiedBYOK(ctx context.Context, wsID uuid.UUID) (bool, error)
	StartWorkspaceTrial(ctx context.Context, wsID uuid.UUID, planTier string, trialDays int, baseCredits float64, byok bool) (*database.WorkspaceTrialState, error)
	MarkWorkspaceTrialStartedEmailSent(ctx context.Context, wsID uuid.UUID) (bool, error)
}

// SetTrialStarter attaches optional trial lifecycle provisioning on registration/activation.
func (c *AuthController) SetTrialStarter(starter AuthTrialStarter) {
	if c != nil {
		c.trialStarter = starter
	}
}

func (c *AuthController) initializeWorkspaceTrialOnActivation(ctx context.Context, wsID uuid.UUID, recipientEmail, recipientName, orgName string) {
	if c == nil || c.trialStarter == nil || wsID == uuid.Nil {
		return
	}
	days, credits := resolveTrialConfigDefaults()
	hasBYOK, bErr := c.trialStarter.HasWorkspaceVerifiedBYOK(ctx, wsID)
	if bErr != nil {
		hasBYOK = false
	}
	state, err := c.trialStarter.StartWorkspaceTrial(ctx, wsID, "teams_managed", days, credits, hasBYOK)
	if err != nil || state == nil {
		slog.Warn("auth.trial.auto_start_failed", "workspace_id", wsID, "error", err)
		return
	}
	if c.mailer == nil || strings.TrimSpace(recipientEmail) == "" {
		return
	}
	claimed, claimErr := c.trialStarter.MarkWorkspaceTrialStartedEmailSent(ctx, wsID)
	if claimErr != nil || !claimed {
		return
	}
	if strings.TrimSpace(recipientName) == "" {
		recipientName = emailLocalPart(recipientEmail)
	}
	if strings.TrimSpace(orgName) == "" {
		orgName = "Your Workspace"
	}
	var endDate time.Time
	if strings.TrimSpace(state.TrialEnd) != "" {
		if parsed, pErr := time.Parse(time.RFC3339, strings.TrimSpace(state.TrialEnd)); pErr == nil {
			endDate = parsed
		}
	}
	dashURL := normalizeMailBaseURL(c.appBaseURL) + "/cockpit"
	if mailErr := c.mailer.SendTrialStartedEmail(ctx, recipientEmail, templates.TrialStartedDetails{
		RecipientName:      recipientName,
		OrgName:            orgName,
		PlanTier:           "Teams Plan",
		TrialDays:          days,
		TrialEndDate:       endDate,
		IncludedCreditsUSD: credits,
		BYOK:               hasBYOK,
		DashboardURL:       dashURL,
	}); mailErr != nil {
		slog.Warn("auth.email.trial_started_failed", "workspace_id", wsID, "error", mailErr)
	}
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
func (c *AuthController) SetSAMLHandler(handler *sso.SAMLHandler) {
	c.samlHandler = handler
}

// SetDeviceFlowManager attaches the RFC 8628 device flow manager.
func (c *AuthController) SetDeviceFlowManager(dfm *cliauth.DeviceFlowManager) {
	c.deviceFlow = dfm
}

// SetLoopbackManager attaches the RFC 8252 loopback authorization manager.
func (c *AuthController) SetLoopbackManager(mgr *cliauth.LoopbackManager) {
	c.loopbackMgr = mgr
}

// SetHelpdeskTokenService attaches the RS256 single sign-on token minter for helpdesk iframe.
func (c *AuthController) SetHelpdeskTokenService(svc *auth.HelpdeskTokenService) {
	c.helpdeskSvc = svc
}

// SetDeviceManager attaches the hardware tracking and device quota manager.
func (c *AuthController) SetDeviceManager(dm *auth.DeviceManager) {
	c.deviceQuota = dm
}

// SetOAuthService attaches the OAuth 2.0 social login provider with a CSRF state store.
func (c *AuthController) SetOAuthService(svc *oauth.OAuthService) {
	c.oauthService = svc
	if c.oauthStateStore == nil {
		c.oauthStateStore = oauth.NewStateStore(10 * time.Minute)
	}
}

// SetOAuthStateStore attaches a custom or distributed Redis-backed OAuth state store.
func (c *AuthController) SetOAuthStateStore(store *oauth.StateStore) {
	c.oauthStateStore = store
}

// SetMailer attaches the transactional email sender for password reset links.
func (c *AuthController) SetMailer(m mailer.EmailSender) {
	c.mailer = m
}

// SetAppBaseURL configures the frontend web app URL for email link generation.
func (c *AuthController) SetAppBaseURL(url string) {
	if strings.TrimSpace(url) != "" {
		c.appBaseURL = strings.TrimRight(url, "/")
	}
}

// SetJWTSecret stores the signing secret for password reset token verification.
func (c *AuthController) SetJWTSecret(secret string) {
	c.jwtSecret = secret
}

// emailChangeSigningSecret returns a domain-separated secret for single-use
// email-change confirmation tokens, falling back to Authenticator key material
// when SetJWTSecret was omitted (e.g. minimal unit-test wiring).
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
func (c *AuthController) SetRateLimiter(tb limiter.RateLimiter) {
	c.rateLimiter = tb
}

// SetRegisterRateLimiter allows customizing or injecting a test registration rate limiter.
func (c *AuthController) SetRegisterRateLimiter(tb limiter.RateLimiter) {
	c.registerRateLimiter = tb
}

// SetAccountLimiter allows customizing or injecting a test account-targeted rate limiter.
func (c *AuthController) SetAccountLimiter(tb limiter.RateLimiter) {
	c.accountLimiter = tb
}

// SetCacheClient attaches the Redis cache client and activates distributed rate limiting across API pods.
func (c *AuthController) SetCacheClient(client *cache.Client) {
	c.cacheClient = client

	var rdb *redis.Client
	if client != nil {
		rdb = client.RawClient()
	}

	// limiter.RedisTokenBucket applies the shared deployment policy: Redis-backed
	// and fail-closed outside development when a store exists, denying when one is
	// required and absent, and a plain local bucket only for single-process
	// environments.
	//
	// Previously these three buckets defaulted to per-process memory and the
	// Redis variant silently degraded to it on any outage, so a login or
	// per-account limit was really "the limit, times the replica count" and an
	// operator could not tell from logs that the control had been removed
	// (AUDIT_REMEDIATION.md F-28/F-29/F-32).
	// RedisTokenBucket never returns nil: when no shared store is available and
	// distributed limiting is required it returns an UnavailableLimiter that
	c.rateLimiter = limiter.RedisTokenBucket(rdb, authRateLimitConfig())
	// RedisTokenBucket never returns nil: when no shared store is available and
	// distributed limiting is required it returns an UnavailableLimiter that
	// fails closed, so the outcome is decided there rather than here.
	c.registerRateLimiter = limiter.RedisTokenBucket(rdb, registerRateLimitConfig())
	// RedisTokenBucket never returns nil: when no shared store is available and
	// distributed limiting is required it returns an UnavailableLimiter that
	// fails closed, so the outcome is decided there rather than here.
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
func (c *AuthController) SetTurnstileSecretKey(key string) {
	c.turnstileSecretKey = strings.TrimSpace(key)
}

// SetAllowedOrigins sets explicitly allowed frontend origins for OAuth handoff redirects.
func (c *AuthController) SetAllowedOrigins(origins []string) {
	c.allowedOrigins = append([]string(nil), origins...)
}

// SetCLITokenService attaches the token service for managed team CLI keys.
func (c *AuthController) SetCLITokenService(svc *clitokens.TokenService) {
	c.cliTokenService = svc
}

// SSOTestWorkbench returns the ephemeral SSO diagnostic test workbench.
func (c *AuthController) SSOTestWorkbench() *sso.SSOTestSessionWorkbench {
	return c.testWorkbench
}

// DomainVerifier returns the enterprise domain verifier service.
func (c *AuthController) DomainVerifier() *sso.DomainVerifierService {
	return c.domainVerifier
}

// Routes mounts the authentication endpoints with public rate limiting.
func (c *AuthController) Routes() chi.Router {
	r := chi.NewRouter()

	// Rate-limited CLI & SSO public endpoints (Master Rule 4.5)
	r.Group(func(rl chi.Router) {
		rl.Use(c.rateLimitMiddleware)

		// CLI key validation & health check
		rl.Get("/cli/validate-key", c.HandleValidateCLIKey)
		rl.Post("/cli/validate-key", c.HandleValidateCLIKey)

		// CLI auth session info for confirmation UI
		rl.Get("/cli/auth/login-info", c.HandleCLILoginInfo)
		rl.Get("/cli/login-info", c.HandleCLILoginInfo)

		// SSO check & SAML bindings
		rl.Get("/sso/check", c.HandleSSOCheck)
		rl.Get("/auth/sso/check", c.HandleSSOCheck)
		rl.Get("/sso/login/{organizationId}", c.HandleSAMLLogin)
		rl.Post("/sso/saml/callback/{organizationId}", c.HandleSAMLACS)
		rl.Post("/sso/test-connection/callback", c.HandleSSOConnectionTestCallback)

		// RFC 8628 CLI Device Authorization (public polling)
		rl.Post("/cli/device/initiate", c.handleDeviceInitiate)
		rl.Get("/cli/device/poll", c.handleDevicePoll)
		rl.Get("/cli/authorize", c.HandleCLIAuthorizePage)
		rl.Post("/cli/authorize/approve", c.HandleCLIAuthorizeApprove)

		// RFC 8252 CLI Loopback Authentication (public polling)
		rl.Post("/cli/loopback/initiate", c.handleLoopbackInitiate)
		rl.Get("/cli/loopback/poll", c.handleLoopbackPoll)
		rl.Post("/cli/auth/login-init", c.handleLoopbackInitiate)
		rl.Post("/cli/auth/device-init", c.HandleCLIDeviceInit)
		rl.Get("/cli/auth/login-poll", c.HandleCLILoginPoll)
	})

	// Rate-limited public authentication endpoints (Master Rule 4.5)
	r.Group(func(public chi.Router) {
		public.Use(c.rateLimitMiddleware)
		public.Post("/login", c.handleLogin)
		public.Post("/mfa/challenge", c.handleMFAChallenge)
		public.Post("/mfa/verify", c.handleMFAChallenge)
		public.Post("/refresh", c.handleRefreshToken)
		public.Post("/logout", c.handleLogout)

		// Registration with dedicated stricter rate limiter (Master Rule 4.5)
		public.Group(func(reg chi.Router) {
			reg.Use(c.registerRateLimitMiddleware)
			reg.Post("/register", c.handleRegister)
			reg.Post("/signup", c.handleRegister)
		})

		// Email Confirmation & Resend
		public.Post("/confirm-email", c.handleConfirmEmail)
		public.Post("/resend-email", c.handleResendEmail)

		// Password Reset (rate-limited, public)
		public.Post("/password/forgot", c.handleForgotPassword)
		public.Post("/password/reset", c.handleResetPassword)
		public.Post("/forgot-password", c.handleForgotPassword)
		public.Post("/reset-password", c.handleResetPassword)

		// OAuth 2.0 Social Logins (public)
		public.Get("/oauth/{provider}/authorize", c.handleOAuthAuthorize)
		public.Get("/oauth/{provider}/callback", c.handleOAuthCallback)
		public.Post("/oauth/{provider}/callback", c.handleOAuthCallback)
		public.Post("/oauth/session", c.handleExchangeOAuthHandoff)

		// NOTE: There is deliberately no POST /oauth route.
		//
		// A token-exchange endpoint that accepted a client-supplied email and
		// minted a session for whichever account that email resolved to was
		// removed as an unauthenticated account-takeover vector (see
		// AUDIT_REMEDIATION.md F-01). The supported flow is the provider
		// redirect above, which derives identity from the provider's own
		// verified response and never from client input.
		//
		// Do not reintroduce a route here that calls GetUserByEmail with a
		// value taken from the request body.

		// SAML 2.0 Enterprise Single Sign-On (public)
		public.Get("/saml/metadata", c.HandleSAMLMetadata)
		public.Get("/saml/login", c.HandleSAMLLogin)
		public.Post("/saml/acs", c.HandleSAMLACS)
	})

	// Protected routes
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

		// CLI device complete requires authenticated user approving the user code
		pr.Post("/cli/device/complete", c.handleDeviceComplete)
		pr.Post("/cli/auth/login-complete", c.HandleCLILoginComplete)

		// Authenticated OAuth workspace-link intent ticket minting
		pr.Post("/oauth/{provider}/link-intent", c.handleCreateOAuthLinkIntent)

		// Helpdesk RS256 SSO token generation (protected, supports GET & POST)
		pr.Get("/helpdesk-token", c.handleGenerateHelpdeskToken)
		pr.Post("/helpdesk-token", c.handleGenerateHelpdeskToken)
		pr.Post("/api/v1/auth/helpdesk-token", c.handleGenerateHelpdeskToken)

		// SSO domain & connection test administration
		pr.Post("/sso/domains/request-verification", c.HandleRequestDomainVerification)
		pr.Get("/sso/domains/status", c.HandleGetDomainStatus)
		pr.Post("/sso/domains/verify-dns", c.HandleVerifyDomainDNS)
		pr.Post("/sso/domains/confirm-token", c.HandleConfirmDomainToken)
		pr.Post("/sso/test-connection/start", c.HandleStartSSOConnectionTest)
		pr.Get("/sso/test-connection/result", c.HandleGetSSOConnectionTestResult)
	})

	return r
}

func (c *AuthController) handleLogin(w http.ResponseWriter, r *http.Request) {
	var req dtos.LoginRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Email == "" || req.Password == "" {
		http.Error(w, `{"error":"email and password are required"}`, http.StatusBadRequest)
		return
	}

	// Single shared credential path: lockout, per-account rate limit, KDF
	// verification with anti-enumeration dummy verify, failure accounting, and
	// transparent hash upgrade. See AuthenticateCredentials (AUDIT F-03).
	clientIP := scandrixMiddleware.ExtractClientIP(r)
	res := c.AuthenticateCredentials(r.Context(), req.Email, req.Password, clientIP)
	if res.Status != CredentialAuthOK {
		writeCredentialAuthFailure(w, res)
		return
	}
	user := res.User

	if user.Status != "active" {
		if user.Status == "pending_email" || user.Status == "pending_verification" || user.Status == "pending" {
			http.Error(w, `{"error":"Please verify your email address to activate your account."}`, http.StatusForbidden)
			return
		}
		http.Error(w, `{"error":"account is not active"}`, http.StatusForbidden)
		return
	}

	if user.OrganizationID == nil || *user.OrganizationID == uuid.Nil {
		http.Error(w, `{"error":"user is not assigned to an active workspace"}`, http.StatusForbidden)
		return
	}
	userID := user.UUID
	wsID := *user.OrganizationID
	userRole := models.UserRole(user.Role)
	displayName := req.Email

	if c.isSAMLRequired(r.Context(), user.Email, wsID) {
		writeSAMLRequiredError(w)
		return
	}

	if mfaEnabled, mfaErr := c.userHasMFAEnabled(r.Context(), userID); mfaErr != nil {
		http.Error(w, `{"error":"failed checking account security policy"}`, http.StatusInternalServerError)
		return
	} else if mfaEnabled {
		challengeTok, chErr := c.authService.GenerateMFAChallengeToken(userID, wsID, userRole, user.Email)
		if chErr != nil {
			http.Error(w, `{"error":"failed generating MFA challenge"}`, http.StatusInternalServerError)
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
				Email:       user.Email,
				DisplayName: displayName,
				Role:        userRole,
			},
		})
		return
	}

	// Update last_active_at activity timestamp
	if err := c.repo.TouchAccountActivity(r.Context(), wsID, user.Email); err != nil {
		slog.Warn("Failed touching user last_active_at on login", "workspace_id", wsID, "email_hash", hashEmailKey(user.Email), "error", err)
	}

	accessToken, refreshToken, err := c.authService.GenerateTokenPairWithEmail(userID, wsID, userRole, user.Email)
	if err != nil {
		http.Error(w, `{"error":"failed generating authentication tokens"}`, http.StatusInternalServerError)
		return
	}

	emailHash := hashEmailKey(req.Email)
	slog.Info("auth.login.success",
		"event", "auth.login.success",
		"client_ip", clientIP,
		"email_hash", emailHash,
		"user_id", userID,
		"workspace_id", wsID,
	)
	// Success telemetry for credential verification is emitted centrally by
	// AuthenticateCredentials so every credential path is counted exactly once.

	// Persist refresh token in database (auth table)
	if c.repo != nil {
		_ = c.repo.CreateRefreshToken(r.Context(), userID, refreshToken, time.Now().Add(30*24*time.Hour))
	}

	// Set hardened session cookie for browser logins
	setAuthCookie(w, r, "scandrix_token", accessToken, int(auth.DefaultAccessTokenTTL.Seconds()))

	expiresIn := int64(900)
	if c.authService != nil {
		expiresIn = c.authService.AccessTokenExpiresIn()
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"statusCode":   http.StatusOK,
		"accessToken":  accessToken,
		"refreshToken": refreshToken,
		"tokenType":    "Bearer",
		"expiresIn":    expiresIn,
		"user": models.AccountProfile{
			ID:          userID,
			WorkspaceID: wsID,
			Email:       req.Email,
			DisplayName: displayName,
			Role:        userRole,
			CreatedAt:   time.Now().UTC(),
			UpdatedAt:   time.Now().UTC(),
		},
		"data": map[string]any{
			"accessToken":  accessToken,
			"refreshToken": refreshToken,
			"tokenType":    "Bearer",
			"expiresIn":    expiresIn,
			"user": map[string]any{
				"id":             userID,
				"organizationId": wsID,
				"email":          req.Email,
				"name":           displayName,
				"role":           userRole,
			},
		},
	})
}

func (c *AuthController) handleRegister(w http.ResponseWriter, r *http.Request) {
	var req dtos.RegisterRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Email == "" || req.Password == "" {
		http.Error(w, `{"error":"email, password, and workspace name are required"}`, http.StatusBadRequest)
		return
	}

	// 1. Anti-bot honeypot check (Master Rule 4.5): Automated scripts filling invisible fields are dropped
	if strings.TrimSpace(req.WebsiteURL) != "" {
		http.Error(w, `{"error":"registration request could not be processed"}`, http.StatusBadRequest)
		return
	}

	// AUDIT_REMEDIATION.md F-21: this was `len(password) < 8`, so `password1`
	// was accepted. The shared policy also blocks breached and predictable
	// values and rejects the account's own email. The client is told the
	// minimum length but not which blocklist rule fired, so the list cannot be
	// used as an oracle.
	if err := auth.ValidatePassword(req.Password, req.Email, req.DisplayName, req.WorkspaceName); err != nil {
		msg := err.Error()
		if errors.Is(err, auth.ErrPasswordTooShort) {
			msg = fmt.Sprintf("password must be at least %d characters long", auth.MinPasswordLength)
		}
		http.Error(w, fmt.Sprintf(`{"error":%q}`, msg), http.StatusBadRequest)
		return
	}
	if auth.GetHashAlgo() == auth.AlgoBcrypt && len(req.Password) > auth.MaxBcryptPasswordLength {
		http.Error(w, `{"error":"password exceeds maximum allowed length of 72 bytes"}`, http.StatusBadRequest)
		return
	}

	// 2. Email syntax & disposable email domain check: Reject throwaway/temporary inboxes and sanitize delivery address
	canonicalEmail, err := auth.ValidateRegistrationEmail(req.Email, c.blockedEmailDomains)
	if err != nil {
		http.Error(w, fmt.Sprintf(`{"error":"%s"}`, err.Error()), http.StatusBadRequest)
		return
	}
	req.Email = canonicalEmail

	// Per-canonical-email throttling defeats rotating proxy blasts against a single inbox.
	if allowed, retryAfter, unavail := c.allowAccountAction(r.Context(), "register_email", hashEmailKey(req.Email)); unavail {
		w.Header().Set("Retry-After", "5")
		http.Error(w, `{"error":"rate limiter unavailable, please retry shortly"}`, http.StatusServiceUnavailable)
		return
	} else if !allowed {
		sec := int(retryAfter.Seconds())
		if sec < 1 {
			sec = 1
		}
		w.Header().Set("Retry-After", strconv.Itoa(sec))
		http.Error(w, `{"error":"too many registration attempts for this email, please retry later"}`, http.StatusTooManyRequests)
		return
	}

	// 3. Cloudflare Turnstile bot verification.
	//
	// AUDIT_REMEDIATION.md F-20: the guard was
	// `if secret != "" && token != ""`, so once a secret was configured an
	// attacker simply omitted turnstile_token and skipped verification
	// entirely. A configured secret must now REQUIRE a token, otherwise
	// registration is refused -- never silently allowed.
	if c.turnstileSecretKey != "" {
		if strings.TrimSpace(req.TurnstileToken) == "" {
			http.Error(w, `{"error":"bot verification challenge is required"}`, http.StatusBadRequest)
			return
		}
		clientIP := scandrixMiddleware.ExtractClientIP(r)
		if err := verifyTurnstileToken(r.Context(), c.turnstileSecretKey, req.TurnstileToken, clientIP); err != nil {
			http.Error(w, `{"error":"bot verification challenge failed"}`, http.StatusBadRequest)
			return
		}
	}

	// Fail closed if database repository is uninitialized (Master Rule 5.7)
	if c.repo == nil {
		http.Error(w, `{"error":"database service unavailable"}`, http.StatusServiceUnavailable)
		return
	}

	wsID := uuid.New()
	userRole := models.RoleOwner

	wsName := "Primary Workspace"
	if strings.TrimSpace(req.WorkspaceName) != "" {
		cleanWS, wsErr := auth.SanitizeHumanName(req.WorkspaceName, 80)
		if wsErr != nil {
			http.Error(w, `{"error":"workspace name contains unsupported characters or exceeds allowed length"}`, http.StatusBadRequest)
			return
		}
		wsName = cleanWS
	}
	slug := auth.SlugifyWorkspaceName(wsName) + "-" + wsID.String()[:8]

	ws := &models.Workspace{
		ID:        wsID,
		Slug:      slug,
		Name:      wsName,
		Status:    models.TenantStatusActive,
		CreatedAt: time.Now().UTC(),
		UpdatedAt: time.Now().UTC(),
	}

	pwHash, err := auth.HashPassword(req.Password)
	if err != nil {
		if errors.Is(err, auth.ErrPasswordTooLong) {
			http.Error(w, `{"error":"password exceeds maximum allowed length of 72 bytes"}`, http.StatusBadRequest)
			return
		}
		http.Error(w, `{"error":"failed processing credentials"}`, http.StatusInternalServerError)
		return
	}

	displayName := emailLocalPart(req.Email)
	if strings.TrimSpace(req.DisplayName) != "" {
		cleanName, nameErr := auth.SanitizeHumanName(req.DisplayName, 80)
		if nameErr != nil {
			http.Error(w, `{"error":"display name contains unsupported characters or exceeds allowed length"}`, http.StatusBadRequest)
			return
		}
		displayName = cleanName
	}

	if c.isSAMLRequired(r.Context(), req.Email, uuid.Nil) {
		writeSAMLRequiredError(w)
		return
	}

	initialStatus := "active"
	if c.requireEmailVerification {
		initialStatus = "pending_email"
	}

	var user *database.UserRecord
	if atomicRepo, ok := c.repo.(atomicWorkspaceRegisterRepo); ok {
		user, err = atomicRepo.CreateWorkspaceWithUserAndStatus(r.Context(), ws, req.Email, pwHash, "owner", displayName, initialStatus)
	} else {
		user, err = c.repo.CreateWorkspaceWithUser(r.Context(), ws, req.Email, pwHash, "owner", displayName)
		if err == nil && c.requireEmailVerification {
			if statusErr := c.repo.UpdateUserStatus(r.Context(), user.UUID, "pending_email"); statusErr != nil {
				slog.Error("Failed setting user status to pending_email", "user_id", user.UUID, "error", statusErr)
			}
		}
	}
	if err != nil {
		slog.Warn("User registration failed", "email_hash", hashEmailKey(req.Email), "error", err)
		if c.requireEmailVerification {
			// Constant neutral response (identical schema & status) prevents unauthenticated account enumeration via signup.
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"statusCode":                http.StatusCreated,
				"message":                   "If this email is eligible, please check your inbox for verification instructions to continue.",
				"requiresEmailVerification": true,
			})
			return
		}
		http.Error(w, `{"error":"Unable to complete registration. Please check your details or sign in."}`, http.StatusBadRequest)
		return
	}
	userID := user.UUID

	// 4. Email Verification Gating: When enabled, user status starts pending_email atomically and no JWTs are issued until verified
	if c.requireEmailVerification {
		if c.jwtSecret != "" {
			token, tokErr := auth.CreateEmailConfirmationToken(userID, req.Email, c.jwtSecret, 24*time.Hour)
			if tokErr == nil {
				if vRepo, ok := c.repo.(verificationTokenRepo); ok {
					if storeErr := vRepo.CreateEmailVerificationToken(r.Context(), userID, req.Email, token, 24*time.Hour); storeErr != nil {
						slog.Error("auth.email.verification_token_store_failed", "user_id", userID, "error", storeErr)
					}
				}
				if c.mailer != nil {
					confirmURL := fmt.Sprintf("%s/confirm-email?token=%s", c.appBaseURL, token)
					// Dispatch confirmation mail asynchronously after DB commit so
					// slow SMTP handshakes do not stall signup responses while
					// SMTPSender DLQ/logging still capture any delivery failure (AUDIT F-04).
					c.dispatchEmailConfirmationAsync(req.Email, confirmURL, "auth.email.confirmation_send_failed")
				}
			}
		}

		// Identical uniform response body as duplicate attempt (zero user.id / enum oracle)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"statusCode":                http.StatusCreated,
			"message":                   "If this email is eligible, please check your inbox for verification instructions to continue.",
			"requiresEmailVerification": true,
		})
		return
	}

	accessToken, refreshToken, err := c.authService.GenerateTokenPairWithEmail(userID, wsID, userRole, req.Email)
	if err != nil {
		http.Error(w, `{"error":"failed generating tokens"}`, http.StatusInternalServerError)
		return
	}

	if c.repo != nil {
		_ = c.repo.CreateRefreshToken(r.Context(), userID, refreshToken, time.Now().Add(30*24*time.Hour))
	}

	if c.mailer != nil {
		dashURL := fmt.Sprintf("%s/dashboard", c.appBaseURL)
		if mailErr := c.mailer.SendNewUserWelcomeEmail(r.Context(), req.Email, displayName, dashURL); mailErr != nil {
			slog.Error("auth.email.welcome_send_failed",
				"event", "auth.email.welcome_send_failed",
				"email_hash", hashEmailKey(req.Email),
				"error", mailErr,
			)
		}
	}
	c.initializeWorkspaceTrialOnActivation(r.Context(), wsID, req.Email, displayName, wsName)

	expiresIn := int64(900)
	if c.authService != nil {
		expiresIn = c.authService.AccessTokenExpiresIn()
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"statusCode":   http.StatusCreated,
		"accessToken":  accessToken,
		"refreshToken": refreshToken,
		"tokenType":    "Bearer",
		"expiresIn":    expiresIn,
		"user": models.AccountProfile{
			ID:          userID,
			WorkspaceID: wsID,
			Email:       req.Email,
			DisplayName: req.DisplayName,
			Role:        userRole,
			CreatedAt:   time.Now().UTC(),
			UpdatedAt:   time.Now().UTC(),
		},
		"data": map[string]any{
			"statusCode":   http.StatusCreated,
			"accessToken":  accessToken,
			"refreshToken": refreshToken,
			"tokenType":    "Bearer",
			"expiresIn":    expiresIn,
			"user": map[string]any{
				"id":             userID,
				"organizationId": wsID,
				"email":          req.Email,
				"name":           req.DisplayName,
				"role":           userRole,
			},
		},
	})
}

// handleRefreshToken implements secure one-time refresh token rotation.
func (c *AuthController) handleRefreshToken(w http.ResponseWriter, r *http.Request) {
	var req dtos.RefreshTokenRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.RefreshToken == "" {
		http.Error(w, `{"error":"refresh_token is required"}`, http.StatusBadRequest)
		return
	}

	// Fail closed if database repository is uninitialized (Master Rule 5.7)
	if c.repo == nil {
		http.Error(w, `{"error":"database service unavailable"}`, http.StatusServiceUnavailable)
		return
	}

	randomBytes := make([]byte, 32)
	if _, err := rand.Read(randomBytes); err != nil {
		http.Error(w, `{"error":"failed generating rotated tokens"}`, http.StatusInternalServerError)
		return
	}
	newRefresh := hex.EncodeToString(randomBytes)

	user, err := c.repo.RotateRefreshTokenSession(r.Context(), req.RefreshToken, newRefresh, time.Now().Add(30*24*time.Hour))
	if err != nil {
		if errors.Is(err, database.ErrRefreshTokenReuse) {
			slog.Warn("Security alert: refresh token reuse detected; all active sessions revoked for user")
			http.Error(w, `{"error":"security violation: token reuse detected; all active sessions revoked"}`, http.StatusUnauthorized)
			return
		}
		http.Error(w, `{"error":"invalid or expired refresh token"}`, http.StatusUnauthorized)
		return
	}

	userID := user.UUID
	wsID := *user.OrganizationID

	if c.isSAMLRequired(r.Context(), user.Email, wsID) {
		writeSAMLRequiredError(w)
		return
	}
	userRole := models.UserRole(user.Role)

	// Update last_active_at
	if err := c.repo.TouchAccountActivity(r.Context(), wsID, user.Email); err != nil {
		slog.Warn("Failed touching user last_active_at on refresh", "workspace_id", wsID, "email_hash", hashEmailKey(user.Email), "error", err)
	}

	newAccess, err := c.authService.GenerateTokenWithEmail(userID, wsID, userRole, user.Email)
	if err != nil {
		http.Error(w, `{"error":"failed generating rotated tokens"}`, http.StatusInternalServerError)
		return
	}

	expiresIn := int64(900)
	if c.authService != nil {
		expiresIn = c.authService.AccessTokenExpiresIn()
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"statusCode":   http.StatusOK,
		"accessToken":  newAccess,
		"refreshToken": newRefresh,
		"tokenType":    "Bearer",
		"expiresIn":    expiresIn,
		"user": models.AccountProfile{
			ID:          userID,
			WorkspaceID: wsID,
			Role:        userRole,
			UpdatedAt:   time.Now().UTC(),
		},
		"data": map[string]any{
			"accessToken":  newAccess,
			"refreshToken": newRefresh,
			"tokenType":    "Bearer",
			"expiresIn":    expiresIn,
			"user": map[string]any{
				"id":             userID,
				"organizationId": wsID,
				"role":           userRole,
			},
		},
	})
}

// handleLogout ends the session: it marks the refresh token spent, revokes the
// access tokens that were already issued, and expires the session cookies.
//
// Revoking the access token is the part that used to be missing. Marking the
// refresh token used only stopped *renewal*; a bearer token copied before
// logout kept authenticating requests for its entire 15-minute lifetime, and
// the revocation hook in the middleware was never wired to anything
// (AUDIT_REMEDIATION.md F-18).
//
// The cutoff is "now", so tokens issued after this call survive: a refresh that
// races with the logout produces a new session rather than being swept up.
func (c *AuthController) handleLogout(w http.ResponseWriter, r *http.Request) {
	var req dtos.LogoutRequest
	_ = json.NewDecoder(r.Body).Decode(&req)

	// Cookies are cleared first, on every path. That step is client-side
	// hygiene and is safe whether or not the server could revoke anything;
	// leaving a live session cookie in the browser because the server had a
	// problem would help nobody.
	setAuthCookie(w, r, "scandrix_token", "", -1)
	setAuthCookie(w, r, "scandrix_cli_code", "", -1)

	// With no repository the session cannot actually be ended. Reporting
	// success would tell the caller they are logged out while their access
	// token keeps working -- the same shape of lie as the F-42/F-43 fabricated
	// responses. Fail closed like /register and /refresh do.
	if c.repo == nil {
		http.Error(w, `{"error":"logout incomplete: the session could not be ended, please retry"}`,
			http.StatusServiceUnavailable)
		return
	}

	// No refresh token means no identity to revoke against. Cookies are already
	// cleared; guessing a user here would revoke somebody else's session.
	if req.RefreshToken == "" {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"logged out successfully"}`))
		return
	}

	if err := c.repo.MarkRefreshTokenUsed(r.Context(), req.RefreshToken); err != nil {
		slog.Error("failed to mark refresh token used on logout", "error", err)
		http.Error(w, `{"error":"logout incomplete: the session could not be ended, please retry"}`,
			http.StatusServiceUnavailable)
		return
	}

	// Identify whose tokens to revoke. The refresh token is hashed at rest, so
	// it is looked up rather than parsed.
	rec, err := c.repo.GetRefreshToken(r.Context(), req.RefreshToken)
	if err != nil || rec == nil || rec.UserUUID == uuid.Nil {
		// The token was already spent or is unknown, so there is no live
		// session behind it to revoke. Cookies are cleared and the caller is
		// logged out from this browser.
		if err != nil {
			slog.Warn("refresh token lookup on logout returned nothing", "error", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"logged out successfully"}`))
		return
	}

	// The cutoff is "now", so tokens issued after this call survive: a refresh
	// that races with the logout produces a new session rather than being swept
	// up with the old one.
	if err := c.repo.RevokeAccessTokensUpTo(r.Context(), rec.UserUUID, time.Now().UTC().Unix()); err != nil {
		// The refresh token is already spent, so the caller cannot renew, but a
		// still-live access token would be an unknown window. Surface it rather
		// than reporting a clean logout. Logged without token material.
		slog.Error("failed to revoke access tokens on logout",
			"user_id", rec.UserUUID, "error", err)
		http.Error(w, `{"error":"logout incomplete: the session could not be fully ended, please retry"}`,
			http.StatusServiceUnavailable)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"status":"logged out successfully"}`))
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

// ============================================================================
// Password Reset (HMAC-SHA256 bound to current password hash)
// ============================================================================

func (c *AuthController) resolveFrontendURL(r *http.Request) string {
	if origin := r.Header.Get("Origin"); origin != "" {
		if allowed := c.resolveAllowedFrontendOrigin(origin); allowed != "" {
			return allowed
		}
	}
	if referer := r.Header.Get("Referer"); referer != "" {
		if u, err := url.Parse(referer); err == nil && u.Scheme != "" && u.Host != "" {
			if allowed := c.resolveAllowedFrontendOrigin(fmt.Sprintf("%s://%s", u.Scheme, u.Host)); allowed != "" {
				return allowed
			}
		}
	}
	if fe := r.Header.Get("X-Frontend-URL"); fe != "" {
		if allowed := c.resolveAllowedFrontendOrigin(fe); allowed != "" {
			return allowed
		}
	}
	if fe := strings.TrimSpace(os.Getenv("FRONTEND_URL")); fe != "" {
		return strings.TrimRight(fe, "/")
	}
	if fe := strings.TrimSpace(os.Getenv("NEXT_PUBLIC_APP_URL")); fe != "" {
		return strings.TrimRight(fe, "/")
	}
	if c.appBaseURL != "" {
		if strings.Contains(c.appBaseURL, ":8080") {
			return strings.Replace(c.appBaseURL, ":8080", ":3000", 1)
		}
		return strings.TrimRight(c.appBaseURL, "/")
	}
	env := strings.ToLower(strings.TrimSpace(firstNonEmptyOAuthEnv("APP_ENV", "API_NODE_ENV", "ENV")))
	if env == "production" {
		return "https://app.scandrix.dev"
	}
	return "http://localhost:3000"
}

func (c *AuthController) handleForgotPassword(w http.ResponseWriter, r *http.Request) {
	var req dtos.ForgotPasswordRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Email == "" {
		http.Error(w, `{"error":"email is required"}`, http.StatusBadRequest)
		return
	}

	email := strings.TrimSpace(req.Email)
	if email == "" {
		http.Error(w, `{"error":"email is required"}`, http.StatusBadRequest)
		return
	}

	// Constant-time response to prevent email enumeration
	w.Header().Set("Content-Type", "application/json")
	successMsg := `{"status":"if that email exists, a password reset link has been sent"}`

	_, cleanEmail, syntaxErr := auth.ValidateEmailSyntax(email)
	if syntaxErr != nil {
		_, _ = w.Write([]byte(successMsg))
		return
	}

	if allowed, retryAfter, unavail := c.allowAccountAction(r.Context(), "forgot_email", hashEmailKey(cleanEmail)); unavail {
		w.Header().Set("Retry-After", "5")
		http.Error(w, `{"error":"rate limiter unavailable, please retry shortly"}`, http.StatusServiceUnavailable)
		return
	} else if !allowed {
		sec := int(retryAfter.Seconds())
		if sec < 1 {
			sec = 1
		}
		w.Header().Set("Retry-After", strconv.Itoa(sec))
		http.Error(w, `{"error":"too many password reset requests for this email, please retry later"}`, http.StatusTooManyRequests)
		return
	}

	if c.repo == nil || c.jwtSecret == "" {
		slog.Warn("auth.password_reset_unconfigured", "has_repo", c.repo != nil, "has_secret", c.jwtSecret != "")
		_, _ = w.Write([]byte(successMsg))
		return
	}

	user, err := c.repo.GetUserByEmail(r.Context(), cleanEmail)
	if err != nil {
		// Don't reveal whether email exists (Master Rule 5.7)
		slog.Warn("auth.password_reset_user_not_found", "email_hash", hashEmailKey(cleanEmail), "error", err)
		_, _ = w.Write([]byte(successMsg))
		return
	}

	token, err := auth.CreatePasswordResetToken(user.UUID, user.Email, user.Password, c.jwtSecret, 15*time.Minute)
	if err != nil {
		slog.Error("auth.password_reset_token_create_failed", "email_hash", hashEmailKey(user.Email), "user_id", user.UUID, "error", err)
		_, _ = w.Write([]byte(successMsg))
		return
	}

	frontendBase := c.resolveFrontendURL(r)
	resetURL := fmt.Sprintf("%s/reset-password?token=%s", frontendBase, token)

	emailDomain := ""
	if at := strings.LastIndex(user.Email, "@"); at != -1 && at+1 < len(user.Email) {
		emailDomain = user.Email[at+1:]
	}
	slog.Info("auth.password_reset_link_generated",
		"user_id", user.UUID,
		"email_domain", emailDomain,
		"request_id", r.Header.Get("X-Request-Id"),
	)

	// Dispatch transactional email with reset link and request context (Master Rule 1.7 — token/URL never logged or returned in API response)
	if c.mailer != nil {
		clientIP := scandrixMiddleware.ExtractClientIP(r)
		userAgent := strings.Map(func(r rune) rune {
			if r < 32 || r == 127 {
				return ' '
			}
			return r
		}, r.UserAgent())
		userAgent = strings.TrimSpace(userAgent)
		if len(userAgent) > 120 {
			userAgent = userAgent[:120]
		}
		details := templates.PasswordResetDetails{
			ResetURL:    resetURL,
			Device:      userAgent,
			IPAddress:   clientIP,
			RequestedAt: time.Now().UTC(),
		}
		if mailErr := c.mailer.SendPasswordResetWithDetailsEmail(r.Context(), user.Email, details); mailErr != nil {
			slog.Error("auth.email.password_reset_send_failed",
				"event", "auth.email.password_reset_send_failed",
				"user_id", user.UUID,
				"error", mailErr,
			)
		} else {
			slog.Info("auth.email.password_reset_sent",
				"user_id", user.UUID,
			)
		}
	} else {
		slog.Warn("auth.email.mailer_not_configured", "user_id", user.UUID)
	}

	_, _ = w.Write([]byte(successMsg))
}

func (c *AuthController) handleResetPassword(w http.ResponseWriter, r *http.Request) {
	var req dtos.ResetPasswordRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Token == "" || req.NewPassword == "" {
		http.Error(w, `{"error":"token and new_password are required"}`, http.StatusBadRequest)
		return
	}

	// Same floor as registration. This was a hardcoded 8 while sign-up enforced
	// auth.MinPasswordLength (12), so a password rejected at sign-up was accepted
	// during reset. Only the length is checked here; the account email is not
	// known until the token is parsed below.
	if len([]rune(req.NewPassword)) < auth.MinPasswordLength {
		http.Error(w, fmt.Sprintf(`{"error":%q}`, fmt.Sprintf("password must be at least %d characters", auth.MinPasswordLength)), http.StatusBadRequest)
		return
	}

	if c.jwtSecret == "" {
		http.Error(w, `{"error":"password reset not configured"}`, http.StatusServiceUnavailable)
		return
	}

	// Extract email from token payload (without sig verification) to look up current password hash.
	tokenParts := strings.SplitN(req.Token, ".", 2)
	if len(tokenParts) != 2 {
		http.Error(w, `{"error":"invalid reset token format"}`, http.StatusBadRequest)
		return
	}

	payloadBytes, err := base64RawURLDecode(tokenParts[0])
	if err != nil {
		http.Error(w, `{"error":"invalid reset token"}`, http.StatusBadRequest)
		return
	}

	var userEmail string
	var jsonPayload struct {
		UserID    uuid.UUID `json:"uid"`
		Email     string    `json:"email"`
		ExpiresAt int64     `json:"exp"`
	}
	if err := json.Unmarshal(payloadBytes, &jsonPayload); err == nil && jsonPayload.Email != "" {
		userEmail = jsonPayload.Email
	} else if payloadParts := strings.SplitN(string(payloadBytes), ":", 3); len(payloadParts) == 3 {
		userEmail = payloadParts[1]
	} else {
		http.Error(w, `{"error":"invalid reset token"}`, http.StatusBadRequest)
		return
	}

	if c.repo == nil {
		http.Error(w, `{"error":"database service unavailable"}`, http.StatusServiceUnavailable)
		return
	}

	user, err := c.repo.GetUserByEmail(r.Context(), userEmail)
	if err != nil {
		http.Error(w, `{"error":"invalid reset token"}`, http.StatusBadRequest)
		return
	}

	// Now verify with the actual current password hash binding
	claims, err := auth.VerifyPasswordResetToken(req.Token, user.Password, c.jwtSecret)
	if err != nil {
		switch err {
		case auth.ErrResetTokenExpired:
			http.Error(w, `{"error":"reset token has expired"}`, http.StatusGone)
		case auth.ErrResetTokenStale:
			http.Error(w, `{"error":"password was already changed; request a new reset link"}`, http.StatusConflict)
		default:
			http.Error(w, `{"error":"invalid reset token"}`, http.StatusBadRequest)
		}
		return
	}

	// The shared policy, matching registration: length floor, maximum, breached
	// and predictable values. The account email is supplied as an identifier so
	// a reset cannot set the password to the address it belongs to. The client is
	// told the minimum length but not which rule fired, so the blocklist cannot be
	// used as an oracle.
	if err := auth.ValidatePassword(req.NewPassword, userEmail); err != nil {
		msg := err.Error()
		if errors.Is(err, auth.ErrPasswordTooShort) {
			msg = fmt.Sprintf("password must be at least %d characters long", auth.MinPasswordLength)
		}
		http.Error(w, fmt.Sprintf(`{"error":%q}`, msg), http.StatusBadRequest)
		return
	}
	if auth.GetHashAlgo() == auth.AlgoBcrypt && len(req.NewPassword) > auth.MaxBcryptPasswordLength {
		http.Error(w, `{"error":"password exceeds maximum allowed length of 72 bytes"}`, http.StatusBadRequest)
		return
	}

	newHash, err := auth.HashPassword(req.NewPassword)
	if err != nil {
		if errors.Is(err, auth.ErrPasswordTooLong) {
			http.Error(w, `{"error":"password exceeds maximum allowed length of 72 bytes"}`, http.StatusBadRequest)
			return
		}
		http.Error(w, `{"error":"failed processing new password"}`, http.StatusInternalServerError)
		return
	}

	if prRepo, ok := c.repo.(atomicPasswordResetRepo); ok {
		if resetErr := prRepo.ResetUserPassword(r.Context(), claims.UserID, user.Password, newHash); resetErr != nil {
			if errors.Is(resetErr, database.ErrInvalidRefreshToken) {
				http.Error(w, `{"error":"password was already changed; request a new reset link"}`, http.StatusConflict)
				return
			}
			http.Error(w, `{"error":"failed updating password"}`, http.StatusInternalServerError)
			return
		}
	} else {
		if err := c.repo.UpdateUserPassword(r.Context(), claims.Email, newHash); err != nil {
			http.Error(w, `{"error":"failed updating password"}`, http.StatusInternalServerError)
			return
		}

		// Invalidate all existing sessions (refresh + outstanding access tokens)
		_ = c.repo.InvalidateAllUserRefreshTokens(r.Context(), claims.UserID)
		_ = c.repo.RevokeAccessTokensUpTo(r.Context(), claims.UserID, time.Now().UTC().Unix())
	}

	if c.mailer != nil && strings.TrimSpace(claims.Email) != "" {
		lockURL := normalizeMailBaseURL(c.resolveFrontendURL(r)) + "/settings/profile"
		if mailErr := c.mailer.SendPasswordChangedEmail(r.Context(), claims.Email, templates.PasswordChangedDetails{
			RecipientName:  emailLocalPart(claims.Email),
			IPAddress:      scandrixMiddleware.ExtractClientIP(r),
			Device:         sanitizeUserAgentHeader(r),
			ChangedAt:      time.Now().UTC(),
			LockAccountURL: lockURL,
		}); mailErr != nil {
			slog.Warn("auth.email.password_changed_failed", "user_id", claims.UserID, "error", mailErr)
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"status":"password reset successful"}`))
}

// HandleCheckEmail returns a constant non-enumerating response so unauthenticated callers
// cannot harvest registered email addresses.
func (c *AuthController) HandleCheckEmail(w http.ResponseWriter, r *http.Request) {
	_ = r
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"available": true,
		"message":   "If this email is eligible, you can proceed to sign up or sign in.",
	})
}

// handleConfirmEmail verifies an email confirmation token and marks the account active.
func (c *AuthController) handleConfirmEmail(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Token == "" {
		http.Error(w, `{"error":"verification token is required"}`, http.StatusBadRequest)
		return
	}

	secret := c.jwtSecret
	if secret == "" {
		http.Error(w, `{"error":"email verification service unavailable: security key not configured"}`, http.StatusServiceUnavailable)
		return
	}

	claims, err := auth.VerifyEmailConfirmationToken(req.Token, secret)
	if err != nil {
		http.Error(w, `{"error":"invalid or expired verification token"}`, http.StatusUnauthorized)
		return
	}

	if c.repo != nil {
		var user *database.UserRecord
		if vRepo, ok := c.repo.(verificationTokenRepo); ok {
			verifiedUser, consumeErr := vRepo.ConsumeEmailVerificationTokenAndConfirm(r.Context(), req.Token)
			if consumeErr != nil || verifiedUser == nil {
				http.Error(w, `{"error":"invalid or expired verification token"}`, http.StatusUnauthorized)
				return
			}
			user = verifiedUser
		} else {
			u, getErr := c.repo.GetUserByEmail(r.Context(), claims.Email)
			if getErr != nil || u == nil {
				http.Error(w, `{"error":"invalid or expired verification token"}`, http.StatusUnauthorized)
				return
			}
			if u.Status == "active" {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]string{"message": "Email already confirmed"})
				return
			}
			if u.Status != "pending_email" {
				http.Error(w, `{"error":"invalid or expired verification token"}`, http.StatusUnauthorized)
				return
			}
			if confirmErr := c.repo.ConfirmUserEmail(r.Context(), u.UUID, u.Email); confirmErr != nil {
				http.Error(w, `{"error":"invalid or expired verification token"}`, http.StatusUnauthorized)
				return
			}
			user = u
		}
		if c.mailer != nil {
			dashURL := fmt.Sprintf("%s/dashboard", c.appBaseURL)
			recipientName := emailLocalPart(user.Email)
			if mailErr := c.mailer.SendNewUserWelcomeEmail(r.Context(), user.Email, recipientName, dashURL); mailErr != nil {
				slog.Error("auth.email.welcome_send_failed",
					"event", "auth.email.welcome_send_failed",
					"email_hash", hashEmailKey(user.Email),
					"user_id", user.UUID,
					"error", mailErr,
				)
			}
		}
		if user.OrganizationID != nil && *user.OrganizationID != uuid.Nil {
			orgName := "Your Workspace"
			if wsRec, wsErr := c.repo.GetWorkspaceByID(r.Context(), *user.OrganizationID); wsErr == nil && wsRec != nil && strings.TrimSpace(wsRec.Name) != "" {
				orgName = wsRec.Name
			}
			c.initializeWorkspaceTrialOnActivation(r.Context(), *user.OrganizationID, user.Email, emailLocalPart(user.Email), orgName)
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"message": "Email confirmed successfully"})
}

// handleResendEmail generates and sends a new verification token for the requested email.
func (c *AuthController) handleResendEmail(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Email string `json:"email"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Email) == "" {
		http.Error(w, `{"error":"email is required"}`, http.StatusBadRequest)
		return
	}

	_, cleanEmail, syntaxErr := auth.ValidateEmailSyntax(req.Email)
	if syntaxErr != nil {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"message": "Verification email sent"})
		return
	}

	if allowed, retryAfter, unavail := c.allowAccountAction(r.Context(), "resend_email", hashEmailKey(cleanEmail)); unavail {
		w.Header().Set("Retry-After", "5")
		http.Error(w, `{"error":"rate limiter unavailable, please retry shortly"}`, http.StatusServiceUnavailable)
		return
	} else if !allowed {
		sec := int(retryAfter.Seconds())
		if sec < 1 {
			sec = 1
		}
		w.Header().Set("Retry-After", strconv.Itoa(sec))
		http.Error(w, `{"error":"too many verification email requests, please retry later"}`, http.StatusTooManyRequests)
		return
	}

	if c.repo != nil {
		user, err := c.repo.GetUserByEmail(r.Context(), cleanEmail)
		if err != nil || user == nil || user.Status != "pending_email" {
			// Fail closed with constant message to prevent account enumeration and never mail non-pending accounts.
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"message": "Verification email sent"})
			return
		}

		secret := c.jwtSecret
		if secret == "" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"message": "Verification email sent"})
			return
		}

		token, err := auth.CreateEmailConfirmationToken(user.UUID, user.Email, secret, 24*time.Hour)
		if err == nil {
			if vRepo, ok := c.repo.(verificationTokenRepo); ok {
				if storeErr := vRepo.CreateEmailVerificationToken(r.Context(), user.UUID, user.Email, token, 24*time.Hour); storeErr != nil {
					slog.Error("auth.email.verification_token_store_failed", "user_id", user.UUID, "error", storeErr)
				}
			}
			if c.mailer != nil {
				confirmURL := fmt.Sprintf("%s/confirm-email?token=%s", c.appBaseURL, token)
				c.dispatchEmailConfirmationAsync(user.Email, confirmURL, "auth.email.confirmation_resend_failed")
			}
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"message": "Verification email sent"})
}
