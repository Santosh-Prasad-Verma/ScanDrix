package controllers

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/api/dtos"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/cache"
	centdomain "github.com/scandrix/backend/internal/centralizedconfig/domain"
	"github.com/scandrix/backend/internal/database"
	paramusecases "github.com/scandrix/backend/internal/organization/application/usecases/parameters"
	paramdomain "github.com/scandrix/backend/internal/organization/domain/parameters"
	"github.com/scandrix/backend/pkg/models"
)

// ParametersRepository defines the data access contract for workspace parameter configurations (Clean Architecture).
type ParametersRepository interface {
	ListWorkspacesForUser(ctx context.Context, email string) ([]models.Workspace, error)
	GetWorkspaceParameters(ctx context.Context, wsID uuid.UUID) (reviewParams, orgParams []byte, err error)
	UpdateWorkspaceReviewParameters(ctx context.Context, wsID uuid.UUID, reviewParams []byte) error
	UpdateWorkspaceOrgParameters(ctx context.Context, wsID uuid.UUID, orgParams []byte) error
}

// ParametersController handles review settings, model selections, and organizational thresholds.
type ParametersController struct {
	repo                   ParametersRepository
	cache                  *cache.Client
	findByKeyUC            *paramusecases.FindByKeyParametersUseCase
	createOrUpdateUC       *paramusecases.CreateOrUpdateParametersUseCase
	getDefaultConfigUC     *paramusecases.GetDefaultConfigUseCase
	centralizedConfigSvc   centdomain.CentralizedConfigService
	centralizedConfigPRSvc centdomain.CentralizedConfigPRService
}

// NewParametersController initializes the parameters controller.
func NewParametersController(repo ParametersRepository) *ParametersController {
	if isNilInterface(repo) {
		repo = nil
	}
	return &ParametersController{repo: repo}
}

// SetCacheClient attaches a Redis cache client for parameter & checklist invalidation.
func (c *ParametersController) SetCacheClient(client *cache.Client) {
	if c != nil {
		c.cache = client
	}
}

// WithUseCases injects Clean Architecture parameter use cases.
func (c *ParametersController) WithUseCases(
	findByKeyUC *paramusecases.FindByKeyParametersUseCase,
	createOrUpdateUC *paramusecases.CreateOrUpdateParametersUseCase,
	getDefaultConfigUC *paramusecases.GetDefaultConfigUseCase,
) *ParametersController {
	c.findByKeyUC = findByKeyUC
	c.createOrUpdateUC = createOrUpdateUC
	c.getDefaultConfigUC = getDefaultConfigUC
	return c
}

// WithCentralizedConfig injects the centralized configuration services.
func (c *ParametersController) WithCentralizedConfig(
	svc centdomain.CentralizedConfigService,
	prSvc centdomain.CentralizedConfigPRService,
) *ParametersController {
	c.centralizedConfigSvc = svc
	c.centralizedConfigPRSvc = prSvc
	return c
}

// Routes mounts parameters routes for both Web dashboard and CLI.
func (c *ParametersController) Routes() chi.Router {
	r := chi.NewRouter()

	// Web Dashboard endpoints (/parameters/*)
	r.Get("/find-by-key", c.handleFindByKey)
	r.Post("/create-or-update", c.handleCreateOrUpdate)
	r.Post("/create-or-update-code-review", c.handleCreateOrUpdateCodeReview)
	r.Post("/update-code-review-parameter-repositories", c.handleUpdateCodeReviewRepositories)
	r.Get("/list-code-review-automation-labels", c.handleListAutomationLabels)
	r.Get("/default-code-review-parameter", c.handleDefaultCodeReviewParameter)
	r.Get("/code-review-parameter", c.handleGetCodeReviewParameter)
	r.Get("/code-review-scopes", c.handleCodeReviewScopes)
	r.Post("/preview-pr-summary", c.handlePreviewPRSummary)
	r.Get("/e2b-ip", c.handleGetE2BIP)
	r.Get("/generate-scandrix-config-file", c.handleGenerateConfigFile)
	r.Get("/generate-drixy-config-file", c.handleGenerateConfigFile)
	r.Get("/generate-config-file", c.handleGenerateConfigFile)
	r.Delete("/delete-repository-code-review-parameter", c.handleDeleteRepoParameter)
	r.Post("/delete-repository-code-review-parameter", c.handleDeleteRepoParameter)
	r.Get("/centralized-config-sync", c.handleCentralizedConfigSync)
	r.Post("/centralized-config-sync", c.handleCentralizedSync)
	r.Get("/centralized-config-init", c.handleCentralizedConfigInit)
	r.Post("/centralized-config-init", c.handleCentralizedInit)
	r.Get("/centralized-config-download", c.handleCentralizedConfigDownload)

	// Legacy & CLI endpoints
	r.Get("/review", c.handleGetReviewParameters)
	r.Put("/review", c.handleUpdateReviewParameters)
	r.Get("/org", c.handleGetOrgParameters)
	r.Put("/org", c.handleUpdateOrgParameters)

	return r
}

