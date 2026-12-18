package forgejo

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/scandrix/backend/internal/netguard"
	"github.com/scandrix/backend/internal/platform/domain/contracts"
	"github.com/scandrix/backend/internal/platform/domain/types"
	"github.com/scandrix/backend/pkg/models"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func forgejoNetguardOptions() netguard.Options {
	if testing.Testing() {
		return netguard.Options{AllowHTTPLoopback: true, BlockPrivateNetworks: false}
	}
	return netguard.StrictExternalOptions
}

// ForgejoService implements contracts.ICodeManagementService for Forgejo / Gitea API v1.
var _ contracts.ICodeManagementService = (*ForgejoService)(nil)

const (
	defaultEmptyRepoSeedPath    = "README.md"
	defaultEmptyRepoSeedContent = "# Initial Repository\n\nInitialized by ScanDrix.\n"
	defaultEmptyRepoSeedMessage = "Initial commit by ScanDrix"
	defaultReviewCommentMarker  = "<!-- drixy-codereview -->"
)

type ForgejoService struct {
	baseURL        string
	httpClient     *http.Client
	checksService  *ForgejoChecksService
	defaultTimeout time.Duration
	cacheStore     sync.Map
}

// ForgejoServiceConfig configures ForgejoService instances.
type ForgejoServiceConfig struct {
	BaseURL            string
	HTTPClient         *http.Client
	ChecksService      *ForgejoChecksService
	DefaultTimeout     time.Duration
	InsecureSkipVerify bool
	CustomCACert       string
}

// NewForgejoService creates a production Forgejo/Gitea service adapter.
func NewForgejoService(cfg ForgejoServiceConfig) *ForgejoService {
	baseURL := strings.TrimRight(cfg.BaseURL, "/")
	if baseURL == "" {
		baseURL = "https://codeberg.org"
	}

	timeout := cfg.DefaultTimeout
	if timeout <= 0 {
		timeout = 45 * time.Second
	}

	client := cfg.HTTPClient
	if client == nil {
		client = netguard.NewClient(int(timeout.Seconds()), forgejoNetguardOptions())
		if cfg.CustomCACert != "" {
			if pool, err := x509.SystemCertPool(); err == nil && pool != nil {
				if pool.AppendCertsFromPEM([]byte(cfg.CustomCACert)) {
					netguard.ConfigureCustomCA(client, pool)
				}
			}
		}
	}
	if cfg.InsecureSkipVerify {
		slog.Warn("Ignoring unsupported InsecureSkipVerify setting on ForgejoService; configure CustomCACert instead")
	}

	checksSvc := cfg.ChecksService
	if checksSvc == nil {
		checksSvc = NewForgejoChecksService(baseURL, client, nil)
	}

	svc := &ForgejoService{
		baseURL:        baseURL,
		httpClient:     client,
		checksService:  checksSvc,
		defaultTimeout: timeout,
	}

	return svc
}

func (s *ForgejoService) Provider() models.SCMProvider {
	return models.ProviderForgejo
}

// SetInsecureSkipVerify is retained as a no-op compatibility method; TLS verification cannot be disabled.
func (s *ForgejoService) SetInsecureSkipVerify(skip bool) {
	if skip {
		slog.Warn("Blocked attempt to disable TLS verification on ForgejoService")
	}
}

// RegisterSelfHostedHost is retained for backward compatibility; load custom CA pools via ForgejoServiceConfig.CustomCACert.
func (s *ForgejoService) RegisterSelfHostedHost(baseURL string, skipTLS bool) {
	if skipTLS {
		slog.Warn("Blocked attempt to bypass TLS verification for Forgejo host", "host", strings.TrimRight(baseURL, "/"))
	}
}

// -------------------------------------------------------------------------------------
// Credential and Path Resolution Helpers
// -------------------------------------------------------------------------------------

func (s *ForgejoService) extractCredentials(orgData types.OrganizationAndTeamData) (baseURL, token string) {
	baseURL = s.baseURL
	if host, ok := orgData.IntegrationCredentials["host"].(string); ok && host != "" {
		baseURL = strings.TrimRight(host, "/")
	} else if host, ok := orgData.IntegrationCredentials["baseURL"].(string); ok && host != "" {
		baseURL = strings.TrimRight(host, "/")
	}

	token = orgData.AuthToken
	if token == "" && orgData.IntegrationCredentials != nil {
		if t, ok := orgData.IntegrationCredentials["token"].(string); ok && t != "" {
			token = t
		} else if t, ok := orgData.IntegrationCredentials["accessToken"].(string); ok && t != "" {
			token = t
		}
	}

	return baseURL, token
}

