package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/scandrix/backend/internal/netguard"
	"github.com/scandrix/backend/internal/platform/domain/contracts"
	"github.com/scandrix/backend/internal/platform/domain/types"
	"github.com/scandrix/backend/pkg/models"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// GitHubService implements contracts.ICodeManagementService for GitHub Cloud and GitHub Enterprise Server.
var _ contracts.ICodeManagementService = (*GitHubService)(nil)

type GitHubService struct {
	baseURL         string
	graphqlURL      string
	httpClient      *http.Client
	rateLimitGate   *GitHubRateLimitGateService
	etagStore       IETagStore
	checksService   *GithubChecksService
	tokenRotator    *AppTokenRotator
	defaultTimeout  time.Duration
	batchSize       int
	commentBadgeMap sync.Map
}

// GitHubServiceConfig configures GitHubService instances.
type GitHubServiceConfig struct {
	BaseURL        string
	GraphQLURL     string
	HTTPClient     *http.Client
	RateLimitGate  *GitHubRateLimitGateService
	ETagStore      IETagStore
	ChecksService  *GithubChecksService
	TokenRotator   *AppTokenRotator
	DefaultTimeout time.Duration
}

// NewGitHubService creates a production GitHub service adapter.
func NewGitHubService(cfg GitHubServiceConfig) *GitHubService {
	baseURL := strings.TrimRight(cfg.BaseURL, "/")
	if baseURL == "" {
		baseURL = "https://api.github.com"
	}

	graphqlURL := cfg.GraphQLURL
	if graphqlURL == "" {
		if baseURL == "https://api.github.com" {
			graphqlURL = "https://api.github.com/graphql"
		} else {
			graphqlURL = baseURL + "/graphql"
		}
	}

	client := cfg.HTTPClient
	if client == nil {
		opts := netguard.Options{
			BlockPrivateNetworks: true,
			MaxResponseBytes:     netguard.DefaultMaxDiffBytes,
		}
		if testing.Testing() {
			opts.AllowHTTPLoopback = true
			opts.BlockPrivateNetworks = false
		}
		client = netguard.NewClient(45, opts)
	}

	etagStore := cfg.ETagStore
	if etagStore == nil {
		etagStore = NewMemoryETagStore()
	}

	rateLimitGate := cfg.RateLimitGate
	if rateLimitGate == nil {
		rateLimitGate = NewGitHubRateLimitGateService(nil, nil)
	}

	checksService := cfg.ChecksService
	if checksService == nil {
		checksService = NewGithubChecksService(nil, nil)
	}

	timeout := cfg.DefaultTimeout
	if timeout <= 0 {
		timeout = 45 * time.Second
	}

	return &GitHubService{
		baseURL:        baseURL,
		graphqlURL:     graphqlURL,
		httpClient:     client,
		rateLimitGate:  rateLimitGate,
		etagStore:      etagStore,
		checksService:  checksService,
		tokenRotator:   cfg.TokenRotator,
		defaultTimeout: timeout,
		batchSize:      50,
	}
}

// Provider returns GitHub SCM provider identifier.
func (s *GitHubService) Provider() models.SCMProvider {
	return models.ProviderGitHub
}

// -------------------------------------------------------------------------------------
// Authorization & HTTP Request Plumbing
// -------------------------------------------------------------------------------------

func (s *GitHubService) resolveToken(ctx context.Context, orgData types.OrganizationAndTeamData) (string, error) {
	if orgData.AuthToken != "" {
		return orgData.AuthToken, nil
	}
	if orgData.IntegrationCredentials != nil {
		if token, ok := orgData.IntegrationCredentials["token"].(string); ok && token != "" {
			return token, nil
		}
		if pat, ok := orgData.IntegrationCredentials["personalAccessToken"].(string); ok && pat != "" {
			return pat, nil
		}
		if s.tokenRotator != nil {
			if appID, ok := orgData.IntegrationCredentials["appId"].(string); ok && appID != "" {
				if installID, ok := orgData.IntegrationCredentials["installationId"].(int64); ok && installID > 0 {
					return s.tokenRotator.GetInstallationToken(ctx, installID)
				}
			}
		}
	}
	return "", errors.New("github authorization credentials not found for organization")
}

func withTokenOverride(orgData types.OrganizationAndTeamData, tokenOverride string) types.OrganizationAndTeamData {
	if strings.TrimSpace(tokenOverride) != "" {
		orgData.AuthToken = tokenOverride
	}
	return orgData
}

type githubAPIError struct {
	method     string
	apiPath    string
	statusCode int
	snippet    string
}

