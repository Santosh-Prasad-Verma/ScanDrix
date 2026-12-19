package bitbucket

import (
	"bytes"
	"context"
	"encoding/json"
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

func bitbucketNetguardOptions() netguard.Options {
	if testing.Testing() {
		return netguard.Options{AllowHTTPLoopback: true, BlockPrivateNetworks: false}
	}
	return netguard.StrictExternalOptions
}

// BitbucketServerService implements contracts.ICodeManagementService for Bitbucket Data Center / Server (1.0 REST API).
var _ contracts.ICodeManagementService = (*BitbucketServerService)(nil)

type BitbucketServerService struct {
	baseURL        string
	httpClient     *http.Client
	defaultTimeout time.Duration
	cacheStore     sync.Map
}

// BitbucketServerConfig configures BitbucketServerService instances.
type BitbucketServerConfig struct {
	BaseURL        string
	HTTPClient     *http.Client
	DefaultTimeout time.Duration
}

type serverCacheEntry struct {
	value     any
	expiresAt time.Time
}

// NewBitbucketServerService creates an enterprise Bitbucket Server / Data Center service adapter.
func NewBitbucketServerService(cfg BitbucketServerConfig) *BitbucketServerService {
	baseURL := strings.TrimRight(cfg.BaseURL, "/")
	if baseURL == "" {
		baseURL = "http://localhost:7990"
	}

	timeout := cfg.DefaultTimeout
	if timeout <= 0 {
		timeout = 45 * time.Second
	}

	client := cfg.HTTPClient
	if client == nil {
		client = netguard.NewClient(int(timeout.Seconds()), bitbucketNetguardOptions())
	}

	return &BitbucketServerService{
		baseURL:        baseURL,
		httpClient:     client,
		defaultTimeout: timeout,
	}
}

func (s *BitbucketServerService) Provider() models.SCMProvider {
	return models.ProviderBitbucket
}

// -------------------------------------------------------------------------------------
// Cache Helpers
// -------------------------------------------------------------------------------------

func (s *BitbucketServerService) getCached(key string) (any, bool) {
	if val, ok := s.cacheStore.Load(key); ok {
		if entry, ok := val.(serverCacheEntry); ok {
			if time.Now().Before(entry.expiresAt) {
				return entry.value, true
			}
		}
		s.cacheStore.Delete(key)
	}
	return nil, false
}

func (s *BitbucketServerService) setCached(key string, value any, ttl time.Duration) {
	s.cacheStore.Store(key, serverCacheEntry{
		value:     value,
		expiresAt: time.Now().Add(ttl),
	})
}

// -------------------------------------------------------------------------------------
// Authentication & HTTP Execution
// -------------------------------------------------------------------------------------

func (s *BitbucketServerService) resolveBaseURL(orgData types.OrganizationAndTeamData) string {
	if orgData.IntegrationCredentials != nil {
		if host, ok := orgData.IntegrationCredentials["host"].(string); ok && host != "" {
			return strings.TrimRight(host, "/")
		}
		if u, ok := orgData.IntegrationCredentials["url"].(string); ok && u != "" {
			return strings.TrimRight(u, "/")
		}
	}
	return s.baseURL
}

func (s *BitbucketServerService) extractToken(orgData types.OrganizationAndTeamData) string {
	if orgData.AuthToken != "" {
		return orgData.AuthToken
	}
	if orgData.IntegrationCredentials != nil {
		if t, ok := orgData.IntegrationCredentials["token"].(string); ok && t != "" {
			return t
		}
		if t, ok := orgData.IntegrationCredentials["personalAccessToken"].(string); ok && t != "" {
			return t
		}
		if t, ok := orgData.IntegrationCredentials["accessToken"].(string); ok && t != "" {
			return t
		}
	}
	return ""
}

func (s *BitbucketServerService) extractBasicAuth(orgData types.OrganizationAndTeamData) (user, pass string) {
	if orgData.IntegrationCredentials != nil {
		u, _ := orgData.IntegrationCredentials["username"].(string)
		p, _ := orgData.IntegrationCredentials["password"].(string)
		if p == "" {
			p, _ = orgData.IntegrationCredentials["token"].(string)
		}
		if u != "" && p != "" {
			return u, p
		}
	}
	return "", ""
}

func (s *BitbucketServerService) executeRequest(ctx context.Context, orgData types.OrganizationAndTeamData, method, endpoint string, body any) ([]byte, int, error) {
	var bodyReader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, 0, fmt.Errorf("marshal body failed: %w", err)
		}
		bodyReader = bytes.NewReader(data)
	}

	baseURL := s.resolveBaseURL(orgData)
	reqURL := endpoint
	if !strings.HasPrefix(reqURL, "http://") && !strings.HasPrefix(reqURL, "https://") {
		reqURL = baseURL + "/" + strings.TrimLeft(endpoint, "/")
	}
	if _, err := netguard.Validate(reqURL, bitbucketNetguardOptions()); err != nil {
		return nil, 0, fmt.Errorf("blocked unsafe Bitbucket Server target URL: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, method, reqURL, bodyReader)
	if err != nil {
		return nil, 0, fmt.Errorf("create server request failed: %w", err)
	}

	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	user, pass := s.extractBasicAuth(orgData)
	if user != "" && pass != "" {
		req.SetBasicAuth(user, pass)
	} else {
		token := s.extractToken(orgData)
		if token != "" {
			if strings.HasPrefix(token, "Bearer ") {
				req.Header.Set("Authorization", token)
			} else {
				req.Header.Set("Authorization", "Bearer "+token)
			}
		}
	}

	var resp *http.Response
	maxRetries := 3
	backoff := 500 * time.Millisecond

	for attempt := 0; attempt <= maxRetries; attempt++ {
		resp, err = s.httpClient.Do(req)
		if err != nil {
			if attempt == maxRetries {
				return nil, 0, fmt.Errorf("execute request failed: %w", err)
			}
			time.Sleep(backoff)
			backoff *= 2
			continue
		}

		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusBadGateway || resp.StatusCode == http.StatusServiceUnavailable {
			resp.Body.Close()
			if attempt == maxRetries {
				return nil, resp.StatusCode, fmt.Errorf("bitbucket server unavailable (status %d)", resp.StatusCode)
			}
			time.Sleep(backoff)
			backoff *= 2
			continue
		}

		break
	}

	defer resp.Body.Close()
	respBytes, err := netguard.ReadBodyBounded(resp.Body, netguard.DefaultMaxDiffBytes)
	if err != nil {
		return nil, resp.StatusCode, fmt.Errorf("read response body failed: %w", err)
	}

	if resp.StatusCode >= 400 {
		return respBytes, resp.StatusCode, fmt.Errorf("bitbucket server error status %d: %s", resp.StatusCode, string(respBytes))
	}

	return respBytes, resp.StatusCode, nil
}

func (s *BitbucketServerService) parseProjectRepo(repo *types.RepositoryDescriptor) (projectKey, repoSlug string) {
	if repo == nil {
		return "", ""
	}
	if repo.Owner != "" && repo.Name != "" {
		return repo.Owner, repo.Name
	}
	fullName := repo.FullName
	if fullName == "" {
		fullName = repo.Name
	}
	parts := strings.Split(strings.Trim(fullName, "/"), "/")
	if len(parts) >= 2 {
		return parts[0], parts[1]
	}
	if repo.Owner != "" {
		return repo.Owner, fullName
	}
	return "", fullName
}

// -------------------------------------------------------------------------------------
// Issues API (Bitbucket Server delegates to Jira, no native issues)
// -------------------------------------------------------------------------------------

func (s *BitbucketServerService) SupportsIssues(ctx context.Context, orgData types.OrganizationAndTeamData) (bool, error) {
	return false, nil
}

func (s *BitbucketServerService) ListIssues(ctx context.Context, params types.ListIssuesParams) ([]types.CodeManagementIssue, error) {
	return []types.CodeManagementIssue{}, nil
}

func (s *BitbucketServerService) GetIssue(ctx context.Context, params types.GetIssueParams) (*types.CodeManagementIssue, error) {
	return nil, nil
}

// -------------------------------------------------------------------------------------
// Repositories API
// -------------------------------------------------------------------------------------

func (s *BitbucketServerService) FindRepositoryByName(ctx context.Context, orgData types.OrganizationAndTeamData, name string) (*types.Repository, error) {
	parts := strings.Split(strings.Trim(name, "/"), "/")
	if len(parts) < 2 {
		return nil, fmt.Errorf("invalid repository full name: %s (expected PROJECT/repo)", name)
	}
	projectKey, repoSlug := parts[0], parts[1]

	endpoint := fmt.Sprintf("/rest/api/1.0/projects/%s/repos/%s", url.PathEscape(projectKey), url.PathEscape(repoSlug))
	data, _, err := s.executeRequest(ctx, orgData, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}

	var raw struct {
		ID            int    `json:"id"`
		Slug          string `json:"slug"`
		Name          string `json:"name"`
		Public        bool   `json:"public"`
		DefaultBranch string `json:"defaultBranch"`
		Project       struct {
			Key  string `json:"key"`
			Name string `json:"name"`
		} `json:"project"`
		Links struct {
			Self []struct {
				Href string `json:"href"`
			} `json:"self"`
			Clone []struct {
				Name string `json:"name"`
				Href string `json:"href"`
			} `json:"clone"`
		} `json:"links"`
	}

	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("decode bitbucket server repo failed: %w", err)
	}

	selfURL := ""
	if len(raw.Links.Self) > 0 {
		selfURL = raw.Links.Self[0].Href
	}
	cloneURL := ""
	for _, c := range raw.Links.Clone {
		if c.Name == "http" {
			cloneURL = c.Href
			break
		}
	}

	defBranch := raw.DefaultBranch
	if defBranch == "" {
		defBranch = "main"
	}

	return &types.Repository{
		ID:               strconv.Itoa(raw.ID),
		Name:             raw.Slug,
		FullName:         fmt.Sprintf("%s/%s", raw.Project.Key, raw.Slug),
		Private:          !raw.Public,
		IsPrivate:        !raw.Public,
		DefaultBranch:    defBranch,
		HTMLURL:          selfURL,
		CloneURL:         cloneURL,
		OrganizationName: raw.Project.Name,
		Provider:         models.ProviderBitbucket,
	}, nil
}