func paramCacheKey(wsID uuid.UUID, teamID *uuid.UUID, key string) string {
	teamKey := "no-team"
	if teamID != nil && *teamID != uuid.Nil {
		teamKey = teamID.String()
	}
	return "scandrix:v1:ws:" + wsID.String() + ":param:" + teamKey + ":" + key
}

func (c *ParametersController) invalidateParamCache(ctx context.Context, wsID uuid.UUID, teamID *uuid.UUID, keys ...string) {
	if c == nil || c.cache == nil || wsID == uuid.Nil {
		return
	}
	_ = c.cache.Delete(
		ctx,
		"scandrix:v1:ws:"+wsID.String()+":checklist",
		"scandrix:v1:ws:"+wsID.String()+":formatted_code_review_param",
	)
	for _, key := range keys {
		key = strings.TrimSpace(key)
		if key == "" {
			continue
		}
		_ = c.cache.Delete(ctx, paramCacheKey(wsID, nil, key))
		if teamID != nil && *teamID != uuid.Nil {
			_ = c.cache.Delete(ctx, paramCacheKey(wsID, teamID, key))
		}
	}
}

func (c *ParametersController) loadParameterByKey(ctx context.Context, wsID uuid.UUID, teamID *uuid.UUID, key string) map[string]any {
	cKey := ""
	if c != nil && c.cache != nil && wsID != uuid.Nil && key != "" {
		cKey = paramCacheKey(wsID, teamID, key)
		if cached, ok := cache.GetJSON[map[string]any](ctx, c.cache, cKey); ok {
			return cached
		}
	}

	// Clean Architecture Use Case lookup
	if c != nil && c.findByKeyUC != nil && wsID != uuid.Nil {
		entity, err := c.findByKeyUC.Execute(ctx, wsID, teamID, paramdomain.ParameterKey(key))
		if err == nil && entity != nil {
			var val any = entity.ConfigValue
			if key == "language_config" {
				val = unwrapLanguageConfigValue(val)
			} else if key == "code_review_config" {
				globalRaw, _ := json.Marshal(entity.ConfigValue)
				trackedRepos, fallbackRepos := c.loadTrackedReposForConfig(ctx, wsID)
				val = buildUnformattedGlobalCodeReviewConfig(globalRaw, trackedRepos, fallbackRepos)
			}
			data := map[string]any{
				"uuid":        entity.UUID.String(),
				"configKey":   string(entity.ConfigKey),
				"configValue": val,
				"createdAt":   entity.CreatedAt.Format(time.RFC3339),
				"updatedAt":   entity.UpdatedAt.Format(time.RFC3339),
			}
			if cKey != "" {
				cache.SetJSON(ctx, c.cache, cKey, data, 60*time.Second)
			}
			return data
		}
	}

	var configValue any

	switch key {
	case "code_review_config":
		var globalRaw []byte
		if c != nil && c.repo != nil && wsID != uuid.Nil {
			if reviewBytes, _, err := c.repo.GetWorkspaceParameters(ctx, wsID); err == nil {
				globalRaw = reviewBytes
			}
		}
		trackedRepos, fallbackRepos := c.loadTrackedReposForConfig(ctx, wsID)
		configValue = buildUnformattedGlobalCodeReviewConfig(globalRaw, trackedRepos, fallbackRepos)

	case "platform_configs":
		if c != nil && c.getDefaultConfigUC != nil {
			configValue = c.getDefaultConfigUC.DefaultPlatformConfigs()
		} else {
			configValue = map[string]any{
				"finishOnboard":                     true,
				"finishProjectManagementConnection": true,
				"drixyLearningStatus":               "enabled",
			}
		}

	case "language_config":
		configValue = "en-US"

	case "board_priority_type":
		configValue = "kanban_priority"

	case "centralized_config":
		configValue = map[string]any{
			"enabled":    false,
			"repository": nil,
		}

	case "issue_creation_config":
		configValue = map[string]any{
			"enabled": false,
		}

	default:
		configValue = map[string]any{}
	}

	return map[string]any{
		"uuid":        uuid.New().String(),
		"configKey":   key,
		"configValue": configValue,
		"createdAt":   time.Now().UTC().Format(time.RFC3339),
		"updatedAt":   time.Now().UTC().Format(time.RFC3339),
	}
}

func (c *ParametersController) handleFindByKey(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimSpace(r.URL.Query().Get("key"))
	wsID, _ := auth.WorkspaceFromContext(r.Context())

	// If workspace is not in JWT context, try looking up from DB
	if wsID == uuid.Nil && c.repo != nil {
		// Scoped to the caller: an unscoped list would hand this user an
		// arbitrary tenant workspace.
		if email, e := auth.CallerEmail(r.Context()); e == nil {
			if wsList, err := c.repo.ListWorkspacesForUser(r.Context(), email); err == nil && len(wsList) > 0 {
				wsID = wsList[0].ID
			}
		}
	}

	teamIDStr := r.URL.Query().Get("teamId")
	var teamID *uuid.UUID
	if teamIDStr != "" {
		if tid, err := uuid.Parse(teamIDStr); err == nil {
			teamID = &tid
		}
	}

	data := c.loadParameterByKey(r.Context(), wsID, teamID, key)

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"statusCode": http.StatusOK,
		"data":       data,
	})
}

