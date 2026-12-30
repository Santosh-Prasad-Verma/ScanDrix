package controllers

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/auth/oauth"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/notifications/templates"
	platformgithub "github.com/scandrix/backend/internal/platform/github"
	"github.com/scandrix/backend/pkg/models"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// handleListOrgRepositories returns all real repositories available to the connected SCM account (GitHub/GitLab).
func (c *CodeManagementController) handleListOrgRepositories(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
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
	if normPlat, ok := normalizeSCMProvider(platform); ok {
		platform = string(normPlat)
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
	for _, adapterProv := range []models.SCMProvider{models.ProviderBitbucket, models.ProviderAzure, models.ProviderForgejo} {
		if platform != string(adapterProv) && platform != "" {
			continue
		}
		provRepos, status := c.fetchAdapterRepositories(r.Context(), wsID, adapterProv, trackedMap)
		repos = append(repos, provRepos...)
		if status == http.StatusUnauthorized || status == http.StatusForbidden {
			authFailureCount++
			if authFailureMsg == "" {
				authFailureMsg = fmt.Sprintf("%s credentials were rejected. Please reconnect your integration.", adapterProv)
			}
		} else if syncRequested && status == http.StatusOK && c.repo != nil && len(provRepos) > 0 {
			if pu, ok := c.repo.(providerUpdater); ok {
				_ = pu.UpdateProviderIntegrationRepoCount(r.Context(), wsID, adapterProv, len(provRepos))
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
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}

	var repos []map[string]any
	if c.repo != nil {
		tracked, err := c.repo.ListTrackedRepositories(r.Context(), wsID)
		if err != nil {
			// Swallowing this returned an empty list, which the dashboard read as
			// "this workspace tracks no repositories" -- a wrong answer presented
			// as a real one.
			writeJSONError(w, r, http.StatusInternalServerError, "failed to list tracked repositories", nil)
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
	type repositoryUntracker interface {
		UntrackRepository(ctx context.Context, wsID, repoID uuid.UUID) error
	}

	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}

	var req struct {
		Repositories []WebRepositoryItem `json:"repositories"`
		TeamID       string              `json:"teamId"`
		Type         string              `json:"type"` // "replace" | "append"
		ConnectionID string              `json:"connectionId"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid request payload", nil)
		return
	}

	if c.repo == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "database service unavailable", nil)
		return
	}

	resolveProvider := func(repo WebRepositoryItem) models.SCMProvider {
		switch strings.ToLower(strings.TrimSpace(repo.Provider)) {
		case "gitlab":
			return models.ProviderGitLab
		case "bitbucket":
			return models.ProviderBitbucket
		case "azure", "azure_repos", "azure_devops":
			return models.SCMProviderAzureDevOps
		case "forgejo", "gitea":
			return models.ProviderForgejo
		case "github":
			return models.ProviderGitHub
		default:
			if strings.Contains(strings.ToLower(repo.HTTPUrl), "gitlab.com") {
				return models.ProviderGitLab
			}
			return models.ProviderGitHub
		}
	}

	savedCount := 0
	var conflictMsgs []string
	var savedGitHubRepos []string
	keptExtKeys := make(map[string]struct{}, len(req.Repositories))
	keptPathKeys := make(map[string]struct{}, len(req.Repositories))
	savedIDs := make(map[uuid.UUID]struct{}, len(req.Repositories))
	replaceProviders := make(map[models.SCMProvider]struct{})

	if connRaw := strings.TrimSpace(req.ConnectionID); connRaw != "" {
		if connID, parseErr := uuid.Parse(connRaw); parseErr == nil && connID != uuid.Nil {
			if conn, cErr := c.repo.GetIntegrationConnectionByID(r.Context(), wsID, connID); cErr == nil && conn != nil && conn.Provider != "" {
				replaceProviders[conn.Provider] = struct{}{}
			}
		}
	}

	for _, repo := range req.Repositories {
		fullName := strings.TrimSpace(repo.FullName)
		if fullName == "" {
			continue
		}
		defBranch := repo.DefaultBranch
		if defBranch == "" {
			defBranch = "main"
		}
		extID := strings.TrimSpace(repo.ID)
		if extID == "" {
			extID = fullName
		}
		provider := resolveProvider(repo)
		if len(replaceProviders) == 0 || strings.TrimSpace(req.ConnectionID) == "" {
			replaceProviders[provider] = struct{}{}
		}
		keptExtKeys[string(provider)+"|"+extID] = struct{}{}
		keptPathKeys[string(provider)+"|"+strings.ToLower(fullName)] = struct{}{}

		saved, err := c.repo.TrackRepository(r.Context(), wsID, provider, extID, fullName, defBranch)
		if err == nil {
			savedCount++
			if saved != nil && saved.ID != uuid.Nil {
				savedIDs[saved.ID] = struct{}{}
			}
			if provider == models.ProviderGitHub {
				savedGitHubRepos = append(savedGitHubRepos, fullName)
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

	// Honor type: "replace" by untracking active repositories omitted from the submitted list.
	// Guard against wiping existing repositories when every submitted item failed to save.
	removedCount := 0
	if strings.EqualFold(strings.TrimSpace(req.Type), "replace") && (len(req.Repositories) == 0 || savedCount > 0) {
		if untracker, ok := c.repo.(repositoryUntracker); ok {
			existing, listErr := c.repo.ListTrackedRepositories(r.Context(), wsID)
			if listErr == nil {
				seenKeptPath := make(map[string]struct{}, len(keptPathKeys))
				for _, tr := range existing {
					if !tr.IsActive {
						continue
					}
					if len(replaceProviders) > 0 {
						if _, matchProvider := replaceProviders[tr.Provider]; !matchProvider {
							continue
						}
					}
					extKey := string(tr.Provider) + "|" + strings.TrimSpace(tr.ExternalID)
					pathKey := string(tr.Provider) + "|" + strings.ToLower(strings.TrimSpace(tr.NamespacePath))
					_, matchExt := keptExtKeys[extKey]
					_, matchPath := keptPathKeys[pathKey]
					keep := matchExt || matchPath
					if keep {
						// If duplicate active rows exist for the same repo path, keep only the canonical saved ID (or first seen).
						if len(savedIDs) > 0 {
							if _, isSaved := savedIDs[tr.ID]; !isSaved {
								if _, alreadyKept := seenKeptPath[pathKey]; alreadyKept {
									keep = false
								}
							}
						} else if _, alreadyKept := seenKeptPath[pathKey]; alreadyKept {
							keep = false
						}
					}
					if keep {
						seenKeptPath[pathKey] = struct{}{}
						continue
					}
					if uErr := untracker.UntrackRepository(r.Context(), wsID, tr.ID); uErr == nil {
						removedCount++
					}
				}
			}
		}
	}

	// Update integration connection repository count
	_ = c.repo.UpdateIntegrationRepoCount(r.Context(), wsID, savedCount)

	webhooksSummary := c.ensureGitHubPATRepoWebhooks(r.Context(), wsID, savedGitHubRepos)

	dataPayload := map[string]any{
		"success": true,
		"count":   savedCount,
		"removed": removedCount,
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
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}

	var req struct {
		Code                    string `json:"code"`
		IntegrationType         string `json:"integrationType"` // "GITHUB" | "GITLAB" | "BITBUCKET" | "AZURE_REPOS" | "FORGEJO"
		Token                   string `json:"token"`
		Host                    string `json:"host"`
		AuthMode                string `json:"authMode"`
		Username                string `json:"username"`
		Email                   string `json:"email"`
		OrgName                 string `json:"orgName"`
		OrganizationAndTeamData struct {
			OrganizationID string `json:"organizationId"`
			TeamID         string `json:"teamId"`
		} `json:"organizationAndTeamData"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid request payload", nil)
		return
	}

	provider, ok := normalizeSCMProvider(req.IntegrationType)
	if !ok {
		if strings.TrimSpace(req.IntegrationType) == "" {
			provider = models.ProviderGitHub
		} else {
			writeJSONError(w, r, http.StatusBadRequest, "unsupported integrationType", nil)
			return
		}
	}

	token := req.Token
	usingPAT := strings.TrimSpace(token) != ""
	if token == "" && req.Code != "" {
		if strings.HasPrefix(req.Code, "gho_") || strings.HasPrefix(req.Code, "glpat-") {
			token = req.Code
			usingPAT = strings.HasPrefix(req.Code, "glpat-")
		} else if c.oauthService != nil {
			oauthProv := oauth.ProviderGitHub
			if provider == models.ProviderGitLab {
				oauthProv = oauth.ProviderGitLab
			} else if provider == models.ProviderBitbucket {
				oauthProv = oauth.ProviderBitbucket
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
		writeJSONError(w, r, http.StatusBadRequest, "authorization token or code is required", nil)
		return
	}

	var accountName, externalAccountID string
	repoCount := 0
	var resolved *scmResolvedIdentity
	if usingPAT {
		var fail *scmConnectFailure
		resolved, fail = validateAndResolveSCM(
			r.Context(),
			c.httpClient,
			c.scmValidation,
			c.tokenValidator,
			provider,
			req.Host,
			req.OrgName,
			req.Username,
			token,
			"",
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
		accountName = resolved.AccountName
		externalAccountID = resolved.ExternalAccountID
		repoCount = resolved.RepoCount
	} else {
		// Query real user info from provider for OAuth-exchanged tokens
		accountName, externalAccountID, repoCount = resolveSCMTokenIdentity(r.Context(), c.httpClient, provider, token)
	}

	if accountName == "" {
		accountName = strings.TrimSpace(req.OrgName)
	}
	if accountName == "" {
		writeJSONError(w, r, http.StatusUnauthorized, "unable to verify provider account with supplied credentials", nil)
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
			writeJSONError(w, r, http.StatusInternalServerError, "failed saving integration connection", nil)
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
		if resolved != nil {
			saveWorkspaceSCMMetadata(r.Context(), c.repo, wsID, provider, resolved.Meta)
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
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}

	if c.repo == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "integration repository unavailable", nil)
		return
	}

	connectionIDRaw := strings.TrimSpace(r.URL.Query().Get("connectionId"))
	if connectionIDRaw == "" {
		writeJSONError(w, r, http.StatusBadRequest, "connectionId is required", nil)
		return
	}
	connectionID, err := uuid.Parse(connectionIDRaw)
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid connectionId parameter", nil)
		return
	}

	connection, err := c.repo.GetIntegrationConnectionByID(r.Context(), wsID, connectionID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeJSONError(w, r, http.StatusNotFound, "integration connection not found", nil)
			return
		}
		writeJSONError(w, r, http.StatusInternalServerError, "failed to resolve integration connection", nil)
		return
	}
	if connection == nil {
		writeJSONError(w, r, http.StatusNotFound, "integration connection not found", nil)
		return
	}

	// Scope the delete to this connection's own provider.
	if err := c.repo.DeleteIntegrationConnection(r.Context(), wsID, connection.Provider); err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed to delete integration connection", nil)
		return
	}
	if err := c.repo.UntrackAllRepositories(r.Context(), wsID, connection.Provider); err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "integration removed but its repositories could not be untracked", nil)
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
