package github

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"github.com/scandrix/backend/internal/platform/domain/types"
	"github.com/scandrix/backend/pkg/models"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// -------------------------------------------------------------------------------------
// Users, Members & Organizations
// -------------------------------------------------------------------------------------

func (s *GitHubService) GetPullRequestAuthors(ctx context.Context, orgData types.OrganizationAndTeamData, determineBots bool) ([]types.PullRequestAuthor, error) {
	prs, err := s.GetPullRequests(ctx, orgData, nil, "all", "", "")
	if err != nil {
		return nil, err
	}

	authorMap := make(map[string]types.PullRequestAuthor)
	for _, pr := range prs {
		if _, exists := authorMap[pr.Author]; !exists {
			isBot := false
			if determineBots {
				isBot = strings.HasSuffix(strings.ToLower(pr.Author), "[bot]") || strings.Contains(strings.ToLower(pr.Author), "bot")
			}
			authorMap[pr.Author] = types.PullRequestAuthor{
				Username: pr.Author,
				IsBot:    isBot,
			}
		}
	}

	results := make([]types.PullRequestAuthor, 0, len(authorMap))
	for _, a := range authorMap {
		results = append(results, a)
	}

	return results, nil
}

func (s *GitHubService) GetListMembers(ctx context.Context, orgData types.OrganizationAndTeamData) ([]types.PullRequestAuthor, error) {
	token, err := s.resolveToken(ctx, orgData)
	if err != nil {
		return nil, err
	}

	owner := ""
	if orgData.IntegrationCredentials != nil {
		if org, ok := orgData.IntegrationCredentials["org"].(string); ok && org != "" {
			owner = org
		}
	}

	if owner == "" {
		return nil, errors.New("organization name required for listing members")
	}

	apiPath := fmt.Sprintf("/orgs/%s/members?per_page=100", owner)

	var members []struct {
		Login string `json:"login"`
		Type  string `json:"type"`
	}

	if err := s.executeRequest(ctx, token, http.MethodGet, apiPath, nil, &members); err != nil {
		return nil, err
	}

	results := make([]types.PullRequestAuthor, len(members))
	for i, m := range members {
		results[i] = types.PullRequestAuthor{
			Username: m.Login,
			IsBot:    m.Type == "Bot",
		}
	}

	return results, nil
}

func (s *GitHubService) GetUserByUsername(ctx context.Context, orgData types.OrganizationAndTeamData, username string) (*types.PullRequestUser, error) {
	token, err := s.resolveToken(ctx, orgData)
	if err != nil {
		return nil, err
	}

	apiPath := fmt.Sprintf("/users/%s", username)

	var u struct {
		ID        int64  `json:"id"`
		Login     string `json:"login"`
		Name      string `json:"name"`
		Email     string `json:"email"`
		AvatarURL string `json:"avatar_url"`
		Type      string `json:"type"`
	}

	if err := s.executeRequest(ctx, token, http.MethodGet, apiPath, nil, &u); err != nil {
		return nil, err
	}

	return &types.PullRequestUser{
		ID:        strconv.FormatInt(u.ID, 10),
		Username:  u.Login,
		Name:      u.Name,
		Email:     u.Email,
		AvatarURL: u.AvatarURL,
		IsBot:     u.Type == "Bot",
	}, nil
}

func (s *GitHubService) GetUsersByUsername(ctx context.Context, orgData types.OrganizationAndTeamData, usernames []string) (map[string]*types.PullRequestUser, error) {
	results := make(map[string]*types.PullRequestUser)
	for _, u := range usernames {
		user, err := s.GetUserByUsername(ctx, orgData, u)
		if err == nil && user != nil {
			results[u] = user
		}
	}
	return results, nil
}

func (s *GitHubService) GetUserByEmailOrName(ctx context.Context, orgData types.OrganizationAndTeamData, email, userName string) (*types.PullRequestUser, error) {
	if userName != "" {
		user, err := s.GetUserByUsername(ctx, orgData, userName)
		if err == nil && user != nil {
			return user, nil
		}
	}
	return nil, fmt.Errorf("user not found for email %q or name %q", email, userName)
}

