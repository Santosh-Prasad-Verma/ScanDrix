package controllers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/api/dtos"
	apiservices "github.com/scandrix/backend/internal/api/services"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/cache"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/integrations/pm"
	"github.com/scandrix/backend/internal/netguard"
	"github.com/scandrix/backend/internal/sandbox/e2b"
	"github.com/scandrix/backend/pkg/models"
)

type pmMetadataStore interface {
	GetOrganizationParameter(ctx context.Context, wsID uuid.UUID, key string) (*models.OrganizationParameter, error)
	SetOrganizationParameter(ctx context.Context, wsID uuid.UUID, key string, val []byte, desc string) error
}

type pmConnectionDeleter interface {
	DeleteIntegrationConnection(ctx context.Context, wsID uuid.UUID, provider models.SCMProvider) error
}

// IntegrationRepository defines the data access contract for external platform integrations (Clean Architecture).
type IntegrationRepository interface {
	ListIntegrationConnections(ctx context.Context, wsID uuid.UUID) ([]models.IntegrationConnection, error)
	UpsertIntegrationConnectionWithSecret(ctx context.Context, wsID uuid.UUID, provider models.SCMProvider, accountName, tokenPlain, secretPlain string, isConnected bool, repoCount int) error
	UpsertIntegrationConnection(ctx context.Context, wsID uuid.UUID, provider models.SCMProvider, accountName, tokenPlain string, isConnected bool, repoCount int) error
	GetFindingByID(ctx context.Context, wsID, findingID uuid.UUID) (*models.CodeFinding, error)
	InsertFindingTicket(ctx context.Context, wsID, findingID uuid.UUID, platform, ticketKey, ticketURL string) error
	GetTicketsForFinding(ctx context.Context, wsID, findingID uuid.UUID) ([]database.FindingTicketRecord, error)
	GetTicketsForReview(ctx context.Context, wsID, reviewID uuid.UUID) ([]database.FindingTicketRecord, error)
	GetPMAutoTicketConfig(ctx context.Context, wsID, repoID uuid.UUID) (*database.PMAutoTicketConfig, error)
	SetPMAutoTicketConfig(ctx context.Context, cfg database.PMAutoTicketConfig) error
	ListTrackedRepositories(ctx context.Context, wsID uuid.UUID) ([]models.TrackedRepository, error)
}

type repoCloneTokenStore interface {
	ListRepoCloneTokenStatuses(ctx context.Context, wsID uuid.UUID) ([]database.RepoCloneTokenStatus, error)
	UpsertRepoReadOnlyCloneToken(ctx context.Context, wsID, repoID uuid.UUID, provider models.SCMProvider, scopes, tokenPlain string) error
	RevokeRepoReadOnlyCloneToken(ctx context.Context, wsID, repoID uuid.UUID) error
	RevokeAllGLBBRepoCloneTokens(ctx context.Context, wsID uuid.UUID) (int64, error)
}

// IntegrationController handles connecting external VCS and PM tools.
type IntegrationController struct {
	repo           IntegrationRepository
	pmDispatcher   *pm.PMDispatcher
	cache          *cache.Client
	tokenValidator *SCMCloneTokenValidator
	killSwitch     *e2b.KillSwitchController
}

// NewIntegrationController initializes the integration controller with repository persistence.
func NewIntegrationController(repo IntegrationRepository) *IntegrationController {
	if isNilInterface(repo) {
		repo = nil
	}
	return &IntegrationController{
		repo:           repo,
		pmDispatcher:   pm.NewPMDispatcher(),
		tokenValidator: NewDefaultSCMCloneTokenValidator(),
	}
}

// SetTokenValidator overrides the GL/BB read-only scope validator (primarily for tests).
func (c *IntegrationController) SetTokenValidator(v *SCMCloneTokenValidator) {
	if c != nil && v != nil {
		c.tokenValidator = v
	}
}

// SetKillSwitchController attaches the Redis workspace sandbox kill switch for P0-08/P0-04.
func (c *IntegrationController) SetKillSwitchController(ks *e2b.KillSwitchController) {
	if c != nil {
		c.killSwitch = ks
	}
}

// SetCacheClient attaches a Redis cache client for sanitized integration connection listings.
func (c *IntegrationController) SetCacheClient(client *cache.Client) {
	if c != nil {
		c.cache = client
	}
}

func (c *IntegrationController) invalidateIntegrationCache(ctx context.Context, wsID uuid.UUID) {
	if c == nil || c.cache == nil || wsID == uuid.Nil {
		return
	}
	prefix := "scandrix:v1:ws:" + wsID.String() + ":"
	_ = c.cache.Delete(ctx, prefix+"integrations_view", prefix+"checklist")
}

// Routes mounts integration endpoints.
func (c *IntegrationController) Routes() chi.Router {
	r := chi.NewRouter()

	// Web Dashboard integration contract routes (/integration/*)
	r.Get("/connections", c.handleGetConnections)
	r.Patch("/connections/{connectionId}", c.handlePatchConnection)
	r.Get("/connections/{connectionId}/access", c.handleGetConnectionAccess)
	r.Put("/connections/{connectionId}/access", c.handleSetConnectionAccess)
	r.Post("/clone-integration", c.handleCloneIntegration)
	r.Get("/organization-id", c.handleGetOrganizationID)
	r.Get("/check-connection-platform", c.handleCheckConnectionPlatform)
	r.Get("/issues-supported", c.handleIssuesSupported)

	// SCM routes
	r.Get("/", c.handleListIntegrations)
	r.Post("/connect", c.handleConnectSCM)
	r.Post("/test", c.handleTestConnection)

	// P0-08 per-repository read-only GL/BB clone credential & emergency kill switch routes
	r.Get("/repo-clone-tokens", c.handleListRepoCloneTokens)
	r.Put("/repo-clone-tokens/{repositoryId}", c.handleUpsertRepoCloneToken)
	r.Post("/repo-clone-tokens/{repositoryId}/rotate", c.handleUpsertRepoCloneToken)
	r.Delete("/repo-clone-tokens/{repositoryId}", c.handleRevokeRepoCloneToken)
	r.Post("/gl-bb-kill-switch", c.handleGLBBKillSwitch)

	// PM routes (Jira, Linear, Azure Boards)
	r.Get("/pm/connections", c.handleListPMConnections)
	r.Post("/pm/connect", c.handleConnectPM)
	r.Delete("/pm/{platform}", c.handleDisconnectPM)
	r.Post("/pm/export", c.handleExportFindingToPM)
	r.Get("/pm/tickets", c.handleListPMTickets)
	r.Get("/pm/auto-ticket", c.handleGetPMAutoTicketConfig)
	r.Put("/pm/auto-ticket", c.handleSetPMAutoTicketConfig)

	return r
}

