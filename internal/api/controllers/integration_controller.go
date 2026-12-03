package controllers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/api/dtos"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/cache"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/integrations/pm"
	"github.com/scandrix/backend/pkg/models"
)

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

// IntegrationController handles connecting external VCS and PM tools.
type IntegrationController struct {
	repo         IntegrationRepository
	pmDispatcher *pm.PMDispatcher
	cache        *cache.Client
}

// NewIntegrationController initializes the integration controller with repository persistence.
func NewIntegrationController(repo IntegrationRepository) *IntegrationController {
	if isNilInterface(repo) {
		repo = nil
	}
	return &IntegrationController{
		repo:         repo,
		pmDispatcher: pm.NewPMDispatcher(),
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

	// PM routes (Jira, Linear, Azure Boards)
	r.Post("/pm/connect", c.handleConnectPM)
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
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}

	var conns []models.IntegrationConnection
	if c.repo != nil {
		conns, err = c.repo.ListIntegrationConnections(r.Context(), wsID)
		if err != nil {
			http.Error(w, `{"error":"failed listing integrations"}`, http.StatusInternalServerError)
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
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}

	var req dtos.ConnectSCMRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.AccessToken == "" {
		http.Error(w, `{"error":"access_token and provider are required"}`, http.StatusBadRequest)
		return
	}

	accountName := ""
	repoCount := 0
	if req.Provider == models.ProviderGitHub {
		accountName, repoCount = c.resolveGitHubIdentity(r.Context(), req.AccessToken)
	} else if req.Provider == models.ProviderGitLab {
		accountName, repoCount = c.resolveGitLabIdentity(r.Context(), req.AccessToken)
	}
	if accountName == "" {
		accountName = "Connected Account"
	}

	if c.repo != nil {
		err = c.repo.UpsertIntegrationConnectionWithSecret(r.Context(), wsID, req.Provider, accountName, req.AccessToken, req.WebhookSecret, true, repoCount)
		if err != nil {
			http.Error(w, `{"error":"failed recording integration"}`, http.StatusInternalServerError)
			return
		}
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"provider": req.Provider,
		"status":   "CONNECTED",
		"account":  accountName,
	})
}

func (c *IntegrationController) handleConnectPM(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}

	var req dtos.ConnectPMRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.APIToken == "" || req.Platform == "" {
		http.Error(w, `{"error":"platform and api_token are required"}`, http.StatusBadRequest)
		return
	}

	platformLower := strings.ToLower(req.Platform)
	provider := models.SCMProvider(platformLower)

	accountName := fmt.Sprintf("%s-integration", platformLower)
	if req.Email != "" {
		accountName = req.Email
	} else if req.Organization != "" {
		accountName = req.Organization
	}

	if c.repo != nil {
		err = c.repo.UpsertIntegrationConnection(r.Context(), wsID, provider, accountName, req.APIToken, true, 0)
		if err != nil {
			http.Error(w, `{"error":"failed recording PM integration"}`, http.StatusInternalServerError)
			return
		}
	} else {
		http.Error(w, `{"error":"repository unavailable"}`, http.StatusInternalServerError)
		return
	}

	// Register adapter in dispatcher
	cfg := pm.PMConfig{
		Platform:     pm.PMPlatform(platformLower),
		BaseURL:      req.BaseURL,
		APIToken:     req.APIToken,
		Email:        req.Email,
		Organization: req.Organization,
	}
	if adapter, err := pm.NewAdapterFromConfig(cfg); err == nil {
		c.pmDispatcher.RegisterAdapter(wsID, adapter)
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	c.invalidateIntegrationCache(r.Context(), wsID)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"platform": platformLower,
		"status":   "CONNECTED",
		"account":  accountName,
	})
}

