package controllers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/api/dtos"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/pkg/models"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
)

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
				} else if tr.Provider == models.ProviderBitbucket || tr.Provider == models.ProviderAzure || tr.Provider == models.ProviderForgejo {
					fetched = c.fetchAdapterPullRequests(r.Context(), wsID, tr.Provider, tr.NamespacePath, tr.ExternalID, stateFilter)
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
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}

	var repos []models.TrackedRepository
	if c.repo != nil {
		repos, err = c.repo.ListTrackedRepositories(r.Context(), wsID)
		if err != nil {
			writeJSONError(w, r, http.StatusInternalServerError, "failed listing repositories", nil)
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
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}

	profile, ok := auth.AccountProfileFromContext(r.Context())
	if ok && profile != nil && profile.Role == models.RoleViewer {
		writeJSONError(w, r, http.StatusForbidden, "forbidden: viewers cannot track repositories", nil)
		return
	}

	var req dtos.TrackRepositoryRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.NamespacePath == "" {
		writeJSONError(w, r, http.StatusBadRequest, "namespace_path is required", nil)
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
		writeJSONError(w, r, http.StatusServiceUnavailable, "database service unavailable", nil)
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
		writeJSONError(w, r, http.StatusInternalServerError, "failed tracking repository", nil)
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
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}

	repoIDStr := chi.URLParam(r, "id")
	repoID, err := uuid.Parse(repoIDStr)
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid repository id", nil)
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
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}

	repoIDStr := chi.URLParam(r, "id")
	repoID, err := uuid.Parse(repoIDStr)
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid repository id", nil)
		return
	}

	if c.repo != nil {
		repos, err := c.repo.ListTrackedRepositories(r.Context(), wsID)
		if err != nil {
			writeJSONError(w, r, http.StatusInternalServerError, "failed querying repositories", nil)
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
			writeJSONError(w, r, http.StatusForbidden, "forbidden: repository access denied", nil)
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