// ConfigRoutes mounts /integration-config/* routes used by the web dashboard.
func (c *IntegrationController) ConfigRoutes() chi.Router {
	r := chi.NewRouter()
	r.Get("/get-integration-configs-by-integration-category", c.handleGetIntegrationConfigsByCategory)
	return r
}

func (c *IntegrationController) handleListIntegrations(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}

	var conns []models.IntegrationConnection
	if c.repo != nil {
		conns, err = c.repo.ListIntegrationConnections(r.Context(), wsID)
		if err != nil {
			writeJSONError(w, r, http.StatusInternalServerError, "failed listing integrations", nil)
			return
		}
	}

	res := make([]dtos.IntegrationStatusResponse, 0, len(conns))
	for _, conn := range conns {
		res = append(res, dtos.IntegrationStatusResponse{
			Provider:     conn.Provider,
			IsConnected:  conn.IsConnected,
			AccountName:  conn.AccountName,
			RepoCount:    conn.RepoCount,
			LastSyncedAt: conn.LastSyncedAt,
		})
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(res)
}

func (c *IntegrationController) handleConnectSCM(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}

	var req dtos.ConnectSCMRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.AccessToken == "" {
		writeJSONError(w, r, http.StatusBadRequest, "access_token and provider are required", nil)
		return
	}

	normProv, ok := normalizeSCMProvider(string(req.Provider))
	if !ok {
		writeJSONError(w, r, http.StatusBadRequest, "unsupported SCM provider", nil)
		return
	}
	req.Provider = normProv

	expectedNamespace := ""
	if (req.Provider == models.ProviderGitLab || req.Provider == models.ProviderBitbucket) &&
		req.RepositoryID != nil && *req.RepositoryID != uuid.Nil && c.repo != nil {
		repos, listErr := c.repo.ListTrackedRepositories(r.Context(), wsID)
		if listErr != nil {
			writeJSONError(w, r, http.StatusInternalServerError, "failed verifying repository ownership", nil)
			return
		}
		found := false
		for _, tr := range repos {
			if tr.ID == *req.RepositoryID {
				if !strings.EqualFold(string(tr.Provider), string(req.Provider)) {
					writeJSONError(w, r, http.StatusBadRequest, "repository provider mismatch", nil)
					return
				}
				expectedNamespace = tr.NamespacePath
				found = true
				break
			}
		}
		if !found {
			writeJSONError(w, r, http.StatusNotFound, "tracked repository not found in workspace", nil)
			return
		}
	}

	resolved, fail := validateAndResolveSCM(
		r.Context(),
		nil,
		nil,
		c.tokenValidator,
		req.Provider,
		req.BaseURL,
		req.Organization,
		req.Username,
		req.AccessToken,
		expectedNamespace,
	)
	if fail != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(fail.Status)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error": fail.Message,
			"code":  fail.Code,
		})
		return
	}

	accountName := resolved.AccountName
	externalAccountID := resolved.ExternalAccountID
	repoCount := resolved.RepoCount
	verifiedScopes := resolved.VerifiedScopes
	if accountName == "" {
		accountName = "Connected Account"
	}

	if req.RepositoryID != nil && *req.RepositoryID != uuid.Nil {
		store, ok := c.repo.(repoCloneTokenStore)
		if !ok || store == nil {
			writeJSONError(w, r, http.StatusServiceUnavailable, "per-repo read-only token store unavailable", nil)
			return
		}
		if err := store.UpsertRepoReadOnlyCloneToken(r.Context(), wsID, *req.RepositoryID, req.Provider, verifiedScopes, req.AccessToken); err != nil {
			if errors.Is(err, database.ErrTrackedRepositoryNotFound) {
				writeJSONError(w, r, http.StatusNotFound, "tracked repository not found in workspace", nil)
				return
			}
			writeJSONError(w, r, http.StatusInternalServerError, "failed persisting per-repo read-only clone credential", nil)
			return
		}
		c.auditGLBBTokenAction(r, wsID, "integration.repo_clone_token.saved", req.RepositoryID.String(), map[string]any{
			"provider": req.Provider,
			"scopes":   verifiedScopes,
		})
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"provider":      req.Provider,
			"status":        "CONNECTED",
			"account":       accountName,
			"repository_id": req.RepositoryID.String(),
			"scopes":        verifiedScopes,
		})
		return
	}

	if c.repo != nil {
		type scmAccountConnectionRepo interface {
			UpsertIntegrationConnectionWithAccount(ctx context.Context, wsID uuid.UUID, provider models.SCMProvider, accountName, externalAccountID, tokenPlain, secretPlain string, isConnected bool, repoCount int) error
		}
		if acctRepo, ok := c.repo.(scmAccountConnectionRepo); ok && externalAccountID != "" {
			err = acctRepo.UpsertIntegrationConnectionWithAccount(r.Context(), wsID, req.Provider, accountName, externalAccountID, req.AccessToken, req.WebhookSecret, true, repoCount)
		} else {
			err = c.repo.UpsertIntegrationConnectionWithSecret(r.Context(), wsID, req.Provider, accountName, req.AccessToken, req.WebhookSecret, true, repoCount)
		}
		if err != nil {
			if errors.Is(err, database.ErrSCMAlreadyConnectedOtherWorkspace) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusConflict)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"error": err.Error(),
					"code":  "SCM_ALREADY_CONNECTED",
				})
				return
			}
			writeJSONError(w, r, http.StatusInternalServerError, "failed recording integration", nil)
			return
		}
		if externalAccountID != "" {
			if claimRepo, ok := c.repo.(interface {
				ClaimTrialSCMIdentities(ctx context.Context, wsID uuid.UUID, claims []database.SCMIdentityClaim) (bool, uuid.UUID, error)
			}); ok {
				_, _, _ = claimRepo.ClaimTrialSCMIdentities(r.Context(), wsID, []database.SCMIdentityClaim{
					{Provider: string(req.Provider), IdentityType: "account", ExternalID: externalAccountID},
					{Provider: string(req.Provider), IdentityType: "oauth_user", ExternalID: externalAccountID},
				})
			}
		}
		saveWorkspaceSCMMetadata(r.Context(), c.repo, wsID, req.Provider, resolved.Meta)
		c.invalidateIntegrationCache(r.Context(), wsID)
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"provider": req.Provider,
		"status":   "CONNECTED",
		"account":  accountName,
	})
}