func (s *GitHubService) GetUserByID(ctx context.Context, orgData types.OrganizationAndTeamData, userID string) (*types.PullRequestUser, error) {
	token, err := s.resolveToken(ctx, orgData)
	if err != nil {
		return nil, err
	}

	apiPath := fmt.Sprintf("/user/%s", userID)

	var u struct {
		ID        int64  `json:"id"`
		Login     string `json:"login"`
		Name      string `json:"name"`
		Email     string `json:"email"`
		AvatarURL string `json:"avatar_url"`
		Type      string `json:"type"`
	}

	if err := s.executeRequest(ctx, token, http.MethodGet, apiPath, nil, &u); err != nil {
		return nil, err
	}

	return &types.PullRequestUser{
		ID:        strconv.FormatInt(u.ID, 10),
		Username:  u.Login,
		Name:      u.Name,
		Email:     u.Email,
		AvatarURL: u.AvatarURL,
		IsBot:     u.Type == "Bot",
	}, nil
}

func (s *GitHubService) GetCurrentUser(ctx context.Context, orgData types.OrganizationAndTeamData) (*types.PullRequestUser, error) {
	token, err := s.resolveToken(ctx, orgData)
	if err != nil {
		return nil, err
	}

	apiPath := "/user"

	var u struct {
		ID        int64  `json:"id"`
		Login     string `json:"login"`
		Name      string `json:"name"`
		Email     string `json:"email"`
		AvatarURL string `json:"avatar_url"`
		Type      string `json:"type"`
	}

	if err := s.executeRequest(ctx, token, http.MethodGet, apiPath, nil, &u); err != nil {
		return nil, err
	}

	return &types.PullRequestUser{
		ID:        strconv.FormatInt(u.ID, 10),
		Username:  u.Login,
		Name:      u.Name,
		Email:     u.Email,
		AvatarURL: u.AvatarURL,
		IsBot:     u.Type == "Bot",
	}, nil
}

func (s *GitHubService) GetOrganizations(ctx context.Context, orgData types.OrganizationAndTeamData) ([]*types.Organization, error) {
	token, err := s.resolveToken(ctx, orgData)
	if err != nil {
		return nil, err
	}

	apiPath := "/user/orgs?per_page=100"

	var orgs []struct {
		ID    int64  `json:"id"`
		Login string `json:"login"`
	}

	if err := s.executeRequest(ctx, token, http.MethodGet, apiPath, nil, &orgs); err != nil {
		return nil, err
	}

	results := make([]*types.Organization, len(orgs))
	for i, o := range orgs {
		results[i] = &types.Organization{
			ID:   strconv.FormatInt(o.ID, 10),
			Name: o.Login,
		}
	}

	return results, nil
}

func (s *GitHubService) GetLanguageRepository(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor) (map[string]int, error) {
	token, err := s.resolveToken(ctx, orgData)
	if err != nil {
		return nil, err
	}

	owner, repoName, err := s.resolveOwnerRepo(orgData, repo)
	if err != nil {
		return nil, err
	}

	apiPath := fmt.Sprintf("/repos/%s/%s/languages", owner, repoName)
	languages := make(map[string]int)

	if err := s.executeRequest(ctx, token, http.MethodGet, apiPath, nil, &languages); err != nil {
		return nil, err
	}

	return languages, nil
}

// -------------------------------------------------------------------------------------
// Files Upload & Pull Request Creation
// -------------------------------------------------------------------------------------

