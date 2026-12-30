package controllers

import (
	"context"
	"encoding/json"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	apiservices "github.com/scandrix/backend/internal/api/services"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/auth/mailer"
	"github.com/scandrix/backend/internal/auth/oauth"
	"github.com/scandrix/backend/internal/codeanalysis/graph"
	platformgithub "github.com/scandrix/backend/internal/platform/github"
	"github.com/scandrix/backend/pkg/models"
	"net/http"
	"strings"
	"time"
)

// CodeManagementRepository defines the data access contract for repository and code tree operations (Clean Architecture).
type CodeManagementRepository interface {
	ListTrackedRepositories(ctx context.Context, wsID uuid.UUID) ([]models.TrackedRepository, error)
	GetIntegrationConnection(ctx context.Context, wsID uuid.UUID, provider models.SCMProvider) (*models.IntegrationConnection, error)
	GetIntegrationConnectionByID(ctx context.Context, wsID, connectionID uuid.UUID) (*models.IntegrationConnection, error)
	TrackRepository(ctx context.Context, wsID uuid.UUID, provider models.SCMProvider, externalID, namespacePath, defaultBranch string) (*models.TrackedRepository, error)
	UpdateIntegrationRepoCount(ctx context.Context, wsID uuid.UUID, count int) error
	UpsertIntegrationConnection(ctx context.Context, wsID uuid.UUID, provider models.SCMProvider, accountName, tokenPlain string, isConnected bool, repoCount int) error
	DeleteIntegrationConnection(ctx context.Context, wsID uuid.UUID, provider models.SCMProvider) error
	UntrackAllRepositories(ctx context.Context, wsID uuid.UUID, provider models.SCMProvider) error
	SetWebhookSecretForRepo(ctx context.Context, wsID uuid.UUID, provider, namespacePath, secretPlain string) error
	InsertAuditLog(ctx context.Context, wsID uuid.UUID, actorID, actorEmail, ipAddress, action, targetType, targetID string, metadata []byte) error
	GetASTNodesByRepository(ctx context.Context, wsID, repoID uuid.UUID) ([]graph.ASTNode, error)
}

// OnboardingReviewTrigger queues an initial pull-request review during onboarding.
type OnboardingReviewTrigger func(ctx context.Context, wsID, repoID uuid.UUID, repoName string, pullNumber int, actorEmail string) (uuid.UUID, error)

// CodeManagementController manages tracked repositories, branches, and code structures.
type CodeManagementController struct {
	repo           CodeManagementRepository
	oauthService   *oauth.OAuthService
	tokenRotator   *platformgithub.AppTokenRotator
	scmResolver    *apiservices.SCMContextResolver
	reviewTrigger  OnboardingReviewTrigger
	webhookBaseURL string
	githubAPIBase  string
	httpClient     *http.Client
	scmValidation  *scmValidationConfig
	tokenValidator *SCMCloneTokenValidator
	mailer         mailer.EmailSender
	appBaseURL     string
}

// SetTokenValidator overrides the P0-08 GL/BB token scope validator (intended for tests).
func (c *CodeManagementController) SetTokenValidator(v *SCMCloneTokenValidator) {
	if c != nil {
		c.tokenValidator = v
	}
}

// SetSCMResolver attaches live SCM provider adapters for org-member lookup and repo sync.
func (c *CodeManagementController) SetSCMResolver(resolver *apiservices.SCMContextResolver) {
	if c != nil {
		c.scmResolver = resolver
	}
}

// SetReviewTrigger attaches a callback to enqueue onboarding PR reviews.
func (c *CodeManagementController) SetReviewTrigger(trigger OnboardingReviewTrigger) {
	if c != nil {
		c.reviewTrigger = trigger
	}
}

// SetMailer attaches transactional email delivery for integration security alerts.
func (c *CodeManagementController) SetMailer(sender mailer.EmailSender, appBaseURL string) {
	if c != nil {
		c.mailer = sender
		c.appBaseURL = normalizeMailBaseURL(appBaseURL)
	}
}

