package api

import (
	"net/http"

	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/scandrix/backend/internal/api/controllers"
	scandrixMiddleware "github.com/scandrix/backend/internal/api/middleware"
	"github.com/scandrix/backend/internal/auth"

	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/enterprise/license"
	"github.com/scandrix/backend/internal/enterprise/rbac"

	"github.com/scandrix/backend/internal/mcp"

	apiservices "github.com/scandrix/backend/internal/api/services"

	"github.com/scandrix/backend/pkg/models"
)

// ═══════════════════════════════════════════════════════════════

// ═══════════════════════════════════════════════════════════════
// 6. PUBLIC API & OAUTH ENDPOINTS (Try-PR demo, SSO, GitHub app & webhooks)
// ═══════════════════════════════════════════════════════════════

// mountAPIRoutes attaches all public, webhook, IDE, MCP, and RBAC-protected routes onto target.
func mountAPIRoutes(target chi.Router, cfg RouterConfig, policyEngine *rbac.PolicyEngine, tierLimiter *scandrixMiddleware.TierAwareRateLimiter, d *routerDeps) {
	// Public Ed25519 JSON Web Key Set for edge/dashboard and external verifiers
	target.Get("/.well-known/jwks.json", func(w http.ResponseWriter, r *http.Request) {
		cfg.AuthService.HandleJWKS(w, r)
	})

	// Public Try-PR showcase & interactive review endpoints (rate-limited by client IP)
	target.Mount("/public", d.publicTryCtrl.Routes())

	// Rate-limited public authentication & verification endpoints (Master Rule 4.5, ASVS V2.2.1)
	target.Group(func(authLim chi.Router) {
		authLim.Use(d.authCtrl.RateLimitMiddleware())
		authLim.Get("/sso/check", d.authCtrl.HandleSSOCheck)
		authLim.Get("/auth/sso/check", d.authCtrl.HandleSSOCheck)
	})

	target.Get("/sso/login/{organizationId}", d.authCtrl.HandleSAMLLogin)
	target.Post("/sso/saml/callback/{organizationId}", d.authCtrl.HandleSAMLACS)

	// Public auth endpoints
	target.Mount("/auth", d.authCtrl.Routes())
	target.Group(func(ideAuthPub chi.Router) {
		ideAuthPub.Use(d.authCtrl.RateLimitMiddleware())
		ideAuthPub.Post("/auth/ide/exchange", d.ideAuthHandler.HandleExchange)
		ideAuthPub.Post("/auth/ide/refresh", d.ideAuthHandler.HandleRefresh)
		ideAuthPub.Post("/auth/ide/logout", d.ideAuthHandler.HandleLogout)
	})

	// Public billing webhook receiver (authenticates via HMAC signature)
	target.Post("/webhooks/billing/webhook", d.billingCtrl.HandleWebhook)
	target.Post("/webhooks/billing/webhook/", d.billingCtrl.HandleWebhook)
	target.Post("/webhooks/billing", d.billingCtrl.HandleWebhook)
	target.Post("/webhooks/billing/", d.billingCtrl.HandleWebhook)
	target.Post("/billing/webhook", d.billingCtrl.HandleWebhook)
	target.Post("/billing/webhook/", d.billingCtrl.HandleWebhook)
	target.Mount("/webhooks/billing", d.billingCtrl.WebhookRoutes())
	target.Mount("/webhooks/billing/webhook", d.billingCtrl.WebhookRoutes())
	target.Mount("/billing/webhook", d.billingCtrl.WebhookRoutes())
	target.Mount("/webhooks/razorpay", d.billingCtrl.WebhookRoutes())
	target.Mount("/api/webhooks/razorpay", d.billingCtrl.WebhookRoutes())
	target.Post("/webhooks/stripe", d.platformCtrl.HandleStripeWebhook)
	target.Post("/api/webhooks/stripe", d.platformCtrl.HandleStripeWebhook)
	target.Get("/billing/plans", d.billingCtrl.HandleListPlans)
	target.Get("/billing/trial-terms", d.billingCtrl.HandleGetTrialTerms)
	target.Get("/billing/trial/terms", d.billingCtrl.HandleGetTrialTerms)

	// Cloudflare Workflow & Upstash QStash durable callback receivers (ARCH-001)
	target.Post("/webhooks/qstash", d.qstashCallbackHandler)
	target.Post("/webhooks/cloudflare-workflow", d.cfWorkflowCallbackHandler)

	// Public SCM webhook receivers (GitHub, GitLab, Bitbucket, Azure DevOps, Forgejo)
	target.Post("/webhooks/github", d.gitWebhookHandler.ServeProvider(models.ProviderGitHub))
	target.Post("/webhooks/gitlab", d.gitWebhookHandler.ServeProvider(models.ProviderGitLab))
	target.Post("/webhooks/bitbucket", d.gitWebhookHandler.ServeProvider(models.ProviderBitbucket))
	target.Post("/webhooks/azure-repos", d.gitWebhookHandler.ServeProvider(models.ProviderAzure))
	target.Post("/webhooks/azure", d.gitWebhookHandler.ServeProvider(models.ProviderAzure))
	target.Post("/webhooks/forgejo", d.gitWebhookHandler.ServeProvider(models.ProviderForgejo))
	target.Post("/webhooks/ingest", d.gitWebhookHandler.ServeHTTP)
	target.Post("/webhooks/{provider}", d.gitWebhookHandler.ServeHTTP)

	// ScanDrix SCM webhook root paths
	target.Post("/github/webhook", d.gitWebhookHandler.ServeProvider(models.ProviderGitHub))
	target.Post("/gitlab/webhook", d.gitWebhookHandler.ServeProvider(models.ProviderGitLab))
	target.Post("/bitbucket/webhook", d.gitWebhookHandler.ServeProvider(models.ProviderBitbucket))
	target.Post("/azure-repos/webhook", d.gitWebhookHandler.ServeProvider(models.ProviderAzure))
	target.Post("/azure/webhook", d.gitWebhookHandler.ServeProvider(models.ProviderAzure))
	target.Post("/forgejo/webhook", d.gitWebhookHandler.ServeProvider(models.ProviderForgejo))

	// Project Management Status Webhook endpoints (Jira & Linear)
	target.Post("/webhooks/jira", d.pmWebhookCtrl.HandleJiraWebhook)
	target.Post("/webhooks/jira/webhook", d.pmWebhookCtrl.HandleJiraWebhook)
	target.Post("/jira/webhook", d.pmWebhookCtrl.HandleJiraWebhook)
	target.Post("/webhooks/linear", d.pmWebhookCtrl.HandleLinearWebhook)
	target.Post("/webhooks/linear/webhook", d.pmWebhookCtrl.HandleLinearWebhook)
	target.Post("/linear/webhook", d.pmWebhookCtrl.HandleLinearWebhook)

	// Interactive Bot Action Webhook endpoints (Slack Block Kit & MS Teams Adaptive Cards)
	target.Post("/webhooks/slack/actions", d.botActionsCtrl.HandleSlackActions)
	target.Post("/notifications/slack/actions", d.botActionsCtrl.HandleSlackActions)
	target.Post("/slack/actions", d.botActionsCtrl.HandleSlackActions)
	target.Post("/webhooks/slack/events", d.chatOpsCtrl.HandleSlackEvents)
	target.Post("/slack/events", d.chatOpsCtrl.HandleSlackEvents)
	target.Post("/webhooks/slack/commands", d.chatOpsCtrl.HandleSlackCommands)
	target.Post("/slack/commands", d.chatOpsCtrl.HandleSlackCommands)
	target.Post("/webhooks/teams/actions", d.botActionsCtrl.HandleTeamsActions)
	target.Post("/notifications/teams/actions", d.botActionsCtrl.HandleTeamsActions)
	target.Post("/teams/actions", d.botActionsCtrl.HandleTeamsActions)
	target.Post("/webhooks/teams/messages", d.chatOpsCtrl.HandleTeamsMessages)
	target.Post("/teams/messages", d.chatOpsCtrl.HandleTeamsMessages)
	target.Post("/webhooks/discord/interactions", d.chatOpsCtrl.HandleDiscordInteractions)
	target.Post("/discord/interactions", d.chatOpsCtrl.HandleDiscordInteractions)
	target.HandleFunc("/public/oob/{token}", d.secV2Ctrl.HandlePublicOOBCallback)

	// ScanDrix Model Context Protocol (MCP) Streamable HTTP Server
	//
	// MCP is disabled by default (SCANDRIX_MCP_SERVER_ENABLED must be set
	// to true) and requires a valid session, so it cannot be reached
	// anonymously with a self-asserted organizationId.
	// See AUDIT_REMEDIATION.md F-15f.
	mcpServer := mcp.NewServer().WithLiveStores(d.gateStore, d.artifactStore)
	if cfg.Repo != nil {
		mcpBackend := apiservices.NewMCPLiveBackend(cfg.Repo, d.scmResolver, d.drixyModule.RulesRepo).
			SetScanDispatcher(d.secDispatcher)
		mcpServer.WithLiveBackends(mcpBackend, mcpBackend, mcpBackend).WithSecurityBackend(mcpBackend).WithPlanningBackend(mcpBackend).WithPlatformSuiteBackend(mcpBackend)
	}
	target.Mount("/mcp", mcp.NewHTTPServer(mcpServer, cfg.AuthService))
	var mcpDB *database.Client
	if cfg.Repo != nil {
		mcpDB = cfg.Repo.Client()
	}
	mcpOAuth := mcp.NewOAuthServer(mcpDB, cfg.AuthService, cfg.AppBaseURL)
	target.Post("/mcp/oauth/token", mcpOAuth.HandleToken)
	target.Get("/.well-known/oauth-authorization-server", mcpOAuth.HandleAuthorizationServerMetadata)
	target.Get("/.well-known/oauth-protected-resource", mcpOAuth.HandleAuthorizationServerMetadata)
	target.Get("/tunnel/connect", d.tunnelCtrl.HandleWebSocketConnect)

	// System Introspection & Public Probes
	target.Mount("/system", d.systemCtrl.Routes())
	target.Mount("/skills", d.skillsCtrl.Routes())
	target.Mount("/user", d.userCtrl.Routes())
	target.With(d.authCtrl.RateLimitMiddleware()).Get("/email/unsubscribe", d.userCtrl.HandlePublicUnsubscribe)
	target.With(d.authCtrl.RateLimitMiddleware()).Post("/email/unsubscribe", d.userCtrl.HandlePublicUnsubscribe)

	// ═══════════════════════════════════════════════════════════════
	// 7. RBAC-PROTECTED DOMAIN ROUTES (Reviews, rules, teams & billing)
	// ═══════════════════════════════════════════════════════════════

	// Authenticated routes with RBAC Policy Guards (@CheckPolicies)
	target.Group(func(authGroup chi.Router) {
		authGroup.Use(cfg.AuthService.Middleware)
		authGroup.Use(auth.EnforceTokenScopes)
		if cfg.Repo != nil && cfg.Repo.Client() != nil {
			authGroup.Use(scandrixMiddleware.IdempotencyKeyMiddleware(cfg.Repo.Client()))
		}
		if tierLimiter != nil && cfg.Repo != nil {
			authGroup.Use(scandrixMiddleware.TierRateLimit(tierLimiter, cfg.Repo))
		}

		authGroup.Mount("/invitations", d.teamCtrl.InvitationRoutes())

		// Entitlement payload for every gate in the client. Readable by any
		// authenticated member: the protected routes enforce entitlement, this
		// only reports it.
		authGroup.Mount("/capabilities", d.capsCtrl.Routes())

		prRouter := d.prCtrl.Routes()
		prRouter.Mount("/{repositoryId}/{prNumber}/explain", d.explainCtrl.SubRoutes(policyEngine))
		authGroup.Group(func(prGroup chi.Router) {
			backfillGuard := rbac.RequirePolicy(policyEngine, rbac.ActionUpdate, rbac.ResourceWorkspace)
			prGroup.Use(func(next http.Handler) http.Handler {
				guarded := backfillGuard(next)
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodPost && strings.HasSuffix(strings.TrimSuffix(r.URL.Path, "/"), "/pull-requests/backfill") {
						guarded.ServeHTTP(w, r)
						return
					}
					next.ServeHTTP(w, r)
				})
			})
			prGroup.Mount("/pull-requests", prRouter)
		})
		authGroup.Mount("/plans", d.planCtrl.Routes(policyEngine))
		authGroup.Mount("/triage", d.triageCtrl.Routes(policyEngine))
		authGroup.Mount("/verify", d.verifyCtrl.Routes(policyEngine))
		authGroup.Mount("/chatops", d.chatOpsCtrl.ProtectedRoutes(policyEngine))
		authGroup.Mount("/reports", d.reportsCtrl.Routes(policyEngine))
		d.analyticsSuiteCtrl.MountOn(authGroup, policyEngine)
		authGroup.Mount("/tunnel", d.tunnelCtrl.ProtectedRoutes(policyEngine))
		authGroup.Post("/mcp/oauth/register", mcpOAuth.HandleRegister)
		authGroup.Get("/mcp/oauth/authorize", mcpOAuth.HandleAuthorizeConsent)
		authGroup.Post("/mcp/oauth/authorize", mcpOAuth.HandleAuthorizeConsent)

		// Previously mounted in the unauthenticated block, where no auth
		// middleware ran: the workspace context was never populated, so these
		// routes rejected every caller. Mounted here so authentication and
		// revocation are enforced by the shared middleware.
		requireReadWritePolicy := func(readAction rbac.Action, readRes rbac.Resource, writeAction rbac.Action, writeRes rbac.Resource) func(http.Handler) http.Handler {
			return func(next http.Handler) http.Handler {
				readGuard := rbac.RequirePolicy(policyEngine, readAction, readRes)(next)
				writeGuard := rbac.RequirePolicy(policyEngine, writeAction, writeRes)(next)
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodGet || r.Method == http.MethodHead {
						readGuard.ServeHTTP(w, r)
						return
					}
					writeGuard.ServeHTTP(w, r)
				})
			}
		}

		authGroup.Group(func(userLogGroup chi.Router) {
			userLogGroup.Use(requireReadWritePolicy(rbac.ActionRead, rbac.ResourceAuditLogs, rbac.ActionUpdate, rbac.ResourceWorkspace))
			userLogGroup.Mount("/user-log", d.userLogCtrl.Routes())
		})
		stepUpGuard := scandrixMiddleware.RequireStepUpAuth(scandrixMiddleware.LoadStepUpMaxAgeFromEnv())
		authGroup.Group(func(ssoGroup chi.Router) {
			ssoGroup.Use(requireReadWritePolicy(rbac.ActionUpdate, rbac.ResourceWorkspace, rbac.ActionManage, rbac.ResourceWorkspace))
			ssoGroup.Use(stepUpGuard)
			ssoGroup.Use(scandrixMiddleware.RequireFeature(cfg.EntitlementResolver(), license.FeatureSSOSAML))
			ssoGroup.Mount("/sso-config", d.ssoConfigCtrl.Routes())
		})

		// SCIM token administration. Behind both strict Owner write RBAC and
		// the FeatureSCIM entitlement gate so non-owners cannot view or mint
		// directory-provisioning credentials.
		authGroup.Group(func(scimGroup chi.Router) {
			scimGroup.Use(requireReadWritePolicy(rbac.ActionUpdate, rbac.ResourceWorkspace, rbac.ActionManage, rbac.ResourceWorkspace))
			scimGroup.Use(stepUpGuard)
			scimGroup.Use(scandrixMiddleware.RequireFeature(cfg.EntitlementResolver(), license.FeatureSCIM))
			scimGroup.Mount("/scim-config", controllers.NewSCIMTokenController(cfg.SCIMService).Routes())
		})

		authGroup.With(rbac.RequirePolicy(policyEngine, rbac.ActionUpdate, rbac.ResourceReviews)).
			Mount("/rule-like", d.drixyModule.RuleLikeController.Routes())
		authGroup.Group(func(centralizedGroup chi.Router) {
			centralizedGroup.Use(requireReadWritePolicy(rbac.ActionRead, rbac.ResourceWorkspace, rbac.ActionUpdate, rbac.ResourceWorkspace))
			centralizedGroup.Mount("/config/centralized", d.paramCtrl.CentralizedConfigRoutes())
		})

		authGroup.Mount("/reviews", d.reviewCtrl.Routes())
		authGroup.Post("/auth/ide/authorize", d.ideAuthHandler.HandleAuthorize)
		authGroup.Get("/auth/ide/session", d.ideAuthHandler.HandleSession)
		authGroup.Get("/auth/ide/workspaces", d.ideAuthHandler.HandleListWorkspaces)
		authGroup.Route("/ide", d.ideReviewHandler.MountRoutes)
		authGroup.Mount("/usage", d.usageCtrl.Routes())
		// Spend limits are budget configuration. Reads are visible to any
		// role granted billing read (owner/admin); writing the cap is a
		// full-authority billing action and stays owner-only, matching the
		// /billing mount below and PermBillingManage in the role matrix.
		// This mount previously carried no policy guard at all, so any
		// authenticated viewer or member could raise or remove the
		// workspace's spend ceiling.
		// Spend limits are budget configuration. Reads are visible to any role
		// granted billing read (owner/admin); writing the cap is a
		// full-authority billing action and stays owner-only, matching the
		// /billing mount below and PermBillingManage in the role matrix.
		// This mount previously carried no policy guard at all, so any
		// authenticated viewer or member could raise or remove the
		// workspace's spend ceiling.
		//
		// Read routes are mounted from their own router; the write routes are
		// registered directly on this group because chi refuses to mount a
		// second router at an already-mounted path, and the two verbs need
		// different policies.
		authGroup.Group(func(spendGroup chi.Router) {
			spendGroup.Use(rbac.RequirePolicy(policyEngine, rbac.ActionRead, rbac.ResourceBilling))
			spendGroup.Mount("/spend-limit", d.spendLimitCtrl.ReadRoutes())
			// Reads are already authorised above. Writes additionally require
			// full billing authority, applied per-route because chi cannot
			// mount a second router at the same path.
			manageBilling := rbac.RequirePolicy(policyEngine, rbac.ActionManage, rbac.ResourceBilling)
			for _, route := range d.spendLimitCtrl.WriteRoutePatterns() {
				spendGroup.Method(route.Method, "/spend-limit"+route.Pattern, manageBilling(route.Handler))
			}
		})
		authGroup.Group(func(cockpitGroup chi.Router) {
			doraGate := scandrixMiddleware.RequireFeature(cfg.EntitlementResolver(), license.FeatureDORAMetrics)
			wsReadGuard := rbac.RequirePolicy(policyEngine, rbac.ActionRead, rbac.ResourceWorkspace)
			reviewReadGuard := rbac.RequirePolicy(policyEngine, rbac.ActionRead, rbac.ResourceReviews)
			cockpitGroup.Use(func(next http.Handler) http.Handler {
				accessHandler := wsReadGuard(next)
				gatedHandler := reviewReadGuard(doraGate(next))
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					cleanPath := strings.TrimSuffix(r.URL.Path, "/")
					if (r.Method == http.MethodGet || r.Method == http.MethodHead) && strings.HasSuffix(cleanPath, "/cockpit/access") {
						accessHandler.ServeHTTP(w, r)
						return
					}
					gatedHandler.ServeHTTP(w, r)
				})
			})
			cockpitGroup.Mount("/cockpit", d.cockpitCtrl.Routes())
		})
		authGroup.Group(func(doraGroup chi.Router) {
			doraGroup.Use(rbac.RequirePolicy(policyEngine, rbac.ActionRead, rbac.ResourceReviews))
			doraGroup.Use(scandrixMiddleware.RequireFeature(cfg.EntitlementResolver(), license.FeatureDORAMetrics))
			d.cockpitCtrl.MountExtendedRoutes(doraGroup)
			doraGroup.Mount("/code-health", d.cockpitCtrl.CodeHealthRoutes())
			doraGroup.Mount("/productivity", d.cockpitCtrl.ProductivityRoutes())
			doraGroup.Get("/analytics/dora", d.cockpitCtrl.HandleProductivityDORA)
		})
		authGroup.Group(func(prMsgGroup chi.Router) {
			prMsgGroup.Use(requireReadWritePolicy(rbac.ActionRead, rbac.ResourceWorkspace, rbac.ActionUpdate, rbac.ResourceWorkspace))
			prMsgGroup.Mount("/pull-request-messages", d.prMessagesCtrl.Routes())
		})
		authGroup.Group(func(secScanGroup chi.Router) {
			secScanGroup.Use(requireReadWritePolicy(rbac.ActionRead, rbac.ResourceReviews, rbac.ActionUpdate, rbac.ResourceReviews))
			secScanGroup.Use(scandrixMiddleware.RequireFeature(cfg.EntitlementResolver(), license.FeatureMultiAgentDeliberation))
			secScanGroup.Mount("/security-scans", d.secScanCtrl.Routes())
		})
		authGroup.With(scandrixMiddleware.RequireFeature(cfg.EntitlementResolver(), license.FeatureMultiAgentDeliberation)).
			Mount("/security", d.secV2Ctrl.Routes(policyEngine))
		authGroup.Group(func(codeReviewFeatureGroup chi.Router) {
			codeReviewFeatureGroup.Use(requireReadWritePolicy(rbac.ActionRead, rbac.ResourceWorkspace, rbac.ActionUpdate, rbac.ResourceWorkspace))
			codeReviewFeatureGroup.Use(scandrixMiddleware.RequireFeature(cfg.EntitlementResolver(), license.FeatureMultiAgentDeliberation))
			codeReviewFeatureGroup.Mount("/code-review/custom-agents", d.customAgentsCtrl.Routes())
			codeReviewFeatureGroup.Mount("/code-review/risk", d.riskCtrl.Routes())
			codeReviewFeatureGroup.Mount("/business-logic", d.bizLogicCtrl.Routes())
		})
		authGroup.Group(func(reposGroup chi.Router) {
			reposGroup.Use(requireReadWritePolicy(rbac.ActionRead, rbac.ResourceRepository, rbac.ActionManage, rbac.ResourceRepository))
			reposGroup.Mount("/repos", d.codeCtrl.Routes(d.paramCtrl))
			reposGroup.Mount("/code-management", d.codeCtrl.Routes(d.paramCtrl))
		})
		// Assigning and revoking per-user repository access is a
		// member-management action. This mount previously carried no policy
		// guard, so any authenticated viewer or member could grant themselves
		// access to a repository an admin had deliberately restricted
		// (AUDIT_REMEDIATION.md F-15a).
		authGroup.Group(func(permGroup chi.Router) {
			permGroup.Use(rbac.RequirePolicy(policyEngine, rbac.ActionManage, rbac.ResourceMembers))
			permGroup.Mount("/permissions", d.permCtrl.Routes())
		})
		authGroup.Group(func(healthGroup chi.Router) {
			healthGroup.Use(func(next http.Handler) http.Handler {
				readGuard := rbac.RequirePolicy(policyEngine, rbac.ActionRead, rbac.ResourceWorkspace)(next)
				writeGuard := rbac.RequirePolicy(policyEngine, rbac.ActionUpdate, rbac.ResourceWorkspace)(next)
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodGet || r.Method == http.MethodHead {
						readGuard.ServeHTTP(w, r)
						return
					}
					writeGuard.ServeHTTP(w, r)
				})
			})
			healthGroup.Mount("/health", d.healthCtrl.Routes())
		})
		authGroup.Group(func(reviewWorkGroup chi.Router) {
			reviewWorkGroup.Use(requireReadWritePolicy(rbac.ActionRead, rbac.ResourceReviews, rbac.ActionUpdate, rbac.ResourceReviews))
			reviewWorkGroup.Mount("/findings", d.feedCtrl.Routes())
			issuesRouter := d.issuesCtrl.Routes()
			issuesRouter.Mount("/intel", d.issuesIntelCtrl.Routes(policyEngine))
			reviewWorkGroup.Mount("/issues", issuesRouter)
			reviewWorkGroup.Mount("/gates", d.gatesAndRelCtrl.GateRoutes())
			reviewWorkGroup.Mount("/release-notes", d.gatesAndRelCtrl.ReleaseNoteRoutes())
			reviewWorkGroup.Mount("/fixes", d.fixCommitsCtrl.Routes())
		})
		authGroup.Group(func(kmsGroup chi.Router) {
			kmsGroup.Use(rbac.RequirePolicy(policyEngine, rbac.ActionUpdate, rbac.ResourceWorkspace))
			kmsGroup.Use(stepUpGuard)
			kmsGroup.Mount("/kms", d.kmsCtrl.Routes())
			kmsGroup.Mount("/enterprise/kms", d.kmsCtrl.Routes())
			kmsGroup.Post("/enterprise/attestations/verify", d.kmsCtrl.HandleVerifyAttestation)
		})
		authGroup.With(rbac.RequirePolicy(policyEngine, rbac.ActionRead, rbac.ResourceWorkspace)).
			Mount("/workspace", d.bootstrapCtrl.Routes())
		authGroup.With(rbac.RequirePolicy(policyEngine, rbac.ActionRead, rbac.ResourceWorkspace)).
			Get("/onboarding/checklist-status", d.workspaceCtrl.HandleGetChecklistStatus)
		authGroup.With(rbac.RequirePolicy(policyEngine, rbac.ActionUpdate, rbac.ResourceWorkspace)).
			Post("/onboarding/checklist-dismiss", d.workspaceCtrl.HandleDismissChecklist)
		authGroup.Group(func(integReadWriteGroup chi.Router) {
			integReadWriteGroup.Use(requireReadWritePolicy(rbac.ActionRead, rbac.ResourceWorkspace, rbac.ActionManage, rbac.ResourceIntegrations))
			integReadWriteGroup.Mount("/integration", d.integCtrl.Routes())
			integReadWriteGroup.Mount("/integration-config", d.integCtrl.ConfigRoutes())
		})
		authGroup.Group(func(orgGroup chi.Router) {
			orgGroup.Use(requireReadWritePolicy(rbac.ActionRead, rbac.ResourceWorkspace, rbac.ActionUpdate, rbac.ResourceWorkspace))
			orgGroup.Mount("/organization", d.orgCtrl.Routes())
		})
		authGroup.Group(func(tmGroup chi.Router) {
			tmGroup.Use(func(next http.Handler) http.Handler {
				guarded := rbac.RequirePolicy(policyEngine, rbac.ActionManage, rbac.ResourceMembers)(next)
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodGet || r.Method == http.MethodHead {
						next.ServeHTTP(w, r)
						return
					}
					guarded.ServeHTTP(w, r)
				})
			})
			tmGroup.Mount("/team-members", d.teamCtrl.TeamMembersRoutes())
		})
		authGroup.Group(func(agentGroup chi.Router) {
			agentGroup.Use(rbac.RequirePolicy(policyEngine, rbac.ActionCreate, rbac.ResourceReviews))
			agentGroup.Mount("/agent", d.agentCtrl.Routes())
		})
		authGroup.Group(func(wqGroup chi.Router) {
			wqGroup.Use(rbac.RequirePolicy(policyEngine, rbac.ActionRead, rbac.ResourceReviews))
			wqGroup.Mount("/workflow-queue", d.workflowQueueCtrl.Routes())
		})
		authGroup.Group(func(ftGroup chi.Router) {
			ftGroup.Use(rbac.RequirePolicy(policyEngine, rbac.ActionUpdate, rbac.ResourceWorkspace))
			ftGroup.Route("/finetuning", d.finetuningCtrl.RegisterRoutes)
		})
		authGroup.Group(func(warehouseGroup chi.Router) {
			warehouseGroup.Use(rbac.RequirePolicy(policyEngine, rbac.ActionUpdate, rbac.ResourceWorkspace))
			warehouseGroup.Use(scandrixMiddleware.RequireFeature(cfg.EntitlementResolver(), license.FeatureAuditWarehouse))
			warehouseGroup.Route("/analytics/warehouse", d.warehouseCtrl.RegisterRoutes)
		})

		// RBAC-protected routes: all workspace roles may list teams; mutations require member management policy
		authGroup.Group(func(teamGroup chi.Router) {
			teamGroup.Use(requireReadWritePolicy(rbac.ActionRead, rbac.ResourceWorkspace, rbac.ActionManage, rbac.ResourceMembers))
			teamGroup.Mount("/teams", d.teamCtrl.Routes())
			teamGroup.Mount("/team", d.teamCtrl.Routes())
			teamGroup.Mount("/api-keys", d.apiKeysCtrl.Routes())
		})

		// GitHub App handshake read-back. These disclose which GitHub account
		// the caller's workspace is connected as, so they require a session:
		// mounted publicly they were an account-identity oracle, and their
		// previous env/token fallbacks disclosed the platform's own GitHub
		// account to every tenant (AUDIT_REMEDIATION.md F-44). The actual App
		// callback lives at /auth/oauth/github/callback and is unaffected.
		authGroup.Group(func(ghGroup chi.Router) {
			ghGroup.Use(requireReadWritePolicy(rbac.ActionRead, rbac.ResourceWorkspace, rbac.ActionManage, rbac.ResourceIntegrations))
			ghGroup.Mount("/github", d.githubCtrl.Routes())
		})

		authGroup.Group(func(paramGroup chi.Router) {
			readParam := rbac.RequirePolicy(policyEngine, rbac.ActionRead, rbac.ResourceWorkspace)
			writeParam := rbac.RequirePolicy(policyEngine, rbac.ActionUpdate, rbac.ResourceWorkspace)
			paramGroup.Use(func(next http.Handler) http.Handler {
				readGuard := readParam(next)
				writeGuard := writeParam(next)
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					isLegacyWrite := strings.HasSuffix(r.URL.Path, "/centralized-config-init") ||
						strings.HasSuffix(r.URL.Path, "/centralized-config-sync")
					if (r.Method == http.MethodGet || r.Method == http.MethodHead) && !isLegacyWrite {
						readGuard.ServeHTTP(w, r)
						return
					}
					writeGuard.ServeHTTP(w, r)
				})
			})
			paramGroup.Mount("/parameters", d.paramCtrl.Routes())
		})
		// Workspace-level provider configuration holds BYOK credentials and
		// model routing. Repointing it sends every subsequent review's source
		// code to whatever endpoint is configured here, so writes require
		// workspace update authority (owner/admin). Reads are visible to any
		// role holding workspace read, because every member legitimately needs
		// to know which model the workspace uses.
		//
		// This mount previously carried no policy guard, so any authenticated
		// viewer or member could replace the workspace's LLM credentials.
		authGroup.Group(func(orgParamGroup chi.Router) {
			orgParamGroup.Use(rbac.RequirePolicy(policyEngine, rbac.ActionRead, rbac.ResourceWorkspace))
			orgParamGroup.Mount("/organization-parameters", d.orgParamCtrl.ReadRoutes())
			// Reads are already authorised above. Mutations additionally require
			// workspace update authority, applied per-route because chi
			// cannot mount a second router at the same path.
			updateWorkspace := rbac.RequirePolicy(policyEngine, rbac.ActionUpdate, rbac.ResourceWorkspace)
			for _, route := range d.orgParamCtrl.WriteRoutePatterns() {
				orgParamGroup.Method(route.Method, "/organization-parameters"+route.Pattern, updateWorkspace(route.Handler))
			}
		})
		authGroup.Group(func(notifGroup chi.Router) {
			notifGroup.Use(requireReadWritePolicy(rbac.ActionRead, rbac.ResourceWorkspace, rbac.ActionUpdate, rbac.ResourceWorkspace))
			notifGroup.Mount("/notifications", d.notifCtrl.Routes())
		})
		authGroup.Group(func(webhookSubGroup chi.Router) {
			webhookSubGroup.Use(requireReadWritePolicy(rbac.ActionRead, rbac.ResourceWorkspace, rbac.ActionManage, rbac.ResourceIntegrations))
			webhookSubGroup.Mount("/webhook-subscriptions", d.webhookSubsCtrl.Routes())
		})

		// RBAC-protected routes: readers (Member/Viewer) may list/browse rules and
		// automations, while mutating actions (create, delete, toggle, status changes,
		// regex/batch dry-run tests) require rule management authority (Admin/Owner).
		// Authoring custom rules and automations additionally requires FeatureCustomRules.
		authGroup.Group(func(rulesGroup chi.Router) {
			rulesGroup.Use(requireReadWritePolicy(rbac.ActionRead, rbac.ResourceRules, rbac.ActionManage, rbac.ResourceRules))
			customRulesGate := scandrixMiddleware.RequireFeature(cfg.EntitlementResolver(), license.FeatureCustomRules)
			rulesGroup.Use(func(next http.Handler) http.Handler {
				gated := customRulesGate(next)
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodGet || r.Method == http.MethodHead ||
						strings.HasSuffix(r.URL.Path, "/rules/test") ||
						strings.HasSuffix(r.URL.Path, "/rules/test/batch") {
						next.ServeHTTP(w, r)
						return
					}
					gated.ServeHTTP(w, r)
				})
			})
			rulesGroup.Mount("/rules", d.rulesCtrl.Routes())
			rulesGroup.Mount("/drixy-rules", d.drixyModule.RulesController.Routes())
			rulesGroup.Mount("/kody-rules", d.drixyModule.RulesController.Routes())
			rulesGroup.Mount("/automations", d.automationCtrl.Routes())
		})
		authGroup.Group(func(personaGroup chi.Router) {
			personaGroup.Use(requireReadWritePolicy(rbac.ActionRead, rbac.ResourceRules, rbac.ActionManage, rbac.ResourceRules))
			personaGroup.Mount("/skills/personas", d.skillsCtrl.PersonaRoutes())
		})

		// RBAC-protected routes: workspace management requires update permission
		authGroup.Group(func(wsGroup chi.Router) {
			wsGroup.Use(rbac.RequirePolicy(policyEngine, rbac.ActionUpdate, rbac.ResourceWorkspace))
			wsGroup.Mount("/workspaces", d.workspaceCtrl.Routes())
			wsGroup.Group(func(auditGroup chi.Router) {
				auditGroup.Use(scandrixMiddleware.RequireFeature(cfg.EntitlementResolver(), license.FeatureAuditWarehouse))
				auditGroup.Mount("/workspaces/{workspaceId}/audit-logs", d.auditCtrl.Routes())
			})
		})

		// RBAC-protected routes: integrations require manage permission
		authGroup.Group(func(integGroup chi.Router) {
			integGroup.Use(rbac.RequirePolicy(policyEngine, rbac.ActionManage, rbac.ResourceIntegrations))
			integGroup.Mount("/integrations", d.integCtrl.Routes())
		})

		// RBAC-protected routes: license seat allocation allows Owner & Admin
		// (matching RoleGuard and UI delegation), while billing mutations remain Owner-only.
		authGroup.Group(func(seatGroup chi.Router) {
			seatGroup.Use(rbac.RequirePolicy(policyEngine, rbac.ActionManage, rbac.ResourceMembers))
			seatGroup.Mount("/license", d.licCtrl.Routes())
		})
		authGroup.Group(func(billingGroup chi.Router) {
			readBilling := rbac.RequirePolicy(policyEngine, rbac.ActionRead, rbac.ResourceBilling)
			manageBilling := rbac.RequirePolicy(policyEngine, rbac.ActionManage, rbac.ResourceBilling)
			billingGroup.Use(func(next http.Handler) http.Handler {
				readGuard := readBilling(next)
				manageGuard := manageBilling(next)
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					isReadOnly := r.Method == http.MethodGet ||
						r.Method == http.MethodHead
					if isReadOnly {
						readGuard.ServeHTTP(w, r)
						return
					}
					manageGuard.ServeHTTP(w, r)
				})
			})
			billingGroup.Mount("/billing", d.billingCtrl.ProtectedRoutes())
		})
		authGroup.Group(func(creditsGroup chi.Router) {
			creditsGroup.Use(rbac.RequirePolicy(policyEngine, rbac.ActionRead, rbac.ResourceBilling))
			creditsGroup.Get("/credits/balance", d.billingCtrl.HandleGetCreditBalance)
			creditsGroup.Get("/credits/charges", d.billingCtrl.HandleGetCreditCharges)
			creditsGroup.Get("/credits/auto-topup", d.billingCtrl.HandleGetCreditAutoTopUp)
			d.platformCtrl.MountBillingReadRoutes(creditsGroup)
		})
		authGroup.Group(func(creditsManageGroup chi.Router) {
			creditsManageGroup.Use(rbac.RequirePolicy(policyEngine, rbac.ActionManage, rbac.ResourceBilling))
			creditsManageGroup.Post("/credits/checkout", d.billingCtrl.HandleCreateCreditCheckout)
			creditsManageGroup.Post("/credits/verify", d.billingCtrl.HandleVerifyCreditCheckout)
			creditsManageGroup.Put("/credits/auto-topup", d.billingCtrl.HandleUpdateCreditAutoTopUp)
			creditsManageGroup.Post("/credits/payment-method/checkout", d.billingCtrl.HandleCreateCreditPaymentMethodCheckout)
			creditsManageGroup.Delete("/credits/payment-method", d.billingCtrl.HandleRemoveCreditPaymentMethod)
			d.platformCtrl.MountBillingManageRoutes(creditsManageGroup)
		})
		authGroup.Group(func(platformGroup chi.Router) {
			platformGroup.Use(requireReadWritePolicy(rbac.ActionRead, rbac.ResourceWorkspace, rbac.ActionUpdate, rbac.ResourceWorkspace))
			d.platformCtrl.MountReadRoutes(platformGroup)
			d.platformCtrl.MountWriteRoutes(platformGroup)
		})
	})
}
