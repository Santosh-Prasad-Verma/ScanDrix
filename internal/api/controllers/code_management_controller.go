package controllers

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/api/dtos"
	apiservices "github.com/scandrix/backend/internal/api/services"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/auth/mailer"
	"github.com/scandrix/backend/internal/auth/oauth"
	"github.com/scandrix/backend/internal/codeanalysis/graph"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/notifications/templates"
	platformgithub "github.com/scandrix/backend/internal/platform/github"
	"github.com/scandrix/backend/pkg/models"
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
	mailer         mailer.EmailSender
	appBaseURL     string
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
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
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
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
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
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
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
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}
	var req struct {
		TeamID                string `json:"teamId"`
		Mode                  string `json:"mode"`
		IncludeForksAndMirror bool   `json:"includeForksAndMirrors"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"invalid repository selection payload"}`, http.StatusBadRequest)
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
		http.Error(w, `{"error":"repository selection persistence unavailable"}`, http.StatusServiceUnavailable)
		return
	}
	saved, err := writer.SetRepositorySelectionConfig(r.Context(), wsID, mode, req.IncludeForksAndMirror, syncStatus)
	if err != nil {
		http.Error(w, `{"error":"failed saving repository selection"}`, http.StatusInternalServerError)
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

	providersToCheck := []models.SCMProvider{models.ProviderGitHub, models.ProviderGitLab, models.ProviderBitbucket, models.ProviderAzure}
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
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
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
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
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
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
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
		http.Error(w, `{"error":"invalid finish-onboarding payload"}`, http.StatusBadRequest)
		return
	}
	actorEmail, _ := auth.CallerEmail(r.Context())
	if marker, ok := c.repo.(interface {
		MarkOnboardingFinished(ctx context.Context, wsID uuid.UUID, actorEmail string) error
	}); ok {
		if err := marker.MarkOnboardingFinished(r.Context(), wsID, actorEmail); err != nil {
			http.Error(w, `{"error":"failed recording onboarding completion"}`, http.StatusInternalServerError)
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

// handleListOrgRepositories returns all real repositories available to the connected SCM account (GitHub/GitLab).
func (c *CodeManagementController) handleListOrgRepositories(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}

	platform := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("platform")))
	if platform == "" {
		platform = strings.ToLower(strings.TrimSpace(r.URL.Query().Get("provider")))
	}
	if platform == "all" {
		platform = ""
	}

	if connIDRaw := strings.TrimSpace(r.URL.Query().Get("connectionId")); connIDRaw != "" && platform == "" && c.repo != nil {
		if connID, parseErr := uuid.Parse(connIDRaw); parseErr == nil {
			if conn, lookupErr := c.repo.GetIntegrationConnectionByID(r.Context(), wsID, connID); lookupErr == nil && conn != nil {
				platform = strings.ToLower(string(conn.Provider))
			}
		}
	}
	syncRequested := strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("sync")), "true")

	// 2. Fetch tracked repositories to mark which ones are currently selected
	trackedMap := make(map[string]bool)
	if c.repo != nil {
		if tracked, err := c.repo.ListTrackedRepositories(r.Context(), wsID); err == nil {
			for _, tr := range tracked {
				trackedMap[tr.NamespacePath] = true
				trackedMap[tr.ExternalID] = true
			}
		}
	}

	repos := make([]WebRepositoryItem, 0)
	authFailureCount := 0
	var authFailureMsg string

	type providerUpdater interface {
		UpdateProviderIntegrationRepoCount(ctx context.Context, wsID uuid.UUID, provider models.SCMProvider, count int) error
	}

	if platform == "github" || platform == "" {
		if token, isApp, ghErr := c.resolveGitHubTokenWithStatus(r.Context(), wsID); token != "" {
			ghRepos, status := c.executeFetchGitHub(r.Context(), token, isApp, wsID, trackedMap)
			repos = append(repos, ghRepos...)
			if status == http.StatusUnauthorized || status == http.StatusForbidden {
				authFailureCount++
				authFailureMsg = "GitHub credentials were rejected by GitHub. Please reconnect your GitHub integration."
			} else if syncRequested && status == http.StatusOK && c.repo != nil {
				if pu, ok := c.repo.(providerUpdater); ok {
					_ = pu.UpdateProviderIntegrationRepoCount(r.Context(), wsID, models.ProviderGitHub, len(ghRepos))
				}
			}
		} else if ghErr != "" {
			authFailureCount++
			authFailureMsg = ghErr
		}
	}
	if platform == "gitlab" || platform == "" {
		if c.repo != nil && wsID != uuid.Nil {
			if glConn, glErr := c.repo.GetIntegrationConnection(r.Context(), wsID, models.ProviderGitLab); glErr == nil && glConn != nil && glConn.IsConnected && glConn.AccessTokenEnc != "" {
				glRepos, status := c.executeFetchGitLab(r.Context(), glConn.AccessTokenEnc, wsID, trackedMap)
				repos = append(repos, glRepos...)
				if status == http.StatusUnauthorized || status == http.StatusForbidden {
					authFailureCount++
					if authFailureMsg == "" {
						authFailureMsg = "GitLab credentials were rejected by GitLab. Please reconnect your GitLab integration."
					}
				} else if syncRequested && status == http.StatusOK {
					if pu, ok := c.repo.(providerUpdater); ok {
						_ = pu.UpdateProviderIntegrationRepoCount(r.Context(), wsID, models.ProviderGitLab, len(glRepos))
					}
				}
			}
		}
	}

	if len(repos) == 0 && authFailureCount > 0 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnprocessableEntity)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error": authFailureMsg,
			"data":  []WebRepositoryItem{},
		})
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"data": repos,
	})
}

func (c *CodeManagementController) resolveGitHubToken(ctx context.Context, wsID uuid.UUID) (string, bool) {
	tok, isApp, _ := c.resolveGitHubTokenWithStatus(ctx, wsID)
	return tok, isApp
}