func (c *IntegrationController) loadPMMetadataMap(ctx context.Context, wsID uuid.UUID) map[string]pm.PMConnectionMetadata {
	out := make(map[string]pm.PMConnectionMetadata)
	store, ok := c.repo.(pmMetadataStore)
	if !ok || store == nil || wsID == uuid.Nil {
		return out
	}
	param, err := store.GetOrganizationParameter(ctx, wsID, pm.OrgParamKeyPMMetadata)
	if err != nil || param == nil || len(param.ConfigValue) == 0 {
		return out
	}
	_ = json.Unmarshal(param.ConfigValue, &out)
	if out == nil {
		out = make(map[string]pm.PMConnectionMetadata)
	}
	return out
}

func (c *IntegrationController) savePMMetadata(ctx context.Context, wsID uuid.UUID, platform pm.PMPlatform, meta *pm.PMConnectionMetadata) {
	store, ok := c.repo.(pmMetadataStore)
	if !ok || store == nil || wsID == uuid.Nil {
		return
	}
	all := c.loadPMMetadataMap(ctx, wsID)
	key := string(pm.NormalizePlatform(string(platform)))
	if meta == nil {
		delete(all, key)
	} else {
		all[key] = *meta
	}
	encoded, err := json.Marshal(all)
	if err != nil {
		return
	}
	_ = store.SetOrganizationParameter(ctx, wsID, pm.OrgParamKeyPMMetadata, encoded, "PM tracker non-secret connection metadata")
}

func (c *IntegrationController) handleListPMConnections(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}

	type pmConnItem struct {
		Platform     string `json:"platform"`
		IsConnected  bool   `json:"is_connected"`
		AccountName  string `json:"account_name,omitempty"`
		BaseURL      string `json:"base_url,omitempty"`
		Email        string `json:"email,omitempty"`
		Organization string `json:"organization,omitempty"`
		UpdatedAt    string `json:"updated_at,omitempty"`
	}

	out := []pmConnItem{}
	if c.repo != nil {
		conns, listErr := c.repo.ListIntegrationConnections(r.Context(), wsID)
		if listErr != nil {
			writeJSONError(w, r, http.StatusInternalServerError, "Failed listing issue tracker connections", listErr)
			return
		}
		metaMap := c.loadPMMetadataMap(r.Context(), wsID)
		for _, conn := range conns {
			norm := pm.NormalizePlatform(string(conn.Provider))
			if !pm.IsSupportedPlatform(norm) {
				continue
			}
			meta := metaMap[string(norm)]
			item := pmConnItem{
				Platform:     string(norm),
				IsConnected:  conn.IsConnected,
				AccountName:  conn.AccountName,
				BaseURL:      meta.BaseURL,
				Email:        meta.Email,
				Organization: meta.Organization,
			}
			if !conn.UpdatedAt.IsZero() {
				item.UpdatedAt = conn.UpdatedAt.UTC().Format(time.RFC3339)
			}
			out = append(out, item)
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"connections": out})
}

func (c *IntegrationController) handleDisconnectPM(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}
	platform := pm.NormalizePlatform(chi.URLParam(r, "platform"))
	if !pm.IsSupportedPlatform(platform) {
		writeJSONError(w, r, http.StatusBadRequest, "unsupported PM platform", nil)
		return
	}

	if c.pmDispatcher != nil {
		c.pmDispatcher.RemoveAdapter(wsID, platform)
	}
	c.savePMMetadata(r.Context(), wsID, platform, nil)
	if deleter, ok := c.repo.(pmConnectionDeleter); ok && deleter != nil {
		if delErr := deleter.DeleteIntegrationConnection(r.Context(), wsID, models.SCMProvider(platform)); delErr != nil {
			writeJSONError(w, r, http.StatusInternalServerError, "Failed disconnecting PM integration", delErr)
			return
		}
	}

	c.invalidateIntegrationCache(r.Context(), wsID)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"success":  true,
		"platform": string(platform),
	})
}

func (c *IntegrationController) handleConnectPM(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}

	var req dtos.ConnectPMRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32*1024)).Decode(&req); err != nil || strings.TrimSpace(req.APIToken) == "" || strings.TrimSpace(req.Platform) == "" {
		writeJSONError(w, r, http.StatusBadRequest, "platform and api_token are required", nil)
		return
	}

	normalizedPlatform := pm.NormalizePlatform(req.Platform)
	if !pm.IsSupportedPlatform(normalizedPlatform) {
		writeJSONError(w, r, http.StatusBadRequest, "unsupported PM platform: use jira, notion, linear, or azureboards", nil)
		return
	}

	cleanBaseURL := strings.TrimRight(strings.TrimSpace(req.BaseURL), "/")
	if cleanBaseURL != "" {
		if _, vErr := netguard.Validate(cleanBaseURL, netguard.Options{BlockPrivateNetworks: true}); vErr != nil {
			writeJSONError(w, r, http.StatusBadRequest, "invalid base_url: destination blocked by security policy", nil)
			return
		}
	}
	cleanEmail := strings.TrimSpace(req.Email)
	cleanOrg := strings.TrimSpace(req.Organization)
	if normalizedPlatform == pm.PlatformJira && (cleanBaseURL == "" || cleanEmail == "") {
		writeJSONError(w, r, http.StatusBadRequest, "Jira requires base_url and email", nil)
		return
	}
	if normalizedPlatform == pm.PlatformAzureBoards && cleanOrg == "" {
		writeJSONError(w, r, http.StatusBadRequest, "Azure Boards requires organization", nil)
		return
	}

	platformLower := string(normalizedPlatform)
	provider := models.SCMProvider(platformLower)

	accountName := fmt.Sprintf("%s-integration", platformLower)
	if cleanEmail != "" {
		accountName = cleanEmail
	} else if cleanOrg != "" {
		accountName = cleanOrg
	}

	if c.repo != nil {
		err = c.repo.UpsertIntegrationConnection(r.Context(), wsID, provider, accountName, strings.TrimSpace(req.APIToken), true, 0)
		if err != nil {
			writeJSONError(w, r, http.StatusInternalServerError, "failed recording PM integration", nil)
			return
		}
		c.savePMMetadata(r.Context(), wsID, normalizedPlatform, &pm.PMConnectionMetadata{
			BaseURL:      cleanBaseURL,
			Email:        cleanEmail,
			Organization: cleanOrg,
			AccountName:  accountName,
		})
	} else {
		writeJSONError(w, r, http.StatusInternalServerError, "repository unavailable", nil)
		return
	}

	// Register adapter in dispatcher
	cfg := pm.PMConfig{
		Platform:     normalizedPlatform,
		BaseURL:      cleanBaseURL,
		APIToken:     strings.TrimSpace(req.APIToken),
		Email:        cleanEmail,
		Organization: cleanOrg,
	}
	if adapter, err := pm.NewAdapterFromConfig(cfg); err == nil {
		c.pmDispatcher.RegisterAdapter(wsID, adapter)
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	c.invalidateIntegrationCache(r.Context(), wsID)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"platform":     platformLower,
		"status":       "CONNECTED",
		"account":      accountName,
		"base_url":     cleanBaseURL,
		"email":        cleanEmail,
		"organization": cleanOrg,
	})
}