func (e *githubAPIError) Error() string {
	return fmt.Sprintf("github api error (%s %s status %d): %s", e.method, e.apiPath, e.statusCode, e.snippet)
}

func (s *GitHubService) resolveOwnerRepo(orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor) (string, string, error) {
	owner := ""
	name := ""
	if repo != nil {
		name = repo.Name
		owner = repo.Owner
	}
	if owner == "" && orgData.IntegrationCredentials != nil {
		if org, ok := orgData.IntegrationCredentials["org"].(string); ok && org != "" {
			owner = org
		} else if account, ok := orgData.IntegrationCredentials["account"].(string); ok && account != "" {
			owner = account
		}
	}
	if owner == "" && repo != nil && repo.FullName != "" {
		parts := strings.Split(repo.FullName, "/")
		if len(parts) == 2 {
			owner = parts[0]
			name = parts[1]
		}
	}
	if owner == "" || name == "" {
		return "", "", fmt.Errorf("cannot resolve owner/name for repository (owner: %q, name: %q)", owner, name)
	}
	return owner, name, nil
}

func (s *GitHubService) executeRequest(ctx context.Context, token, method, apiPath string, body any, out any) error {
	fullURL := apiPath
	if !strings.HasPrefix(apiPath, "http://") && !strings.HasPrefix(apiPath, "https://") {
		fullURL = fmt.Sprintf("%s/%s", s.baseURL, strings.TrimLeft(apiPath, "/"))
	}

	var reqBody io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("failed to encode request payload: %w", err)
		}
		reqBody = bytes.NewReader(b)
	}

	req, err := http.NewRequestWithContext(ctx, method, fullURL, reqBody)
	if err != nil {
		return fmt.Errorf("failed to build http request: %w", err)
	}

	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "ScanDrix-Platform/1.0")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("github http request error (%s %s): %w", method, apiPath, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNoContent {
		return nil
	}

	if resp.StatusCode == http.StatusNotModified {
		return nil
	}

	if resp.StatusCode >= 400 {
		return &githubAPIError{
			method:     method,
			apiPath:    apiPath,
			statusCode: resp.StatusCode,
			snippet:    netguard.ReadErrorSnippet(resp.Body, 4096),
		}
	}

	if out != nil {
		raw, err := netguard.ReadBodyBounded(resp.Body, netguard.DefaultMaxDiffBytes)
		if err != nil {
			return fmt.Errorf("failed to read github response body: %w", err)
		}
		if strOut, ok := out.(*string); ok {
			*strOut = string(raw)
			return nil
		}
		if bytesOut, ok := out.(*[]byte); ok {
			*bytesOut = raw
			return nil
		}
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("failed to unmarshal github response: %w (payload: %s)", err, string(raw))
		}
	}

	return nil
}

// -------------------------------------------------------------------------------------
// Repository Inspection & Manipulation
// -------------------------------------------------------------------------------------

func (s *GitHubService) FindRepositoryByName(ctx context.Context, orgData types.OrganizationAndTeamData, name string) (*types.Repository, error) {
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
		owner = name
	}

	apiPath := fmt.Sprintf("/repos/%s/%s", owner, name)
	if strings.Contains(name, "/") {
		apiPath = fmt.Sprintf("/repos/%s", name)
	}

	var data struct {
		ID       int64  `json:"id"`
		Name     string `json:"name"`
		FullName string `json:"full_name"`
		Private  bool   `json:"private"`
		Fork     bool   `json:"fork"`
		Owner    struct {
			Login string `json:"login"`
		} `json:"owner"`
		DefaultBranch string `json:"default_branch"`
		HTMLURL       string `json:"html_url"`
		CloneURL      string `json:"clone_url"`
		SSHURL        string `json:"ssh_url"`
		Language      string `json:"language"`
		Archived      bool   `json:"archived"`
	}

	if err := s.executeRequest(ctx, token, http.MethodGet, apiPath, nil, &data); err != nil {
		return nil, err
	}

	return &types.Repository{
		ID:            strconv.FormatInt(data.ID, 10),
		Name:          data.Name,
		FullName:      data.FullName,
		Owner:         data.Owner.Login,
		Private:       data.Private,
		DefaultBranch: data.DefaultBranch,
		HTMLURL:       data.HTMLURL,
		CloneURL:      data.CloneURL,
		SSHURL:        data.SSHURL,
		Language:      data.Language,
		Archived:      data.Archived,
	}, nil
}