func (c *CodeManagementController) resolveGitHubTokenWithStatus(ctx context.Context, wsID uuid.UUID) (string, bool, string) {
	if c.repo == nil || wsID == uuid.Nil {
		return "", false, ""
	}
	ghConn, err := c.repo.GetIntegrationConnection(ctx, wsID, models.ProviderGitHub)
	if err != nil || ghConn == nil || !ghConn.IsConnected {
		return "", false, ""
	}
	if ghConn.AuthType == "app" && ghConn.InstallationID > 0 {
		if c.tokenRotator == nil {
			slog.Warn("GitHub App connection exists but AppTokenRotator is not configured", "workspace_id", wsID)
			return "", true, "GitHub App authentication is unavailable on the API server. Please try reconnecting GitHub."
		}
		tok, err := c.tokenRotator.GetInstallationToken(ctx, ghConn.InstallationID)
		if err != nil {
			slog.Error("Failed minting GitHub App installation token", "workspace_id", wsID, "installation_id", ghConn.InstallationID, "error", err)
			return "", true, "Could not authenticate with your GitHub App installation. Please reinstall or reconnect ScanDrix on GitHub."
		}
		return tok, true, ""
	}
	if strings.TrimSpace(ghConn.AccessTokenEnc) == "" {
		return "", false, "Your GitHub integration is missing a valid access token. Please install the ScanDrix GitHub App or add a PAT."
	}
	return ghConn.AccessTokenEnc, false, ""
}

func (c *CodeManagementController) listWorkspaceGitHubRepositories(ctx context.Context, wsID uuid.UUID, tracked map[string]bool) []WebRepositoryItem {
	token, isApp := c.resolveGitHubToken(ctx, wsID)
	if token == "" {
		return nil
	}
	return c.fetchGitHubRepositories(ctx, token, isApp, wsID, tracked)
}

func (c *CodeManagementController) listWorkspaceGitLabRepositories(ctx context.Context, wsID uuid.UUID, tracked map[string]bool) []WebRepositoryItem {
	if c.repo == nil || wsID == uuid.Nil {
		return nil
	}
	glConn, err := c.repo.GetIntegrationConnection(ctx, wsID, models.ProviderGitLab)
	if err != nil || glConn == nil || !glConn.IsConnected || glConn.AccessTokenEnc == "" {
		return nil
	}
	return c.fetchGitLabRepositories(ctx, glConn.AccessTokenEnc, wsID, tracked)
}

// handleListSelectedRepositories returns the repositories currently tracked in the database.
func (c *CodeManagementController) handleListSelectedRepositories(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}

	var repos []map[string]any
	if c.repo != nil {
		tracked, err := c.repo.ListTrackedRepositories(r.Context(), wsID)
		if err != nil {
			// Swallowing this returned an empty list, which the dashboard read as
			// "this workspace tracks no repositories" -- a wrong answer presented
			// as a real one.
			http.Error(w, `{"error":"failed to list tracked repositories"}`, http.StatusInternalServerError)
			return
		}
		for _, tr := range tracked {
			parts := strings.Split(tr.NamespacePath, "/")
			name := tr.NamespacePath
			org := ""
			if len(parts) >= 2 {
				org = parts[0]
				name = parts[1]
			}
			// Every field here is a real column on tracked_repositories. The
			// endpoint previously returned only four of them, and the client
			// invented the rest -- including created_at, which made every
			// repository look freshly created.
			repos = append(repos, map[string]any{
				"id":               tr.ExternalID,
				"internal_id":      tr.ID.String(),
				"workspace_id":     tr.WorkspaceID.String(),
				"provider":         string(tr.Provider),
				"name":             name,
				"full_name":        tr.NamespacePath,
				"organizationName": org,
				"default_branch":   tr.DefaultBranch,
				"is_active":        tr.IsActive,
				"created_at":       tr.CreatedAt.UTC().Format(time.RFC3339),
				"updated_at":       tr.UpdatedAt.UTC().Format(time.RFC3339),
			})
		}
	}

	if repos == nil {
		repos = []map[string]any{}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"data": repos,
	})
}

