package bitbucket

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
	"time"
)

// BitbucketCloudService implements contracts.ICodeManagementService for Bitbucket Cloud (2.0 API).
var _ contracts.ICodeManagementService = (*BitbucketCloudService)(nil)

type BitbucketCloudService struct {
	baseURL        string
	httpClient     *http.Client
	defaultTimeout time.Duration
	cacheStore     sync.Map
}

// BitbucketCloudConfig configures the BitbucketCloudService adapter.
type BitbucketCloudConfig struct {
	BaseURL        string
	HTTPClient     *http.Client
	DefaultTimeout time.Duration
}

type cloudCacheEntry struct {
	value     any
	expiresAt time.Time
}

// NewBitbucketCloudService creates a production Bitbucket Cloud service adapter.
func NewBitbucketCloudService(cfg BitbucketCloudConfig) *BitbucketCloudService {
	baseURL := strings.TrimRight(cfg.BaseURL, "/")
	if baseURL == "" {
		baseURL = "https://api.bitbucket.org/2.0"
	}

	timeout := cfg.DefaultTimeout
	if timeout <= 0 {
		timeout = 45 * time.Second
	}

	client := cfg.HTTPClient
	if client == nil {
		client = netguard.NewClient(int(timeout.Seconds()), bitbucketNetguardOptions())
	}

	return &BitbucketCloudService{
		baseURL:        baseURL,
		httpClient:     client,
		defaultTimeout: timeout,
	}
}

func (s *BitbucketCloudService) Provider() models.SCMProvider {
	return models.ProviderBitbucket
}

// -------------------------------------------------------------------------------------
// Cache Helpers
// -------------------------------------------------------------------------------------

func (s *BitbucketCloudService) getCached(key string) (any, bool) {
	if val, ok := s.cacheStore.Load(key); ok {
		if entry, ok := val.(cloudCacheEntry); ok {
			if time.Now().Before(entry.expiresAt) {
				return entry.value, true
			}
		}
		s.cacheStore.Delete(key)
	}
	return nil, false
}

func (s *BitbucketCloudService) setCached(key string, value any, ttl time.Duration) {
	s.cacheStore.Store(key, cloudCacheEntry{
		value:     value,
		expiresAt: time.Now().Add(ttl),
	})
}

// -------------------------------------------------------------------------------------
// HTTP Request Execution & Authentication
// -------------------------------------------------------------------------------------

func (s *BitbucketCloudService) extractToken(orgData types.OrganizationAndTeamData) string {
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
		if t, ok := orgData.IntegrationCredentials["oauthToken"].(string); ok && t != "" {
			return t
		}
	}
	return ""
}

func (s *BitbucketCloudService) extractBasicAuth(orgData types.OrganizationAndTeamData) (user, pass string) {
	if orgData.IntegrationCredentials != nil {
		u, _ := orgData.IntegrationCredentials["username"].(string)
		p, _ := orgData.IntegrationCredentials["appPassword"].(string)
		if p == "" {
			p, _ = orgData.IntegrationCredentials["password"].(string)
		}
		if u != "" && p != "" {
			return u, p
		}
	}
	return "", ""
}

func (s *BitbucketCloudService) executeRequest(ctx context.Context, orgData types.OrganizationAndTeamData, method, endpoint string, body any) ([]byte, int, error) {
	var bodyReader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, 0, fmt.Errorf("marshal request body failed: %w", err)
		}
		bodyReader = bytes.NewReader(data)
	}

	reqURL := endpoint
	if !strings.HasPrefix(reqURL, "http://") && !strings.HasPrefix(reqURL, "https://") {
		reqURL = s.baseURL + "/" + strings.TrimLeft(endpoint, "/")
	}

	req, err := http.NewRequestWithContext(ctx, method, reqURL, bodyReader)
	if err != nil {
		return nil, 0, fmt.Errorf("create request failed: %w", err)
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
				return nil, resp.StatusCode, fmt.Errorf("bitbucket cloud rate limited or unavailable (status %d)", resp.StatusCode)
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
		return respBytes, resp.StatusCode, fmt.Errorf("bitbucket cloud api error status %d: %s", resp.StatusCode, string(respBytes))
	}

	return respBytes, resp.StatusCode, nil
}