func (s *GitHubService) CreatePullRequestWithFiles(ctx context.Context, orgData types.OrganizationAndTeamData, repo types.RepositoryDescriptor, sourceBranch, targetBranch, title, description, commitMessage string, author *types.GitActor, files []types.PullRequestFileChange) (*types.PullRequest, error) {
	token, err := s.resolveToken(ctx, orgData)
	if err != nil {
		return nil, err
	}

	owner, repoName, err := s.resolveOwnerRepo(orgData, &repo)
	if err != nil {
		return nil, err
	}

	if targetBranch == "" {
		targetBranch, _ = s.GetDefaultBranch(ctx, orgData, &repo)
	}

	// 1. Upload files to source branch
	ok, err := s.UploadFiles(ctx, orgData, repo, sourceBranch, targetBranch, commitMessage, author, files)
	if err != nil || !ok {
		return nil, fmt.Errorf("failed to upload files to branch %q: %w", sourceBranch, err)
	}

	// 2. Create Pull Request
	apiPath := fmt.Sprintf("/repos/%s/%s/pulls", owner, repoName)
	payload := map[string]any{
		"title": title,
		"body":  description,
		"head":  sourceBranch,
		"base":  targetBranch,
	}

	var pr struct {
		Number  int    `json:"number"`
		Title   string `json:"title"`
		Body    string `json:"body"`
		State   string `json:"state"`
		HTMLURL string `json:"html_url"`
		Head    struct {
			SHA string `json:"sha"`
			Ref string `json:"ref"`
		} `json:"head"`
		Base struct {
			SHA string `json:"sha"`
			Ref string `json:"ref"`
		} `json:"base"`
		CreatedAt time.Time `json:"created_at"`
	}

	if err := s.executeRequest(ctx, token, http.MethodPost, apiPath, payload, &pr); err != nil {
		return nil, err
	}

	return &types.PullRequest{
		Number:       pr.Number,
		PullNumber:   pr.Number,
		Title:        pr.Title,
		Body:         pr.Body,
		Description:  pr.Body,
		State:        pr.State,
		SourceBranch: pr.Head.Ref,
		TargetBranch: pr.Base.Ref,
		HeadSHA:      pr.Head.SHA,
		BaseSHA:      pr.Base.SHA,
		URL:          pr.HTMLURL,
		PRURL:        pr.HTMLURL,
		CreatedAt:    pr.CreatedAt.Format(time.RFC3339),
	}, nil
}

func (s *GitHubService) UploadFiles(ctx context.Context, orgData types.OrganizationAndTeamData, repo types.RepositoryDescriptor, branchName, baseBranch, message string, author *types.GitActor, files []types.PullRequestFileChange) (bool, error) {
	token, err := s.resolveToken(ctx, orgData)
	if err != nil {
		return false, err
	}

	owner, repoName, err := s.resolveOwnerRepo(orgData, &repo)
	if err != nil {
		return false, err
	}

	if baseBranch == "" {
		baseBranch, _ = s.GetDefaultBranch(ctx, orgData, &repo)
	}

	// 1. Get base branch SHA
	refPath := fmt.Sprintf("/repos/%s/%s/git/ref/heads/%s", owner, repoName, baseBranch)
	var refData struct {
		Object struct {
			SHA string `json:"sha"`
		} `json:"object"`
	}
	if err := s.executeRequest(ctx, token, http.MethodGet, refPath, nil, &refData); err != nil {
		return false, fmt.Errorf("failed to get base ref %s: %w", baseBranch, err)
	}
	baseSHA := refData.Object.SHA

	// 2. Create blobs
	type treeEntry struct {
		Path string `json:"path"`
		Mode string `json:"mode"`
		Type string `json:"type"`
		SHA  string `json:"sha"`
	}
	var treeEntries []treeEntry

	for _, f := range files {
		blobPath := fmt.Sprintf("/repos/%s/%s/git/blobs", owner, repoName)
		blobPayload := map[string]string{
			"content":  base64.StdEncoding.EncodeToString([]byte(f.Content)),
			"encoding": "base64",
		}
		var blobResp struct {
			SHA string `json:"sha"`
		}
		if err := s.executeRequest(ctx, token, http.MethodPost, blobPath, blobPayload, &blobResp); err != nil {
			return false, fmt.Errorf("failed to create blob for %s: %w", f.Path, err)
		}

		treeEntries = append(treeEntries, treeEntry{
			Path: strings.TrimPrefix(f.Path, "/"),
			Mode: "100644",
			Type: "blob",
			SHA:  blobResp.SHA,
		})
	}

	// 3. Create tree
	treePath := fmt.Sprintf("/repos/%s/%s/git/trees", owner, repoName)
	treePayload := map[string]any{
		"base_tree": baseSHA,
		"tree":      treeEntries,
	}
	var newTreeResp struct {
		SHA string `json:"sha"`
	}
	if err := s.executeRequest(ctx, token, http.MethodPost, treePath, treePayload, &newTreeResp); err != nil {
		return false, fmt.Errorf("failed to create git tree: %w", err)
	}

	// 4. Create commit
	commitPath := fmt.Sprintf("/repos/%s/%s/git/commits", owner, repoName)
	commitPayload := map[string]any{
		"message": message,
		"tree":    newTreeResp.SHA,
		"parents": []string{baseSHA},
	}
	var newCommitResp struct {
		SHA string `json:"sha"`
	}
	if err := s.executeRequest(ctx, token, http.MethodPost, commitPath, commitPayload, &newCommitResp); err != nil {
		return false, fmt.Errorf("failed to create commit: %w", err)
	}

	// 5. Create or update branch reference
	branchRefPath := fmt.Sprintf("/repos/%s/%s/git/refs/heads/%s", owner, repoName, branchName)
	updatePayload := map[string]any{
		"sha":   newCommitResp.SHA,
		"force": true,
	}
	if err := s.executeRequest(ctx, token, http.MethodPatch, branchRefPath, updatePayload, nil); err != nil {
		// Try creating the ref if it doesn't exist
		createRefPath := fmt.Sprintf("/repos/%s/%s/git/refs", owner, repoName)
		createPayload := map[string]any{
			"ref": "refs/heads/" + branchName,
			"sha": newCommitResp.SHA,
		}
		if err2 := s.executeRequest(ctx, token, http.MethodPost, createRefPath, createPayload, nil); err2 != nil {
			return false, fmt.Errorf("failed to create branch ref %s: %w", branchName, err2)
		}
	}

	return true, nil
}