// handleSaveRepositories persists user-selected repositories from the web dashboard.
func (c *CodeManagementController) handleSaveRepositories(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}

	var req struct {
		Repositories []WebRepositoryItem `json:"repositories"`
		TeamID       string              `json:"teamId"`
		Type         string              `json:"type"` // "replace" | "append"
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"invalid request payload"}`, http.StatusBadRequest)
		return
	}

	if c.repo == nil {
		http.Error(w, `{"error":"database service unavailable"}`, http.StatusServiceUnavailable)
		return
	}

	savedCount := 0
	var conflictMsgs []string
	var savedGitHubRepos []string
	for _, repo := range req.Repositories {
		if repo.FullName == "" {
			continue
		}
		defBranch := repo.DefaultBranch
		if defBranch == "" {
			defBranch = "main"
		}
		extID := repo.ID
		if extID == "" {
			extID = repo.FullName
		}
		provider := models.ProviderGitHub
		switch strings.ToLower(strings.TrimSpace(repo.Provider)) {
		case "gitlab":
			provider = models.ProviderGitLab
		case "bitbucket":
			provider = models.ProviderBitbucket
		case "azure", "azure_repos", "azure_devops":
			provider = models.SCMProviderAzureDevOps
		case "forgejo", "gitea":
			provider = models.ProviderForgejo
		case "github":
			provider = models.ProviderGitHub
		default:
			if strings.Contains(strings.ToLower(repo.HTTPUrl), "gitlab.com") {
				provider = models.ProviderGitLab
			}
		}
		_, err := c.repo.TrackRepository(r.Context(), wsID, provider, extID, repo.FullName, defBranch)
		if err == nil {
			savedCount++
			if provider == models.ProviderGitHub {
				savedGitHubRepos = append(savedGitHubRepos, repo.FullName)
			}
		} else if errors.Is(err, database.ErrRepositoryTrackedOtherWorkspace) {
			conflictMsgs = append(conflictMsgs, err.Error())
		}
	}
	if savedCount == 0 && len(conflictMsgs) > 0 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error": conflictMsgs[0],
			"code":  "REPOSITORY_ALREADY_TRACKED",
		})
		return
	}

	// Update integration connection repository count
	_ = c.repo.UpdateIntegrationRepoCount(r.Context(), wsID, savedCount)

	webhooksSummary := c.ensureGitHubPATRepoWebhooks(r.Context(), wsID, savedGitHubRepos)

	dataPayload := map[string]any{
		"success": true,
		"count":   savedCount,
	}
	if webhooksSummary != nil {
		dataPayload["webhooks"] = webhooksSummary
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"statusCode": http.StatusOK,
		"data":       dataPayload,
	})
}

type webhookSyncSummary struct {
	Status   string   `json:"status"`
	Target   string   `json:"targetUrl,omitempty"`
	Created  int      `json:"created"`
	Existing int      `json:"existing"`
	Skipped  int      `json:"skipped"`
	Failed   int      `json:"failed"`
	Errors   []string `json:"errors,omitempty"`
}

func resolveGitHubWebhookTarget(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || !strings.EqualFold(parsed.Scheme, "https") || parsed.Host == "" {
		return "", false
	}
	host := strings.ToLower(strings.TrimSuffix(parsed.Hostname(), "."))
	if host == "" || host == "localhost" || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") || strings.HasSuffix(host, ".localhost") {
		return "", false
	}
	if ip := net.ParseIP(host); ip != nil && (ip.IsLoopback() || ip.IsUnspecified() || ip.IsLinkLocalUnicast()) {
		return "", false
	}
	if parsed.Path == "" || parsed.Path == "/" {
		parsed.Path = "/webhooks/github"
	}
	return parsed.String(), true
}

func generateWebhookSecret() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

// ensureGitHubPATRepoWebhooks registers idempotent GitHub repository webhooks for PAT/OAuth
// connections (GitHub App installations already receive App-level webhooks).
func (c *CodeManagementController) ensureGitHubPATRepoWebhooks(ctx context.Context, wsID uuid.UUID, repos []string) *webhookSyncSummary {
	if c.repo == nil || len(repos) == 0 {
		return nil
	}
	conn, err := c.repo.GetIntegrationConnection(ctx, wsID, models.ProviderGitHub)
	if err != nil || conn == nil || !conn.IsConnected || conn.AuthType == "app" || strings.TrimSpace(conn.AccessTokenEnc) == "" {
		return nil
	}

	targetURL, ok := resolveGitHubWebhookTarget(c.webhookBaseURL)
	if !ok {
		return &webhookSyncSummary{
			Status:  "skipped_no_public_url",
			Skipped: len(repos),
		}
	}

	summary := &webhookSyncSummary{
		Status: "synced",
		Target: targetURL,
	}
	apiBase := strings.TrimRight(c.githubAPIBase, "/")
	if apiBase == "" {
		apiBase = "https://api.github.com"
	}
	svc := platformgithub.NewGitHubTreesAndHooksService(apiBase, conn.AccessTokenEnc, c.httpClient)

	for _, fullName := range repos {
		parts := strings.SplitN(fullName, "/", 2)
		if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
			summary.Skipped++
			continue
		}
		owner, repoName := parts[0], parts[1]

		hooks, listErr := svc.ListHooks(ctx, owner, repoName)
		if listErr == nil {
			alreadyPresent := false
			for _, h := range hooks {
				if h.Active && strings.TrimRight(h.Config.URL, "/") == strings.TrimRight(targetURL, "/") {
					alreadyPresent = true
					break
				}
			}
			if alreadyPresent {
				summary.Existing++
				continue
			}
		}

		secret, secErr := generateWebhookSecret()
		if secErr != nil {
			summary.Failed++
			summary.Errors = append(summary.Errors, fmt.Sprintf("%s: failed generating webhook secret", fullName))
			continue
		}
		if saveErr := c.repo.SetWebhookSecretForRepo(ctx, wsID, string(models.ProviderGitHub), fullName, secret); saveErr != nil {
			summary.Failed++
			summary.Errors = append(summary.Errors, fmt.Sprintf("%s: failed storing webhook secret", fullName))
			continue
		}

		_, createErr := svc.CreateHook(ctx, owner, repoName, platformgithub.CreateGitHubHookRequest{
			Name:   "web",
			Active: true,
			Events: []string{"pull_request", "issue_comment", "pull_request_review_comment", "push"},
			Config: platformgithub.GitHubHookConfig{
				URL:         targetURL,
				ContentType: "json",
				Secret:      secret,
				InsecureSSL: "0",
			},
		})
		if createErr != nil {
			if strings.Contains(createErr.Error(), "Hook already exists") {
				summary.Existing++
				continue
			}
			summary.Failed++
			summary.Errors = append(summary.Errors, fmt.Sprintf("%s: %v", fullName, createErr))
			slog.Warn("Failed registering GitHub PAT webhook", "workspace_id", wsID, "repo", fullName, "error", createErr)
			continue
		}
		summary.Created++
	}

	if summary.Failed > 0 {
		if summary.Created == 0 && summary.Existing == 0 {
			summary.Status = "failed"
		} else {
			summary.Status = "partial"
		}
	}
	return summary
}

// handleAuthIntegration completes the OAuth handshake or App installation handshake.
func (c *CodeManagementController) handleAuthIntegration(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}

	var req struct {
		Code                    string `json:"code"`
		IntegrationType         string `json:"integrationType"` // "GITHUB" | "GITLAB"
		Token                   string `json:"token"`
		Username                string `json:"username"`
		Email                   string `json:"email"`
		OrgName                 string `json:"orgName"`
		OrganizationAndTeamData struct {
			OrganizationID string `json:"organizationId"`
			TeamID         string `json:"teamId"`
		} `json:"organizationAndTeamData"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"invalid request payload"}`, http.StatusBadRequest)
		return
	}

	providerType := strings.ToLower(strings.TrimSpace(req.IntegrationType))
	provider := models.ProviderGitHub
	if strings.Contains(providerType, "gitlab") {
		provider = models.ProviderGitLab
	}

	token := req.Token
	if token == "" && req.Code != "" {
		if strings.HasPrefix(req.Code, "gho_") || strings.HasPrefix(req.Code, "glpat-") {
			token = req.Code
		} else if c.oauthService != nil {
			oauthProv := oauth.ProviderGitHub
			if provider == models.ProviderGitLab {
				oauthProv = oauth.ProviderGitLab
			}
			exchangedToken, err := c.oauthService.ExchangeAccessToken(r.Context(), oauthProv, req.Code)
			if err == nil && exchangedToken != "" {
				token = exchangedToken
			} else if err != nil {
				slog.Warn("Failed to exchange OAuth code for access token in handleAuthIntegration", "provider", provider, "error", err)
			}
		}
	}
	if token == "" {
		http.Error(w, `{"error":"authorization token or code is required"}`, http.StatusBadRequest)
		return
	}

	// Query real user info from provider to avoid any hardcoded accounts
	var accountName, externalAccountID string
	repoCount := 0
	accountName, externalAccountID, repoCount = resolveSCMTokenIdentity(r.Context(), c.httpClient, provider, token)

	if accountName == "" {
		accountName = strings.TrimSpace(req.OrgName)
	}
	if accountName == "" {
		http.Error(w, `{"error":"unable to verify provider account with supplied credentials"}`, http.StatusUnauthorized)
		return
	}

	if c.repo != nil {
		type scmAccountConnectionRepo interface {
			UpsertIntegrationConnectionWithAccount(ctx context.Context, wsID uuid.UUID, provider models.SCMProvider, accountName, externalAccountID, tokenPlain, secretPlain string, isConnected bool, repoCount int) error
		}
		var saveErr error
		if acctRepo, ok := c.repo.(scmAccountConnectionRepo); ok && externalAccountID != "" {
			saveErr = acctRepo.UpsertIntegrationConnectionWithAccount(r.Context(), wsID, provider, accountName, externalAccountID, token, "", true, repoCount)
		} else {
			saveErr = c.repo.UpsertIntegrationConnection(r.Context(), wsID, provider, accountName, token, true, repoCount)
		}
		if saveErr != nil {
			if errors.Is(saveErr, database.ErrSCMAlreadyConnectedOtherWorkspace) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusConflict)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"error": saveErr.Error(),
					"code":  "SCM_ALREADY_CONNECTED",
				})
				return
			}
			http.Error(w, `{"error":"failed saving integration connection"}`, http.StatusInternalServerError)
			return
		}
		if externalAccountID != "" {
			if claimRepo, ok := c.repo.(interface {
				ClaimTrialSCMIdentities(ctx context.Context, wsID uuid.UUID, claims []database.SCMIdentityClaim) (bool, uuid.UUID, error)
			}); ok {
				_, _, _ = claimRepo.ClaimTrialSCMIdentities(r.Context(), wsID, []database.SCMIdentityClaim{
					{Provider: string(provider), IdentityType: "account", ExternalID: externalAccountID},
					{Provider: string(provider), IdentityType: "oauth_user", ExternalID: externalAccountID},
				})
			}
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"statusCode": http.StatusOK,
		"data": map[string]any{
			"success": true,
			"status":  "SUCCESS",
		},
	})
}

// handleDeleteIntegration removes one SCM connection and its tracked repositories.
//
// The connection to remove is named by `connectionId`, and the provider that
// gets deleted is read from the stored row rather than taken from the request.
// This handler previously ignored its input entirely and unconditionally deleted
// both the GitHub and the GitLab connection plus every repository tracked under
// them, then reported success — so disconnecting a Bitbucket credential destroyed
// the workspace's GitHub integration.
//
// A missing or unknown connectionId is now a 400 or 404. It is never treated as
// success, because a silent 200 on an ignored parameter is how the old
// behaviour stayed invisible.
func (c *CodeManagementController) handleDeleteIntegration(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}

	if c.repo == nil {
		http.Error(w, `{"error":"integration repository unavailable"}`, http.StatusServiceUnavailable)
		return
	}

	connectionIDRaw := strings.TrimSpace(r.URL.Query().Get("connectionId"))
	if connectionIDRaw == "" {
		http.Error(w, `{"error":"connectionId is required"}`, http.StatusBadRequest)
		return
	}
	connectionID, err := uuid.Parse(connectionIDRaw)
	if err != nil {
		http.Error(w, `{"error":"invalid connectionId parameter"}`, http.StatusBadRequest)
		return
	}

	connection, err := c.repo.GetIntegrationConnectionByID(r.Context(), wsID, connectionID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			http.Error(w, `{"error":"integration connection not found"}`, http.StatusNotFound)
			return
		}
		http.Error(w, `{"error":"failed to resolve integration connection"}`, http.StatusInternalServerError)
		return
	}
	if connection == nil {
		http.Error(w, `{"error":"integration connection not found"}`, http.StatusNotFound)
		return
	}

	// Scope the delete to this connection's own provider.
	if err := c.repo.DeleteIntegrationConnection(r.Context(), wsID, connection.Provider); err != nil {
		http.Error(w, `{"error":"failed to delete integration connection"}`, http.StatusInternalServerError)
		return
	}
	if err := c.repo.UntrackAllRepositories(r.Context(), wsID, connection.Provider); err != nil {
		http.Error(w, `{"error":"integration removed but its repositories could not be untracked"}`, http.StatusInternalServerError)
		return
	}

	if auditErr := c.repo.InsertAuditLog(
		r.Context(), wsID, "", "", "", "code_management.integration_disconnect",
		"integration_connection", connection.ID.String(), nil,
	); auditErr != nil {
		// The disconnect already succeeded; record the gap rather than undoing it.
		slog.Warn("audit log write failed for integration disconnect", "connectionId", connection.ID, "error", auditErr)
	}

	if c.mailer != nil {
		ownerEmail, ownerName, orgName := resolveWorkspaceOwnerAndName(r.Context(), c.repo, wsID)
		actorEmail := actorEmailFromContext(r.Context())
		if ownerEmail == "" {
			ownerEmail = actorEmail
		}
		if ownerEmail != "" {
			_ = c.mailer.SendIntegrationDisconnectedEmail(r.Context(), ownerEmail, templates.IntegrationDisconnectedDetails{
				RecipientName: ownerName,
				OrgName:       orgName,
				Provider:      string(connection.Provider),
				ActorEmail:    actorEmail,
				Reason:        "Disconnected via workspace settings",
				ReconnectURL:  normalizeMailBaseURL(c.appBaseURL) + "/integrations",
			})
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"statusCode": http.StatusOK,
		"data": map[string]any{
			"success":  true,
			"provider": connection.Provider,
		},
	})
}

// handleGetPullRequests returns PRs for onboarding or repo inspection.
func (c *CodeManagementController) handleGetPullRequests(w http.ResponseWriter, r *http.Request) {
	wsID, _ := auth.WorkspaceFromContext(r.Context())
	numberFilter := strings.TrimSpace(r.URL.Query().Get("number"))
	titleFilter := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("title")))
	repoIDFilter := strings.TrimSpace(r.URL.Query().Get("repositoryId"))
	repoNameFilter := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("repositoryName")))
	if repoNameFilter == "" {
		repoNameFilter = strings.ToLower(strings.TrimSpace(r.URL.Query().Get("repository")))
	}
	stateFilter := normalizeGitHubPRState(r.URL.Query().Get("state"))
	glStateFilter := normalizeGitLabMRState(r.URL.Query().Get("state"))

	prs := make([]WebPullRequestItem, 0)

	// Fetch tracked repos from DB
	var trackedRepos []models.TrackedRepository
	if c.repo != nil && wsID != uuid.Nil {
		if trs, err := c.repo.ListTrackedRepositories(r.Context(), wsID); err == nil {
			trackedRepos = trs
		}
	}

	// Resolve GitHub token (GitHub App installation or stored OAuth/PAT)
	ghToken, ghIsApp := c.resolveGitHubToken(r.Context(), wsID)

	// Resolve GitLab token
	glToken := ""
	if c.repo != nil && wsID != uuid.Nil {
		if glConn, err := c.repo.GetIntegrationConnection(r.Context(), wsID, models.ProviderGitLab); err == nil && glConn.IsConnected && glConn.AccessTokenEnc != "" {
			glToken = glConn.AccessTokenEnc
		}
	}

	// 1. Fetch from tracked repositories if any exist (bounded parallelism)
	if len(trackedRepos) > 0 {
		var mu sync.Mutex
		var wg sync.WaitGroup
		sem := make(chan struct{}, 4)

		for _, tr := range trackedRepos {
			if repoIDFilter != "" && tr.ExternalID != repoIDFilter && tr.ID.String() != repoIDFilter {
				continue
			}
			if repoNameFilter != "" && !strings.Contains(strings.ToLower(tr.NamespacePath), repoNameFilter) {
				continue
			}

			tr := tr
			wg.Add(1)
			go func() {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()

				var fetched []WebPullRequestItem
				if tr.Provider == models.ProviderGitHub && ghToken != "" {
					fetched = c.fetchGitHubPullRequestsForRepoWithState(r.Context(), ghToken, tr.NamespacePath, tr.ExternalID, stateFilter)
				} else if tr.Provider == models.ProviderGitLab && glToken != "" {
					fetched = c.fetchGitLabMergeRequestsForProjectWithState(r.Context(), glToken, tr.NamespacePath, tr.ExternalID, glStateFilter)
				}
				if len(fetched) > 0 {
					mu.Lock()
					prs = append(prs, fetched...)
					mu.Unlock()
				}
			}()
		}
		wg.Wait()
	} else {
		// If no repos are tracked yet, fetch active PRs from connected repositories
		if ghToken != "" {
			ghPrs := c.fetchGitHubUserPullRequestsWithState(r.Context(), ghToken, ghIsApp, stateFilter)
			prs = append(prs, ghPrs...)
		}
		if glToken != "" {
			glPrs := c.fetchGitLabUserMergeRequestsWithState(r.Context(), glToken, glStateFilter)
			prs = append(prs, glPrs...)
		}
	}

	// Apply query filters
	filtered := make([]WebPullRequestItem, 0, len(prs))
	for _, p := range prs {
		if numberFilter != "" && fmt.Sprintf("%d", p.PullNumber) != numberFilter {
			continue
		}
		if titleFilter != "" && !strings.Contains(strings.ToLower(p.Title), titleFilter) {
			continue
		}
		if repoIDFilter != "" && p.Repository.ID != repoIDFilter {
			continue
		}
		if repoNameFilter != "" && !strings.Contains(strings.ToLower(p.Repository.Name), repoNameFilter) {
			continue
		}
		filtered = append(filtered, p)
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"data": filtered,
	})
}

func normalizeGitHubPRState(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "open":
		return "open"
	case "closed":
		return "closed"
	default:
		return "all"
	}
}

func normalizeGitLabMRState(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "open", "opened":
		return "opened"
	case "closed":
		return "closed"
	case "merged":
		return "merged"
	default:
		return "all"
	}
}

func safeOwnerRepoPath(fullName string) (string, string, bool) {
	parts := strings.Split(strings.TrimSpace(fullName), "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", false
	}
	if strings.ContainsAny(fullName, "?#@\\") || strings.Contains(fullName, "..") {
		return "", "", false
	}
	return parts[0], parts[1], true
}

func (c *CodeManagementController) fetchGitHubPullRequestsForRepo(ctx context.Context, token, repoFullName, repoID string) []WebPullRequestItem {
	return c.fetchGitHubPullRequestsForRepoWithState(ctx, token, repoFullName, repoID, "all")
}

func (c *CodeManagementController) fetchGitHubPullRequestsForRepoWithState(ctx context.Context, token, repoFullName, repoID, state string) []WebPullRequestItem {
	owner, repoName, ok := safeOwnerRepoPath(repoFullName)
	if !ok {
		return nil
	}
	q := url.Values{}
	q.Set("state", normalizeGitHubPRState(state))
	q.Set("per_page", "20")
	q.Set("sort", "updated")
	q.Set("direction", "desc")
	u := url.URL{
		Scheme:   "https",
		Host:     "api.github.com",
		Path:     "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(repoName) + "/pulls",
		RawQuery: q.Encode(),
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "ScanDrix-Platform")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil
	}

	var rawPulls []struct {
		ID        int64  `json:"id"`
		Number    int    `json:"number"`
		Title     string `json:"title"`
		State     string `json:"state"`
		HTMLURL   string `json:"html_url"`
		UpdatedAt string `json:"updated_at"`
		User      struct {
			Login string `json:"login"`
		} `json:"user"`
		Head struct {
			Ref string `json:"ref"`
		} `json:"head"`
		Base struct {
			Ref string `json:"ref"`
		} `json:"base"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&rawPulls); err != nil {
		return nil
	}

	items := make([]WebPullRequestItem, 0, len(rawPulls))
	for _, p := range rawPulls {
		items = append(items, WebPullRequestItem{
			ID:         fmt.Sprintf("%d", p.ID),
			PullNumber: p.Number,
			Repository: WebRepoRef{
				ID:   repoID,
				Name: repoFullName,
			},
			Title:          p.Title,
			State:          p.State,
			Author:         p.User.Login,
			SourceBranch:   p.Head.Ref,
			TargetBranch:   p.Base.Ref,
			URL:            p.HTMLURL,
			LastActivityAt: p.UpdatedAt,
		})
	}
	return items
}