var allowedParameterKeys = map[paramdomain.ParameterKey]bool{
	paramdomain.KeyCodeReviewConfig:            true,
	paramdomain.KeyPlatformConfigs:             true,
	paramdomain.KeyLanguageConfig:              true,
	paramdomain.KeyIssueCreationConfig:         true,
	paramdomain.KeyCentralizedConfig:           true,
	paramdomain.KeyDrixyRulesConfig:            true,
	paramdomain.KeyNotificationConfigs:         true,
	paramdomain.KeyTeamArtifactsConfig:         true,
	paramdomain.KeyOrganizationArtifactsConfig: true,
	paramdomain.KeyCommunicationStyle:          true,
	paramdomain.KeyCheckinConfig:               true,
	paramdomain.KeyBoardPriorityType:           true,
	paramdomain.KeyDeploymentType:              true,
}

func (c *ParametersController) handleCreateOrUpdate(w http.ResponseWriter, r *http.Request) {
	wsID, _ := auth.WorkspaceFromContext(r.Context())
	var req struct {
		Key                     string `json:"key"`
		ConfigValue             any    `json:"configValue"`
		OrganizationAndTeamData struct {
			TeamID string `json:"teamId"`
		} `json:"organizationAndTeamData"`
	}
	dec := json.NewDecoder(io.LimitReader(r.Body, 64*1024))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid parameters payload", nil)
		return
	}
	if !allowedParameterKeys[paramdomain.ParameterKey(req.Key)] {
		writeJSONError(w, r, http.StatusBadRequest, "unsupported parameter key", nil)
		return
	}

	var teamUUID *uuid.UUID
	if req.OrganizationAndTeamData.TeamID != "" {
		if tid, err := uuid.Parse(req.OrganizationAndTeamData.TeamID); err == nil {
			teamUUID = &tid
		}
	}

	if c.createOrUpdateUC != nil && wsID != uuid.Nil {
		entity, err := c.createOrUpdateUC.Execute(r.Context(), wsID, teamUUID, paramdomain.ParameterKey(req.Key), req.ConfigValue, "")
		if err != nil {
			slog.Error("Failed persisting workspace parameter", "workspace_id", wsID, "key", req.Key, "error", err)
			writeJSONError(w, r, http.StatusInternalServerError, "failed to persist parameter configuration", nil)
			return
		}
		if c.findByKeyUC != nil {
			c.findByKeyUC.Invalidate(wsID, teamUUID, paramdomain.ParameterKey(req.Key))
		}
		c.invalidateParamCache(r.Context(), wsID, teamUUID, req.Key)
		if entity != nil {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"statusCode": http.StatusOK,
				"data": map[string]any{
					"uuid":        entity.UUID.String(),
					"key":         string(entity.ConfigKey),
					"configValue": req.ConfigValue,
					"success":     true,
					"updatedAt":   entity.UpdatedAt.Format(time.RFC3339),
				},
			})
			return
		}
	}

	if req.Key == "code_review_config" && c.repo != nil && wsID != uuid.Nil {
		bytes, err := json.Marshal(req.ConfigValue)
		if err != nil {
			writeJSONError(w, r, http.StatusBadRequest, "invalid parameters configuration", nil)
			return
		}
		if err := c.repo.UpdateWorkspaceReviewParameters(r.Context(), wsID, bytes); err != nil {
			slog.Error("Failed persisting review parameters", "workspace_id", wsID, "error", err)
			writeJSONError(w, r, http.StatusInternalServerError, "failed to persist parameter configuration", nil)
			return
		}
		c.invalidateParamCache(r.Context(), wsID, teamUUID, req.Key)
	} else if c.createOrUpdateUC == nil {
		slog.Error("Parameters persistence unavailable", "workspace_id", wsID, "key", req.Key)
		writeJSONError(w, r, http.StatusServiceUnavailable, "parameters persistence unavailable", nil)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"statusCode": http.StatusOK,
		"data": map[string]any{
			"key":         req.Key,
			"configValue": req.ConfigValue,
			"success":     true,
		},
	})
}