// -------------------------------------------------------------------------------------
// Verification, Clone Params & Webhooks
// -------------------------------------------------------------------------------------

func (s *GitHubService) VerifyConnection(ctx context.Context, orgData types.OrganizationAndTeamData) (*types.CodeManagementConnectionStatus, error) {
	token, err := s.resolveToken(ctx, orgData)
	if err != nil {
		return &types.CodeManagementConnectionStatus{
			IsConnected: false,
			Message:     err.Error(),
		}, nil
	}

	var u struct {
		Login string `json:"login"`
	}
	if err := s.executeRequest(ctx, token, http.MethodGet, "/user", nil, &u); err != nil {
		return &types.CodeManagementConnectionStatus{
			IsConnected: false,
			Message:     err.Error(),
		}, nil
	}

	return &types.CodeManagementConnectionStatus{
		IsConnected: true,
		Message:     fmt.Sprintf("Authenticated as %s", u.Login),
	}, nil
}

func (s *GitHubService) GetAuthenticationOAuthToken(ctx context.Context, orgData types.OrganizationAndTeamData) (string, error) {
	return s.resolveToken(ctx, orgData)
}

func (s *GitHubService) GetCloneParams(ctx context.Context, orgData types.OrganizationAndTeamData, repo types.RepositoryDescriptor) (*types.GitCloneParams, error) {
	token, err := s.resolveToken(ctx, orgData)
	if err != nil {
		return nil, err
	}

	owner, repoName, err := s.resolveOwnerRepo(orgData, &repo)
	if err != nil {
		return nil, err
	}

	cleanHost := strings.TrimPrefix(s.baseURL, "https://")
	cleanHost = strings.TrimPrefix(cleanHost, "http://")
	if cleanHost == "api.github.com" {
		cleanHost = "github.com"
	}

	authenticatedURL := fmt.Sprintf("https://x-access-token:%s@%s/%s/%s.git", token, cleanHost, owner, repoName)

	return &types.GitCloneParams{
		URL:      authenticatedURL,
		Token:    token,
		Username: "x-access-token",
	}, nil
}

func (s *GitHubService) DeleteWebhook(ctx context.Context, orgData types.OrganizationAndTeamData) error {
	token, err := s.resolveToken(ctx, orgData)
	if err != nil {
		return err
	}

	owner := ""
	if orgData.IntegrationCredentials != nil {
		if org, ok := orgData.IntegrationCredentials["org"].(string); ok {
			owner = org
		}
	}

	if owner == "" {
		return errors.New("organization required for webhook deletion")
	}

	apiPath := fmt.Sprintf("/orgs/%s/hooks", owner)

	var hooks []struct {
		ID     int64 `json:"id"`
		Config struct {
			URL string `json:"url"`
		} `json:"config"`
	}

	if err := s.executeRequest(ctx, token, http.MethodGet, apiPath, nil, &hooks); err != nil {
		return err
	}

	for _, h := range hooks {
		if strings.Contains(h.Config.URL, "scandrix") {
			delPath := fmt.Sprintf("/orgs/%s/hooks/%d", owner, h.ID)
			_ = s.executeRequest(ctx, token, http.MethodDelete, delPath, nil, nil)
		}
	}

	return nil
}

