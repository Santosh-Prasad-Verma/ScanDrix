package infrastructure

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"strings"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/centralizedconfig/domain"
	"github.com/scandrix/backend/internal/netguard"
	"github.com/scandrix/backend/pkg/models"
)

var (
	// ErrVCSSourceUnavailable indicates the database repository was not provided to the VCS adapter.
	ErrVCSSourceUnavailable = errors.New("centralizedconfig: vcs repository store unavailable")
	// ErrVCSRepoNotFound indicates the repository could not be found in the caller workspace.
	ErrVCSRepoNotFound = errors.New("centralizedconfig: repository not found in workspace")
	// ErrVCSNotConnected indicates the workspace has no connected SCM credentials for the repository provider.
	ErrVCSNotConnected = errors.New("centralizedconfig: scm integration is not connected")
)

// VCSSourceRepository resolves tracked repositories and decrypted SCM integration connections.
type VCSSourceRepository interface {
	GetTrackedRepositoryByID(ctx context.Context, wsID, repositoryID uuid.UUID) (*models.TrackedRepository, error)
	ListTrackedRepositories(ctx context.Context, wsID uuid.UUID) ([]models.TrackedRepository, error)
	GetIntegrationConnection(ctx context.Context, wsID uuid.UUID, provider models.SCMProvider) (*models.IntegrationConnection, error)
}

// InstallationTokenSource mints short-lived GitHub App installation access tokens.
type InstallationTokenSource interface {
	GetInstallationToken(ctx context.Context, installationID int64) (string, error)
}

// VCSClientOptions configures base URLs and transport controls for centralized-config Git operations.
type VCSClientOptions struct {
	HTTPClient               *http.Client
	GitHubAPIBaseURL         string
	GitLabAPIBaseURL         string
	BitbucketAPIBaseURL      string
	ForgejoAPIBaseURL        string
	AllowHTTPLoopbackForTest bool
}

type vcsBackend struct {
	source       VCSSourceRepository
	tokenRotator InstallationTokenSource
	opts         VCSClientOptions
	httpClient   *http.Client
}

func newVCSBackend(source VCSSourceRepository, tokenRotator InstallationTokenSource, opts VCSClientOptions) *vcsBackend {
	client := opts.HTTPClient
	if client == nil {
		ngOpts := netguard.Options{
			BlockPrivateNetworks: !opts.AllowHTTPLoopbackForTest,
			AllowHTTPLoopback:    opts.AllowHTTPLoopbackForTest,
		}
		client = netguard.NewClient(30, ngOpts)
	}
	return &vcsBackend{
		source:       source,
		tokenRotator: tokenRotator,
		opts:         opts,
		httpClient:   client,
	}
}

type resolvedVCSRepo struct {
	wsID     uuid.UUID
	repo     *models.TrackedRepository
	owner    string
	name     string
	baseURL  string
	token    string
	username string
}

func (b *vcsBackend) resolve(ctx context.Context, orgID, repoID string) (*resolvedVCSRepo, error) {
	if b == nil || b.source == nil {
		return nil, ErrVCSSourceUnavailable
	}
	wsID, err := uuid.Parse(strings.TrimSpace(orgID))
	if err != nil || wsID == uuid.Nil {
		return nil, fmt.Errorf("centralizedconfig: valid organization UUID required, got %q", orgID)
	}

	var tracked *models.TrackedRepository
	repoTrimmed := strings.TrimSpace(repoID)
	if parsedRepoID, pErr := uuid.Parse(repoTrimmed); pErr == nil && parsedRepoID != uuid.Nil {
		tracked, err = b.source.GetTrackedRepositoryByID(ctx, wsID, parsedRepoID)
		if err != nil {
			tracked = nil
		}
	}
	if tracked == nil {
		repos, listErr := b.source.ListTrackedRepositories(ctx, wsID)
		if listErr != nil {
			return nil, fmt.Errorf("centralizedconfig: failed listing tracked repositories: %w", listErr)
		}
		for i := range repos {
			r := repos[i]
			if !r.IsActive {
				continue
			}
			if repoTrimmed == "" ||
				strings.EqualFold(r.ID.String(), repoTrimmed) ||
				strings.EqualFold(r.NamespacePath, repoTrimmed) ||
				strings.EqualFold(r.ExternalID, repoTrimmed) {
				tracked = &r
				break
			}
		}
	}
	if tracked == nil || !tracked.IsActive {
		return nil, ErrVCSRepoNotFound
	}

	conn, err := b.source.GetIntegrationConnection(ctx, wsID, tracked.Provider)
	if err != nil || conn == nil || !conn.IsConnected {
		return nil, fmt.Errorf("%s: %w", tracked.Provider, ErrVCSNotConnected)
	}
	token := strings.TrimSpace(conn.AccessTokenEnc)
	if tracked.Provider == models.ProviderGitHub && (conn.AuthType == "app" || token == "") && conn.InstallationID > 0 {
		if b.tokenRotator == nil {
			return nil, fmt.Errorf("github app token rotator unavailable: %w", ErrVCSNotConnected)
		}
		minted, mErr := b.tokenRotator.GetInstallationToken(ctx, conn.InstallationID)
		if mErr != nil {
			return nil, fmt.Errorf("failed minting github installation token: %w", mErr)
		}
		token = strings.TrimSpace(minted)
	}
	if token == "" {
		return nil, fmt.Errorf("%s credential empty: %w", tracked.Provider, ErrVCSNotConnected)
	}

	baseURL, err := b.baseURLFor(tracked.Provider)
	if err != nil {
		return nil, err
	}

	owner, name := splitRepoNamespace(tracked.NamespacePath)
	return &resolvedVCSRepo{
		wsID:     wsID,
		repo:     tracked,
		owner:    owner,
		name:     name,
		baseURL:  strings.TrimRight(baseURL, "/"),
		token:    token,
		username: strings.TrimSpace(conn.AccountName),
	}, nil
}