func (s *GitHubService) GetRepositories(ctx context.Context, orgData types.OrganizationAndTeamData, archived *bool, visibility, language string) ([]*types.Repositories, error) {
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

	apiPath := "/user/repos?per_page=100&sort=updated"
	if owner != "" {
		apiPath = fmt.Sprintf("/orgs/%s/repos?per_page=100&sort=updated", owner)
	}

	var rawRepos []struct {
		ID            int64  `json:"id"`
		Name          string `json:"name"`
		FullName      string `json:"full_name"`
		Private       bool   `json:"private"`
		Archived      bool   `json:"archived"`
		Language      string `json:"language"`
		DefaultBranch string `json:"default_branch"`
		Owner         struct {
			Login string `json:"login"`
		} `json:"owner"`
	}

	if err := s.executeRequest(ctx, token, http.MethodGet, apiPath, nil, &rawRepos); err != nil {
		return nil, err
	}

	results := make([]*types.Repositories, 0, len(rawRepos))
	for _, r := range rawRepos {
		if archived != nil && r.Archived != *archived {
			continue
		}
		if visibility == "private" && !r.Private {
			continue
		}
		if visibility == "public" && r.Private {
			continue
		}
		if language != "" && !strings.EqualFold(r.Language, language) {
			continue
		}

		results = append(results, &types.Repositories{
			ID:            strconv.FormatInt(r.ID, 10),
			Name:          r.Name,
			FullName:      r.FullName,
			Owner:         r.Owner.Login,
			Private:       r.Private,
			Archived:      r.Archived,
			DefaultBranch: r.DefaultBranch,
			Language:      r.Language,
		})
	}

	return results, nil
}

// -------------------------------------------------------------------------------------
// Pull Requests
// -------------------------------------------------------------------------------------

func (s *GitHubService) GetPullRequests(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, state, author, branch string) ([]*types.PullRequest, error) {
	token, err := s.resolveToken(ctx, orgData)
	if err != nil {
		return nil, err
	}

	owner, repoName, err := s.resolveOwnerRepo(orgData, repo)
	if err != nil {
		return nil, err
	}

	if state == "" {
		state = "open"
	}

	query := url.Values{}
	query.Set("state", state)
	query.Set("per_page", "100")
	if branch != "" {
		query.Set("head", fmt.Sprintf("%s:%s", owner, branch))
	}

	apiPath := fmt.Sprintf("/repos/%s/%s/pulls?%s", owner, repoName, query.Encode())

	var rawPRs []struct {
		Number int    `json:"number"`
		Title  string `json:"title"`
		Body   string `json:"body"`
		State  string `json:"state"`
		Draft  bool   `json:"draft"`
		User   struct {
			Login string `json:"login"`
			ID    int64  `json:"id"`
		} `json:"user"`
		Head struct {
			Ref string `json:"ref"`
			SHA string `json:"sha"`
		} `json:"head"`
		Base struct {
			Ref string `json:"ref"`
			SHA string `json:"sha"`
		} `json:"base"`
		CreatedAt time.Time  `json:"created_at"`
		UpdatedAt time.Time  `json:"updated_at"`
		ClosedAt  *time.Time `json:"closed_at"`
		MergedAt  *time.Time `json:"merged_at"`
		HTMLURL   string     `json:"html_url"`
	}

	if err := s.executeRequest(ctx, token, http.MethodGet, apiPath, nil, &rawPRs); err != nil {
		return nil, err
	}

	results := make([]*types.PullRequest, 0, len(rawPRs))
	for _, r := range rawPRs {
		if author != "" && !strings.EqualFold(r.User.Login, author) {
			continue
		}

		var closedAtStr, mergedAtStr string
		if r.ClosedAt != nil {
			closedAtStr = r.ClosedAt.Format(time.RFC3339)
		}
		if r.MergedAt != nil {
			mergedAtStr = r.MergedAt.Format(time.RFC3339)
		}

		results = append(results, &types.PullRequest{
			Number:       r.Number,
			PullNumber:   r.Number,
			Title:        r.Title,
			Body:         r.Body,
			Description:  r.Body,
			State:        r.State,
			IsDraft:      r.Draft,
			Author:       r.User.Login,
			SourceBranch: r.Head.Ref,
			TargetBranch: r.Base.Ref,
			HeadSHA:      r.Head.SHA,
			BaseSHA:      r.Base.SHA,
			CreatedAt:    r.CreatedAt.Format(time.RFC3339),
			UpdatedAt:    r.UpdatedAt.Format(time.RFC3339),
			ClosedAt:     closedAtStr,
			MergedAt:     mergedAtStr,
			URL:          r.HTMLURL,
			PRURL:        r.HTMLURL,
		})
	}

	return results, nil
}