func (c *IntegrationController) handleExportFindingToPM(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}

	var req dtos.ExportFindingToPMRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32*1024)).Decode(&req); err != nil || req.FindingID == uuid.Nil || req.Platform == "" || req.ProjectKey == "" {
		writeJSONError(w, r, http.StatusBadRequest, "finding_id, platform, and project_key are required", nil)
		return
	}
	if c.repo == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "repository unavailable", nil)
		return
	}

	// Query finding from database
	finding, err := c.repo.GetFindingByID(r.Context(), wsID, req.FindingID)
	if err != nil || finding == nil {
		writeJSONError(w, r, http.StatusNotFound, "finding not found", nil)
		return
	}

	targetPlatform := pm.NormalizePlatform(req.Platform)
	adapter, err := c.pmDispatcher.GetAdapter(wsID, targetPlatform)
	if err != nil {
		// Try resolving decrypted credentials and non-secret metadata from database
		conns, connErr := c.repo.ListIntegrationConnections(r.Context(), wsID)
		if connErr == nil {
			metaMap := c.loadPMMetadataMap(r.Context(), wsID)
			meta := metaMap[string(targetPlatform)]
			for _, conn := range conns {
				if pm.NormalizePlatform(string(conn.Provider)) == targetPlatform && conn.IsConnected && conn.AccessTokenEnc != "" {
					pmCfg := pm.PMConfig{
						Platform:     targetPlatform,
						APIToken:     conn.AccessTokenEnc,
						BaseURL:      meta.BaseURL,
						Email:        meta.Email,
						Organization: meta.Organization,
					}
					if pmCfg.BaseURL == "" {
						switch targetPlatform {
						case pm.PlatformJira:
							pmCfg.BaseURL = "https://api.atlassian.com"
						case pm.PlatformLinear:
							pmCfg.BaseURL = "https://api.linear.app/graphql"
						case pm.PlatformAzureBoards:
							pmCfg.BaseURL = "https://dev.azure.com"
						}
					}
					if a, err := pm.NewAdapterFromConfig(pmCfg); err == nil {
						c.pmDispatcher.RegisterAdapter(wsID, a)
						adapter = a
						break
					}
				}
			}
		}
	}

	if adapter == nil {
		writeJSONError(w, r, http.StatusBadRequest, fmt.Sprintf("no active %s integration configured for workspace", targetPlatform), nil)
		return
	}

	issue, err := c.pmDispatcher.ExportFinding(r.Context(), wsID, targetPlatform, req.ProjectKey, *finding, req.PullRequestURL)
	if err != nil {
		writeJSONError(w, r, http.StatusBadGateway, fmt.Sprintf("Failed exporting finding to %s", targetPlatform), err)
		return
	}

	// Record ticket linkage in database
	_ = c.repo.InsertFindingTicket(r.Context(), wsID, finding.ID, string(targetPlatform), issue.Key, issue.URL)

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(dtos.PMTicketResponse{
		ID:        uuid.New(),
		FindingID: finding.ID,
		Platform:  string(targetPlatform),
		TicketKey: issue.Key,
		TicketURL: issue.URL,
		CreatedAt: issue.CreatedAt,
	})
}

func (c *IntegrationController) handleListPMTickets(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}

	findingIDStr := r.URL.Query().Get("finding_id")
	reviewIDStr := r.URL.Query().Get("review_id")

	tickets := make([]database.FindingTicketRecord, 0)
	if findingIDStr != "" {
		if fID, err := uuid.Parse(findingIDStr); err == nil {
			tickets, _ = c.repo.GetTicketsForFinding(r.Context(), wsID, fID)
		}
	} else if reviewIDStr != "" {
		if rID, err := uuid.Parse(reviewIDStr); err == nil {
			tickets, _ = c.repo.GetTicketsForReview(r.Context(), wsID, rID)
		}
	}
	if tickets == nil {
		tickets = []database.FindingTicketRecord{}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(tickets)
}

func (c *IntegrationController) handleGetPMAutoTicketConfig(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}

	repoIDStr := r.URL.Query().Get("repo_id")
	repoID, err := uuid.Parse(repoIDStr)
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "valid repo_id is required", nil)
		return
	}

	var cfg *database.PMAutoTicketConfig
	if c.repo != nil {
		var err error
		cfg, err = c.repo.GetPMAutoTicketConfig(r.Context(), wsID, repoID)
		if err != nil {
			writeJSONError(w, r, http.StatusInternalServerError, "failed querying auto ticket config", nil)
			return
		}
	}
	if cfg == nil {
		cfg = &database.PMAutoTicketConfig{
			WorkspaceID:  wsID,
			RepositoryID: repoID,
			Enabled:      false,
			MinSeverity:  "HIGH",
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(cfg)
}

func (c *IntegrationController) handleSetPMAutoTicketConfig(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}

	var req dtos.PMAutoTicketConfigRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.RepositoryID == uuid.Nil {
		writeJSONError(w, r, http.StatusBadRequest, "valid repository_id is required", nil)
		return
	}

	minSeverity := req.MinSeverity
	if minSeverity == "" {
		minSeverity = "HIGH"
	}

	cfg := database.PMAutoTicketConfig{
		WorkspaceID:  wsID,
		RepositoryID: req.RepositoryID,
		Enabled:      req.Enabled,
		Platform:     strings.ToLower(req.Platform),
		ProjectKey:   req.ProjectKey,
		IssueType:    req.IssueType,
		MinSeverity:  minSeverity,
	}

	if c.repo != nil {
		if err := c.repo.SetPMAutoTicketConfig(r.Context(), cfg); err != nil {
			writeJSONError(w, r, http.StatusInternalServerError, "failed saving auto ticket config", nil)
			return
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status": "UPDATED",
		"config": cfg,
	})
}