func (b *vcsBackend) baseURLFor(provider models.SCMProvider) (string, error) {
	var raw string
	switch provider {
	case models.ProviderGitHub:
		raw = firstNonEmpty(b.opts.GitHubAPIBaseURL, "https://api.github.com")
	case models.ProviderGitLab:
		raw = firstNonEmpty(b.opts.GitLabAPIBaseURL, "https://gitlab.com/api/v4")
	case models.ProviderBitbucket:
		raw = firstNonEmpty(b.opts.BitbucketAPIBaseURL, "https://api.bitbucket.org/2.0")
	case models.ProviderForgejo:
		raw = firstNonEmpty(b.opts.ForgejoAPIBaseURL, "https://codeberg.org/api/v1")
	default:
		return "", fmt.Errorf("unsupported scm provider %q", provider)
	}
	ngOpts := netguard.Options{
		BlockPrivateNetworks: !b.opts.AllowHTTPLoopbackForTest,
		AllowHTTPLoopback:    b.opts.AllowHTTPLoopbackForTest,
	}
	u, err := netguard.Validate(raw, ngOpts)
	if err != nil {
		return "", err
	}
	return strings.TrimRight(u.String(), "/"), nil
}

func (b *vcsBackend) doJSON(ctx context.Context, resolved *resolvedVCSRepo, method, reqURL string, body any, accept string) ([]byte, int, error) {
	ngOpts := netguard.Options{
		BlockPrivateNetworks: !b.opts.AllowHTTPLoopbackForTest,
		AllowHTTPLoopback:    b.opts.AllowHTTPLoopbackForTest,
	}
	if _, err := netguard.Validate(reqURL, ngOpts); err != nil {
		return nil, 0, err
	}

	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, 0, err
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, reqURL, reader)
	if err != nil {
		return nil, 0, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	applyAuthHeaders(req, resolved)

	resp, err := b.httpClient.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, resp.StatusCode, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return respBytes, resp.StatusCode, fmt.Errorf("%s API error (HTTP %d): %s", resolved.repo.Provider, resp.StatusCode, strings.TrimSpace(string(respBytes)))
	}
	return respBytes, resp.StatusCode, nil
}

func applyAuthHeaders(req *http.Request, resolved *resolvedVCSRepo) {
	switch resolved.repo.Provider {
	case models.ProviderGitHub:
		req.Header.Set("Authorization", "Bearer "+resolved.token)
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	case models.ProviderGitLab:
		req.Header.Set("PRIVATE-TOKEN", resolved.token)
	case models.ProviderBitbucket:
		if resolved.username != "" {
			req.SetBasicAuth(resolved.username, resolved.token)
		} else {
			req.Header.Set("Authorization", "Bearer "+resolved.token)
		}
	case models.ProviderForgejo:
		req.Header.Set("Authorization", "token "+resolved.token)
	}
}

// VCSTreeProvider implements RepositoryTreeProvider using real VCS REST APIs.
type VCSTreeProvider struct {
	backend *vcsBackend
}

// NewVCSTreeProvider creates a fail-closed, SSRF-guarded RepositoryTreeProvider backed by stored SCM integrations.
func NewVCSTreeProvider(source VCSSourceRepository, tokenRotator InstallationTokenSource) *VCSTreeProvider {
	return NewVCSTreeProviderWithOptions(source, tokenRotator, VCSClientOptions{})
}

// NewVCSTreeProviderWithOptions creates a VCSTreeProvider with explicit options (e.g. test HTTP server overrides).
func NewVCSTreeProviderWithOptions(source VCSSourceRepository, tokenRotator InstallationTokenSource, opts VCSClientOptions) *VCSTreeProvider {
	return &VCSTreeProvider{backend: newVCSBackend(source, tokenRotator, opts)}
}