func (c *CodeManagementController) fetchGitHubUserPullRequests(ctx context.Context, token string, isApp bool) []WebPullRequestItem {
	return c.fetchGitHubUserPullRequestsWithState(ctx, token, isApp, "all")
}

func (c *CodeManagementController) fetchGitHubUserPullRequestsWithState(ctx context.Context, token string, isApp bool, state string) []WebPullRequestItem {
	endpoint := "https://api.github.com/user/repos?per_page=10&sort=updated"
	if isApp {
		endpoint = "https://api.github.com/installation/repositories?per_page=10"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "ScanDrix-Platform")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil
	}

	type rawPRRepo struct {
		ID       int64  `json:"id"`
		FullName string `json:"full_name"`
	}
	var rawRepos []rawPRRepo
	if isApp {
		var envelope struct {
			Repositories []rawPRRepo `json:"repositories"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&envelope); err != nil {
			return nil
		}
		rawRepos = envelope.Repositories
	} else {
		if err := json.NewDecoder(resp.Body).Decode(&rawRepos); err != nil {
			return nil
		}
	}

	var allPRs []WebPullRequestItem
	for _, r := range rawRepos {
		prs := c.fetchGitHubPullRequestsForRepoWithState(ctx, token, r.FullName, fmt.Sprintf("%d", r.ID), state)
		allPRs = append(allPRs, prs...)
		if len(allPRs) >= 20 {
			break
		}
	}
	return allPRs
}

func (c *CodeManagementController) fetchGitLabMergeRequestsForProject(ctx context.Context, token, projectPath, projectID string) []WebPullRequestItem {
	return c.fetchGitLabMergeRequestsForProjectWithState(ctx, token, projectPath, projectID, "all")
}

func (c *CodeManagementController) fetchGitLabMergeRequestsForProjectWithState(ctx context.Context, token, projectPath, projectID, state string) []WebPullRequestItem {
	trimmedProject := strings.TrimSpace(projectID)
	if trimmedProject == "" || strings.ContainsAny(trimmedProject, "/?#@\\") || strings.Contains(trimmedProject, "..") {
		return nil
	}
	q := url.Values{}
	q.Set("state", normalizeGitLabMRState(state))
	q.Set("per_page", "20")
	u := url.URL{
		Scheme:   "https",
		Host:     "gitlab.com",
		Path:     "/api/v4/projects/" + url.PathEscape(trimmedProject) + "/merge_requests",
		RawQuery: q.Encode(),
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("PRIVATE-TOKEN", token)
	req.Header.Set("User-Agent", "ScanDrix-Platform")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil
	}

	var rawMRs []struct {
		ID           int64  `json:"id"`
		IID          int    `json:"iid"`
		Title        string `json:"title"`
		State        string `json:"state"`
		SourceBranch string `json:"source_branch"`
		TargetBranch string `json:"target_branch"`
		WebURL       string `json:"web_url"`
		UpdatedAt    string `json:"updated_at"`
		ProjectID    int64  `json:"project_id"`
		Author       struct {
			Username string `json:"username"`
		} `json:"author"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&rawMRs); err != nil {
		return nil
	}

	items := make([]WebPullRequestItem, 0, len(rawMRs))
	for _, m := range rawMRs {
		items = append(items, WebPullRequestItem{
			ID:         fmt.Sprintf("%d", m.ID),
			PullNumber: m.IID,
			Repository: WebRepoRef{
				ID:   projectID,
				Name: projectPath,
			},
			Title:          m.Title,
			State:          m.State,
			Author:         m.Author.Username,
			SourceBranch:   m.SourceBranch,
			TargetBranch:   m.TargetBranch,
			URL:            m.WebURL,
			LastActivityAt: m.UpdatedAt,
		})
	}
	return items
}