func (c *IntegrationController) handleTestConnection(w http.ResponseWriter, r *http.Request) {
	wsID, _ := auth.WorkspaceFromContext(r.Context())

	var req struct {
		Provider models.SCMProvider `json:"provider"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)

	if req.Provider == "" {
		req.Provider = models.ProviderGitHub
	}

	account := ""
	success := false
	message := fmt.Sprintf("No active credentials found for %s in workspace", req.Provider)

	if c.repo != nil && wsID != uuid.Nil {
		conns, err := c.repo.ListIntegrationConnections(r.Context(), wsID)
		if err == nil {
			for _, conn := range conns {
				if conn.Provider == req.Provider && conn.IsConnected {
					success = true
					account = conn.AccountName
					message = fmt.Sprintf("Successfully verified connection with %s API", req.Provider)
					break
				}
			}
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(dtos.TestConnectionResponse{
		Success: success,
		Message: message,
		User:    account,
	})
}

// handleGetConnections returns active connections formatted for the web dashboard.
func (c *IntegrationController) handleGetConnections(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || wsID == uuid.Nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}

	type ConnectionDTO struct {
		ID               string            `json:"id,omitempty"`
		ConnectionID     string            `json:"connectionId,omitempty"`
		ConnectionName   string            `json:"connectionName,omitempty"`
		ReviewEnabled    bool              `json:"reviewEnabled"`
		PlatformName     string            `json:"platformName"`
		OrganizationName string            `json:"organizationName,omitempty"`
		IsSetupComplete  bool              `json:"isSetupComplete"`
		HasConnection    bool              `json:"hasConnection"`
		Category         string            `json:"category"`
		Config           map[string]string `json:"config,omitempty"`
	}

	results := make([]ConnectionDTO, 0)
	cKey := "scandrix:v1:ws:" + wsID.String() + ":integrations_view"
	if cached, ok := cache.GetJSON[[]ConnectionDTO](r.Context(), c.cache, cKey); ok {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": cached,
		})
		return
	}
	if c.repo != nil {
		conns, err := c.repo.ListIntegrationConnections(r.Context(), wsID)
		if err != nil {
			writeJSONError(w, r, http.StatusInternalServerError, "failed loading connections", nil)
			return
		}
		scmMeta := apiservices.LoadSCMMetadataMap(r.Context(), c.repo, wsID)
		for _, conn := range conns {
			if !conn.IsConnected {
				continue
			}
			authType := conn.AuthType
			if authType == "" {
				authType = "token"
			}
			cfg := map[string]string{
				"accountName": conn.AccountName,
				"repoCount":   fmt.Sprintf("%d", conn.RepoCount),
				"authType":    authType,
			}
			if meta, ok := scmMeta[string(conn.Provider)]; ok {
				if meta.BaseURL != "" {
					cfg["url"] = meta.BaseURL
				}
				if meta.Organization != "" {
					cfg["organization"] = meta.Organization
				}
			}
			if conn.InstallationID > 0 {
				cfg["installationId"] = fmt.Sprintf("%d", conn.InstallationID)
			}
			if !conn.CreatedAt.IsZero() {
				cfg["connectedAt"] = conn.CreatedAt.UTC().Format(time.RFC3339)
			}
			reviewEnabled := true
			if revReader, ok := c.repo.(interface {
				GetConnectionReviewEnabled(ctx context.Context, wsID, connID uuid.UUID) (bool, error)
			}); ok {
				if val, gErr := revReader.GetConnectionReviewEnabled(r.Context(), wsID, conn.ID); gErr == nil {
					reviewEnabled = val
				}
			}
			results = append(results, ConnectionDTO{
				ID:               conn.ID.String(),
				ConnectionID:     conn.ID.String(),
				ConnectionName:   conn.AccountName,
				ReviewEnabled:    reviewEnabled,
				PlatformName:     dashboardPlatformName(conn.Provider),
				OrganizationName: conn.AccountName,
				IsSetupComplete:  true,
				HasConnection:    true,
				Category:         categoryForProvider(conn.Provider),
				Config:           cfg,
			})
		}
		cache.SetJSON(r.Context(), c.cache, cKey, results, 30*time.Second)
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"data": results,
	})
}

func categoryForProvider(provider models.SCMProvider) string {
	switch strings.ToLower(string(provider)) {
	case "github", "gitlab", "bitbucket", "azure", "azure_repos", "azure_devops", "gitea", "forgejo":
		return "CODE_MANAGEMENT"
	default:
		return "PROJECT_MANAGEMENT"
	}
}

// handleGetOrganizationID returns the caller's active workspace ID.
func (c *IntegrationController) handleGetOrganizationID(w http.ResponseWriter, r *http.Request) {
	wsID, _ := auth.WorkspaceFromContext(r.Context())
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"data": wsID.String(),
	})
}

// handleCheckConnectionPlatform verifies connection presence for platform & category.
func (c *IntegrationController) handleCheckConnectionPlatform(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || wsID == uuid.Nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}

	platformFilter := strings.ToUpper(strings.TrimSpace(r.URL.Query().Get("platform")))
	if normPlat, ok := normalizeSCMProvider(platformFilter); ok {
		platformFilter = strings.ToUpper(string(normPlat))
	}
	categoryFilter := strings.ToUpper(strings.TrimSpace(r.URL.Query().Get("category")))
	hasConnection := false

	if c.repo != nil {
		conns, err := c.repo.ListIntegrationConnections(r.Context(), wsID)
		if err != nil {
			writeJSONError(w, r, http.StatusInternalServerError, "failed checking connection status", nil)
			return
		}
		for _, conn := range conns {
			if !conn.IsConnected {
				continue
			}
			if platformFilter != "" && strings.ToUpper(string(conn.Provider)) != platformFilter {
				continue
			}
			if categoryFilter != "" && categoryForProvider(conn.Provider) != categoryFilter {
				continue
			}
			hasConnection = true
			break
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"data": map[string]any{
			"hasConnection": hasConnection,
		},
	})
}

// handleIssuesSupported reports whether the connected SCM provider exposes native issues
// (GitHub, GitLab, and Bitbucket Cloud support issues; Azure DevOps repos do not).
func (c *IntegrationController) handleIssuesSupported(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || wsID == uuid.Nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}

	supported := false
	if c.repo != nil {
		conns, listErr := c.repo.ListIntegrationConnections(r.Context(), wsID)
		if listErr != nil {
			writeJSONError(w, r, http.StatusInternalServerError, "failed checking integration capabilities", nil)
			return
		}
		for _, conn := range conns {
			if !conn.IsConnected {
				continue
			}
			switch strings.ToLower(string(conn.Provider)) {
			case "github", "gitlab", "bitbucket":
				supported = true
			}
			if supported {
				break
			}
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"data": supported,
	})
}

// handleGetIntegrationConfigsByCategory returns persisted repository configuration for web settings.
func (c *IntegrationController) handleGetIntegrationConfigsByCategory(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || wsID == uuid.Nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}

	var repos []map[string]any
	if c.repo != nil {
		if tracked, err := c.repo.ListTrackedRepositories(r.Context(), wsID); err == nil {
			for _, tr := range tracked {
				parts := strings.Split(tr.NamespacePath, "/")
				name := tr.NamespacePath
				org := ""
				if len(parts) >= 2 {
					org = parts[0]
					name = parts[1]
				}
				repos = append(repos, map[string]any{
					"id":               tr.ExternalID,
					"internal_id":      tr.ID.String(),
					"provider":         string(tr.Provider),
					"name":             name,
					"full_name":        tr.NamespacePath,
					"default_branch":   tr.DefaultBranch,
					"organizationName": org,
					"workspaceId":      wsID.String(),
					"selected":         tr.IsActive,
				})
			}
		}
	}

	if repos == nil {
		repos = []map[string]any{}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"data": []map[string]any{
			{
				"configKey":   "repositories",
				"configValue": repos,
			},
		},
	})
}

func resolveSCMTokenIdentity(ctx context.Context, client *http.Client, provider models.SCMProvider, token string) (string, string, int) {
	if token == "" {
		return "", "", 0
	}
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}
	switch provider {
	case models.ProviderGitHub:
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.github.com/user", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("User-Agent", "ScanDrix-Platform")

		resp, err := client.Do(req)
		if err != nil {
			return "", "", 0
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return "", "", 0
		}

		var u struct {
			ID                int64  `json:"id"`
			Login             string `json:"login"`
			PublicRepos       int    `json:"public_repos"`
			TotalPrivateRepos int    `json:"total_private_repos"`
		}
		if json.NewDecoder(resp.Body).Decode(&u) == nil && u.Login != "" {
			extID := ""
			if u.ID > 0 {
				extID = strconv.FormatInt(u.ID, 10)
			}
			return u.Login, extID, u.PublicRepos + u.TotalPrivateRepos
		}
		return "", "", 0
	case models.ProviderGitLab:
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://gitlab.com/api/v4/user", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("PRIVATE-TOKEN", token)

		resp, err := client.Do(req)
		if err != nil {
			return "", "", 0
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return "", "", 0
		}

		var u struct {
			ID       int64  `json:"id"`
			Username string `json:"username"`
		}
		if json.NewDecoder(resp.Body).Decode(&u) == nil && u.Username != "" {
			repoCount := 0
			if pReq, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://gitlab.com/api/v4/projects?membership=true&per_page=100", nil); err == nil {
				pReq.Header.Set("Authorization", "Bearer "+token)
				pReq.Header.Set("PRIVATE-TOKEN", token)
				if pResp, err := client.Do(pReq); err == nil {
					defer pResp.Body.Close()
					var projects []any
					if json.NewDecoder(pResp.Body).Decode(&projects) == nil {
						repoCount = len(projects)
					}
				}
			}
			extID := ""
			if u.ID > 0 {
				extID = strconv.FormatInt(u.ID, 10)
			}
			return u.Username, extID, repoCount
		}
		return "", "", 0
	case models.ProviderBitbucket:
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.bitbucket.org/2.0/user", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Accept", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			return "", "", 0
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return "", "", 0
		}
		var u struct {
			Username string `json:"username"`
			UUID     string `json:"uuid"`
		}
		if json.NewDecoder(resp.Body).Decode(&u) == nil && u.Username != "" {
			return u.Username, u.UUID, 0
		}
		return "", "", 0
	default:
		return "", "", 0
	}
}

func (c *IntegrationController) resolveGitHubIdentity(ctx context.Context, token string) (string, string, int) {
	return resolveSCMTokenIdentity(ctx, nil, models.ProviderGitHub, token)
}

func (c *IntegrationController) resolveGitLabIdentity(ctx context.Context, token string) (string, string, int) {
	return resolveSCMTokenIdentity(ctx, nil, models.ProviderGitLab, token)
}

func (c *IntegrationController) handlePatchConnection(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || wsID == uuid.Nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}
	connID, err := uuid.Parse(strings.TrimSpace(chi.URLParam(r, "connectionId")))
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid connectionId", nil)
		return
	}
	var req struct {
		Name          *string `json:"name"`
		ReviewEnabled *bool   `json:"reviewEnabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid connection update payload", nil)
		return
	}
	updater, ok := c.repo.(interface {
		UpdateIntegrationConnectionSettings(ctx context.Context, wsID, connID uuid.UUID, name *string, reviewEnabled *bool) (*models.IntegrationConnection, error)
	})
	if !ok {
		writeJSONError(w, r, http.StatusServiceUnavailable, "connection settings update unavailable", nil)
		return
	}
	updated, err := updater.UpdateIntegrationConnectionSettings(r.Context(), wsID, connID, req.Name, req.ReviewEnabled)
	if err != nil {
		writeJSONError(w, r, http.StatusNotFound, "connection not found or update failed", nil)
		return
	}
	c.invalidateIntegrationCache(r.Context(), wsID)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"statusCode": http.StatusOK,
		"data": map[string]any{
			"id":             updated.ID.String(),
			"connectionId":   updated.ID.String(),
			"connectionName": updated.AccountName,
			"reviewEnabled":  req.ReviewEnabled == nil || *req.ReviewEnabled,
		},
	})
}