// GetRepositoryTree lists files and directories recursively from the default branch of the central repository.
func (p *VCSTreeProvider) GetRepositoryTree(ctx context.Context, orgID, teamID, repoID string) ([]domain.TreeItem, error) {
	resolved, err := p.backend.resolve(ctx, orgID, repoID)
	if err != nil {
		return nil, err
	}

	defBranch := strings.TrimSpace(resolved.repo.DefaultBranch)
	if defBranch == "" {
		defBranch = "main"
	}

	switch resolved.repo.Provider {
	case models.ProviderGitHub:
		endpoint := fmt.Sprintf("%s/repos/%s/%s/git/trees/%s?recursive=1",
			resolved.baseURL, url.PathEscape(resolved.owner), url.PathEscape(resolved.name), url.PathEscape(defBranch))
		raw, _, err := p.backend.doJSON(ctx, resolved, http.MethodGet, endpoint, nil, "")
		if err != nil {
			return nil, err
		}
		var payload struct {
			Tree []struct {
				Path string `json:"path"`
				Type string `json:"type"`
				SHA  string `json:"sha"`
				Size int64  `json:"size"`
				URL  string `json:"url"`
			} `json:"tree"`
		}
		if err := json.Unmarshal(raw, &payload); err != nil {
			return nil, err
		}
		items := make([]domain.TreeItem, 0, len(payload.Tree))
		for _, item := range payload.Tree {
			typ := item.Type
			if typ == "tree" {
				typ = "directory"
			}
			items = append(items, domain.TreeItem{
				Path: item.Path,
				Type: typ,
				SHA:  item.SHA,
				Size: item.Size,
				URL:  item.URL,
			})
		}
		return items, nil

	case models.ProviderGitLab:
		project := url.PathEscape(resolved.repo.NamespacePath)
		endpoint := fmt.Sprintf("%s/projects/%s/repository/tree?recursive=true&per_page=100&ref=%s",
			resolved.baseURL, project, url.QueryEscape(defBranch))
		raw, _, err := p.backend.doJSON(ctx, resolved, http.MethodGet, endpoint, nil, "")
		if err != nil {
			return nil, err
		}
		var payload []struct {
			Path string `json:"path"`
			Type string `json:"type"`
			ID   string `json:"id"`
		}
		if err := json.Unmarshal(raw, &payload); err != nil {
			return nil, err
		}
		items := make([]domain.TreeItem, 0, len(payload))
		for _, item := range payload {
			typ := item.Type
			if typ == "tree" {
				typ = "directory"
			}
			items = append(items, domain.TreeItem{
				Path: item.Path,
				Type: typ,
				SHA:  item.ID,
			})
		}
		return items, nil

	case models.ProviderBitbucket:
		endpoint := fmt.Sprintf("%s/repositories/%s/%s/src/%s/?pagelen=100",
			resolved.baseURL, url.PathEscape(resolved.owner), url.PathEscape(resolved.name), url.PathEscape(defBranch))
		raw, _, err := p.backend.doJSON(ctx, resolved, http.MethodGet, endpoint, nil, "")
		if err != nil {
			return nil, err
		}
		var payload struct {
			Values []struct {
				Path string `json:"path"`
				Type string `json:"type"`
				Size int64  `json:"size"`
			} `json:"values"`
		}
		if err := json.Unmarshal(raw, &payload); err != nil {
			return nil, err
		}
		items := make([]domain.TreeItem, 0, len(payload.Values))
		for _, v := range payload.Values {
			typ := "blob"
			if v.Type == "commit_directory" {
				typ = "directory"
			}
			items = append(items, domain.TreeItem{Path: v.Path, Type: typ, Size: v.Size})
		}
		return items, nil

	case models.ProviderForgejo:
		endpoint := fmt.Sprintf("%s/repos/%s/%s/git/trees/%s?recursive=1",
			resolved.baseURL, url.PathEscape(resolved.owner), url.PathEscape(resolved.name), url.PathEscape(defBranch))
		raw, _, err := p.backend.doJSON(ctx, resolved, http.MethodGet, endpoint, nil, "")
		if err != nil {
			return nil, err
		}
		var payload struct {
			Tree []struct {
				Path string `json:"path"`
				Type string `json:"type"`
				SHA  string `json:"sha"`
				Size int64  `json:"size"`
			} `json:"tree"`
		}
		if err := json.Unmarshal(raw, &payload); err != nil {
			return nil, err
		}
		items := make([]domain.TreeItem, 0, len(payload.Tree))
		for _, item := range payload.Tree {
			typ := item.Type
			if typ == "tree" {
				typ = "directory"
			}
			items = append(items, domain.TreeItem{Path: item.Path, Type: typ, SHA: item.SHA, Size: item.Size})
		}
		return items, nil
	default:
		return nil, fmt.Errorf("unsupported provider %s", resolved.repo.Provider)
	}
}

// GetFileContent reads a single configuration file from the repository's default branch.
func (p *VCSTreeProvider) GetFileContent(ctx context.Context, orgID, teamID, repoID, filePath string) ([]byte, error) {
	resolved, err := p.backend.resolve(ctx, orgID, repoID)
	if err != nil {
		return nil, err
	}
	defBranch := firstNonEmpty(resolved.repo.DefaultBranch, "main")
	return p.backend.getFileAtRef(ctx, resolved, filePath, defBranch)
}

func (b *vcsBackend) getFileAtRef(ctx context.Context, resolved *resolvedVCSRepo, filePath, ref string) ([]byte, error) {
	cleanPath := strings.TrimPrefix(strings.TrimSpace(filePath), "/")
	if ref == "" {
		ref = firstNonEmpty(resolved.repo.DefaultBranch, "main")
	}

	switch resolved.repo.Provider {
	case models.ProviderGitHub, models.ProviderForgejo:
		endpoint := fmt.Sprintf("%s/repos/%s/%s/contents/%s?ref=%s",
			resolved.baseURL, url.PathEscape(resolved.owner), url.PathEscape(resolved.name),
			escapePathSegments(cleanPath), url.QueryEscape(ref))
		raw, _, err := b.doJSON(ctx, resolved, http.MethodGet, endpoint, nil, "")
		if err != nil {
			return nil, err
		}
		var payload struct {
			Encoding string `json:"encoding"`
			Content  string `json:"content"`
		}
		if err := json.Unmarshal(raw, &payload); err != nil {
			return nil, err
		}
		cleaned := strings.ReplaceAll(payload.Content, "\n", "")
		return base64.StdEncoding.DecodeString(cleaned)

	case models.ProviderGitLab:
		project := url.PathEscape(resolved.repo.NamespacePath)
		endpoint := fmt.Sprintf("%s/projects/%s/repository/files/%s?ref=%s",
			resolved.baseURL, project, url.PathEscape(cleanPath), url.QueryEscape(ref))
		raw, _, err := b.doJSON(ctx, resolved, http.MethodGet, endpoint, nil, "")
		if err != nil {
			return nil, err
		}
		var payload struct {
			Content string `json:"content"`
		}
		if err := json.Unmarshal(raw, &payload); err != nil {
			return nil, err
		}
		return base64.StdEncoding.DecodeString(strings.ReplaceAll(payload.Content, "\n", ""))

	case models.ProviderBitbucket:
		endpoint := fmt.Sprintf("%s/repositories/%s/%s/src/%s/%s",
			resolved.baseURL, url.PathEscape(resolved.owner), url.PathEscape(resolved.name),
			url.PathEscape(ref), escapePathSegments(cleanPath))
		raw, _, err := b.doJSON(ctx, resolved, http.MethodGet, endpoint, nil, "text/plain")
		return raw, err
	default:
		return nil, fmt.Errorf("unsupported provider %s", resolved.repo.Provider)
	}
}