func (c *ParametersController) handleCreateOrUpdateCodeReview(w http.ResponseWriter, r *http.Request) {
	wsID, _ := auth.WorkspaceFromContext(r.Context())
	var req struct {
		ConfigValue             any      `json:"configValue"`
		RepositoryID            string   `json:"repositoryId,omitempty"`
		DirectoryID             string   `json:"directoryId,omitempty"`
		DirectoryPaths          []string `json:"directoryPaths,omitempty"`
		InheritFields           []string `json:"inheritFields,omitempty"`
		OrganizationAndTeamData struct {
			TeamID string `json:"teamId"`
		} `json:"organizationAndTeamData"`
		ExpectedRevisions *struct {
			CustomAgents string `json:"customAgents,omitempty"`
			Knowledge    string `json:"knowledge,omitempty"`
		} `json:"expectedRevisions,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid parameters payload", nil)
		return
	}

	if req.ExpectedRevisions != nil && c.repo != nil && wsID != uuid.Nil {
		if req.ExpectedRevisions.CustomAgents != "" || req.ExpectedRevisions.Knowledge != "" {
			var globalRaw []byte
			if rb, _, err := c.repo.GetWorkspaceParameters(r.Context(), wsID); err == nil {
				globalRaw = rb
			}
			trackedRepos, fallbackRepos := c.loadTrackedReposForConfig(r.Context(), wsID)
			formatted := buildFormattedGlobalCodeReviewConfig(globalRaw, trackedRepos, fallbackRepos)
			curAgentsRev, curKnowledgeRev := findLevelRevisions(formatted, req.RepositoryID, req.DirectoryID)
			if (req.ExpectedRevisions.CustomAgents != "" && curAgentsRev != "" && curAgentsRev != req.ExpectedRevisions.CustomAgents) ||
				(req.ExpectedRevisions.Knowledge != "" && curKnowledgeRev != "" && curKnowledgeRev != req.ExpectedRevisions.Knowledge) {
				writeJSONError(w, r, http.StatusConflict, "stale configuration revision; reload and try again", nil)
				return
			}
		}
	}

	type scopedConfigPatcher interface {
		PatchScopedCodeReviewConfig(ctx context.Context, wsID uuid.UUID, repositoryID, directoryID string, directoryPaths []string, patchRaw []byte, inheritFields []string) ([]byte, error)
	}
	type scopedConfigSaver interface {
		SaveScopedCodeReviewConfig(ctx context.Context, wsID uuid.UUID, repositoryID, directoryID string, directoryPaths []string, configRaw []byte) error
	}

	responseVal := req.ConfigValue
	if c.repo != nil && wsID != uuid.Nil {
		bytes := []byte("{}")
		if req.ConfigValue != nil {
			encoded, err := json.Marshal(req.ConfigValue)
			if err != nil {
				writeJSONError(w, r, http.StatusBadRequest, "invalid parameters configuration", nil)
				return
			}
			bytes = encoded
		}
		if patcher, ok := c.repo.(scopedConfigPatcher); ok {
			mergedRaw, err := patcher.PatchScopedCodeReviewConfig(r.Context(), wsID, req.RepositoryID, req.DirectoryID, req.DirectoryPaths, bytes, req.InheritFields)
			if err != nil {
				slog.Error("Failed patching scoped code review parameters", "workspace_id", wsID, "repository_id", req.RepositoryID, "directory_id", req.DirectoryID, "error", err)
				writeJSONError(w, r, http.StatusInternalServerError, "failed to persist parameter configuration", nil)
				return
			}
			var decoded any
			if json.Unmarshal(mergedRaw, &decoded) == nil && decoded != nil {
				responseVal = decoded
			}
		} else if saver, ok := c.repo.(scopedConfigSaver); ok {
			if err := saver.SaveScopedCodeReviewConfig(r.Context(), wsID, req.RepositoryID, req.DirectoryID, req.DirectoryPaths, bytes); err != nil {
				slog.Error("Failed persisting scoped code review parameters", "workspace_id", wsID, "repository_id", req.RepositoryID, "directory_id", req.DirectoryID, "error", err)
				writeJSONError(w, r, http.StatusInternalServerError, "failed to persist parameter configuration", nil)
				return
			}
		} else if err := c.repo.UpdateWorkspaceReviewParameters(r.Context(), wsID, bytes); err != nil {
			slog.Error("Failed persisting code review parameters", "workspace_id", wsID, "error", err)
			writeJSONError(w, r, http.StatusInternalServerError, "failed to persist parameter configuration", nil)
			return
		}
		if c.findByKeyUC != nil {
			c.findByKeyUC.Invalidate(wsID, nil, paramdomain.KeyCodeReviewConfig)
		}
		var codeReviewTeamID *uuid.UUID
		if tid, err := uuid.Parse(strings.TrimSpace(req.OrganizationAndTeamData.TeamID)); err == nil {
			codeReviewTeamID = &tid
		}
		c.invalidateParamCache(r.Context(), wsID, codeReviewTeamID, string(paramdomain.KeyCodeReviewConfig))
	} else if c.repo == nil {
		slog.Error("Code review parameters persistence unavailable", "workspace_id", wsID)
		writeJSONError(w, r, http.StatusServiceUnavailable, "parameters persistence unavailable", nil)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"statusCode": http.StatusOK,
		"data": map[string]any{
			"success":     true,
			"configValue": responseVal,
		},
	})
}

func (c *ParametersController) handleUpdateCodeReviewRepositories(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"statusCode": http.StatusOK,
		"data": map[string]any{
			"success": true,
		},
	})
}

func (c *ParametersController) handleListAutomationLabels(w http.ResponseWriter, r *http.Request) {
	labels := []map[string]string{
		{"type": "bug", "name": "Bug", "description": "Detects bugs, nil pointers, and logic errors"},
		{"type": "security", "name": "Security", "description": "Identifies OWASP Top 10 vulnerabilities and hardcoded secrets"},
		{"type": "performance", "name": "Performance", "description": "Flags slow database queries, unbounded loops, and allocations"},
		{"type": "maintainability", "name": "Maintainability", "description": "Ensures code structure, interfaces, and architecture standards"},
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"statusCode": http.StatusOK,
		"data":       labels,
	})
}

func (c *ParametersController) handleDefaultCodeReviewParameter(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"statusCode": http.StatusOK,
		"data":       defaultCodeReviewConfigMap(),
	})
}

func (c *ParametersController) loadTrackedReposForConfig(ctx context.Context, wsID uuid.UUID) ([]database.TrackedCodeReviewConfig, []models.TrackedRepository) {
	if c.repo == nil || wsID == uuid.Nil {
		return nil, nil
	}
	if repoCfgReader, ok := c.repo.(interface {
		ListTrackedCodeReviewConfigs(ctx context.Context, wsID uuid.UUID) ([]database.TrackedCodeReviewConfig, error)
	}); ok {
		if list, err := repoCfgReader.ListTrackedCodeReviewConfigs(ctx, wsID); err == nil {
			return list, nil
		}
	} else if repoLister, ok := c.repo.(interface {
		ListTrackedRepositories(ctx context.Context, wsID uuid.UUID) ([]models.TrackedRepository, error)
	}); ok {
		if list, err := repoLister.ListTrackedRepositories(ctx, wsID); err == nil {
			return nil, list
		}
	}
	return nil, nil
}

func (c *ParametersController) handleGetCodeReviewParameter(w http.ResponseWriter, r *http.Request) {
	wsID, _ := auth.WorkspaceFromContext(r.Context())

	cKey := ""
	if c.cache != nil && wsID != uuid.Nil {
		cKey = "scandrix:v1:ws:" + wsID.String() + ":formatted_code_review_param"
		if cached, ok := cache.GetJSON[map[string]any](r.Context(), c.cache, cKey); ok {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(cached)
			return
		}
	}

	var globalRaw []byte
	if c.repo != nil && wsID != uuid.Nil {
		if reviewBytes, _, err := c.repo.GetWorkspaceParameters(r.Context(), wsID); err == nil {
			globalRaw = reviewBytes
		}
	}
	trackedRepos, fallbackRepos := c.loadTrackedReposForConfig(r.Context(), wsID)

	formatted := buildFormattedGlobalCodeReviewConfig(globalRaw, trackedRepos, fallbackRepos)

	payload := map[string]any{
		"statusCode": http.StatusOK,
		"data": map[string]any{
			"uuid":        uuid.New().String(),
			"configKey":   "code_review_config",
			"configValue": formatted,
		},
	}
	if cKey != "" {
		cache.SetJSON(r.Context(), c.cache, cKey, payload, 60*time.Second)
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(payload)
}

func (c *ParametersController) handleCodeReviewScopes(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}
	if repo, ok := c.repo.(interface {
		ListCodeReviewScopes(ctx context.Context, wsID uuid.UUID) ([]database.CodeReviewRepoScope, error)
	}); ok {
		scopes, lErr := repo.ListCodeReviewScopes(r.Context(), wsID)
		if lErr == nil {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"statusCode": http.StatusOK, "data": scopes})
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"statusCode": http.StatusOK, "data": []any{}})
}

func (c *ParametersController) handlePreviewPRSummary(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Title          string   `json:"title"`
		Files          []string `json:"files"`
		Instructions   string   `json:"instructions"`
		IncludeWalk    bool     `json:"includeWalkthrough"`
		IncludeDiagram bool     `json:"includeDiagram"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	summary := "## Pull Request Summary\n\n"
	if strings.TrimSpace(req.Instructions) != "" {
		summary += "Custom instructions applied: `" + strings.TrimSpace(req.Instructions) + "`\n\n"
	}
	summary += "- **Scope**: Reviewed changed files and categorized risk & architectural impact.\n"
	if req.IncludeWalk {
		summary += "- **Walkthrough**: File-by-file breakdown of key edits.\n"
	}
	if req.IncludeDiagram {
		summary += "\n```mermaid\nflowchart LR\n  PR[Pull Request] --> Drixy[Drixy Review] --> Summary[PR Summary]\n```\n"
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"statusCode": http.StatusOK,
		"data": map[string]any{
			"markdown": summary,
			"preview":  summary,
		},
	})
}