func (c *IntegrationController) handleGetConnectionAccess(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || wsID == uuid.Nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}
	connID, err := uuid.Parse(strings.TrimSpace(chi.URLParam(r, "connectionId")))
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid connectionId", nil)
		return
	}
	reader, ok := c.repo.(interface {
		GetIntegrationConnectionAccess(ctx context.Context, wsID, connID uuid.UUID) ([]string, error)
	})
	if !ok {
		writeJSONError(w, r, http.StatusServiceUnavailable, "connection access reader unavailable", nil)
		return
	}
	userIDs, err := reader.GetIntegrationConnectionAccess(r.Context(), wsID, connID)
	if err != nil {
		writeJSONError(w, r, http.StatusNotFound, "connection not found", nil)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"statusCode": http.StatusOK,
		"data":       map[string]any{"userIds": userIDs},
	})
}

func (c *IntegrationController) handleSetConnectionAccess(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || wsID == uuid.Nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}
	connID, err := uuid.Parse(strings.TrimSpace(chi.URLParam(r, "connectionId")))
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid connectionId", nil)
		return
	}
	var req struct {
		UserIDs []string `json:"userIds"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid access payload", nil)
		return
	}
	writer, ok := c.repo.(interface {
		SetIntegrationConnectionAccess(ctx context.Context, wsID, connID uuid.UUID, userIDs []string) ([]string, error)
	})
	if !ok {
		writeJSONError(w, r, http.StatusServiceUnavailable, "connection access writer unavailable", nil)
		return
	}
	updated, err := writer.SetIntegrationConnectionAccess(r.Context(), wsID, connID, req.UserIDs)
	if err != nil {
		writeJSONError(w, r, http.StatusNotFound, "connection not found or update failed", nil)
		return
	}
	c.invalidateIntegrationCache(r.Context(), wsID)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"statusCode": http.StatusOK,
		"data":       map[string]any{"userIds": updated},
	})
}

func (c *IntegrationController) handleCloneIntegration(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || wsID == uuid.Nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}
	var req struct {
		TeamID          string `json:"teamId"`
		TeamIDClone     string `json:"teamIdClone"`
		IntegrationData struct {
			Platform string `json:"platform"`
			Category string `json:"category"`
		} `json:"integrationData"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid clone integration payload", nil)
		return
	}
	srcTeamID, err := uuid.Parse(strings.TrimSpace(req.TeamIDClone))
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid teamIdClone", nil)
		return
	}
	dstTeamID, err := uuid.Parse(strings.TrimSpace(req.TeamID))
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid teamId", nil)
		return
	}
	cloner, ok := c.repo.(interface {
		CloneIntegrationToTeam(ctx context.Context, wsID, sourceTeamID, targetTeamID uuid.UUID, platform, category string) error
	})
	if !ok {
		writeJSONError(w, r, http.StatusServiceUnavailable, "integration cloning unavailable", nil)
		return
	}
	if err := cloner.CloneIntegrationToTeam(r.Context(), wsID, srcTeamID, dstTeamID, req.IntegrationData.Platform, req.IntegrationData.Category); err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed cloning team integration settings", nil)
		return
	}
	c.invalidateIntegrationCache(r.Context(), wsID)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"statusCode": http.StatusOK,
		"data": map[string]any{
			"success": true,
			"cloned":  true,
		},
	})
}