func (s *BitbucketServerService) GetRepositories(ctx context.Context, orgData types.OrganizationAndTeamData, archived *bool, visibility, language string) ([]*types.Repositories, error) {
	endpoint := "/rest/api/1.0/repos?limit=100"
	data, _, err := s.executeRequest(ctx, orgData, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}

	var raw struct {
		Values []struct {
			ID            int    `json:"id"`
			Slug          string `json:"slug"`
			Name          string `json:"name"`
			Public        bool   `json:"public"`
			DefaultBranch string `json:"defaultBranch"`
			Project       struct {
				Key  string `json:"key"`
				Name string `json:"name"`
			} `json:"project"`
			Links struct {
				Self []struct {
					Href string `json:"href"`
				} `json:"self"`
			} `json:"links"`
		} `json:"values"`
	}

	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("decode bitbucket server repos failed: %w", err)
	}

	results := make([]*types.Repositories, 0, len(raw.Values))
	for _, r := range raw.Values {
		if visibility == "private" && r.Public {
			continue
		}
		if visibility == "public" && !r.Public {
			continue
		}

		selfURL := ""
		if len(r.Links.Self) > 0 {
			selfURL = r.Links.Self[0].Href
		}

		defBranch := r.DefaultBranch
		if defBranch == "" {
			defBranch = "main"
		}

		results = append(results, &types.Repositories{
			ID:               strconv.Itoa(r.ID),
			Name:             r.Slug,
			FullName:         fmt.Sprintf("%s/%s", r.Project.Key, r.Slug),
			Private:          !r.Public,
			DefaultBranch:    defBranch,
			HTTPURL:          selfURL,
			OrganizationName: r.Project.Name,
		})
	}

	return results, nil
}

