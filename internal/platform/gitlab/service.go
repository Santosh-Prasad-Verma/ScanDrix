package gitlab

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
	"path"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func gitlabNetguardOptions() netguard.Options {
	if testing.Testing() {
		return netguard.Options{AllowHTTPLoopback: true, BlockPrivateNetworks: false}
	}
	return netguard.StrictExternalOptions
}

// GitLabService implements contracts.ICodeManagementService for GitLab SaaS and GitLab Self-Managed.
var _ contracts.ICodeManagementService = (*GitLabService)(nil)

type GitLabService struct {
	baseURL        string
	httpClient     *http.Client
	cacheStore     sync.Map
	defaultTimeout time.Duration
}

// GitLabServiceConfig configures GitLabService instances.
type GitLabServiceConfig struct {
	BaseURL        string
	HTTPClient     *http.Client
	DefaultTimeout time.Duration
}

type cacheEntry struct {
	value     any
	expiresAt time.Time
}

// NewGitLabService creates an enterprise GitLab service adapter.
func NewGitLabService(cfg GitLabServiceConfig) *GitLabService {
	baseURL := strings.TrimRight(cfg.BaseURL, "/")
	if baseURL == "" {
		baseURL = "https://gitlab.com"
	}

	timeout := cfg.DefaultTimeout
	if timeout <= 0 {
		timeout = 45 * time.Second
	}

	client := cfg.HTTPClient
	if client == nil {
		client = netguard.NewClient(int(timeout.Seconds()), gitlabNetguardOptions())
	}

	return &GitLabService{
		baseURL:        baseURL,
		httpClient:     client,
		defaultTimeout: timeout,
	}
}

func (s *GitLabService) Provider() models.SCMProvider {
	return models.ProviderGitLab
}

// -------------------------------------------------------------------------------------
// Cache Helpers
// -------------------------------------------------------------------------------------

func (s *GitLabService) getCached(key string) (any, bool) {
	if val, ok := s.cacheStore.Load(key); ok {
		if entry, ok := val.(cacheEntry); ok {
			if time.Now().Before(entry.expiresAt) {
				return entry.value, true
			}
		}
		s.cacheStore.Delete(key)
	}
	return nil, false
}

func (s *GitLabService) setCached(key string, value any, ttl time.Duration) {
	s.cacheStore.Store(key, cacheEntry{
		value:     value,
		expiresAt: time.Now().Add(ttl),
	})
}

// -------------------------------------------------------------------------------------
// HTTP Request Dispatcher with Rate-Limiting and Retry
// -------------------------------------------------------------------------------------

func (s *GitLabService) resolveToken(orgData types.OrganizationAndTeamData) string {
	if orgData.AuthToken != "" {
		return orgData.AuthToken
	}
	if orgData.IntegrationCredentials != nil {
		if token, ok := orgData.IntegrationCredentials["token"].(string); ok && token != "" {
			return token
		}
		if pat, ok := orgData.IntegrationCredentials["personalAccessToken"].(string); ok && pat != "" {
			return pat
		}
		if oauth, ok := orgData.IntegrationCredentials["accessToken"].(string); ok && oauth != "" {
			return oauth
		}
	}
	return ""
}

func (s *GitLabService) resolveBaseURL(orgData types.OrganizationAndTeamData) string {
	if orgData.IntegrationCredentials != nil {
		if host, ok := orgData.IntegrationCredentials["host"].(string); ok && host != "" {
			host = strings.TrimRight(host, "/")
			if !strings.HasPrefix(host, "http://") && !strings.HasPrefix(host, "https://") {
				host = "https://" + host
			}
			return host
		}
	}
	return s.baseURL
}