// VCSPRClient implements GitPlatformPRClient for centralized config PR workflows.
type VCSPRClient struct {
	backend *vcsBackend
}

// NewVCSPRClient creates a fail-closed, SSRF-guarded GitPlatformPRClient.
func NewVCSPRClient(source VCSSourceRepository, tokenRotator InstallationTokenSource) *VCSPRClient {
	return NewVCSPRClientWithOptions(source, tokenRotator, VCSClientOptions{})
}

// NewVCSPRClientWithOptions creates a VCSPRClient with custom options.
func NewVCSPRClientWithOptions(source VCSSourceRepository, tokenRotator InstallationTokenSource, opts VCSClientOptions) *VCSPRClient {
	return &VCSPRClient{backend: newVCSBackend(source, tokenRotator, opts)}
}

// GetDefaultBranch fetches the configured default branch from the remote host.
func (c *VCSPRClient) GetDefaultBranch(ctx context.Context, orgID, teamID, repoID string) (string, error) {
	resolved, err := c.backend.resolve(ctx, orgID, repoID)
	if err != nil {
		return "", err
	}

	switch resolved.repo.Provider {
	case models.ProviderGitHub, models.ProviderForgejo:
		endpoint := fmt.Sprintf("%s/repos/%s/%s",
			resolved.baseURL, url.PathEscape(resolved.owner), url.PathEscape(resolved.name))
		raw, _, err := c.backend.doJSON(ctx, resolved, http.MethodGet, endpoint, nil, "")
		if err != nil {
			return "", err
		}
		var payload struct {
			DefaultBranch string `json:"default_branch"`
		}
		if err := json.Unmarshal(raw, &payload); err != nil {
			return "", err
		}
		return firstNonEmpty(payload.DefaultBranch, resolved.repo.DefaultBranch, "main"), nil

	case models.ProviderGitLab:
		project := url.PathEscape(resolved.repo.NamespacePath)
		endpoint := fmt.Sprintf("%s/projects/%s", resolved.baseURL, project)
		raw, _, err := c.backend.doJSON(ctx, resolved, http.MethodGet, endpoint, nil, "")
		if err != nil {
			return "", err
		}
		var payload struct {
			DefaultBranch string `json:"default_branch"`
		}
		if err := json.Unmarshal(raw, &payload); err != nil {
			return "", err
		}
		return firstNonEmpty(payload.DefaultBranch, resolved.repo.DefaultBranch, "main"), nil

	case models.ProviderBitbucket:
		endpoint := fmt.Sprintf("%s/repositories/%s/%s",
			resolved.baseURL, url.PathEscape(resolved.owner), url.PathEscape(resolved.name))
		raw, _, err := c.backend.doJSON(ctx, resolved, http.MethodGet, endpoint, nil, "")
		if err != nil {
			return "", err
		}
		var payload struct {
			MainBranch struct {
				Name string `json:"name"`
			} `json:"mainbranch"`
		}
		if err := json.Unmarshal(raw, &payload); err != nil {
			return "", err
		}
		return firstNonEmpty(payload.MainBranch.Name, resolved.repo.DefaultBranch, "main"), nil

	default:
		return "", fmt.Errorf("unsupported provider %s", resolved.repo.Provider)
	}
}

// GetFileContent reads a repository file at a specific ref.
func (c *VCSPRClient) GetFileContent(ctx context.Context, orgID, teamID, repoID, filePath, ref string) ([]byte, error) {
	resolved, err := c.backend.resolve(ctx, orgID, repoID)
	if err != nil {
		return nil, err
	}
	return c.backend.getFileAtRef(ctx, resolved, filePath, ref)
}