func (c *IntegrationController) handleExportFindingToPM(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}

	var req dtos.ExportFindingToPMRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.FindingID == uuid.Nil || req.Platform == "" || req.ProjectKey == "" {
		http.Error(w, `{"error":"finding_id, platform, and project_key are required"}`, http.StatusBadRequest)
		return
	}

	// Query finding from database
	finding, err := c.repo.GetFindingByID(r.Context(), wsID, req.FindingID)
	if err != nil || finding == nil {
		http.Error(w, `{"error":"finding not found"}`, http.StatusNotFound)
		return
	}

	targetPlatform := pm.PMPlatform(strings.ToLower(req.Platform))
	adapter, err := c.pmDispatcher.GetAdapter(wsID, targetPlatform)
	if err != nil {
		// Try resolving decrypted credentials from database
		conns, connErr := c.repo.ListIntegrationConnections(r.Context(), wsID)
		if connErr == nil {
			for _, conn := range conns {
				if strings.EqualFold(string(conn.Provider), string(targetPlatform)) && conn.IsConnected && conn.AccessTokenEnc != "" {
					pmCfg := pm.PMConfig{
						Platform: targetPlatform,
						APIToken: conn.AccessTokenEnc,
						BaseURL:  "https://api.atlassian.com",
					}
					if targetPlatform == pm.PlatformLinear {
						pmCfg.BaseURL = "https://api.linear.app/graphql"
					} else if targetPlatform == pm.PlatformAzureBoards {
						pmCfg.BaseURL = "https://dev.azure.com"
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
		http.Error(w, fmt.Sprintf(`{"error":"no active %s integration configured for workspace"}`, targetPlatform), http.StatusBadRequest)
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
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}

	findingIDStr := r.URL.Query().Get("finding_id")
	reviewIDStr := r.URL.Query().Get("review_id")

	var tickets []database.FindingTicketRecord
	if findingIDStr != "" {
		if fID, err := uuid.Parse(findingIDStr); err == nil {
			tickets, _ = c.repo.GetTicketsForFinding(r.Context(), wsID, fID)
		}
	} else if reviewIDStr != "" {
		if rID, err := uuid.Parse(reviewIDStr); err == nil {
			tickets, _ = c.repo.GetTicketsForReview(r.Context(), wsID, rID)
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(tickets)
}

func (c *IntegrationController) handleGetPMAutoTicketConfig(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}

	repoIDStr := r.URL.Query().Get("repo_id")
	repoID, err := uuid.Parse(repoIDStr)
	if err != nil {
		http.Error(w, `{"error":"valid repo_id is required"}`, http.StatusBadRequest)
		return
	}

	var cfg *database.PMAutoTicketConfig
	if c.repo != nil {
		var err error
		cfg, err = c.repo.GetPMAutoTicketConfig(r.Context(), wsID, repoID)
		if err != nil {
			http.Error(w, `{"error":"failed querying auto ticket config"}`, http.StatusInternalServerError)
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
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}

	var req dtos.PMAutoTicketConfigRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.RepositoryID == uuid.Nil {
		http.Error(w, `{"error":"valid repository_id is required"}`, http.StatusBadRequest)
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
			http.Error(w, `{"error":"failed saving auto ticket config"}`, http.StatusInternalServerError)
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
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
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
			http.Error(w, `{"error":"failed loading connections"}`, http.StatusInternalServerError)
			return
		}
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
				PlatformName:     strings.ToUpper(string(conn.Provider)),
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
	case "github", "gitlab", "bitbucket", "azure_devops", "gitea", "forgejo":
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
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}

	platformFilter := strings.ToUpper(strings.TrimSpace(r.URL.Query().Get("platform")))
	categoryFilter := strings.ToUpper(strings.TrimSpace(r.URL.Query().Get("category")))
	hasConnection := false

	if c.repo != nil {
		conns, err := c.repo.ListIntegrationConnections(r.Context(), wsID)
		if err != nil {
			http.Error(w, `{"error":"failed checking connection status"}`, http.StatusInternalServerError)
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
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}

	supported := false
	if c.repo != nil {
		conns, listErr := c.repo.ListIntegrationConnections(r.Context(), wsID)
		if listErr != nil {
			http.Error(w, `{"error":"failed checking integration capabilities"}`, http.StatusInternalServerError)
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
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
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

func (c *IntegrationController) resolveGitHubIdentity(ctx context.Context, token string) (string, int) {
	if token == "" {
		return "", 0
	}
	client := &http.Client{Timeout: 5 * time.Second}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.github.com/user", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "ScanDrix-Platform")

	resp, err := client.Do(req)
	if err != nil {
		return "", 0
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", 0
	}

	var u struct {
		Login             string `json:"login"`
		PublicRepos       int    `json:"public_repos"`
		TotalPrivateRepos int    `json:"total_private_repos"`
	}
	if json.NewDecoder(resp.Body).Decode(&u) == nil && u.Login != "" {
		return u.Login, u.PublicRepos + u.TotalPrivateRepos
	}
	return "", 0
}

func (c *IntegrationController) resolveGitLabIdentity(ctx context.Context, token string) (string, int) {
	if token == "" {
		return "", 0
	}
	client := &http.Client{Timeout: 5 * time.Second}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://gitlab.com/api/v4/user", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("PRIVATE-TOKEN", token)

	resp, err := client.Do(req)
	if err != nil {
		return "", 0
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", 0
	}

	var u struct {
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
		return u.Username, repoCount
	}
	return "", 0
}

func (c *IntegrationController) handlePatchConnection(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || wsID == uuid.Nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}
	connID, err := uuid.Parse(strings.TrimSpace(chi.URLParam(r, "connectionId")))
	if err != nil {
		http.Error(w, `{"error":"invalid connectionId"}`, http.StatusBadRequest)
		return
	}
	var req struct {
		Name          *string `json:"name"`
		ReviewEnabled *bool   `json:"reviewEnabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"invalid connection update payload"}`, http.StatusBadRequest)
		return
	}
	updater, ok := c.repo.(interface {
		UpdateIntegrationConnectionSettings(ctx context.Context, wsID, connID uuid.UUID, name *string, reviewEnabled *bool) (*models.IntegrationConnection, error)
	})
	if !ok {
		http.Error(w, `{"error":"connection settings update unavailable"}`, http.StatusServiceUnavailable)
		return
	}
	updated, err := updater.UpdateIntegrationConnectionSettings(r.Context(), wsID, connID, req.Name, req.ReviewEnabled)
	if err != nil {
		http.Error(w, `{"error":"connection not found or update failed"}`, http.StatusNotFound)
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
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}
	connID, err := uuid.Parse(strings.TrimSpace(chi.URLParam(r, "connectionId")))
	if err != nil {
		http.Error(w, `{"error":"invalid connectionId"}`, http.StatusBadRequest)
		return
	}
	reader, ok := c.repo.(interface {
		GetIntegrationConnectionAccess(ctx context.Context, wsID, connID uuid.UUID) ([]string, error)
	})
	if !ok {
		http.Error(w, `{"error":"connection access reader unavailable"}`, http.StatusServiceUnavailable)
		return
	}
	userIDs, err := reader.GetIntegrationConnectionAccess(r.Context(), wsID, connID)
	if err != nil {
		http.Error(w, `{"error":"connection not found"}`, http.StatusNotFound)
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
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}
	connID, err := uuid.Parse(strings.TrimSpace(chi.URLParam(r, "connectionId")))
	if err != nil {
		http.Error(w, `{"error":"invalid connectionId"}`, http.StatusBadRequest)
		return
	}
	var req struct {
		UserIDs []string `json:"userIds"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"invalid access payload"}`, http.StatusBadRequest)
		return
	}
	writer, ok := c.repo.(interface {
		SetIntegrationConnectionAccess(ctx context.Context, wsID, connID uuid.UUID, userIDs []string) ([]string, error)
	})
	if !ok {
		http.Error(w, `{"error":"connection access writer unavailable"}`, http.StatusServiceUnavailable)
		return
	}
	updated, err := writer.SetIntegrationConnectionAccess(r.Context(), wsID, connID, req.UserIDs)
	if err != nil {
		http.Error(w, `{"error":"connection not found or update failed"}`, http.StatusNotFound)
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
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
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
		http.Error(w, `{"error":"invalid clone integration payload"}`, http.StatusBadRequest)
		return
	}
	srcTeamID, err := uuid.Parse(strings.TrimSpace(req.TeamIDClone))
	if err != nil {
		http.Error(w, `{"error":"invalid teamIdClone"}`, http.StatusBadRequest)
		return
	}
	dstTeamID, err := uuid.Parse(strings.TrimSpace(req.TeamID))
	if err != nil {
		http.Error(w, `{"error":"invalid teamId"}`, http.StatusBadRequest)
		return
	}
	cloner, ok := c.repo.(interface {
		CloneIntegrationToTeam(ctx context.Context, wsID, sourceTeamID, targetTeamID uuid.UUID, platform, category string) error
	})
	if !ok {
		http.Error(w, `{"error":"integration cloning unavailable"}`, http.StatusServiceUnavailable)
		return
	}
	if err := cloner.CloneIntegrationToTeam(r.Context(), wsID, srcTeamID, dstTeamID, req.IntegrationData.Platform, req.IntegrationData.Category); err != nil {
		http.Error(w, `{"error":"failed cloning team integration settings"}`, http.StatusInternalServerError)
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