func (s *GitLabService) doRequest(ctx context.Context, orgData types.OrganizationAndTeamData, method, apiPath string, body any) (*http.Response, []byte, error) {
	baseURL := s.resolveBaseURL(orgData)
	token := s.resolveToken(orgData)

	fullURL := baseURL + "/api/v4" + apiPath
	if _, err := netguard.Validate(fullURL, gitlabNetguardOptions()); err != nil {
		return nil, nil, fmt.Errorf("blocked unsafe GitLab target URL: %w", err)
	}
	var bodyReader io.Reader
	var jsonBytes []byte
	var err error

	if body != nil {
		jsonBytes, err = json.Marshal(body)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to marshal gitlab request payload: %w", err)
		}
		bodyReader = bytes.NewReader(jsonBytes)
	}

	var resp *http.Response
	var respBody []byte

	for attempt := 0; attempt <= MaxRetryAttempts; attempt++ {
		req, err := http.NewRequestWithContext(ctx, method, fullURL, bodyReader)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to construct gitlab request: %w", err)
		}

		if token != "" {
			// GitLab supports both PRIVATE-TOKEN and Bearer (OAuth)
			if strings.HasPrefix(token, "glpat-") || !strings.Contains(token, ".") {
				req.Header.Set("PRIVATE-TOKEN", token)
			} else {
				req.Header.Set("Authorization", "Bearer "+token)
			}
		}

		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("Accept", "application/json")

		resp, err = s.httpClient.Do(req)
		if err != nil {
			if attempt == MaxRetryAttempts {
				return nil, nil, fmt.Errorf("gitlab request %s %s failed after %d attempts: %w", method, apiPath, attempt, err)
			}
			time.Sleep(CalculateBackoff(attempt))
			if bodyReader != nil {
				bodyReader = bytes.NewReader(jsonBytes)
			}
			continue
		}

		respBody, err = netguard.ReadBodyBounded(resp.Body, netguard.DefaultMaxDiffBytes)
		_ = resp.Body.Close()
		if err != nil {
			return nil, nil, fmt.Errorf("failed to read gitlab response body: %w", err)
		}

		if IsGitLabRateLimitError(resp, nil) {
			if attempt == MaxRetryAttempts {
				return resp, respBody, ToGitLabRateLimitError(resp, errors.New("gitlab rate limit exhausted"), orgData)
			}
			retryDuration := ParseRetryAfter(resp.Header.Get("Retry-After"))
			if retryDuration > 5*time.Second {
				return resp, respBody, ToGitLabRateLimitError(resp, errors.New("gitlab rate limit hit with high retry-after"), orgData)
			}
			time.Sleep(retryDuration)
			if bodyReader != nil {
				bodyReader = bytes.NewReader(jsonBytes)
			}
			continue
		}

		if resp.StatusCode >= 500 && attempt < MaxRetryAttempts {
			time.Sleep(CalculateBackoff(attempt))
			if bodyReader != nil {
				bodyReader = bytes.NewReader(jsonBytes)
			}
			continue
		}

		break
	}

	return resp, respBody, nil
}

func (s *GitLabService) encodeProjectID(repo *types.RepositoryDescriptor) string {
	if repo == nil {
		return ""
	}
	if repo.ID != "" && repo.ID != "0" {
		return repo.ID
	}
	if repo.FullName != "" {
		return url.PathEscape(repo.FullName)
	}
	if repo.Owner != "" && repo.Name != "" {
		return url.PathEscape(repo.Owner + "/" + repo.Name)
	}
	return url.PathEscape(repo.Name)
}

// -------------------------------------------------------------------------------------
// Issues API
// -------------------------------------------------------------------------------------