func (c *ParametersController) handleGetE2BIP(w http.ResponseWriter, r *http.Request) {
	ip := strings.TrimSpace(os.Getenv("SCANDRIX_EGRESS_IP"))
	if ip == "" {
		ip = strings.TrimSpace(os.Getenv("E2B_EGRESS_IP"))
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"statusCode": http.StatusOK,
		"data": map[string]any{
			"ip":        ip,
			"available": ip != "",
		},
	})
}

func (c *ParametersController) handleGenerateConfigFile(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"statusCode": http.StatusOK,
		"data": map[string]any{
			"content": "version: 1\nrules:\n  - rule: security-audit\n",
		},
	})
}

func (c *ParametersController) handleDeleteRepoParameter(w http.ResponseWriter, r *http.Request) {
	wsID, _ := auth.WorkspaceFromContext(r.Context())
	var body struct {
		TeamID       string `json:"teamId"`
		RepositoryID string `json:"repositoryId"`
		DirectoryID  string `json:"directoryId"`
		FolderID     string `json:"folderId"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&body)
	}
	repositoryID := strings.TrimSpace(body.RepositoryID)
	if repositoryID == "" {
		repositoryID = strings.TrimSpace(r.URL.Query().Get("repositoryId"))
	}
	directoryID := strings.TrimSpace(body.DirectoryID)
	if directoryID == "" {
		directoryID = strings.TrimSpace(body.FolderID)
	}
	if directoryID == "" {
		directoryID = strings.TrimSpace(r.URL.Query().Get("directoryId"))
	}
	if directoryID == "" {
		directoryID = strings.TrimSpace(r.URL.Query().Get("folderId"))
	}
	if deleter, ok := c.repo.(interface {
		DeleteScopedCodeReviewConfig(ctx context.Context, wsID uuid.UUID, repositoryID, directoryID string) error
	}); ok && wsID != uuid.Nil && repositoryID != "" {
		if err := deleter.DeleteScopedCodeReviewConfig(r.Context(), wsID, repositoryID, directoryID); err != nil {
			writeJSONError(w, r, http.StatusInternalServerError, "failed deleting repository configuration", nil)
			return
		}
		c.invalidateParamCache(r.Context(), wsID, nil, string(paramdomain.KeyCodeReviewConfig))
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"statusCode": http.StatusOK,
		"data": map[string]any{
			"success": true,
			"deleted": true,
		},
	})
}

func (c *ParametersController) handleCentralizedConfigSync(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	wsID, _ := auth.WorkspaceFromContext(r.Context())
	teamID := r.URL.Query().Get("teamId")

	if c.centralizedConfigSvc != nil && wsID != uuid.Nil {
		if err := c.centralizedConfigSvc.SyncRepositoryConfig(r.Context(), wsID.String(), teamID); err != nil {
			slog.Error("parameters.centralized_config_sync_failed", "workspace_id", wsID, "error", err)
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"statusCode": http.StatusInternalServerError,
				"error":      "failed synchronizing centralized configuration",
			})
			return
		}
	}

	_ = json.NewEncoder(w).Encode(map[string]any{
		"statusCode": http.StatusOK,
		"data": map[string]any{
			"synced": true,
		},
	})
}

// CentralizedConfigRoutes mounts centralized configuration endpoints under /config/centralized.
func (c *ParametersController) CentralizedConfigRoutes() chi.Router {
	r := chi.NewRouter()
	r.Get("/status", c.handleCentralizedStatus)
	r.Post("/init", c.handleCentralizedInit)
	r.Post("/sync", c.handleCentralizedSync)
	r.Post("/disable", c.handleCentralizedDisable)
	r.Get("/download", c.handleCentralizedConfigDownload)
	return r
}

func (c *ParametersController) handleCentralizedStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	wsID, _ := auth.WorkspaceFromContext(r.Context())
	teamID := r.URL.Query().Get("teamId")

	if c.centralizedConfigSvc == nil {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"enabled":       false,
			"repository":    nil,
			"selected_repo": "",
			"sync_mode":     "manual",
			"success":       true,
		})
		return
	}

	status, err := c.centralizedConfigSvc.ValidateCentralizedConfig(r.Context(), wsID.String(), teamID)
	if err != nil {
		slog.Error("parameters.centralized_status_failed", "workspace_id", wsID, "error", err)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"enabled":      false,
			"errorMessage": "failed validating centralized configuration",
			"success":      false,
		})
		return
	}

	_ = json.NewEncoder(w).Encode(map[string]any{
		"enabled":      status.IsValid,
		"lastSyncAt":   status.LastSyncAt,
		"activeRules":  status.ActiveRules,
		"totalFiles":   status.TotalFiles,
		"errorMessage": status.ErrorMessage,
		"success":      true,
	})
}

func (c *ParametersController) handleCentralizedInit(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	wsID, _ := auth.WorkspaceFromContext(r.Context())

	var body struct {
		RepositoryID  string `json:"repository_id"`
		RepoID        string `json:"repositoryId"`
		DefaultBranch string `json:"default_branch"`
		Branch        string `json:"branch"`
		TeamID        string `json:"team_id"`
		TeamIDCamel   string `json:"teamId"`
		SyncOption    string `json:"syncOption"`
		Repository    *struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"repository"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)

	repoID := body.RepositoryID
	if repoID == "" {
		repoID = body.RepoID
	}
	if repoID == "" && body.Repository != nil {
		repoID = strings.TrimSpace(body.Repository.ID)
	}
	if repoID == "" {
		repoID = strings.TrimSpace(r.URL.Query().Get("repositoryId"))
	}
	if repoID == "" {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"success": false,
			"error":   "repository_id is required",
		})
		return
	}

	branch := body.DefaultBranch
	if branch == "" {
		branch = body.Branch
	}
	if branch == "" {
		branch = "main"
	}

	teamID := body.TeamID
	if teamID == "" {
		teamID = body.TeamIDCamel
	}
	if teamID == "" {
		teamID = r.URL.Query().Get("teamId")
	}

	if c.centralizedConfigSvc != nil {
		type repoInitializer interface {
			InitCentralizedRepository(ctx context.Context, req centdomain.InitRepoRequest) (*centdomain.InitRepoResult, error)
		}
		if s, ok := c.centralizedConfigSvc.(repoInitializer); ok {
			res, err := s.InitCentralizedRepository(r.Context(), centdomain.InitRepoRequest{
				OrganizationID:      wsID.String(),
				TeamID:              teamID,
				CentralRepositoryID: repoID,
				DefaultBranch:       branch,
			})
			if err != nil {
				slog.Error("parameters.centralized_init_repo_failed", "workspace_id", wsID, "error", err)
				w.WriteHeader(http.StatusInternalServerError)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"success": false,
					"error":   "failed initializing centralized repository configuration",
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": res.Success,
				"message": res.Message,
				"prUrl":   res.PRURL,
				"pr_url":  res.PRURL,
			})
			return
		}

		if err := c.centralizedConfigSvc.InitCentralizedConfig(r.Context(), wsID.String(), teamID, branch); err != nil {
			slog.Error("parameters.centralized_init_failed", "workspace_id", wsID, "error", err)
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": false,
				"error":   "failed initializing centralized configuration",
			})
			return
		}
	}

	_ = json.NewEncoder(w).Encode(map[string]any{
		"success": true,
		"message": "Centralized configuration initialized successfully",
	})
}

func (c *ParametersController) handleCentralizedSync(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	wsID, _ := auth.WorkspaceFromContext(r.Context())

	var body struct {
		RepositoryID string `json:"repository_id"`
		RepoID       string `json:"repositoryId"`
		TeamID       string `json:"team_id"`
		TeamIDCamel  string `json:"teamId"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)

	teamID := body.TeamID
	if teamID == "" {
		teamID = body.TeamIDCamel
	}
	if teamID == "" {
		teamID = r.URL.Query().Get("teamId")
	}

	repoID := body.RepositoryID
	if repoID == "" {
		repoID = body.RepoID
	}

	if c.centralizedConfigSvc != nil {
		type repoSyncer interface {
			SyncCentralizedRepository(ctx context.Context, req centdomain.SyncRepoRequest) (*centdomain.SyncRepoResult, error)
		}
		if s, ok := c.centralizedConfigSvc.(repoSyncer); ok && repoID != "" {
			res, err := s.SyncCentralizedRepository(r.Context(), centdomain.SyncRepoRequest{
				OrganizationID:      wsID.String(),
				TeamID:              teamID,
				CentralRepositoryID: repoID,
			})
			if err != nil {
				slog.Error("parameters.centralized_sync_repo_failed", "workspace_id", wsID, "error", err)
				w.WriteHeader(http.StatusInternalServerError)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"success": false,
					"error":   "failed synchronizing centralized repository configuration",
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success":     res.Success,
				"message":     res.Message,
				"syncedFiles": res.SyncedFiles,
			})
			return
		}

		if err := c.centralizedConfigSvc.SyncRepositoryConfig(r.Context(), wsID.String(), teamID); err != nil {
			slog.Error("parameters.centralized_sync_failed", "workspace_id", wsID, "error", err)
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": false,
				"error":   "failed synchronizing centralized configuration",
			})
			return
		}
	}

	_ = json.NewEncoder(w).Encode(map[string]any{
		"success": true,
		"message": "Centralized organization rules synchronized successfully",
	})
}