func (c *CodeManagementController) fetchGitLabUserMergeRequests(ctx context.Context, token string) []WebPullRequestItem {
	return c.fetchGitLabUserMergeRequestsWithState(ctx, token, "all")
}

func (c *CodeManagementController) fetchGitLabUserMergeRequestsWithState(ctx context.Context, token, state string) []WebPullRequestItem {
	q := url.Values{}
	q.Set("scope", "all")
	q.Set("state", normalizeGitLabMRState(state))
	q.Set("per_page", "20")
	u := url.URL{
		Scheme:   "https",
		Host:     "gitlab.com",
		Path:     "/api/v4/merge_requests",
		RawQuery: q.Encode(),
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("PRIVATE-TOKEN", token)
	req.Header.Set("User-Agent", "ScanDrix-Platform")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil
	}

	var rawMRs []struct {
		ID           int64  `json:"id"`
		IID          int    `json:"iid"`
		Title        string `json:"title"`
		State        string `json:"state"`
		SourceBranch string `json:"source_branch"`
		TargetBranch string `json:"target_branch"`
		WebURL       string `json:"web_url"`
		UpdatedAt    string `json:"updated_at"`
		ProjectID    int64  `json:"project_id"`
		Author       struct {
			Username string `json:"username"`
		} `json:"author"`
		References struct {
			Full string `json:"full"`
		} `json:"references"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&rawMRs); err != nil {
		return nil
	}

	items := make([]WebPullRequestItem, 0, len(rawMRs))
	for _, m := range rawMRs {
		name := m.References.Full
		if name == "" {
			name = fmt.Sprintf("project-%d", m.ProjectID)
		}
		items = append(items, WebPullRequestItem{
			ID:         fmt.Sprintf("%d", m.ID),
			PullNumber: m.IID,
			Repository: WebRepoRef{
				ID:   fmt.Sprintf("%d", m.ProjectID),
				Name: name,
			},
			Title:          m.Title,
			State:          m.State,
			Author:         m.Author.Username,
			SourceBranch:   m.SourceBranch,
			TargetBranch:   m.TargetBranch,
			URL:            m.WebURL,
			LastActivityAt: m.UpdatedAt,
		})
	}
	return items
}

// ============================================================================
// Real Provider Resolvers & Fetchers (GitHub & GitLab)
// ============================================================================

type rawGitHubRepo struct {
	ID            int64  `json:"id"`
	Name          string `json:"name"`
	FullName      string `json:"full_name"`
	DefaultBranch string `json:"default_branch"`
	HTMLURL       string `json:"html_url"`
	Language      string `json:"language"`
	Private       bool   `json:"private"`
	UpdatedAt     string `json:"updated_at"`
	Owner         struct {
		Login     string `json:"login"`
		AvatarURL string `json:"avatar_url"`
	} `json:"owner"`
}

func (c *CodeManagementController) fetchGitHubRepositories(ctx context.Context, token string, isApp bool, wsID uuid.UUID, tracked map[string]bool) []WebRepositoryItem {
	if token == "" {
		return []WebRepositoryItem{}
	}
	repos, _ := c.executeFetchGitHub(ctx, token, isApp, wsID, tracked)
	return repos
}

func (c *CodeManagementController) executeFetchGitHub(ctx context.Context, token string, isApp bool, wsID uuid.UUID, tracked map[string]bool) ([]WebRepositoryItem, int) {
	const maxPages = 10
	items := make([]WebRepositoryItem, 0)
	lastStatus := 0

	for page := 1; page <= maxPages; page++ {
		endpoint := fmt.Sprintf("https://api.github.com/user/repos?per_page=100&sort=updated&page=%d", page)
		if isApp {
			endpoint = fmt.Sprintf("https://api.github.com/installation/repositories?per_page=100&page=%d", page)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return items, lastStatus
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("User-Agent", "ScanDrix-Platform")

		resp, err := c.httpClient.Do(req)
		if err != nil {
			slog.Error("Failed fetching GitHub repositories", "error", err, "page", page)
			return items, lastStatus
		}
		lastStatus = resp.StatusCode
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			slog.Warn("GitHub repository API non-200", "status", resp.StatusCode, "page", page)
			return items, resp.StatusCode
		}

		var rawRepos []rawGitHubRepo
		totalCount := -1
		if isApp {
			var envelope struct {
				TotalCount   int             `json:"total_count"`
				Repositories []rawGitHubRepo `json:"repositories"`
			}
			err = json.NewDecoder(resp.Body).Decode(&envelope)
			rawRepos = envelope.Repositories
			totalCount = envelope.TotalCount
		} else {
			err = json.NewDecoder(resp.Body).Decode(&rawRepos)
		}
		resp.Body.Close()
		if err != nil {
			return items, lastStatus
		}

		for _, r := range rawRepos {
			defBranch := r.DefaultBranch
			if defBranch == "" {
				defBranch = "main"
			}
			lang := r.Language
			if lang == "" {
				lang = "Unknown"
			}
			vis := "public"
			if r.Private {
				vis = "private"
			}
			idStr := fmt.Sprintf("%d", r.ID)
			isSelected := tracked[r.FullName] || tracked[idStr]

			items = append(items, WebRepositoryItem{
				ID:               idStr,
				Provider:         "github",
				Name:             r.Name,
				FullName:         r.FullName,
				DefaultBranch:    defBranch,
				HTTPUrl:          r.HTMLURL,
				AvatarURL:        r.Owner.AvatarURL,
				Language:         lang,
				OrganizationName: r.Owner.Login,
				Visibility:       vis,
				WorkspaceID:      wsID.String(),
				Selected:         isSelected,
				LastActivityAt:   r.UpdatedAt,
			})
		}

		if len(rawRepos) < 100 || (totalCount >= 0 && len(items) >= totalCount) {
			break
		}
	}

	return items, http.StatusOK
}

func (c *CodeManagementController) fetchGitLabRepositories(ctx context.Context, token string, wsID uuid.UUID, tracked map[string]bool) []WebRepositoryItem {
	if token == "" {
		return []WebRepositoryItem{}
	}
	repos, _ := c.executeFetchGitLab(ctx, token, wsID, tracked)
	return repos
}

func (c *CodeManagementController) executeFetchGitLab(ctx context.Context, token string, wsID uuid.UUID, tracked map[string]bool) ([]WebRepositoryItem, int) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://gitlab.com/api/v4/projects?membership=true&per_page=100", nil)
	if err != nil {
		return []WebRepositoryItem{}, 0
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("PRIVATE-TOKEN", token)
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		slog.Error("Failed fetching GitLab projects", "error", err)
		return []WebRepositoryItem{}, 0
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return []WebRepositoryItem{}, resp.StatusCode
	}

	var rawProjects []struct {
		ID                int64  `json:"id"`
		Name              string `json:"name"`
		PathWithNamespace string `json:"path_with_namespace"`
		DefaultBranch     string `json:"default_branch"`
		WebURL            string `json:"web_url"`
		AvatarURL         string `json:"avatar_url"`
		Visibility        string `json:"visibility"`
		LastActivityAt    string `json:"last_activity_at"`
		Namespace         struct {
			Name string `json:"name"`
		} `json:"namespace"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&rawProjects); err != nil {
		return []WebRepositoryItem{}, resp.StatusCode
	}

	items := make([]WebRepositoryItem, 0, len(rawProjects))
	for _, p := range rawProjects {
		defBranch := p.DefaultBranch
		if defBranch == "" {
			defBranch = "main"
		}
		idStr := fmt.Sprintf("%d", p.ID)
		isSelected := tracked[p.PathWithNamespace] || tracked[idStr]

		items = append(items, WebRepositoryItem{
			ID:               idStr,
			Provider:         "gitlab",
			Name:             p.Name,
			FullName:         p.PathWithNamespace,
			DefaultBranch:    defBranch,
			HTTPUrl:          p.WebURL,
			AvatarURL:        p.AvatarURL,
			Language:         "Unknown",
			OrganizationName: p.Namespace.Name,
			Visibility:       p.Visibility,
			WorkspaceID:      wsID.String(),
			Selected:         isSelected,
			LastActivityAt:   p.LastActivityAt,
		})
	}
	return items, http.StatusOK
}