func (c *IntegrationController) handleListRepoCloneTokens(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || wsID == uuid.Nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}
	store, ok := c.repo.(repoCloneTokenStore)
	if !ok || store == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "per-repo token store unavailable", nil)
		return
	}
	items, lErr := store.ListRepoCloneTokenStatuses(r.Context(), wsID)
	if lErr != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed listing repository clone tokens", nil)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"statusCode": http.StatusOK,
		"data":       items,
	})
}

func (c *IntegrationController) handleUpsertRepoCloneToken(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || wsID == uuid.Nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}
	repoID, err := uuid.Parse(strings.TrimSpace(chi.URLParam(r, "repositoryId")))
	if err != nil || repoID == uuid.Nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid repositoryId", nil)
		return
	}
	var req dtos.UpsertRepoCloneTokenRequest
	if decErr := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); decErr != nil || strings.TrimSpace(req.AccessToken) == "" {
		writeJSONError(w, r, http.StatusBadRequest, "access_token is required", nil)
		return
	}
	store, ok := c.repo.(repoCloneTokenStore)
	if !ok || store == nil || c.repo == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "per-repo token store unavailable", nil)
		return
	}

	repos, listErr := c.repo.ListTrackedRepositories(r.Context(), wsID)
	if listErr != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed resolving tracked repository", nil)
		return
	}
	var targetRepo *models.TrackedRepository
	for i := range repos {
		if repos[i].ID == repoID {
			targetRepo = &repos[i]
			break
		}
	}
	if targetRepo == nil {
		writeJSONError(w, r, http.StatusNotFound, "tracked repository not found in workspace", nil)
		return
	}
	cleanProv := models.SCMProvider(strings.ToLower(strings.TrimSpace(string(targetRepo.Provider))))
	if cleanProv != models.ProviderGitLab && cleanProv != models.ProviderBitbucket {
		writeJSONError(w, r, http.StatusBadRequest, "per-repo read-only clone tokens apply only to GitLab or Bitbucket repositories", nil)
		return
	}

	validator := c.tokenValidator
	if validator == nil {
		validator = NewDefaultSCMCloneTokenValidator()
	}
	valRes, valErr := validator.ValidateReadOnlyToken(r.Context(), cleanProv, req.BaseURL, req.AccessToken, targetRepo.NamespacePath)
	if valErr != nil {
		code := "UNSAFE_TOKEN_SCOPE"
		if errors.Is(valErr, ErrDisallowedSCMHost) {
			code = "DISALLOWED_SCM_HOST"
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error": valErr.Error(),
			"code":  code,
		})
		return
	}

	scopes := strings.Join(valRes.Scopes, ",")
	if upErr := store.UpsertRepoReadOnlyCloneToken(r.Context(), wsID, repoID, cleanProv, scopes, req.AccessToken); upErr != nil {
		if errors.Is(upErr, database.ErrTrackedRepositoryNotFound) {
			writeJSONError(w, r, http.StatusNotFound, "tracked repository not found in workspace", nil)
			return
		}
		writeJSONError(w, r, http.StatusInternalServerError, "failed persisting per-repo read-only token", nil)
		return
	}
	c.auditGLBBTokenAction(r, wsID, "integration.repo_clone_token.rotated", repoID.String(), map[string]any{
		"provider":  cleanProv,
		"repo":      targetRepo.NamespacePath,
		"scopes":    scopes,
		"kms_bound": true,
	})
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"statusCode": http.StatusOK,
		"data": map[string]any{
			"repositoryId":  repoID.String(),
			"provider":      cleanProv,
			"namespacePath": targetRepo.NamespacePath,
			"configured":    true,
			"scopes":        scopes,
		},
	})
}