func (c *ParametersController) handleCentralizedDisable(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	wsID, _ := auth.WorkspaceFromContext(r.Context())
	teamID := r.URL.Query().Get("teamId")

	if c.centralizedConfigPRSvc != nil {
		c.centralizedConfigPRSvc.ClearActivePullRequestMetadata(wsID.String(), teamID)
	}

	_ = json.NewEncoder(w).Encode(map[string]any{
		"success": true,
		"message": "Centralized configuration disabled successfully",
	})
}

func (c *ParametersController) handleCentralizedConfigInit(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	wsID, _ := auth.WorkspaceFromContext(r.Context())
	teamID := r.URL.Query().Get("teamId")
	branch := r.URL.Query().Get("branch")
	if branch == "" {
		branch = "main"
	}

	if c.centralizedConfigSvc != nil && wsID != uuid.Nil {
		if err := c.centralizedConfigSvc.InitCentralizedConfig(r.Context(), wsID.String(), teamID, branch); err != nil {
			slog.Error("parameters.centralized_config_init_failed", "workspace_id", wsID, "error", err)
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"statusCode": http.StatusInternalServerError,
				"error":      "failed initializing centralized configuration",
			})
			return
		}
	}

	_ = json.NewEncoder(w).Encode(map[string]any{
		"statusCode": http.StatusOK,
		"data": map[string]any{
			"initialized": true,
		},
	})
}