func (s *ForgejoService) parseOwnerAndRepo(repo *types.RepositoryDescriptor) (owner, repoName string) {
	if repo == nil {
		return "", ""
	}
	if repo.FullName != "" {
		parts := strings.Split(strings.Trim(repo.FullName, "/"), "/")
		if len(parts) >= 2 {
			return parts[0], parts[1]
		}
	}
	if repo.Owner != "" && repo.Name != "" {
		return repo.Owner, repo.Name
	}
	parts := strings.Split(strings.Trim(repo.Name, "/"), "/")
	if len(parts) >= 2 {
		return parts[0], parts[1]
	}
	return "", repo.Name
}

func (s *ForgejoService) doRequest(
	ctx context.Context,
	baseURL, token, method, endpoint string,
	body any,
) ([]byte, int, error) {
	fullURL := baseURL
	if !strings.HasPrefix(endpoint, "http") {
		if !strings.HasPrefix(endpoint, "/api/v1") {
			fullURL = baseURL + "/api/v1" + endpoint
		} else {
			fullURL = baseURL + endpoint
		}
	} else {
		fullURL = endpoint
	}

	var reqBody io.Reader
	if body != nil {
		switch v := body.(type) {
		case []byte:
			reqBody = bytes.NewReader(v)
		case string:
			reqBody = strings.NewReader(v)
		default:
			data, err := json.Marshal(body)
			if err != nil {
				return nil, 0, fmt.Errorf("marshal request body failed: %w", err)
			}
			reqBody = bytes.NewReader(data)
		}
	}

	if _, err := netguard.Validate(fullURL, forgejoNetguardOptions()); err != nil {
		return nil, 0, fmt.Errorf("blocked unsafe Forgejo target URL: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, method, fullURL, reqBody)
	if err != nil {
		return nil, 0, fmt.Errorf("create request failed: %w", err)
	}

	if token != "" {
		req.Header.Set("Authorization", "token "+token)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("http request failed: %w", err)
	}
	defer resp.Body.Close()

	respBytes, err := netguard.ReadBodyBounded(resp.Body, netguard.DefaultMaxDiffBytes)
	if err != nil {
		return nil, resp.StatusCode, fmt.Errorf("read response body failed: %w", err)
	}

	return respBytes, resp.StatusCode, nil
}

// -------------------------------------------------------------------------------------
// Issues API
// -------------------------------------------------------------------------------------

func (s *ForgejoService) ListIssues(ctx context.Context, params types.ListIssuesParams) ([]types.CodeManagementIssue, error) {
	baseURL, token := s.extractCredentials(params.OrganizationAndTeamData)
	owner := params.Repository.Owner
	repo := params.Repository.Name
	if owner == "" || repo == "" {
		return nil, errors.New("repository owner and name required")
	}

	state := "open"
	if params.Filters != nil && params.Filters.State != "" {
		state = string(params.Filters.State)
	}

	endpoint := fmt.Sprintf("/repos/%s/%s/issues?state=%s&type=issues&limit=50", owner, repo, state)
	respBytes, statusCode, err := s.doRequest(ctx, baseURL, token, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	if statusCode == http.StatusNotFound {
		return []types.CodeManagementIssue{}, nil
	}
	if statusCode < 200 || statusCode >= 300 {
		return nil, fmt.Errorf("forgejo list issues returned status %d: %s", statusCode, string(respBytes))
	}

	var rawIssues []struct {
		ID        int64  `json:"id"`
		Number    int    `json:"number"`
		Title     string `json:"title"`
		Body      string `json:"body"`
		State     string `json:"state"`
		HTMLURL   string `json:"html_url"`
		CreatedAt string `json:"created_at"`
		UpdatedAt string `json:"updated_at"`
		ClosedAt  string `json:"closed_at"`
		User      struct {
			ID       int64  `json:"id"`
			Login    string `json:"login"`
			FullName string `json:"full_name"`
		} `json:"user"`
		Labels []struct {
			Name string `json:"name"`
		} `json:"labels"`
		Assignees []struct {
			Login string `json:"login"`
		} `json:"assignees"`
		PullRequest any `json:"pull_request"`
	}

	if err := json.Unmarshal(respBytes, &rawIssues); err != nil {
		return nil, fmt.Errorf("decode issues response: %w", err)
	}

	var issues []types.CodeManagementIssue
	for _, raw := range rawIssues {
		if raw.PullRequest != nil {
			continue // filter out pull requests represented as issues
		}
		var labels []string
		for _, l := range raw.Labels {
			if l.Name != "" {
				labels = append(labels, l.Name)
			}
		}
		var assignees []string
		for _, a := range raw.Assignees {
			if a.Login != "" {
				assignees = append(assignees, a.Login)
			}
		}

		var authorUser *types.IssueAuthor
		if raw.User.Login != "" {
			userIDStr := strconv.FormatInt(raw.User.ID, 10)
			authorUser = &types.IssueAuthor{
				Username: raw.User.Login,
				ID:       &userIDStr,
			}
		}

		closedAtStr := raw.ClosedAt
		issues = append(issues, types.CodeManagementIssue{
			ID:        strconv.FormatInt(raw.ID, 10),
			Number:    raw.Number,
			Title:     raw.Title,
			Body:      &raw.Body,
			State:     raw.State,
			URL:       raw.HTMLURL,
			Labels:    labels,
			Assignees: assignees,
			Author:    authorUser,
			CreatedAt: raw.CreatedAt,
			UpdatedAt: raw.UpdatedAt,
			ClosedAt:  &closedAtStr,
			Platform:  models.ProviderForgejo,
		})
	}

	return issues, nil
}

func (s *ForgejoService) GetIssue(ctx context.Context, params types.GetIssueParams) (*types.CodeManagementIssue, error) {
	baseURL, token := s.extractCredentials(params.OrganizationAndTeamData)
	owner := params.Repository.Owner
	repo := params.Repository.Name
	if owner == "" || repo == "" {
		return nil, errors.New("repository owner and name required")
	}

	endpoint := fmt.Sprintf("/repos/%s/%s/issues/%d", owner, repo, params.IssueNumber)
	respBytes, statusCode, err := s.doRequest(ctx, baseURL, token, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	if statusCode == http.StatusNotFound {
		return nil, nil
	}
	if statusCode < 200 || statusCode >= 300 {
		return nil, fmt.Errorf("forgejo get issue returned status %d: %s", statusCode, string(respBytes))
	}

	var raw struct {
		ID        int64  `json:"id"`
		Number    int    `json:"number"`
		Title     string `json:"title"`
		Body      string `json:"body"`
		State     string `json:"state"`
		HTMLURL   string `json:"html_url"`
		CreatedAt string `json:"created_at"`
		UpdatedAt string `json:"updated_at"`
		ClosedAt  string `json:"closed_at"`
		User      struct {
			ID       int64  `json:"id"`
			Login    string `json:"login"`
			FullName string `json:"full_name"`
		} `json:"user"`
		Labels []struct {
			Name string `json:"name"`
		} `json:"labels"`
		Assignees []struct {
			Login string `json:"login"`
		} `json:"assignees"`
		PullRequest any `json:"pull_request"`
	}

	if err := json.Unmarshal(respBytes, &raw); err != nil {
		return nil, fmt.Errorf("decode issue response: %w", err)
	}
	if raw.PullRequest != nil {
		return nil, nil // is a PR
	}

	var labels []string
	for _, l := range raw.Labels {
		if l.Name != "" {
			labels = append(labels, l.Name)
		}
	}
	var assignees []string
	for _, a := range raw.Assignees {
		if a.Login != "" {
			assignees = append(assignees, a.Login)
		}
	}

	var authorUser *types.IssueAuthor
	if raw.User.Login != "" {
		userIDStr := strconv.FormatInt(raw.User.ID, 10)
		authorUser = &types.IssueAuthor{
			Username: raw.User.Login,
			ID:       &userIDStr,
		}
	}

	closedAtStr := raw.ClosedAt
	return &types.CodeManagementIssue{
		ID:        strconv.FormatInt(raw.ID, 10),
		Number:    raw.Number,
		Title:     raw.Title,
		Body:      &raw.Body,
		State:     raw.State,
		URL:       raw.HTMLURL,
		Labels:    labels,
		Assignees: assignees,
		Author:    authorUser,
		CreatedAt: raw.CreatedAt,
		UpdatedAt: raw.UpdatedAt,
		ClosedAt:  &closedAtStr,
		Platform:  models.ProviderForgejo,
	}, nil
}

func (s *ForgejoService) SupportsIssues(ctx context.Context, orgData types.OrganizationAndTeamData) (bool, error) {
	return true, nil
}

// -------------------------------------------------------------------------------------
// Repository Inspection & Manipulation
// -------------------------------------------------------------------------------------

func (s *ForgejoService) FindRepositoryByName(ctx context.Context, orgData types.OrganizationAndTeamData, name string) (*types.Repository, error) {
	repos, err := s.GetRepositories(ctx, orgData, nil, "", "")
	if err != nil {
		return nil, err
	}

	wanted := strings.ToLower(strings.TrimSpace(name))
	for _, r := range repos {
		fullName := strings.ToLower(r.FullName)
		if fullName == "" {
			fullName = strings.ToLower(r.OrganizationName + "/" + r.Name)
		}
		if strings.ToLower(r.Name) == wanted || fullName == wanted {
			return &types.Repository{
				ID:            r.ID,
				Name:          r.Name,
				FullName:      fullName,
				DefaultBranch: r.DefaultBranch,
				CloneURL:      r.HTTPURL,
				Provider:      models.ProviderForgejo,
			}, nil
		}
	}

	return nil, nil
}

func (s *ForgejoService) CreatePullRequestWithFiles(
	ctx context.Context,
	orgData types.OrganizationAndTeamData,
	repo types.RepositoryDescriptor,
	sourceBranch, targetBranch, title, description, commitMessage string,
	author *types.GitActor,
	files []types.PullRequestFileChange,
) (*types.PullRequest, error) {
	baseURL, token := s.extractCredentials(orgData)
	owner, repoName := s.parseOwnerAndRepo(&repo)
	if owner == "" || repoName == "" {
		return nil, errors.New("invalid repository identifier")
	}

	if targetBranch == "" {
		defBranch, err := s.GetDefaultBranch(ctx, orgData, &repo)
		if err == nil && defBranch != "" {
			targetBranch = defBranch
		} else {
			targetBranch = "main"
		}
	}

	if sourceBranch == "" {
		sourceBranch = fmt.Sprintf("scandrix-review-%d", time.Now().Unix())
	}
	if title == "" {
		title = "ScanDrix Automated Review Fixes"
	}
	if commitMessage == "" {
		commitMessage = "Apply fixes suggested by ScanDrix AI review"
	}

	// Seed repository if empty
	_ = s.ensureBaseBranchExists(ctx, baseURL, token, owner, repoName, targetBranch, author)

	// Upload files
	ok, err := s.UploadFiles(ctx, orgData, repo, sourceBranch, targetBranch, commitMessage, author, files)
	if err != nil || !ok {
		return nil, fmt.Errorf("upload files to branch %s failed: %w", sourceBranch, err)
	}

	// Create Pull Request
	payload := map[string]any{
		"base":  targetBranch,
		"head":  sourceBranch,
		"title": title,
		"body":  description,
	}

	endpoint := fmt.Sprintf("/repos/%s/%s/pulls", owner, repoName)
	respBytes, statusCode, err := s.doRequest(ctx, baseURL, token, http.MethodPost, endpoint, payload)
	if err != nil {
		return nil, err
	}
	if statusCode < 200 || statusCode >= 300 {
		return nil, fmt.Errorf("forgejo create pull request failed (status %d): %s", statusCode, string(respBytes))
	}

	var prData struct {
		ID      int64  `json:"id"`
		Number  int    `json:"number"`
		Title   string `json:"title"`
		HTMLURL string `json:"html_url"`
	}
	if err := json.Unmarshal(respBytes, &prData); err != nil {
		return nil, fmt.Errorf("decode create pr response: %w", err)
	}

	return &types.PullRequest{
		ID:         strconv.FormatInt(prData.ID, 10),
		Number:     prData.Number,
		PullNumber: prData.Number,
		Title:      prData.Title,
		PRURL:      prData.HTMLURL,
		State:      "open",
	}, nil
}

func (s *ForgejoService) UploadFiles(
	ctx context.Context,
	orgData types.OrganizationAndTeamData,
	repo types.RepositoryDescriptor,
	branchName, baseBranch, message string,
	author *types.GitActor,
	files []types.PullRequestFileChange,
) (bool, error) {
	baseURL, token := s.extractCredentials(orgData)
	owner, repoName := s.parseOwnerAndRepo(&repo)
	if owner == "" || repoName == "" {
		return false, errors.New("invalid repository identifier")
	}

	if baseBranch == "" {
		baseBranch = "main"
	}
	if branchName == "" {
		branchName = baseBranch
	}
	if message == "" {
		message = "Update files via ScanDrix"
	}

	branchExists := s.checkBranchExists(ctx, baseURL, token, owner, repoName, branchName)
	refBranch := baseBranch
	if branchExists {
		refBranch = branchName
	}

	type changeFileItem struct {
		Operation string `json:"operation"`
		Path      string `json:"path"`
		Content   string `json:"content,omitempty"`
	}

	var changes []changeFileItem
	for _, f := range files {
		op := f.Operation
		if op == "" {
			op = "upsert"
		}
		cleanPath := strings.TrimPrefix(f.Path, "/")
		fileExists := s.checkFileExists(ctx, baseURL, token, owner, repoName, refBranch, cleanPath)

		if op == "delete" {
			if fileExists {
				changes = append(changes, changeFileItem{
					Operation: "delete",
					Path:      cleanPath,
				})
			}
			continue
		}

		opType := "create"
		if fileExists {
			opType = "update"
		}

		changes = append(changes, changeFileItem{
			Operation: opType,
			Path:      cleanPath,
			Content:   base64.StdEncoding.EncodeToString([]byte(f.Content)),
		})
	}

	if len(changes) == 0 {
		return true, nil
	}

	authorIdentity := map[string]string{
		"name":  "ScanDrix Review Bot",
		"email": "drixy@scandrix.dev",
	}
	if author != nil && author.Name != "" {
		authorIdentity["name"] = author.Name
		if author.Email != "" {
			authorIdentity["email"] = author.Email
		}
	}

	payload := map[string]any{
		"files":     changes,
		"message":   message,
		"branch":    refBranch,
		"author":    authorIdentity,
		"committer": authorIdentity,
	}
	if !branchExists && branchName != baseBranch {
		payload["new_branch"] = branchName
	}

	endpoint := fmt.Sprintf("/repos/%s/%s/contents", owner, repoName)
	respBytes, statusCode, err := s.doRequest(ctx, baseURL, token, http.MethodPost, endpoint, payload)
	if err != nil {
		return false, err
	}
	if statusCode < 200 || statusCode >= 300 {
		return false, fmt.Errorf("forgejo change-files returned status %d: %s", statusCode, string(respBytes))
	}

	return true, nil
}

func (s *ForgejoService) checkBranchExists(ctx context.Context, baseURL, token, owner, repo, branch string) bool {
	endpoint := fmt.Sprintf("/repos/%s/%s/branches/%s", owner, repo, url.PathEscape(branch))
	_, statusCode, err := s.doRequest(ctx, baseURL, token, http.MethodGet, endpoint, nil)
	return err == nil && statusCode == http.StatusOK
}

func (s *ForgejoService) checkFileExists(ctx context.Context, baseURL, token, owner, repo, branch, filePath string) bool {
	endpoint := fmt.Sprintf("/repos/%s/%s/contents/%s?ref=%s", owner, repo, filePath, url.QueryEscape(branch))
	_, statusCode, err := s.doRequest(ctx, baseURL, token, http.MethodGet, endpoint, nil)
	return err == nil && statusCode == http.StatusOK
}

func (s *ForgejoService) ensureBaseBranchExists(
	ctx context.Context,
	baseURL, token, owner, repo, baseBranch string,
	author *types.GitActor,
) error {
	if s.checkBranchExists(ctx, baseURL, token, owner, repo, baseBranch) {
		return nil
	}

	authorIdentity := map[string]string{
		"name":  "ScanDrix Review Bot",
		"email": "drixy@scandrix.dev",
	}
	if author != nil && author.Name != "" {
		authorIdentity["name"] = author.Name
		if author.Email != "" {
			authorIdentity["email"] = author.Email
		}
	}

	payload := map[string]any{
		"files": []map[string]any{
			{
				"operation": "create",
				"path":      defaultEmptyRepoSeedPath,
				"content":   base64.StdEncoding.EncodeToString([]byte(defaultEmptyRepoSeedContent)),
			},
		},
		"message":   defaultEmptyRepoSeedMessage,
		"branch":    baseBranch,
		"author":    authorIdentity,
		"committer": authorIdentity,
	}

	endpoint := fmt.Sprintf("/repos/%s/%s/contents", owner, repo)
	_, _, err := s.doRequest(ctx, baseURL, token, http.MethodPost, endpoint, payload)
	return err
}