// NewCodeManagementController initializes the repository management controller with repository persistence.
func NewCodeManagementController(repo CodeManagementRepository) *CodeManagementController {
	if isNilInterface(repo) {
		repo = nil
	}
	return &CodeManagementController{
		repo:          repo,
		githubAPIBase: "https://api.github.com",
		httpClient: &http.Client{
			Timeout: 15 * time.Second,
		},
	}
}

// SetOAuthService sets the OAuth service for authorization code exchange.
func (c *CodeManagementController) SetOAuthService(svc *oauth.OAuthService) {
	c.oauthService = svc
}

// SetTokenRotator configures the GitHub App token rotator for installation-scoped API calls.
func (c *CodeManagementController) SetTokenRotator(rotator *platformgithub.AppTokenRotator) {
	c.tokenRotator = rotator
}

// SetWebhookBaseURL sets the public HTTPS base or GitHub webhook endpoint used for PAT repo webhook creation.
func (c *CodeManagementController) SetWebhookBaseURL(webhookURL string) {
	c.webhookBaseURL = strings.TrimSpace(webhookURL)
}

// SetGitHubAPIBase overrides the GitHub REST API base URL (used in tests).
func (c *CodeManagementController) SetGitHubAPIBase(apiBase string) {
	trimmed := strings.TrimRight(strings.TrimSpace(apiBase), "/")
	if trimmed != "" {
		c.githubAPIBase = trimmed
	}
}

// WebRepositoryItem represents a repository summary for the frontend dashboard.
type WebRepositoryItem struct {
	ID               string `json:"id"`
	Provider         string `json:"provider,omitempty"`
	Name             string `json:"name"`
	FullName         string `json:"full_name"`
	DefaultBranch    string `json:"default_branch"`
	HTTPUrl          string `json:"http_url"`
	AvatarURL        string `json:"avatar_url"`
	Language         string `json:"language"`
	OrganizationName string `json:"organizationName"`
	Visibility       string `json:"visibility"`
	WorkspaceID      string `json:"workspaceId,omitempty"`
	Selected         bool   `json:"selected"`
	LastActivityAt   string `json:"lastActivityAt,omitempty"`
}

// WebPullRequestItem represents a pull request item for the frontend dashboard.
type WebPullRequestItem struct {
	ID             string     `json:"id"`
	PullNumber     int        `json:"pull_number"`
	Repository     WebRepoRef `json:"repository"`
	Title          string     `json:"title"`
	State          string     `json:"state,omitempty"`
	Author         string     `json:"author,omitempty"`
	SourceBranch   string     `json:"sourceBranch,omitempty"`
	TargetBranch   string     `json:"targetBranch,omitempty"`
	URL            string     `json:"url"`
	LastActivityAt string     `json:"lastActivityAt,omitempty"`
}

// WebRepoRef is the nested repository identifier expected in PR payloads
type WebRepoRef struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Routes mounts repository management and per-repository review settings routes for the web dashboard.
func (c *CodeManagementController) Routes(paramCtrl ...*ParametersController) chi.Router {
	r := chi.NewRouter()

	// Web Dashboard routes (/code-management/* and /repos/*)
	r.Get("/repositories/org", c.handleListOrgRepositories)
	r.Get("/repositories/selected", c.handleListSelectedRepositories)
	r.Post("/repositories", c.handleSaveRepositories)
	if len(paramCtrl) > 0 && paramCtrl[0] != nil {
		r.Get("/repositories/{id}/settings", paramCtrl[0].handleRepositorySettings)
		r.Patch("/repositories/{id}/settings", paramCtrl[0].handleRepositorySettings)
		r.Delete("/repositories/{id}", paramCtrl[0].handleRepositorySettings)
	}
	r.Post("/auth-integration", c.handleAuthIntegration)
	r.Delete("/delete-integration", c.handleDeleteIntegration)
	r.Delete("/delete-integration-and-repositories", c.handleDeleteIntegration)
	r.Get("/get-prs", c.handleGetPullRequests)
	r.Get("/get-prs-repo", c.handleGetPullRequests)
	r.Get("/area-risk-map", c.handleAreaRiskMap)
	r.Get("/hook-failures", c.handleHookFailures)
	r.Get("/repository-selection", c.handleGetRepositorySelection)
	r.Put("/repository-selection", c.handleSetRepositorySelection)
	r.Get("/repository-selection/preview", c.handleRepositorySelectionPreview)
	r.Post("/repository-selection/preview", c.handleRepositorySelectionPreview)
	r.Get("/organization-members", c.handleListOrganizationMembers)
	r.Get("/organization-members/labels", c.handleGetOrganizationMemberLabels)
	r.Post("/organization-members/refresh", c.handleRefreshOrganizationMembers)
	r.Post("/finish-onboarding", c.handleFinishOnboarding)
	r.Get("/get-repository-tree-by-directory", c.handleGetFileTree)

	// Core API repository routes
	r.Get("/", c.handleListRepositories)
	r.Post("/track", c.handleTrackRepository)
	r.Get("/{id}/branches", c.handleListBranches)
	r.Get("/{id}/tree", c.handleGetFileTree)

	return r
}