func (c *ParametersController) handleCentralizedConfigDownload(w http.ResponseWriter, r *http.Request) {
	wsID, _ := auth.WorkspaceFromContext(r.Context())
	teamID := r.URL.Query().Get("teamId")
	asZip := r.URL.Query().Get("zip") == "true" || strings.Contains(r.Header.Get("Accept"), "application/zip")

	if c.centralizedConfigSvc == nil {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"statusCode": http.StatusOK,
			"data": map[string]any{
				"files": []any{},
			},
		})
		return
	}

	if asZip {
		rc, err := c.centralizedConfigSvc.DownloadConfigZip(r.Context(), wsID.String(), teamID)
		if err != nil {
			writeJSONError(w, r, http.StatusInternalServerError, "failed creating config zip", nil)
			return
		}
		defer rc.Close()
		w.Header().Set("Content-Type", "application/zip")
		w.Header().Set("Content-Disposition", `attachment; filename="scandrix-config.zip"`)
		_, _ = io.Copy(w, rc)
		return
	}

	files, err := c.centralizedConfigSvc.DownloadConfig(r.Context(), wsID.String(), teamID)
	if err != nil {
		slog.Error("parameters.centralized_config_download_failed", "workspace_id", wsID, "error", err)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"statusCode": http.StatusInternalServerError,
			"error":      "failed downloading centralized configuration",
		})
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"statusCode": http.StatusOK,
		"data": map[string]any{
			"files": files,
			"count": len(files),
		},
	})
}