func (c *CodeManagementController) resolveGitHubIdentity(ctx context.Context, token string) (string, int) {
	acct, _, count := resolveSCMTokenIdentity(ctx, c.httpClient, models.ProviderGitHub, token)
	return acct, count
}

func (c *CodeManagementController) resolveGitLabIdentity(ctx context.Context, token string) (string, int) {
	acct, _, count := resolveSCMTokenIdentity(ctx, c.httpClient, models.ProviderGitLab, token)
	return acct, count
}

// ============================================================================
// Core / CLI Repository Endpoints
// ============================================================================

func (c *CodeManagementController) handleListRepositories(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}

	var repos []models.TrackedRepository
	if c.repo != nil {
		repos, err = c.repo.ListTrackedRepositories(r.Context(), wsID)
		if err != nil {
			http.Error(w, `{"error":"failed listing repositories"}`, http.StatusInternalServerError)
			return
		}
	}

	res := make([]dtos.RepositoryResponse, 0, len(repos))
	for _, repo := range repos {
		res = append(res, dtos.RepositoryResponse{
			ID:            repo.ID,
			WorkspaceID:   repo.WorkspaceID,
			Provider:      repo.Provider,
			ExternalID:    repo.ExternalID,
			NamespacePath: repo.NamespacePath,
			DefaultBranch: repo.DefaultBranch,
			IsActive:      repo.IsActive,
			CreatedAt:     repo.CreatedAt,
		})
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(res)
}