func (s *BitbucketServerService) GetOrganizations(ctx context.Context, orgData types.OrganizationAndTeamData) ([]*types.Organization, error) {
	data, _, err := s.executeRequest(ctx, orgData, http.MethodGet, "/rest/api/1.0/projects?limit=100", nil)
	if err != nil {
		return nil, err
	}

	var raw struct {
		Values []struct {
			ID    int    `json:"id"`
			Key   string `json:"key"`
			Name  string `json:"name"`
			Links struct {
				Self []struct {
					Href string `json:"href"`
				} `json:"self"`
			} `json:"links"`
		} `json:"values"`
	}

	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("decode bitbucket server projects failed: %w", err)
	}

	orgs := make([]*types.Organization, 0, len(raw.Values))
	for _, p := range raw.Values {
		orgs = append(orgs, &types.Organization{
			ID:    strconv.Itoa(p.ID),
			Login: p.Key,
			Name:  p.Name,
		})
	}

	return orgs, nil
}

func (s *BitbucketServerService) GetListMembers(ctx context.Context, orgData types.OrganizationAndTeamData) ([]types.PullRequestAuthor, error) {
	data, _, err := s.executeRequest(ctx, orgData, http.MethodGet, "/rest/api/1.0/users?limit=100", nil)
	if err != nil {
		return nil, err
	}

	var raw struct {
		Values []struct {
			ID           int    `json:"id"`
			Name         string `json:"name"`
			DisplayName  string `json:"displayName"`
			EmailAddress string `json:"emailAddress"`
		} `json:"values"`
	}

	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("decode bitbucket server users failed: %w", err)
	}

	authors := make([]types.PullRequestAuthor, 0, len(raw.Values))
	for _, u := range raw.Values {
		authors = append(authors, types.PullRequestAuthor{
			ID:       strconv.Itoa(u.ID),
			Username: u.Name,
			Name:     u.DisplayName,
		})
	}

	return authors, nil
}