// SearchPullRequestsByTitle searches pull requests in a repository using GitHub's Search API.
func (s *GitHubService) SearchPullRequestsByTitle(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, title string, state string, author string, branch string) ([]*types.PullRequest, error) {
	token, err := s.resolveToken(ctx, orgData)
	if err != nil {
		return nil, err
	}

	owner, repoName, err := s.resolveOwnerRepo(orgData, repo)
	if err != nil {
		return nil, err
	}

	queryParts := []string{
		"is:pr",
		fmt.Sprintf("repo:%s/%s", owner, repoName),
	}

	if title != "" {
		queryParts = append(queryParts, fmt.Sprintf("%s in:title", title))
	}
	if state != "" && state != "all" {
		queryParts = append(queryParts, fmt.Sprintf("is:%s", state))
	}
	if author != "" {
		queryParts = append(queryParts, fmt.Sprintf("author:%s", author))
	}
	if branch != "" {
		queryParts = append(queryParts, fmt.Sprintf("base:%s", branch))
	}

	q := strings.Join(queryParts, " ")
	apiPath := fmt.Sprintf("/search/issues?q=%s&sort=created&order=desc&per_page=100", url.QueryEscape(q))

	var searchResp struct {
		TotalCount int `json:"total_count"`
		Items      []struct {
			Number int    `json:"number"`
			Title  string `json:"title"`
			Body   string `json:"body"`
			State  string `json:"state"`
			Draft  bool   `json:"draft"`
			User   struct {
				Login string `json:"login"`
				ID    int64  `json:"id"`
			} `json:"user"`
			CreatedAt time.Time  `json:"created_at"`
			UpdatedAt time.Time  `json:"updated_at"`
			ClosedAt  *time.Time `json:"closed_at"`
			HTMLURL   string     `json:"html_url"`
			PullReq   *struct {
				URL string `json:"url"`
			} `json:"pull_request"`
		} `json:"items"`
	}

	if err := s.executeRequest(ctx, token, http.MethodGet, apiPath, nil, &searchResp); err != nil {
		return nil, err
	}

	results := make([]*types.PullRequest, 0, len(searchResp.Items))
	for _, item := range searchResp.Items {
		if item.PullReq == nil {
			continue
		}

		var closedAtStr string
		if item.ClosedAt != nil {
			closedAtStr = item.ClosedAt.Format(time.RFC3339)
		}

		results = append(results, &types.PullRequest{
			Number:      item.Number,
			PullNumber:  item.Number,
			Title:       item.Title,
			Body:        item.Body,
			Description: item.Body,
			State:       item.State,
			IsDraft:     item.Draft,
			Author:      item.User.Login,
			CreatedAt:   item.CreatedAt.Format(time.RFC3339),
			UpdatedAt:   item.UpdatedAt.Format(time.RFC3339),
			ClosedAt:    closedAtStr,
			URL:         item.HTMLURL,
			PRURL:       item.HTMLURL,
		})
	}

	return results, nil
}

func (s *GitHubService) GetPullRequest(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int) (*types.PullRequest, error) {
	token, err := s.resolveToken(ctx, orgData)
	if err != nil {
		return nil, err
	}

	owner, repoName, err := s.resolveOwnerRepo(orgData, repo)
	if err != nil {
		return nil, err
	}

	apiPath := fmt.Sprintf("/repos/%s/%s/pulls/%d", owner, repoName, prNumber)

	var r struct {
		Number int    `json:"number"`
		Title  string `json:"title"`
		Body   string `json:"body"`
		State  string `json:"state"`
		Draft  bool   `json:"draft"`
		User   struct {
			Login string `json:"login"`
			ID    int64  `json:"id"`
		} `json:"user"`
		Head struct {
			Ref string `json:"ref"`
			SHA string `json:"sha"`
		} `json:"head"`
		Base struct {
			Ref string `json:"ref"`
			SHA string `json:"sha"`
		} `json:"base"`
		CreatedAt time.Time  `json:"created_at"`
		UpdatedAt time.Time  `json:"updated_at"`
		ClosedAt  *time.Time `json:"closed_at"`
		MergedAt  *time.Time `json:"merged_at"`
		HTMLURL   string     `json:"html_url"`
	}

	if err := s.executeRequest(ctx, token, http.MethodGet, apiPath, nil, &r); err != nil {
		return nil, err
	}

	var closedAtStr, mergedAtStr string
	if r.ClosedAt != nil {
		closedAtStr = r.ClosedAt.Format(time.RFC3339)
	}
	if r.MergedAt != nil {
		mergedAtStr = r.MergedAt.Format(time.RFC3339)
	}

	return &types.PullRequest{
		Number:       r.Number,
		PullNumber:   r.Number,
		Title:        r.Title,
		Body:         r.Body,
		Description:  r.Body,
		State:        r.State,
		IsDraft:      r.Draft,
		Author:       r.User.Login,
		SourceBranch: r.Head.Ref,
		TargetBranch: r.Base.Ref,
		HeadSHA:      r.Head.SHA,
		BaseSHA:      r.Base.SHA,
		CreatedAt:    r.CreatedAt.Format(time.RFC3339),
		UpdatedAt:    r.UpdatedAt.Format(time.RFC3339),
		ClosedAt:     closedAtStr,
		MergedAt:     mergedAtStr,
		URL:          r.HTMLURL,
		PRURL:        r.HTMLURL,
	}, nil
}