func (c *CodeManagementController) handleTrackRepository(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}

	profile, ok := auth.AccountProfileFromContext(r.Context())
	if ok && profile != nil && profile.Role == models.RoleViewer {
		http.Error(w, `{"error":"forbidden: viewers cannot track repositories"}`, http.StatusForbidden)
		return
	}

	var req dtos.TrackRepositoryRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.NamespacePath == "" {
		http.Error(w, `{"error":"namespace_path is required"}`, http.StatusBadRequest)
		return
	}

	if req.DefaultBranch == "" {
		req.DefaultBranch = "main"
	}
	if req.Provider == "" {
		req.Provider = models.ProviderGitHub
	}
	if req.ExternalID == "" {
		req.ExternalID = req.NamespacePath
	}

	if c.repo == nil {
		http.Error(w, `{"error":"database service unavailable"}`, http.StatusServiceUnavailable)
		return
	}

	repo, err := c.repo.TrackRepository(r.Context(), wsID, req.Provider, req.ExternalID, req.NamespacePath, req.DefaultBranch)
	if err != nil {
		if errors.Is(err, database.ErrRepositoryTrackedOtherWorkspace) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": err.Error(),
				"code":  "REPOSITORY_ALREADY_TRACKED",
			})
			return
		}
		http.Error(w, `{"error":"failed tracking repository"}`, http.StatusInternalServerError)
		return
	}

	actorID := ""
	actorEmail := ""
	if profile != nil {
		actorID = profile.ID.String()
		actorEmail = profile.Email
	}
	_ = c.repo.InsertAuditLog(r.Context(), wsID, actorID, actorEmail, r.RemoteAddr, "repository.track", "repository", req.NamespacePath, nil)

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(dtos.RepositoryResponse{
		ID:            repo.ID,
		WorkspaceID:   wsID,
		Provider:      repo.Provider,
		ExternalID:    repo.ExternalID,
		NamespacePath: repo.NamespacePath,
		DefaultBranch: repo.DefaultBranch,
		IsActive:      repo.IsActive,
		CreatedAt:     repo.CreatedAt,
	})
}