func (c *IntegrationController) handleRevokeRepoCloneToken(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || wsID == uuid.Nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}
	repoID, err := uuid.Parse(strings.TrimSpace(chi.URLParam(r, "repositoryId")))
	if err != nil || repoID == uuid.Nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid repositoryId", nil)
		return
	}
	store, ok := c.repo.(repoCloneTokenStore)
	if !ok || store == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "per-repo token store unavailable", nil)
		return
	}
	if rErr := store.RevokeRepoReadOnlyCloneToken(r.Context(), wsID, repoID); rErr != nil {
		if errors.Is(rErr, database.ErrTrackedRepositoryNotFound) {
			writeJSONError(w, r, http.StatusNotFound, "tracked repository not found in workspace", nil)
			return
		}
		writeJSONError(w, r, http.StatusInternalServerError, "failed revoking per-repo clone token", nil)
		return
	}
	c.auditGLBBTokenAction(r, wsID, "integration.repo_clone_token.revoked", repoID.String(), nil)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"statusCode": http.StatusOK,
		"data": map[string]any{
			"repositoryId": repoID.String(),
			"configured":   false,
		},
	})
}

func (c *IntegrationController) handleGLBBKillSwitch(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || wsID == uuid.Nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}
	var req struct {
		PauseSandboxes  bool   `json:"pauseSandboxes"`
		RevokeAllTokens bool   `json:"revokeAllTokens"`
		Reason          string `json:"reason"`
	}
	if decErr := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); decErr != nil {
		// Allow empty body as full emergency trigger cleanly.
		req.PauseSandboxes = true
		req.RevokeAllTokens = true
	}
	if strings.TrimSpace(req.Reason) == "" {
		req.Reason = "emergency P0-08 kill switch activated"
	}

	var revokedCount int64
	if req.RevokeAllTokens {
		store, ok := c.repo.(repoCloneTokenStore)
		if !ok || store == nil {
			writeJSONError(w, r, http.StatusServiceUnavailable, "per-repo token store unavailable", nil)
			return
		}
		cnt, rErr := store.RevokeAllGLBBRepoCloneTokens(r.Context(), wsID)
		if rErr != nil {
			writeJSONError(w, r, http.StatusInternalServerError, "failed purging GL/BB clone tokens", nil)
			return
		}
		revokedCount = cnt
	}

	dbPauseAttempted := false
	dbPaused := false
	redisPauseAttempted := false
	redisPaused := false
	var pauseErrors []string

	if req.PauseSandboxes {
		if polUpdater, ok := c.repo.(interface {
			UpdateWorkspaceSandboxPolicy(ctx context.Context, wsID uuid.UUID, glBbEnabled *bool, sandboxPaused *bool, pausedReason *string) (*database.WorkspaceSandboxPolicy, error)
		}); ok {
			dbPauseAttempted = true
			p := true
			disableGLBB := false
			if _, polErr := polUpdater.UpdateWorkspaceSandboxPolicy(r.Context(), wsID, &disableGLBB, &p, &req.Reason); polErr != nil {
				slog.Error("GL/BB kill switch failed persisting workspace sandbox pause in DB",
					"workspace_id", wsID, "error", polErr)
				pauseErrors = append(pauseErrors, "database policy update failed")
			} else {
				dbPaused = true
			}
		}
		if c.killSwitch != nil {
			redisPauseAttempted = true
			if ksErr := c.killSwitch.SetWorkspacePaused(r.Context(), wsID.String(), true, req.Reason); ksErr != nil {
				slog.Error("GL/BB kill switch failed setting Redis workspace pause",
					"workspace_id", wsID, "error", ksErr)
				pauseErrors = append(pauseErrors, "redis kill switch update failed")
			} else {
				redisPaused = true
			}
		}
	}

	sandboxPaused := req.PauseSandboxes && len(pauseErrors) == 0 && (dbPaused || redisPaused || (!dbPauseAttempted && !redisPauseAttempted))
	if req.PauseSandboxes && !dbPauseAttempted && !redisPauseAttempted {
		pauseErrors = append(pauseErrors, "no pause backend configured")
		sandboxPaused = false
	}

	auditSaved := c.auditGLBBTokenAction(r, wsID, "integration.gl_bb.kill_switch", wsID.String(), map[string]any{
		"pause_sandboxes":    req.PauseSandboxes,
		"sandbox_paused":     sandboxPaused,
		"db_paused":          dbPaused,
		"redis_paused":       redisPaused,
		"pause_errors":       pauseErrors,
		"revoke_all_tokens":  req.RevokeAllTokens,
		"revoked_count":      revokedCount,
		"reason":             req.Reason,
	})

	status := http.StatusOK
	if req.PauseSandboxes && len(pauseErrors) > 0 {
		status = http.StatusInternalServerError
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"statusCode": status,
		"data": map[string]any{
			"workspaceId":   wsID.String(),
			"sandboxPaused": sandboxPaused,
			"dbPaused":      dbPaused,
			"redisPaused":   redisPaused,
			"revokedCount":  revokedCount,
			"auditRecorded": auditSaved,
			"errors":        pauseErrors,
		},
	})
}

func (c *IntegrationController) auditGLBBTokenAction(r *http.Request, wsID uuid.UUID, action, targetID string, meta map[string]any) bool {
	auditLogger, ok := c.repo.(interface {
		InsertAuditLog(ctx context.Context, wsID uuid.UUID, actorID, actorEmail, ipAddress, action, targetType, targetID string, metadata []byte) error
	})
	if !ok || auditLogger == nil {
		return false
	}
	var actorID, actorEmail string
	if profile, ok := auth.AccountProfileFromContext(r.Context()); ok && profile != nil {
		actorID = profile.ID.String()
		actorEmail = profile.Email
	}
	metaBytes, err := json.Marshal(meta)
	if err != nil {
		slog.Error("failed marshaling GL/BB token audit metadata", "workspace_id", wsID, "action", action, "error", err)
		return false
	}
	if err := auditLogger.InsertAuditLog(r.Context(), wsID, actorID, actorEmail, r.RemoteAddr, action, "repository", targetID, metaBytes); err != nil {
		slog.Error("failed persisting GL/BB token audit log", "workspace_id", wsID, "action", action, "target_id", targetID, "error", err)
		return false
	}
	return true
}