func (s *GitHubService) IsWebhookActive(ctx context.Context, orgData types.OrganizationAndTeamData, repositoryID string) (bool, error) {
	token, err := s.resolveToken(ctx, orgData)
	if err != nil {
		return false, err
	}

	apiPath := fmt.Sprintf("/repos/%s/hooks", repositoryID)

	var hooks []struct {
		Active bool `json:"active"`
		Config struct {
			URL string `json:"url"`
		} `json:"config"`
	}

	if err := s.executeRequest(ctx, token, http.MethodGet, apiPath, nil, &hooks); err != nil {
		return false, err
	}

	for _, h := range hooks {
		if strings.Contains(h.Config.URL, "scandrix") && h.Active {
			return true, nil
		}
	}

	return false, nil
}

// -------------------------------------------------------------------------------------
// Issues API
// -------------------------------------------------------------------------------------

func (s *GitHubService) SupportsIssues(ctx context.Context, orgData types.OrganizationAndTeamData) (bool, error) {
	return true, nil
}

func (s *GitHubService) ListIssues(ctx context.Context, params types.ListIssuesParams) ([]types.CodeManagementIssue, error) {
	token, err := s.resolveToken(ctx, params.OrganizationAndTeamData)
	if err != nil {
		return nil, err
	}

	state := "open"
	if params.Filters != nil && params.Filters.State != "" {
		state = params.Filters.State
	}

	owner := params.Repository.Owner
	repoName := params.Repository.Name
	if owner == "" {
		owner, repoName, _ = s.resolveOwnerRepo(params.OrganizationAndTeamData, nil)
	}

	apiPath := fmt.Sprintf("/repos/%s/%s/issues?state=%s&per_page=100", owner, repoName, state)

	var rawIssues []struct {
		Number      int       `json:"number"`
		Title       string    `json:"title"`
		Body        string    `json:"body"`
		State       string    `json:"state"`
		CreatedAt   time.Time `json:"created_at"`
		UpdatedAt   time.Time `json:"updated_at"`
		HTMLURL     string    `json:"html_url"`
		PullRequest *struct {
			URL string `json:"url"`
		} `json:"pull_request"`
	}

	if err := s.executeRequest(ctx, token, http.MethodGet, apiPath, nil, &rawIssues); err != nil {
		return nil, err
	}

	results := make([]types.CodeManagementIssue, 0, len(rawIssues))
	for _, issue := range rawIssues {
		if issue.PullRequest != nil {
			continue // Skip pull requests returned as issues
		}
		bodyStr := issue.Body
		results = append(results, types.CodeManagementIssue{
			Number:      issue.Number,
			Title:       issue.Title,
			Body:        &bodyStr,
			Description: issue.Body,
			State:       issue.State,
			URL:         issue.HTMLURL,
			CreatedAt:   issue.CreatedAt.Format(time.RFC3339),
			UpdatedAt:   issue.UpdatedAt.Format(time.RFC3339),
			Platform:    models.ProviderGitHub,
		})
	}

	return results, nil
}

func (s *GitHubService) GetIssue(ctx context.Context, params types.GetIssueParams) (*types.CodeManagementIssue, error) {
	token, err := s.resolveToken(ctx, params.OrganizationAndTeamData)
	if err != nil {
		return nil, err
	}

	owner := params.Repository.Owner
	repoName := params.Repository.Name
	if owner == "" {
		owner, repoName, _ = s.resolveOwnerRepo(params.OrganizationAndTeamData, nil)
	}

	apiPath := fmt.Sprintf("/repos/%s/%s/issues/%d", owner, repoName, params.IssueNumber)

	var issue struct {
		Number    int       `json:"number"`
		Title     string    `json:"title"`
		Body      string    `json:"body"`
		State     string    `json:"state"`
		CreatedAt time.Time `json:"created_at"`
		UpdatedAt time.Time `json:"updated_at"`
		HTMLURL   string    `json:"html_url"`
	}

	if err := s.executeRequest(ctx, token, http.MethodGet, apiPath, nil, &issue); err != nil {
		return nil, err
	}

	bodyStr := issue.Body
	return &types.CodeManagementIssue{
		Number:      issue.Number,
		Title:       issue.Title,
		Body:        &bodyStr,
		Description: issue.Body,
		State:       issue.State,
		URL:         issue.HTMLURL,
		CreatedAt:   issue.CreatedAt.Format(time.RFC3339),
		UpdatedAt:   issue.UpdatedAt.Format(time.RFC3339),
		Platform:    models.ProviderGitHub,
	}, nil
}