// CreateBranch creates a remote branch from baseBranch if it does not already exist.
func (c *VCSPRClient) CreateBranch(ctx context.Context, orgID, teamID, repoID, branchName, baseBranch string) error {
	resolved, err := c.backend.resolve(ctx, orgID, repoID)
	if err != nil {
		return err
	}
	baseBranch = firstNonEmpty(baseBranch, resolved.repo.DefaultBranch, "main")

	switch resolved.repo.Provider {
	case models.ProviderGitHub:
		refEndpoint := fmt.Sprintf("%s/repos/%s/%s/git/ref/heads/%s",
			resolved.baseURL, url.PathEscape(resolved.owner), url.PathEscape(resolved.name), escapePathSegments(baseBranch))
		raw, _, err := c.backend.doJSON(ctx, resolved, http.MethodGet, refEndpoint, nil, "")
		if err != nil {
			return err
		}
		var baseRef struct {
			Object struct {
				SHA string `json:"sha"`
			} `json:"object"`
		}
		if err := json.Unmarshal(raw, &baseRef); err != nil || baseRef.Object.SHA == "" {
			return fmt.Errorf("could not resolve base branch %q SHA", baseBranch)
		}
		createURL := fmt.Sprintf("%s/repos/%s/%s/git/refs",
			resolved.baseURL, url.PathEscape(resolved.owner), url.PathEscape(resolved.name))
		_, status, err := c.backend.doJSON(ctx, resolved, http.MethodPost, createURL, map[string]any{
			"ref": "refs/heads/" + branchName,
			"sha": baseRef.Object.SHA,
		}, "")
		if status == http.StatusUnprocessableEntity {
			return nil
		}
		return err

	case models.ProviderGitLab:
		project := url.PathEscape(resolved.repo.NamespacePath)
		createURL := fmt.Sprintf("%s/projects/%s/repository/branches", resolved.baseURL, project)
		_, status, err := c.backend.doJSON(ctx, resolved, http.MethodPost, createURL, map[string]any{
			"branch": branchName,
			"ref":    baseBranch,
		}, "")
		if status == http.StatusBadRequest {
			return nil
		}
		return err

	case models.ProviderBitbucket:
		refsURL := fmt.Sprintf("%s/repositories/%s/%s/refs/branches/%s",
			resolved.baseURL, url.PathEscape(resolved.owner), url.PathEscape(resolved.name), url.PathEscape(baseBranch))
		raw, _, err := c.backend.doJSON(ctx, resolved, http.MethodGet, refsURL, nil, "")
		if err != nil {
			return err
		}
		var baseRef struct {
			Target struct {
				Hash string `json:"hash"`
			} `json:"target"`
		}
		if err := json.Unmarshal(raw, &baseRef); err != nil {
			return err
		}
		createURL := fmt.Sprintf("%s/repositories/%s/%s/refs/branches",
			resolved.baseURL, url.PathEscape(resolved.owner), url.PathEscape(resolved.name))
		_, _, err = c.backend.doJSON(ctx, resolved, http.MethodPost, createURL, map[string]any{
			"name":   branchName,
			"target": map[string]string{"hash": baseRef.Target.Hash},
		}, "")
		return err

	case models.ProviderForgejo:
		createURL := fmt.Sprintf("%s/repos/%s/%s/branches",
			resolved.baseURL, url.PathEscape(resolved.owner), url.PathEscape(resolved.name))
		_, status, err := c.backend.doJSON(ctx, resolved, http.MethodPost, createURL, map[string]any{
			"new_branch_name": branchName,
			"old_branch_name": baseBranch,
		}, "")
		if status == http.StatusConflict {
			return nil
		}
		return err

	default:
		return fmt.Errorf("unsupported provider %s", resolved.repo.Provider)
	}
}

// CreateCommit commits one or more centralized config mutations to branchName.
func (c *VCSPRClient) CreateCommit(ctx context.Context, orgID, teamID, repoID, branchName, commitMessage string, mutations []domain.FileMutationOp) (string, error) {
	resolved, err := c.backend.resolve(ctx, orgID, repoID)
	if err != nil {
		return "", err
	}
	if len(mutations) == 0 {
		return "", errors.New("centralizedconfig: at least one file mutation is required")
	}

	switch resolved.repo.Provider {
	case models.ProviderGitHub:
		return c.commitGitHub(ctx, resolved, branchName, commitMessage, mutations)
	case models.ProviderGitLab:
		return c.commitGitLab(ctx, resolved, branchName, commitMessage, mutations)
	case models.ProviderBitbucket:
		return c.commitBitbucket(ctx, resolved, branchName, commitMessage, mutations)
	case models.ProviderForgejo:
		return c.commitForgejo(ctx, resolved, branchName, commitMessage, mutations)
	default:
		return "", fmt.Errorf("unsupported provider %s", resolved.repo.Provider)
	}
}

func (c *VCSPRClient) commitGitHub(ctx context.Context, resolved *resolvedVCSRepo, branchName, message string, mutations []domain.FileMutationOp) (string, error) {
	owner := url.PathEscape(resolved.owner)
	repo := url.PathEscape(resolved.name)

	refURL := fmt.Sprintf("%s/repos/%s/%s/git/ref/heads/%s", resolved.baseURL, owner, repo, escapePathSegments(branchName))
	rawRef, _, err := c.backend.doJSON(ctx, resolved, http.MethodGet, refURL, nil, "")
	if err != nil {
		return "", err
	}
	var refObj struct {
		Object struct {
			SHA string `json:"sha"`
		} `json:"object"`
	}
	if err := json.Unmarshal(rawRef, &refObj); err != nil || refObj.Object.SHA == "" {
		return "", fmt.Errorf("failed parsing branch head ref")
	}

	commitURL := fmt.Sprintf("%s/repos/%s/%s/git/commits/%s", resolved.baseURL, owner, repo, refObj.Object.SHA)
	rawCommit, _, err := c.backend.doJSON(ctx, resolved, http.MethodGet, commitURL, nil, "")
	if err != nil {
		return "", err
	}
	var commitObj struct {
		Tree struct {
			SHA string `json:"sha"`
		} `json:"tree"`
	}
	if err := json.Unmarshal(rawCommit, &commitObj); err != nil {
		return "", err
	}

	treeEntries := make([]map[string]any, 0, len(mutations))
	for _, op := range mutations {
		cleanPath := strings.TrimPrefix(op.Path, "/")
		if op.Action == domain.ActionDelete || op.Operation == "delete" {
			treeEntries = append(treeEntries, map[string]any{
				"path": cleanPath,
				"mode": "100644",
				"type": "blob",
				"sha":  nil,
			})
			continue
		}
		treeEntries = append(treeEntries, map[string]any{
			"path":    cleanPath,
			"mode":    "100644",
			"type":    "blob",
			"content": op.Content,
		})
	}

	createTreeURL := fmt.Sprintf("%s/repos/%s/%s/git/trees", resolved.baseURL, owner, repo)
	rawTree, _, err := c.backend.doJSON(ctx, resolved, http.MethodPost, createTreeURL, map[string]any{
		"base_tree": commitObj.Tree.SHA,
		"tree":      treeEntries,
	}, "")
	if err != nil {
		return "", err
	}
	var treeObj struct {
		SHA string `json:"sha"`
	}
	if err := json.Unmarshal(rawTree, &treeObj); err != nil {
		return "", err
	}

	createCommitURL := fmt.Sprintf("%s/repos/%s/%s/git/commits", resolved.baseURL, owner, repo)
	rawNewCommit, _, err := c.backend.doJSON(ctx, resolved, http.MethodPost, createCommitURL, map[string]any{
		"message": message,
		"tree":    treeObj.SHA,
		"parents": []string{refObj.Object.SHA},
	}, "")
	if err != nil {
		return "", err
	}
	var newCommit struct {
		SHA string `json:"sha"`
	}
	if err := json.Unmarshal(rawNewCommit, &newCommit); err != nil {
		return "", err
	}

	patchRefURL := fmt.Sprintf("%s/repos/%s/%s/git/refs/heads/%s", resolved.baseURL, owner, repo, escapePathSegments(branchName))
	_, _, err = c.backend.doJSON(ctx, resolved, http.MethodPatch, patchRefURL, map[string]any{
		"sha": newCommit.SHA,
	}, "")
	if err != nil {
		return "", err
	}
	return newCommit.SHA, nil
}