func (s *BitbucketCloudService) parseRepoSlug(repo *types.RepositoryDescriptor) (workspace, repoSlug string) {
	if repo == nil {
		return "", ""
	}
	if repo.Owner != "" && repo.Name != "" {
		return repo.Owner, repo.Name
	}
	slug := repo.FullName
	if slug == "" {
		slug = repo.Name
	}
	parts := strings.Split(strings.Trim(slug, "/"), "/")
	if len(parts) >= 2 {
		return parts[0], parts[1]
	}
	if repo.Owner != "" {
		return repo.Owner, slug
	}
	return "", slug
}

// -------------------------------------------------------------------------------------
// Issues API
// -------------------------------------------------------------------------------------

func (s *BitbucketCloudService) SupportsIssues(ctx context.Context, orgData types.OrganizationAndTeamData) (bool, error) {
	return true, nil
}

func (s *BitbucketCloudService) ListIssues(ctx context.Context, params types.ListIssuesParams) ([]types.CodeManagementIssue, error) {
	repoDesc := &types.RepositoryDescriptor{
		Name:  params.Repository.Name,
		Owner: params.Repository.Owner,
	}
	ws, slug := s.parseRepoSlug(repoDesc)
	if ws == "" || slug == "" {
		return nil, errors.New("bitbucket cloud list issues: workspace or repository slug missing")
	}

	endpoint := fmt.Sprintf("/repositories/%s/%s/issues?pagelen=50", url.PathEscape(ws), url.PathEscape(slug))
	if params.Filters != nil && params.Filters.State != "" {
		endpoint += fmt.Sprintf("&q=state%%3D%%22%s%%22", url.QueryEscape(params.Filters.State))
	}

	data, _, err := s.executeRequest(ctx, params.OrganizationAndTeamData, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}

	var raw struct {
		Values []struct {
			ID        int    `json:"id"`
			Title     string `json:"title"`
			State     string `json:"state"`
			CreatedOn string `json:"created_on"`
			UpdatedOn string `json:"updated_on"`
			Content   struct {
				Raw string `json:"raw"`
			} `json:"content"`
			Reporter struct {
				DisplayName string `json:"display_name"`
				Nickname    string `json:"nickname"`
				AccountID   string `json:"account_id"`
			} `json:"reporter"`
			Links struct {
				HTML struct {
					Href string `json:"href"`
				} `json:"html"`
			} `json:"links"`
		} `json:"values"`
	}

	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("decode bitbucket issues failed: %w", err)
	}

	issues := make([]types.CodeManagementIssue, 0, len(raw.Values))
	for _, it := range raw.Values {
		body := it.Content.Raw
		username := it.Reporter.Nickname
		if username == "" {
			username = it.Reporter.DisplayName
		}
		issues = append(issues, types.CodeManagementIssue{
			ID:          strconv.Itoa(it.ID),
			Number:      it.ID,
			Title:       it.Title,
			Body:        &body,
			Description: body,
			State:       it.State,
			URL:         it.Links.HTML.Href,
			CreatedAt:   it.CreatedOn,
			UpdatedAt:   it.UpdatedOn,
			Author: &types.IssueAuthor{
				Username: username,
			},
			Platform: models.ProviderBitbucket,
		})
	}

	return issues, nil
}

func (s *BitbucketCloudService) GetIssue(ctx context.Context, params types.GetIssueParams) (*types.CodeManagementIssue, error) {
	repoDesc := &types.RepositoryDescriptor{
		Name:  params.Repository.Name,
		Owner: params.Repository.Owner,
	}
	ws, slug := s.parseRepoSlug(repoDesc)
	if ws == "" || slug == "" {
		return nil, errors.New("bitbucket cloud get issue: workspace or repository slug missing")
	}

	endpoint := fmt.Sprintf("/repositories/%s/%s/issues/%d", url.PathEscape(ws), url.PathEscape(slug), params.IssueNumber)
	data, _, err := s.executeRequest(ctx, params.OrganizationAndTeamData, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}

	var it struct {
		ID        int    `json:"id"`
		Title     string `json:"title"`
		State     string `json:"state"`
		CreatedOn string `json:"created_on"`
		UpdatedOn string `json:"updated_on"`
		Content   struct {
			Raw string `json:"raw"`
		} `json:"content"`
		Reporter struct {
			DisplayName string `json:"display_name"`
			Nickname    string `json:"nickname"`
		} `json:"reporter"`
		Links struct {
			HTML struct {
				Href string `json:"href"`
			} `json:"html"`
		} `json:"links"`
	}

	if err := json.Unmarshal(data, &it); err != nil {
		return nil, fmt.Errorf("decode bitbucket issue failed: %w", err)
	}

	body := it.Content.Raw
	username := it.Reporter.Nickname
	if username == "" {
		username = it.Reporter.DisplayName
	}

	return &types.CodeManagementIssue{
		ID:          strconv.Itoa(it.ID),
		Number:      it.ID,
		Title:       it.Title,
		Body:        &body,
		Description: body,
		State:       it.State,
		URL:         it.Links.HTML.Href,
		CreatedAt:   it.CreatedOn,
		UpdatedAt:   it.UpdatedOn,
		Author: &types.IssueAuthor{
			Username: username,
		},
		Platform: models.ProviderBitbucket,
	}, nil
}