func buildAreaRiskMapPayload(areas []map[string]any) map[string]any {
	now := time.Now().UTC()
	windowStart := now.AddDate(0, 0, -30).Format(time.RFC3339)
	nowISO := now.Format(time.RFC3339)

	directDirectories := make([]map[string]any, 0, len(areas))
	rankedAreaPaths := make([]string, 0, len(areas))
	for _, row := range areas {
		path, _ := row["area"].(string)
		if strings.TrimSpace(path) == "" {
			continue
		}
		totalFindings, _ := row["totalFindings"].(int)
		highRiskFindings, _ := row["highRiskFindings"].(int)
		affectedFiles, _ := row["affectedFiles"].(int)

		rankedAreaPaths = append(rankedAreaPaths, path)
		directDirectories = append(directDirectories, map[string]any{
			"path":              path,
			"changedPrs":        totalFindings,
			"linkedBugFixPrs":   highRiskFindings,
			"titleBugFixPrs":    0,
			"recentEvidence":    []any{},
			"linkedBugEvidence": []any{},
			"structure": map[string]any{
				"eligibleFiles":             affectedFiles,
				"analyzedFiles":             affectedFiles,
				"functions":                 0,
				"functionsNeedingAttention": highRiskFindings,
			},
		})
	}

	return map[string]any{
		"map": map[string]any{
			"directDirectories": directDirectories,
			"windowStart":       windowStart,
			"windowEnd":         nowISO,
			"refreshedAt":       nowISO,
			"coverage": map[string]any{
				"scannedPrs":          len(directDirectories),
				"scanComplete":        true,
				"prsWithIssueSupport": 0,
			},
		},
		"sync":            nil,
		"rankedAreaPaths": rankedAreaPaths,
	}
}