func (s *GitLabService) ListIssues(ctx context.Context, params types.ListIssuesParams) ([]types.CodeManagementIssue, error) {
	repoDesc := &types.RepositoryDescriptor{
		Name:  params.Repository.Name,
		Owner: params.Repository.Owner,
	}
	projectID := s.encodeProjectID(repoDesc)
	if projectID == "" {
		return nil, errors.New("missing repository identification for ListIssues")
	}

	q := url.Values{}
	q.Set("per_page", "50")
	if params.Filters != nil && params.Filters.State != "" {
		q.Set("state", params.Filters.State)
	}

	apiPath := fmt.Sprintf("/projects/%s/issues?%s", projectID, q.Encode())
	resp, body, err := s.doRequest(ctx, params.OrganizationAndTeamData, http.MethodGet, apiPath, nil)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gitlab ListIssues failed status %d: %s", resp.StatusCode, string(body))
	}

	var issuesRaw []struct {
		ID          int      `json:"id"`
		IID         int      `json:"iid"`
		Title       string   `json:"title"`
		Description string   `json:"description"`
		State       string   `json:"state"`
		WebURL      string   `json:"web_url"`
		Labels      []string `json:"labels"`
		CreatedAt   string   `json:"created_at"`
		UpdatedAt   string   `json:"updated_at"`
		ClosedAt    string   `json:"closed_at"`
		Author      struct {
			Username  string `json:"username"`
			Name      string `json:"name"`
			AvatarURL string `json:"avatar_url"`
		} `json:"author"`
	}

	if err := json.Unmarshal(body, &issuesRaw); err != nil {
		return nil, fmt.Errorf("failed to decode gitlab issues: %w", err)
	}

	issues := make([]types.CodeManagementIssue, len(issuesRaw))
	for i, r := range issuesRaw {
		desc := r.Description
		var closedAt *string
		if r.ClosedAt != "" {
			closedAt = &r.ClosedAt
		}
		issues[i] = types.CodeManagementIssue{
			ID:          strconv.Itoa(r.ID),
			Number:      r.IID,
			Title:       r.Title,
			Body:        &desc,
			Description: r.Description,
			State:       r.State,
			URL:         r.WebURL,
			Labels:      r.Labels,
			CreatedAt:   r.CreatedAt,
			UpdatedAt:   r.UpdatedAt,
			ClosedAt:    closedAt,
			Author: &types.IssueAuthor{
				Username: r.Author.Username,
			},
			Platform: models.ProviderGitLab,
		}
	}

	return issues, nil
}

func (s *GitLabService) GetIssue(ctx context.Context, params types.GetIssueParams) (*types.CodeManagementIssue, error) {
	repoDesc := &types.RepositoryDescriptor{
		Name:  params.Repository.Name,
		Owner: params.Repository.Owner,
	}
	projectID := s.encodeProjectID(repoDesc)
	if projectID == "" {
		return nil, errors.New("missing repository identification for GetIssue")
	}

	apiPath := fmt.Sprintf("/projects/%s/issues/%d", projectID, params.IssueNumber)
	resp, body, err := s.doRequest(ctx, params.OrganizationAndTeamData, http.MethodGet, apiPath, nil)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gitlab GetIssue failed status %d: %s", resp.StatusCode, string(body))
	}

	var r struct {
		ID          int      `json:"id"`
		IID         int      `json:"iid"`
		Title       string   `json:"title"`
		Description string   `json:"description"`
		State       string   `json:"state"`
		WebURL      string   `json:"web_url"`
		Labels      []string `json:"labels"`
		CreatedAt   string   `json:"created_at"`
		UpdatedAt   string   `json:"updated_at"`
		ClosedAt    string   `json:"closed_at"`
		Author      struct {
			Username  string `json:"username"`
			Name      string `json:"name"`
			AvatarURL string `json:"avatar_url"`
		} `json:"author"`
	}

	if err := json.Unmarshal(body, &r); err != nil {
		return nil, fmt.Errorf("failed to decode gitlab issue: %w", err)
	}

	desc := r.Description
	var closedAt *string
	if r.ClosedAt != "" {
		closedAt = &r.ClosedAt
	}
	return &types.CodeManagementIssue{
		ID:          strconv.Itoa(r.ID),
		Number:      r.IID,
		Title:       r.Title,
		Body:        &desc,
		Description: r.Description,
		State:       r.State,
		URL:         r.WebURL,
		Labels:      r.Labels,
		CreatedAt:   r.CreatedAt,
		UpdatedAt:   r.UpdatedAt,
		ClosedAt:    closedAt,
		Author: &types.IssueAuthor{
			Username: r.Author.Username,
		},
		Platform: models.ProviderGitLab,
	}, nil
}

func (s *GitLabService) SupportsIssues(ctx context.Context, orgData types.OrganizationAndTeamData) (bool, error) {
	return true, nil
}

// -------------------------------------------------------------------------------------
// Repositories & Search
// -------------------------------------------------------------------------------------