// -------------------------------------------------------------------------------------
// Repositories API
// -------------------------------------------------------------------------------------

func (s *BitbucketCloudService) FindRepositoryByName(ctx context.Context, orgData types.OrganizationAndTeamData, name string) (*types.Repository, error) {
	parts := strings.Split(strings.Trim(name, "/"), "/")
	if len(parts) < 2 {
		return nil, fmt.Errorf("invalid repository full name: %s (expected workspace/repo)", name)
	}
	ws, slug := parts[0], parts[1]

	endpoint := fmt.Sprintf("/repositories/%s/%s", url.PathEscape(ws), url.PathEscape(slug))
	data, _, err := s.executeRequest(ctx, orgData, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}

	var raw struct {
		UUID       string `json:"uuid"`
		FullName   string `json:"full_name"`
		Name       string `json:"name"`
		IsPrivate  bool   `json:"is_private"`
		MainBranch struct {
			Name string `json:"name"`
		} `json:"mainbranch"`
		Links struct {
			HTML struct {
				Href string `json:"href"`
			} `json:"html"`
			Clone []struct {
				Name string `json:"name"`
				Href string `json:"href"`
			} `json:"clone"`
		} `json:"links"`
	}

	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("decode bitbucket repository failed: %w", err)
	}

	cloneURL := ""
	for _, c := range raw.Links.Clone {
		if c.Name == "https" {
			cloneURL = c.Href
			break
		}
	}

	return &types.Repository{
		ID:            raw.UUID,
		Name:          raw.Name,
		FullName:      raw.FullName,
		Private:       raw.IsPrivate,
		IsPrivate:     raw.IsPrivate,
		DefaultBranch: raw.MainBranch.Name,
		HTMLURL:       raw.Links.HTML.Href,
		CloneURL:      cloneURL,
		Provider:      models.ProviderBitbucket,
	}, nil
}

func (s *BitbucketCloudService) GetRepositories(ctx context.Context, orgData types.OrganizationAndTeamData, archived *bool, visibility, language string) ([]*types.Repositories, error) {
	var results []*types.Repositories
	endpoint := "/repositories?role=member&pagelen=100"

	for endpoint != "" {
		data, _, err := s.executeRequest(ctx, orgData, http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, err
		}

		var page struct {
			Next   string `json:"next"`
			Values []struct {
				UUID       string `json:"uuid"`
				FullName   string `json:"full_name"`
				Name       string `json:"name"`
				IsPrivate  bool   `json:"is_private"`
				Language   string `json:"language"`
				MainBranch struct {
					Name string `json:"name"`
				} `json:"mainbranch"`
				Links struct {
					HTML struct {
						Href string `json:"href"`
					} `json:"html"`
				} `json:"links"`
			} `json:"values"`
		}

		if err := json.Unmarshal(data, &page); err != nil {
			return nil, fmt.Errorf("decode bitbucket repositories page failed: %w", err)
		}

		for _, r := range page.Values {
			if visibility == "private" && !r.IsPrivate {
				continue
			}
			if visibility == "public" && r.IsPrivate {
				continue
			}
			if language != "" && !strings.EqualFold(r.Language, language) {
				continue
			}

			results = append(results, &types.Repositories{
				ID:            r.UUID,
				Name:          r.Name,
				FullName:      r.FullName,
				Private:       r.IsPrivate,
				DefaultBranch: r.MainBranch.Name,
				HTTPURL:       r.Links.HTML.Href,
				Language:      r.Language,
			})
		}

		endpoint = page.Next
	}

	return results, nil
}