func (c *CodeManagementController) handleAreaRiskMap(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}
	var repoID *uuid.UUID
	if raw := strings.TrimSpace(r.URL.Query().Get("repositoryId")); raw != "" {
		if id, parseErr := uuid.Parse(raw); parseErr == nil {
			repoID = &id
		}
	}
	if riskRepo, ok := c.repo.(interface {
		GetAreaRiskMap(ctx context.Context, wsID uuid.UUID, repoID *uuid.UUID) ([]map[string]any, error)
	}); ok {
		areas, qErr := riskRepo.GetAreaRiskMap(r.Context(), wsID, repoID)
		if qErr == nil {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(buildAreaRiskMapPayload(areas))
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(buildAreaRiskMapPayload(nil))
}

func (c *CodeManagementController) handleHookFailures(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode([]any{})
}

func (c *CodeManagementController) computeRepositorySelectionStats(ctx context.Context, wsID uuid.UUID, includeForks bool) (visible, eligible, alreadySelected, toAdd, archived, skippedForks int, discovered []WebRepositoryItem) {
	trackedMap := make(map[string]bool)
	if c.repo != nil {
		if tracked, err := c.repo.ListTrackedRepositories(ctx, wsID); err == nil {
			for _, tr := range tracked {
				if tr.IsActive {
					trackedMap[tr.NamespacePath] = true
					trackedMap[tr.ExternalID] = true
					alreadySelected++
				}
			}
		}
	}
	all := make([]WebRepositoryItem, 0)
	if gh := c.listWorkspaceGitHubRepositories(ctx, wsID, trackedMap); len(gh) > 0 {
		all = append(all, gh...)
	}
	if gl := c.listWorkspaceGitLabRepositories(ctx, wsID, trackedMap); len(gl) > 0 {
		all = append(all, gl...)
	}
	visible = len(all)
	if visible == 0 {
		visible = alreadySelected
	}
	for _, repo := range all {
		// Note: executeFetchGitHub/GitLab excludes or flags archived repos when possible.
		isFork := false
		if !includeForks && isFork {
			skippedForks++
			continue
		}
		eligible++
		if !trackedMap[repo.FullName] && !trackedMap[repo.ID] {
			toAdd++
		}
		discovered = append(discovered, repo)
	}
	if len(all) == 0 {
		eligible = alreadySelected
	}
	return
}

func (c *CodeManagementController) handleRepositorySelectionPreview(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}
	includeForks := strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("includeForksAndMirrors")), "true")
	var req struct {
		RepositoryIDs         []string `json:"repositoryIds"`
		IncludeForksAndMirror bool     `json:"includeForksAndMirrors"`
	}
	if r.Body != nil && r.Method == http.MethodPost {
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.IncludeForksAndMirror {
			includeForks = true
		}
	}

	visible, eligible, alreadySelected, toAdd, archived, skippedForks, _ := c.computeRepositorySelectionStats(r.Context(), wsID, includeForks)
	selectedCount := len(req.RepositoryIDs)
	if selectedCount == 0 {
		selectedCount = alreadySelected
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"statusCode": http.StatusOK,
		"data": map[string]any{
			"visible":         visible,
			"eligible":        eligible,
			"alreadySelected": alreadySelected,
			"toAdd":           toAdd,
			"skipped": map[string]any{
				"archived":        archived,
				"forksAndMirrors": skippedForks,
			},
			"selectedCount": selectedCount,
			"allowed":       true,
		},
		"selectedCount": selectedCount,
		"allowed":       true,
	})
}

func (c *CodeManagementController) handleGetRepositorySelection(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}
	if reader, ok := c.repo.(interface {
		GetRepositorySelectionConfig(ctx context.Context, wsID uuid.UUID) (map[string]any, error)
	}); ok {
		cfg, gErr := reader.GetRepositorySelectionConfig(r.Context(), wsID)
		if gErr == nil && cfg != nil {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"statusCode": http.StatusOK,
				"type":       "success",
				"data":       cfg,
			})
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"statusCode": http.StatusOK,
		"type":       "success",
		"data": map[string]any{
			"mode":                   "manual",
			"includeForksAndMirrors": false,
			"sync":                   nil,
		},
	})
}