func (s *GitHubService) GetPullRequestByNumber(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int) (*types.PullRequest, error) {
	return s.GetPullRequest(ctx, orgData, repo, prNumber)
}

func (s *GitHubService) GetPullRequestsByRepository(ctx context.Context, orgData types.OrganizationAndTeamData, repo types.RepositoryDescriptor) ([]*types.PullRequest, error) {
	return s.GetPullRequests(ctx, orgData, &repo, "open", "", "")
}

func (s *GitHubService) GetPullRequestsWithFiles(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor) ([]*types.PullRequestWithFiles, error) {
	prs, err := s.GetPullRequests(ctx, orgData, repo, "open", "", "")
	if err != nil {
		return nil, err
	}

	results := make([]*types.PullRequestWithFiles, 0, len(prs))
	for _, pr := range prs {
		files, err := s.GetFilesByPullRequestId(ctx, orgData, repo, pr.Number)
		if err != nil {
			return nil, fmt.Errorf("failed to fetch files for PR #%d: %w", pr.Number, err)
		}
		results = append(results, &types.PullRequestWithFiles{
			PullRequest: *pr,
			Files:       files,
		})
	}

	return results, nil
}

func (s *GitHubService) GetPullRequestsForRTTM(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor) ([]*types.PullRequestCodeReviewTime, error) {
	prs, err := s.GetPullRequests(ctx, orgData, repo, "all", "", "")
	if err != nil {
		return nil, err
	}

	results := make([]*types.PullRequestCodeReviewTime, 0, len(prs))
	for _, pr := range prs {
		createdAt, _ := time.Parse(time.RFC3339, pr.CreatedAt)
		var mergedAtPtr, closedAtPtr *time.Time
		var reviewTime float64

		if pr.MergedAt != "" {
			if m, err := time.Parse(time.RFC3339, pr.MergedAt); err == nil {
				mergedAtPtr = &m
				reviewTime = m.Sub(createdAt).Seconds()
			}
		} else if pr.ClosedAt != "" {
			if c, err := time.Parse(time.RFC3339, pr.ClosedAt); err == nil {
				closedAtPtr = &c
				reviewTime = c.Sub(createdAt).Seconds()
			}
		}

		results = append(results, &types.PullRequestCodeReviewTime{
			PRNumber:       pr.Number,
			ReviewDuration: reviewTime,
			CreatedAt:      createdAt,
			MergedAt:       mergedAtPtr,
			ClosedAt:       closedAtPtr,
			Author:         pr.Author,
		})
	}

	return results, nil
}

func (s *GitHubService) IsDraftPullRequest(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int) (bool, error) {
	pr, err := s.GetPullRequest(ctx, orgData, repo, prNumber)
	if err != nil {
		return false, err
	}
	return pr.IsDraft, nil
}

func (s *GitHubService) GetReviewStatusByPullRequest(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int) (types.PullRequestReviewState, error) {
	pr, err := s.GetPullRequest(ctx, orgData, repo, prNumber)
	if err != nil {
		return "", err
	}
	return types.PullRequestReviewState(pr.State), nil
}

func (s *GitHubService) UpdateDescriptionInPullRequest(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, description string) error {
	token, err := s.resolveToken(ctx, orgData)
	if err != nil {
		return err
	}

	owner, repoName, err := s.resolveOwnerRepo(orgData, repo)
	if err != nil {
		return err
	}

	apiPath := fmt.Sprintf("/repos/%s/%s/pulls/%d", owner, repoName, prNumber)
	body := map[string]string{
		"body": description,
	}

	return s.executeRequest(ctx, token, http.MethodPatch, apiPath, body, nil)
}