func (c *CodeManagementController) handleListBranches(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}

	repoIDStr := chi.URLParam(r, "id")
	repoID, err := uuid.Parse(repoIDStr)
	if err != nil {
		http.Error(w, `{"error":"invalid repository id"}`, http.StatusBadRequest)
		return
	}

	defaultBranch := "main"
	branches := []string{"main"}
	if c.repo != nil {
		if repos, err := c.repo.ListTrackedRepositories(r.Context(), wsID); err == nil {
			for _, tr := range repos {
				if tr.ID == repoID {
					if tr.DefaultBranch != "" {
						defaultBranch = tr.DefaultBranch
						branches = []string{tr.DefaultBranch}
					}
					break
				}
			}
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(dtos.BranchListResponse{
		DefaultBranch: defaultBranch,
		Branches:      branches,
	})
}

func (c *CodeManagementController) handleGetFileTree(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}

	repoIDStr := chi.URLParam(r, "id")
	repoID, err := uuid.Parse(repoIDStr)
	if err != nil {
		http.Error(w, `{"error":"invalid repository id"}`, http.StatusBadRequest)
		return
	}

	if c.repo != nil {
		repos, err := c.repo.ListTrackedRepositories(r.Context(), wsID)
		if err != nil {
			http.Error(w, `{"error":"failed querying repositories"}`, http.StatusInternalServerError)
			return
		}
		found := false
		for _, tr := range repos {
			if tr.ID == repoID {
				found = true
				break
			}
		}
		if !found {
			http.Error(w, `{"error":"forbidden: repository access denied"}`, http.StatusForbidden)
			return
		}
	}

	ref := r.URL.Query().Get("ref")
	if ref == "" {
		ref = "HEAD"
	}

	entries := []dtos.FileTreeEntry{}
	if c.repo != nil {
		if nodes, err := c.repo.GetASTNodesByRepository(r.Context(), wsID, repoID); err == nil && len(nodes) > 0 {
			seenPaths := make(map[string]bool)
			for _, node := range nodes {
				if node.FilePath != "" && !seenPaths[node.FilePath] {
					seenPaths[node.FilePath] = true
					entries = append(entries, dtos.FileTreeEntry{
						Path: node.FilePath,
						Type: "blob",
						Size: 0,
					})
				}
			}
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(dtos.FileTreeResponse{
		CommitSHA: ref,
		Entries:   entries,
	})
}