func (c *VCSPRClient) commitGitLab(ctx context.Context, resolved *resolvedVCSRepo, branchName, message string, mutations []domain.FileMutationOp) (string, error) {
	project := url.PathEscape(resolved.repo.NamespacePath)
	actions := make([]map[string]any, 0, len(mutations))
	for _, op := range mutations {
		cleanPath := strings.TrimPrefix(op.Path, "/")
		act := "update"
		switch {
		case op.Action == domain.ActionDelete || op.Operation == "delete":
			act = "delete"
		case op.Action == domain.ActionCreate:
			act = "create"
		}
		entry := map[string]any{
			"action":    act,
			"file_path": cleanPath,
		}
		if act != "delete" {
			entry["content"] = op.Content
		}
		actions = append(actions, entry)
	}
	endpoint := fmt.Sprintf("%s/projects/%s/repository/commits", resolved.baseURL, project)
	raw, _, err := c.backend.doJSON(ctx, resolved, http.MethodPost, endpoint, map[string]any{
		"branch":         branchName,
		"commit_message": message,
		"actions":        actions,
	}, "")
	if err != nil {
		return "", err
	}
	var res struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(raw, &res)
	return res.ID, nil
}

func (c *VCSPRClient) commitBitbucket(ctx context.Context, resolved *resolvedVCSRepo, branchName, message string, mutations []domain.FileMutationOp) (string, error) {
	ngOpts := netguard.Options{
		BlockPrivateNetworks: !c.backend.opts.AllowHTTPLoopbackForTest,
		AllowHTTPLoopback:    c.backend.opts.AllowHTTPLoopbackForTest,
	}
	endpoint := fmt.Sprintf("%s/repositories/%s/%s/src",
		resolved.baseURL, url.PathEscape(resolved.owner), url.PathEscape(resolved.name))
	if _, err := netguard.Validate(endpoint, ngOpts); err != nil {
		return "", err
	}
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("branch", branchName)
	_ = mw.WriteField("message", message)
	for _, op := range mutations {
		cleanPath := strings.TrimPrefix(op.Path, "/")
		if op.Action == domain.ActionDelete || op.Operation == "delete" {
			_ = mw.WriteField("files", cleanPath)
			continue
		}
		_ = mw.WriteField(cleanPath, op.Content)
	}
	_ = mw.Close()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, &buf)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	applyAuthHeaders(req, resolved)
	resp, err := c.backend.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return "", fmt.Errorf("bitbucket commit error (HTTP %d): %s", resp.StatusCode, string(body))
	}
	return "bitbucket-commit", nil
}

func (c *VCSPRClient) commitForgejo(ctx context.Context, resolved *resolvedVCSRepo, branchName, message string, mutations []domain.FileMutationOp) (string, error) {
	files := make([]map[string]any, 0, len(mutations))
	for _, op := range mutations {
		cleanPath := strings.TrimPrefix(op.Path, "/")
		opName := "update"
		if op.Action == domain.ActionCreate {
			opName = "create"
		} else if op.Action == domain.ActionDelete || op.Operation == "delete" {
			opName = "delete"
		}
		files = append(files, map[string]any{
			"operation": opName,
			"path":      cleanPath,
			"content":   base64.StdEncoding.EncodeToString([]byte(op.Content)),
		})
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/contents",
		resolved.baseURL, url.PathEscape(resolved.owner), url.PathEscape(resolved.name))
	raw, _, err := c.backend.doJSON(ctx, resolved, http.MethodPost, endpoint, map[string]any{
		"branch":  branchName,
		"message": message,
		"files":   files,
	}, "")
	if err != nil {
		return "", err
	}
	var res struct {
		Commit struct {
			SHA string `json:"sha"`
		} `json:"commit"`
	}
	_ = json.Unmarshal(raw, &res)
	return res.Commit.SHA, nil
}