func (s *BitbucketCloudService) GetOrganizations(ctx context.Context, orgData types.OrganizationAndTeamData) ([]*types.Organization, error) {
	data, _, err := s.executeRequest(ctx, orgData, http.MethodGet, "/workspaces?pagelen=100", nil)
	if err != nil {
		return nil, err
	}

	var raw struct {
		Values []struct {
			UUID  string `json:"uuid"`
			Slug  string `json:"slug"`
			Name  string `json:"name"`
			Links struct {
				HTML struct {
					Href string `json:"href"`
				} `json:"html"`
				Avatar struct {
					Href string `json:"href"`
				} `json:"avatar"`
			} `json:"links"`
		} `json:"values"`
	}

	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("decode bitbucket workspaces failed: %w", err)
	}

	orgs := make([]*types.Organization, 0, len(raw.Values))
	for _, w := range raw.Values {
		orgs = append(orgs, &types.Organization{
			ID:        w.UUID,
			Login:     w.Slug,
			Name:      w.Name,
			AvatarURL: w.Links.Avatar.Href,
		})
	}

	return orgs, nil
}

func (s *BitbucketCloudService) GetListMembers(ctx context.Context, orgData types.OrganizationAndTeamData) ([]types.PullRequestAuthor, error) {
	data, _, err := s.executeRequest(ctx, orgData, http.MethodGet, "/user/permissions/workspaces?pagelen=50", nil)
	if err != nil {
		return nil, err
	}

	var raw struct {
		Values []struct {
			User struct {
				UUID        string `json:"uuid"`
				DisplayName string `json:"display_name"`
				Nickname    string `json:"nickname"`
				AccountID   string `json:"account_id"`
				Links       struct {
					Avatar struct {
						Href string `json:"href"`
					} `json:"avatar"`
				} `json:"links"`
			} `json:"user"`
		} `json:"values"`
	}

	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("decode bitbucket members failed: %w", err)
	}

	authors := make([]types.PullRequestAuthor, 0, len(raw.Values))
	for _, it := range raw.Values {
		username := it.User.Nickname
		if username == "" {
			username = it.User.DisplayName
		}
		authors = append(authors, types.PullRequestAuthor{
			ID:       it.User.AccountID,
			Username: username,
			Name:     it.User.DisplayName,
		})
	}

	return authors, nil
}

func (s *BitbucketCloudService) VerifyConnection(ctx context.Context, orgData types.OrganizationAndTeamData) (*types.CodeManagementConnectionStatus, error) {
	data, code, err := s.executeRequest(ctx, orgData, http.MethodGet, "/user", nil)
	if err != nil || code != http.StatusOK {
		return &types.CodeManagementConnectionStatus{
			HasConnection:   false,
			IsConnected:     false,
			IsSetupComplete: false,
			Message:         fmt.Sprintf("verification failed (status %d): %v", code, err),
			PlatformName:    string(models.ProviderBitbucket),
		}, nil
	}

	var user struct {
		DisplayName string `json:"display_name"`
		Nickname    string `json:"nickname"`
	}
	_ = json.Unmarshal(data, &user)

	name := user.Nickname
	if name == "" {
		name = user.DisplayName
	}

	return &types.CodeManagementConnectionStatus{
		HasConnection:   true,
		IsConnected:     true,
		IsSetupComplete: true,
		Message:         "connected as " + name,
		PlatformName:    string(models.ProviderBitbucket),
	}, nil
}

func (s *BitbucketCloudService) GetDefaultBranch(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor) (string, error) {
	ws, slug := s.parseRepoSlug(repo)
	if ws == "" || slug == "" {
		return "main", nil
	}

	endpoint := fmt.Sprintf("/repositories/%s/%s", url.PathEscape(ws), url.PathEscape(slug))
	data, _, err := s.executeRequest(ctx, orgData, http.MethodGet, endpoint, nil)
	if err != nil {
		return "main", nil
	}

	var raw struct {
		MainBranch struct {
			Name string `json:"name"`
		} `json:"mainbranch"`
	}
	if err := json.Unmarshal(data, &raw); err == nil && raw.MainBranch.Name != "" {
		return raw.MainBranch.Name, nil
	}

	return "main", nil
}