func (c *CodeManagementController) handleSetRepositorySelection(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}
	var req struct {
		TeamID                string `json:"teamId"`
		Mode                  string `json:"mode"`
		IncludeForksAndMirror bool   `json:"includeForksAndMirrors"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid repository selection payload", nil)
		return
	}
	mode := "manual"
	if strings.EqualFold(strings.TrimSpace(req.Mode), "all") {
		mode = "all"
	}

	var syncStatus map[string]any
	if mode == "all" {
		startedAt := time.Now().UTC()
		visible, _, _, _, archived, skippedForks, discovered := c.computeRepositorySelectionStats(r.Context(), wsID, req.IncludeForksAndMirror)
		added := 0
		if c.repo != nil {
			for _, repo := range discovered {
				if repo.Selected {
					continue
				}
				prov := models.SCMProvider(strings.ToLower(strings.TrimSpace(repo.Provider)))
				if prov == "" {
					prov = models.ProviderGitHub
				}
				branch := repo.DefaultBranch
				if branch == "" {
					branch = "main"
				}
				if _, tErr := c.repo.TrackRepository(r.Context(), wsID, prov, repo.ID, repo.FullName, branch); tErr == nil {
					added++
				}
			}
		}
		finishedAt := time.Now().UTC()
		syncStatus = map[string]any{
			"status":           "done",
			"trigger":          "enable",
			"startedAt":        startedAt.Format(time.RFC3339),
			"finishedAt":       finishedAt.Format(time.RFC3339),
			"lastSuccessAt":    finishedAt.Format(time.RFC3339),
			"visible":          visible,
			"skipped":          map[string]any{"archived": archived, "forksAndMirrors": skippedForks},
			"total":            len(discovered),
			"done":             len(discovered),
			"added":            added,
			"pendingAstBuilds": 0,
			"pendingBackfills": 0,
		}
	}

	writer, ok := c.repo.(interface {
		SetRepositorySelectionConfig(ctx context.Context, wsID uuid.UUID, mode string, includeForks bool, syncStatus map[string]any) (map[string]any, error)
	})
	if !ok {
		writeJSONError(w, r, http.StatusServiceUnavailable, "repository selection persistence unavailable", nil)
		return
	}
	saved, err := writer.SetRepositorySelectionConfig(r.Context(), wsID, mode, req.IncludeForksAndMirror, syncStatus)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed saving repository selection", nil)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"statusCode": http.StatusOK,
		"type":       "success",
		"data":       saved,
	})
}

func (c *CodeManagementController) fetchOrganizationMembers(ctx context.Context, wsID uuid.UUID, connectionID string) (members []map[string]any, complete bool, status string) {
	status = "unavailable"
	members = make([]map[string]any, 0)
	seen := make(map[string]bool)
	appendMember := func(id, name, login, mType string) {
		key := strings.ToLower(strings.TrimSpace(id))
		if key == "" {
			key = strings.ToLower(strings.TrimSpace(login))
		}
		if key == "" || seen[key] {
			return
		}
		seen[key] = true
		if mType == "" {
			if strings.HasSuffix(strings.ToLower(login), "[bot]") {
				mType = "bot"
			} else {
				mType = "user"
			}
		}
		display := strings.TrimSpace(name)
		if display == "" {
			display = login
		}
		members = append(members, map[string]any{
			"id":          id,
			"name":        display,
			"login":       login,
			"username":    login,
			"displayName": display,
			"type":        mType,
		})
	}

	providersToCheck := []models.SCMProvider{models.ProviderGitHub, models.ProviderGitLab, models.ProviderBitbucket, models.ProviderAzure, models.ProviderForgejo}
	if connectionID != "" && c.repo != nil {
		if cid, err := uuid.Parse(strings.TrimSpace(connectionID)); err == nil {
			if conn, gErr := c.repo.GetIntegrationConnectionByID(ctx, wsID, cid); gErr == nil && conn != nil {
				providersToCheck = []models.SCMProvider{conn.Provider}
			}
		}
	}

	fetchedFromSCM := false
	if c.scmResolver != nil {
		for _, prov := range providersToCheck {
			resolved, rErr := c.scmResolver.ResolveProvider(ctx, wsID, prov)
			if rErr != nil || resolved == nil || resolved.Adapter == nil {
				continue
			}
			list, lErr := resolved.Adapter.GetListMembers(ctx, resolved.OrgData)
			if lErr == nil {
				fetchedFromSCM = true
				for _, m := range list {
					mID := m.Username
					if mID == "" {
						mID = m.ID
					}
					appendMember(mID, m.Name, m.Username, m.Type)
				}
			}
		}
	}

	if len(members) == 0 && c.repo != nil {
		if prAuthorLister, ok := c.repo.(interface {
			ListWorkspacePRAuthors(ctx context.Context, wsID uuid.UUID) ([]string, error)
		}); ok {
			if authors, aErr := prAuthorLister.ListWorkspacePRAuthors(ctx, wsID); aErr == nil && len(authors) > 0 {
				for _, a := range authors {
					appendMember(a, a, a, "")
				}
			}
		}
	}

	if fetchedFromSCM {
		return members, true, "ok"
	}
	if len(members) > 0 {
		return members, false, "ok"
	}
	return members, false, "unavailable"
}

func (c *CodeManagementController) handleListOrganizationMembers(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}
	connID := strings.TrimSpace(r.URL.Query().Get("connectionId"))
	members, complete, status := c.fetchOrganizationMembers(r.Context(), wsID, connID)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"statusCode": http.StatusOK,
		"data": map[string]any{
			"status":   status,
			"complete": complete,
			"members":  members,
		},
	})
}

func (c *CodeManagementController) handleRefreshOrganizationMembers(w http.ResponseWriter, r *http.Request) {
	c.handleListOrganizationMembers(w, r)
}

func (c *CodeManagementController) handleGetOrganizationMemberLabels(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}
	rawIDs := strings.TrimSpace(r.URL.Query().Get("ids"))
	labels := make(map[string]string)
	if rawIDs == "" {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"statusCode": http.StatusOK, "data": labels})
		return
	}
	members, _, _ := c.fetchOrganizationMembers(r.Context(), wsID, "")
	byKey := make(map[string]string, len(members)*2)
	for _, m := range members {
		label, _ := m["displayName"].(string)
		if label == "" {
			label, _ = m["login"].(string)
		}
		if idStr, _ := m["id"].(string); idStr != "" && label != "" {
			byKey[strings.ToLower(idStr)] = label
		}
		if loginStr, _ := m["login"].(string); loginStr != "" && label != "" {
			byKey[strings.ToLower(loginStr)] = label
		}
	}
	for _, part := range strings.Split(rawIDs, ",") {
		id := strings.TrimSpace(part)
		if id == "" {
			continue
		}
		if label, ok := byKey[strings.ToLower(id)]; ok {
			labels[id] = label
		} else {
			labels[id] = id
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"statusCode": http.StatusOK,
		"data":       labels,
	})
}

func (c *CodeManagementController) handleFinishOnboarding(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}
	var req struct {
		TeamID         string `json:"teamId"`
		ReviewPR       bool   `json:"reviewPR"`
		RepositoryID   string `json:"repositoryId"`
		RepositoryName string `json:"repositoryName"`
		PullNumber     int    `json:"pullNumber"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid finish-onboarding payload", nil)
		return
	}
	actorEmail, _ := auth.CallerEmail(r.Context())
	if marker, ok := c.repo.(interface {
		MarkOnboardingFinished(ctx context.Context, wsID uuid.UUID, actorEmail string) error
	}); ok {
		if err := marker.MarkOnboardingFinished(r.Context(), wsID, actorEmail); err != nil {
			writeJSONError(w, r, http.StatusInternalServerError, "failed recording onboarding completion", nil)
			return
		}
	}

	var triggeredReviewID string
	if req.ReviewPR && req.PullNumber > 0 && c.reviewTrigger != nil {
		var repoUUID uuid.UUID
		if parsed, pErr := uuid.Parse(strings.TrimSpace(req.RepositoryID)); pErr == nil {
			repoUUID = parsed
		} else if c.repo != nil && strings.TrimSpace(req.RepositoryID) != "" {
			if tracked, lErr := c.repo.ListTrackedRepositories(r.Context(), wsID); lErr == nil {
				for _, tr := range tracked {
					if tr.ExternalID == req.RepositoryID || tr.NamespacePath == req.RepositoryName || tr.NamespacePath == req.RepositoryID {
						repoUUID = tr.ID
						if req.RepositoryName == "" {
							req.RepositoryName = tr.NamespacePath
						}
						break
					}
				}
			}
		}
		if repoUUID != uuid.Nil {
			if revID, tErr := c.reviewTrigger(r.Context(), wsID, repoUUID, req.RepositoryName, req.PullNumber, actorEmail); tErr == nil && revID != uuid.Nil {
				triggeredReviewID = revID.String()
			}
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"statusCode": http.StatusOK,
		"data": map[string]any{
			"finished": true,
			"reviewId": triggeredReviewID,
		},
	})
}