// OpenPullRequest opens a Pull/Merge Request from sourceBranch into targetBranch and returns its web URL.
func (c *VCSPRClient) OpenPullRequest(ctx context.Context, orgID, teamID, repoID, title, description, sourceBranch, targetBranch string) (string, error) {
	resolved, err := c.backend.resolve(ctx, orgID, repoID)
	if err != nil {
		return "", err
	}
	targetBranch = firstNonEmpty(targetBranch, resolved.repo.DefaultBranch, "main")

	switch resolved.repo.Provider {
	case models.ProviderGitHub, models.ProviderForgejo:
		endpoint := fmt.Sprintf("%s/repos/%s/%s/pulls",
			resolved.baseURL, url.PathEscape(resolved.owner), url.PathEscape(resolved.name))
		raw, _, err := c.backend.doJSON(ctx, resolved, http.MethodPost, endpoint, map[string]any{
			"title": title,
			"body":  description,
			"head":  sourceBranch,
			"base":  targetBranch,
		}, "")
		if err != nil {
			return "", err
		}
		var res struct {
			HTMLURL string `json:"html_url"`
		}
		if err := json.Unmarshal(raw, &res); err != nil {
			return "", err
		}
		return res.HTMLURL, nil

	case models.ProviderGitLab:
		project := url.PathEscape(resolved.repo.NamespacePath)
		endpoint := fmt.Sprintf("%s/projects/%s/merge_requests", resolved.baseURL, project)
		raw, _, err := c.backend.doJSON(ctx, resolved, http.MethodPost, endpoint, map[string]any{
			"title":         title,
			"description":   description,
			"source_branch": sourceBranch,
			"target_branch": targetBranch,
		}, "")
		if err != nil {
			return "", err
		}
		var res struct {
			WebURL string `json:"web_url"`
		}
		if err := json.Unmarshal(raw, &res); err != nil {
			return "", err
		}
		return res.WebURL, nil

	case models.ProviderBitbucket:
		endpoint := fmt.Sprintf("%s/repositories/%s/%s/pullrequests",
			resolved.baseURL, url.PathEscape(resolved.owner), url.PathEscape(resolved.name))
		raw, _, err := c.backend.doJSON(ctx, resolved, http.MethodPost, endpoint, map[string]any{
			"title":       title,
			"description": description,
			"source":      map[string]any{"branch": map[string]string{"name": sourceBranch}},
			"destination": map[string]any{"branch": map[string]string{"name": targetBranch}},
		}, "")
		if err != nil {
			return "", err
		}
		var res struct {
			Links struct {
				HTML struct {
					Href string `json:"href"`
				} `json:"html"`
			} `json:"links"`
		}
		if err := json.Unmarshal(raw, &res); err != nil {
			return "", err
		}
		return res.Links.HTML.Href, nil

	default:
		return "", fmt.Errorf("unsupported provider %s", resolved.repo.Provider)
	}
}

// ListOpenPullRequests returns currently open pull/merge requests for the repository.
func (c *VCSPRClient) ListOpenPullRequests(ctx context.Context, orgID, teamID, repoID string) ([]RemotePullRequest, error) {
	resolved, err := c.backend.resolve(ctx, orgID, repoID)
	if err != nil {
		return nil, err
	}

	switch resolved.repo.Provider {
	case models.ProviderGitHub, models.ProviderForgejo:
		endpoint := fmt.Sprintf("%s/repos/%s/%s/pulls?state=open&per_page=50",
			resolved.baseURL, url.PathEscape(resolved.owner), url.PathEscape(resolved.name))
		raw, _, err := c.backend.doJSON(ctx, resolved, http.MethodGet, endpoint, nil, "")
		if err != nil {
			return nil, err
		}
		var items []struct {
			Number  int    `json:"number"`
			Title   string `json:"title"`
			HTMLURL string `json:"html_url"`
			State   string `json:"state"`
			Head    struct {
				Ref string `json:"ref"`
			} `json:"head"`
			Base struct {
				Ref string `json:"ref"`
			} `json:"base"`
		}
		if err := json.Unmarshal(raw, &items); err != nil {
			return nil, err
		}
		out := make([]RemotePullRequest, 0, len(items))
		for _, it := range items {
			out = append(out, RemotePullRequest{
				Number:       it.Number,
				Title:        it.Title,
				SourceBranch: it.Head.Ref,
				TargetBranch: it.Base.Ref,
				URL:          it.HTMLURL,
				State:        it.State,
			})
		}
		return out, nil

	case models.ProviderGitLab:
		project := url.PathEscape(resolved.repo.NamespacePath)
		endpoint := fmt.Sprintf("%s/projects/%s/merge_requests?state=opened&per_page=50", resolved.baseURL, project)
		raw, _, err := c.backend.doJSON(ctx, resolved, http.MethodGet, endpoint, nil, "")
		if err != nil {
			return nil, err
		}
		var items []struct {
			IID          int    `json:"iid"`
			Title        string `json:"title"`
			SourceBranch string `json:"source_branch"`
			TargetBranch string `json:"target_branch"`
			WebURL       string `json:"web_url"`
			State        string `json:"state"`
		}
		if err := json.Unmarshal(raw, &items); err != nil {
			return nil, err
		}
		out := make([]RemotePullRequest, 0, len(items))
		for _, it := range items {
			out = append(out, RemotePullRequest{
				Number:       it.IID,
				Title:        it.Title,
				SourceBranch: it.SourceBranch,
				TargetBranch: it.TargetBranch,
				URL:          it.WebURL,
				State:        it.State,
			})
		}
		return out, nil

	case models.ProviderBitbucket:
		endpoint := fmt.Sprintf("%s/repositories/%s/%s/pullrequests?state=OPEN",
			resolved.baseURL, url.PathEscape(resolved.owner), url.PathEscape(resolved.name))
		raw, _, err := c.backend.doJSON(ctx, resolved, http.MethodGet, endpoint, nil, "")
		if err != nil {
			return nil, err
		}
		var payload struct {
			Values []struct {
				ID     int    `json:"id"`
				Title  string `json:"title"`
				State  string `json:"state"`
				Source struct {
					Branch struct {
						Name string `json:"name"`
					} `json:"branch"`
				} `json:"source"`
				Destination struct {
					Branch struct {
						Name string `json:"name"`
					} `json:"branch"`
				} `json:"destination"`
				Links struct {
					HTML struct {
						Href string `json:"href"`
					} `json:"html"`
				} `json:"links"`
			} `json:"values"`
		}
		if err := json.Unmarshal(raw, &payload); err != nil {
			return nil, err
		}
		out := make([]RemotePullRequest, 0, len(payload.Values))
		for _, it := range payload.Values {
			out = append(out, RemotePullRequest{
				Number:       it.ID,
				Title:        it.Title,
				SourceBranch: it.Source.Branch.Name,
				TargetBranch: it.Destination.Branch.Name,
				URL:          it.Links.HTML.Href,
				State:        it.State,
			})
		}
		return out, nil

	default:
		return nil, fmt.Errorf("unsupported provider %s", resolved.repo.Provider)
	}
}