func (s *GitLabService) FindRepositoryByName(ctx context.Context, orgData types.OrganizationAndTeamData, name string) (*types.Repository, error) {
	repos, err := s.GetRepositories(ctx, orgData, nil, "", "")
	if err != nil {
		return nil, err
	}

	wanted := strings.TrimSpace(strings.ToLower(name))
	for _, r := range repos {
		fullName := strings.ToLower(r.FullName)
		repoName := strings.ToLower(r.Name)
		if repoName == wanted || fullName == wanted {
			return &types.Repository{
				ID:            r.ID,
				Name:          r.Name,
				FullName:      r.FullName,
				DefaultBranch: r.DefaultBranch,
				Private:       r.Private,
				HTMLURL:       r.HTTPURL,
				CloneURL:      r.HTTPURL,
			}, nil
		}
	}

	return nil, nil
}

func (s *GitLabService) GetRepositories(ctx context.Context, orgData types.OrganizationAndTeamData, archived *bool, visibility, language string) ([]*types.Repositories, error) {
	q := url.Values{}
	q.Set("membership", "true")
	q.Set("per_page", "100")
	if archived != nil {
		q.Set("archived", strconv.FormatBool(*archived))
	}
	if visibility != "" {
		q.Set("visibility", strings.ToLower(visibility))
	}

	apiPath := "/projects?" + q.Encode()
	resp, body, err := s.doRequest(ctx, orgData, http.MethodGet, apiPath, nil)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gitlab GetRepositories failed status %d: %s", resp.StatusCode, string(body))
	}

	var projects []struct {
		ID                int    `json:"id"`
		Name              string `json:"name"`
		NameWithNamespace string `json:"name_with_namespace"`
		PathWithNamespace string `json:"path_with_namespace"`
		DefaultBranch     string `json:"default_branch"`
		Description       string `json:"description"`
		Visibility        string `json:"visibility"`
		WebURL            string `json:"web_url"`
		HTTPURLToRepo     string `json:"http_url_to_repo"`
		Archived          bool   `json:"archived"`
	}

	if err := json.Unmarshal(body, &projects); err != nil {
		return nil, fmt.Errorf("failed to decode gitlab projects: %w", err)
	}

	result := make([]*types.Repositories, len(projects))
	for i, p := range projects {
		isPrivate := p.Visibility != "public"
		result[i] = &types.Repositories{
			ID:               strconv.Itoa(p.ID),
			Name:             p.Name,
			FullName:         p.PathWithNamespace,
			OrganizationName: path.Dir(p.PathWithNamespace),
			DefaultBranch:    p.DefaultBranch,
			Private:          isPrivate,
			HTTPURL:          p.WebURL,
		}
	}

	return result, nil
}

func (s *GitLabService) GetOrganizations(ctx context.Context, orgData types.OrganizationAndTeamData) ([]*types.Organization, error) {
	resp, body, err := s.doRequest(ctx, orgData, http.MethodGet, "/groups?per_page=100", nil)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gitlab GetOrganizations failed status %d: %s", resp.StatusCode, string(body))
	}

	var groups []struct {
		ID          int    `json:"id"`
		Name        string `json:"name"`
		Path        string `json:"path"`
		Description string `json:"description"`
		WebURL      string `json:"web_url"`
		AvatarURL   string `json:"avatar_url"`
	}

	if err := json.Unmarshal(body, &groups); err != nil {
		return nil, fmt.Errorf("failed to decode gitlab groups: %w", err)
	}

	orgs := make([]*types.Organization, len(groups))
	for i, g := range groups {
		orgs[i] = &types.Organization{
			ID:        strconv.Itoa(g.ID),
			Login:     g.Path,
			Name:      g.Name,
			AvatarURL: g.AvatarURL,
		}
	}

	return orgs, nil
}

func (s *GitLabService) GetDefaultBranch(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor) (string, error) {
	projectID := s.encodeProjectID(repo)
	if projectID == "" {
		return "main", errors.New("missing repository ID for GetDefaultBranch")
	}

	apiPath := fmt.Sprintf("/projects/%s", projectID)
	resp, body, err := s.doRequest(ctx, orgData, http.MethodGet, apiPath, nil)
	if err != nil {
		return "main", err
	}
	if resp.StatusCode != http.StatusOK {
		return "main", fmt.Errorf("gitlab GetDefaultBranch failed status %d: %s", resp.StatusCode, string(body))
	}

	var p struct {
		DefaultBranch string `json:"default_branch"`
	}
	if err := json.Unmarshal(body, &p); err == nil && p.DefaultBranch != "" {
		return p.DefaultBranch, nil
	}

	return "main", nil
}