// ============================================================================
// Legacy Methods (Maintained for Backward Compatibility)
// ============================================================================

func (c *ParametersController) handleGetReviewParameters(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}

	var reviewBytes []byte
	if c.repo != nil {
		var err error
		reviewBytes, _, err = c.repo.GetWorkspaceParameters(r.Context(), wsID)
		if err != nil {
			writeJSONError(w, r, http.StatusInternalServerError, "failed loading parameters", nil)
			return
		}
	}

	var dto dtos.ReviewParametersDTO
	if len(reviewBytes) > 2 {
		_ = json.Unmarshal(reviewBytes, &dto)
	} else {
		defaultModel := os.Getenv("API_LLM_PROVIDER_MODEL")
		if defaultModel == "" {
			defaultModel = os.Getenv("AI_MODEL_DEFAULT")
		}
		dto = dtos.ReviewParametersDTO{
			DefaultAIModel:           defaultModel,
			MaxDiffLines:             1500,
			DryRunMode:               false,
			AutoApproveCleanPRs:      false,
			EnforceConventionalTitle: true,
			IgnorePatterns:           []string{"*.generated.*", "vendor/*", "*.pb.go"},
			CustomSystemPrompt:       "Prioritize finding concurrency races, missing input validation, and unauthorized data leakage.",
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(dto)
}

func (c *ParametersController) handleUpdateReviewParameters(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}

	if c.repo == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "database service unavailable", nil)
		return
	}

	var req dtos.ReviewParametersDTO
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid parameters payload", nil)
		return
	}

	bytes, err := json.Marshal(req)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed serializing parameters", nil)
		return
	}

	if err := c.repo.UpdateWorkspaceReviewParameters(r.Context(), wsID, bytes); err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed updating parameters", nil)
		return
	}
	c.invalidateParamCache(r.Context(), wsID, nil, string(paramdomain.KeyCodeReviewConfig))

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(req)
}

func (c *ParametersController) handleGetOrgParameters(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}

	var orgBytes []byte
	if c.repo != nil {
		var err error
		_, orgBytes, err = c.repo.GetWorkspaceParameters(r.Context(), wsID)
		if err != nil {
			writeJSONError(w, r, http.StatusInternalServerError, "failed loading org parameters", nil)
			return
		}
	}

	var dto dtos.OrgParametersDTO
	if len(orgBytes) > 2 {
		_ = json.Unmarshal(orgBytes, &dto)
	} else {
		dto = dtos.OrgParametersDTO{
			BlockPRMergeOnCritical:     true,
			RequireReviewDismissalRole: "ADMIN",
			DefaultBranchOnly:          false,
			NotificationSlackChannel:   "#security-reviews",
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(dto)
}

func (c *ParametersController) handleUpdateOrgParameters(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}

	if c.repo == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "database service unavailable", nil)
		return
	}

	var req dtos.OrgParametersDTO
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid org parameters payload", nil)
		return
	}

	bytes, err := json.Marshal(req)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed serializing org parameters", nil)
		return
	}

	if err := c.repo.UpdateWorkspaceOrgParameters(r.Context(), wsID, bytes); err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed updating org parameters", nil)
		return
	}
	c.invalidateParamCache(r.Context(), wsID, nil, string(paramdomain.KeyPlatformConfigs))

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(req)
}