// GetPullRequest retrieves the live state of a centralized configuration PR.
func (c *VCSPRClient) GetPullRequest(ctx context.Context, orgID, teamID, repoID string, prNumber int) (*RemotePullRequest, error) {
	resolved, err := c.backend.resolve(ctx, orgID, repoID)
	if err != nil {
		return nil, err
	}

	switch resolved.repo.Provider {
	case models.ProviderGitHub, models.ProviderForgejo:
		endpoint := fmt.Sprintf("%s/repos/%s/%s/pulls/%d",
			resolved.baseURL, url.PathEscape(resolved.owner), url.PathEscape(resolved.name), prNumber)
		raw, _, err := c.backend.doJSON(ctx, resolved, http.MethodGet, endpoint, nil, "")
		if err != nil {
			return nil, err
		}
		var item struct {
			Number  int    `json:"number"`
			Title   string `json:"title"`
			HTMLURL string `json:"html_url"`
			State   string `json:"state"`
			Merged  bool   `json:"merged"`
			Head    struct {
				Ref string `json:"ref"`
			} `json:"head"`
			Base struct {
				Ref string `json:"ref"`
			} `json:"base"`
		}
		if err := json.Unmarshal(raw, &item); err != nil {
			return nil, err
		}
		state := item.State
		if item.Merged {
			state = "MERGED"
		}
		return &RemotePullRequest{
			Number:       item.Number,
			Title:        item.Title,
			SourceBranch: item.Head.Ref,
			TargetBranch: item.Base.Ref,
			URL:          item.HTMLURL,
			State:        state,
		}, nil

	case models.ProviderGitLab:
		project := url.PathEscape(resolved.repo.NamespacePath)
		endpoint := fmt.Sprintf("%s/projects/%s/merge_requests/%d", resolved.baseURL, project, prNumber)
		raw, _, err := c.backend.doJSON(ctx, resolved, http.MethodGet, endpoint, nil, "")
		if err != nil {
			return nil, err
		}
		var item struct {
			IID          int    `json:"iid"`
			Title        string `json:"title"`
			SourceBranch string `json:"source_branch"`
			TargetBranch string `json:"target_branch"`
			WebURL       string `json:"web_url"`
			State        string `json:"state"`
		}
		if err := json.Unmarshal(raw, &item); err != nil {
			return nil, err
		}
		return &RemotePullRequest{
			Number:       item.IID,
			Title:        item.Title,
			SourceBranch: item.SourceBranch,
			TargetBranch: item.TargetBranch,
			URL:          item.WebURL,
			State:        item.State,
		}, nil

	case models.ProviderBitbucket:
		endpoint := fmt.Sprintf("%s/repositories/%s/%s/pullrequests/%d",
			resolved.baseURL, url.PathEscape(resolved.owner), url.PathEscape(resolved.name), prNumber)
		raw, _, err := c.backend.doJSON(ctx, resolved, http.MethodGet, endpoint, nil, "")
		if err != nil {
			return nil, err
		}
		var item struct {
			ID     int    `json:"id"`
			Title  string `json:"title"`
			State  string `json:"state"`
			Source struct {
				Branch struct {
					Name string `json:"name"`
				} `json:"branch"`
			} `json:"source"`
			Destination struct {
				Branch struct {
					Name string `json:"name"`
				} `json:"branch"`
			} `json:"destination"`
			Links struct {
				HTML struct {
					Href string `json:"href"`
				} `json:"html"`
			} `json:"links"`
		}
		if err := json.Unmarshal(raw, &item); err != nil {
			return nil, err
		}
		return &RemotePullRequest{
			Number:       item.ID,
			Title:        item.Title,
			SourceBranch: item.Source.Branch.Name,
			TargetBranch: item.Destination.Branch.Name,
			URL:          item.Links.HTML.Href,
			State:        item.State,
		}, nil

	default:
		return nil, fmt.Errorf("unsupported provider %s", resolved.repo.Provider)
	}
}

func splitRepoNamespace(ns string) (owner, name string) {
	trimmed := strings.Trim(strings.TrimSpace(ns), "/")
	if idx := strings.LastIndex(trimmed, "/"); idx >= 0 {
		return trimmed[:idx], trimmed[idx+1:]
	}
	return "", trimmed
}

func escapePathSegments(p string) string {
	parts := strings.Split(strings.TrimPrefix(p, "/"), "/")
	for i := range parts {
		parts[i] = url.PathEscape(parts[i])
	}
	return strings.Join(parts, "/")
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}