func (s *BitbucketServerService) VerifyConnection(ctx context.Context, orgData types.OrganizationAndTeamData) (*types.CodeManagementConnectionStatus, error) {
	data, code, err := s.executeRequest(ctx, orgData, http.MethodGet, "/rest/api/1.0/users?limit=1", nil)
	if err != nil || code != http.StatusOK {
		return &types.CodeManagementConnectionStatus{
			HasConnection:   false,
			IsConnected:     false,
			IsSetupComplete: false,
			Message:         fmt.Sprintf("verification failed (status %d): %v", code, err),
			PlatformName:    string(models.ProviderBitbucket),
		}, nil
	}

	_ = data
	return &types.CodeManagementConnectionStatus{
		HasConnection:   true,
		IsConnected:     true,
		IsSetupComplete: true,
		Message:         "connected to bitbucket data center",
		PlatformName:    string(models.ProviderBitbucket),
	}, nil
}

func (s *BitbucketServerService) GetDefaultBranch(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor) (string, error) {
	projectKey, repoSlug := s.parseProjectRepo(repo)
	if projectKey == "" || repoSlug == "" {
		return "main", nil
	}

	endpoint := fmt.Sprintf("/rest/api/1.0/projects/%s/repos/%s/default-branch", url.PathEscape(projectKey), url.PathEscape(repoSlug))
	data, _, err := s.executeRequest(ctx, orgData, http.MethodGet, endpoint, nil)
	if err != nil {
		return "main", nil
	}

	var raw struct {
		DisplayID string `json:"displayId"`
	}
	if err := json.Unmarshal(data, &raw); err == nil && raw.DisplayID != "" {
		return raw.DisplayID, nil
	}

	return "main", nil
}

// -------------------------------------------------------------------------------------
// Pull Requests API
// -------------------------------------------------------------------------------------
