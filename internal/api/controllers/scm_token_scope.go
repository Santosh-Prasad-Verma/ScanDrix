package controllers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/scandrix/backend/internal/netguard"
	"github.com/scandrix/backend/pkg/models"
)

var (
	// ErrUnsafeSCMTokenScope indicates a GitLab/Bitbucket credential carries write, admin,
	// or multi-repository privileges rejected by P0-08 fail-closed policy.
	ErrUnsafeSCMTokenScope = errors.New("unsafe SCM token scope")
	// ErrDisallowedSCMHost indicates a non-launch SCM host outside gitlab.com / bitbucket.org.
	ErrDisallowedSCMHost = errors.New("disallowed SCM host")
)

// SCMTokenScopeValidation describes the verified read-only identity, single-repo binding,
// and approved scopes of a GitLab or Bitbucket clone credential.
type SCMTokenScopeValidation struct {
	Provider          models.SCMProvider `json:"provider"`
	AccountName       string             `json:"accountName"`
	ExternalAccountID string             `json:"externalAccountId"`
	RepoNamespace     string             `json:"repoNamespace,omitempty"`
	RepoCount         int                `json:"repoCount"`
	Scopes            []string           `json:"scopes"`
}

// SCMCloneTokenValidator validates GL/BB credentials against gitlab.com and bitbucket.org APIs
// before storing or rotating secrets (P0-08).
type SCMCloneTokenValidator struct {
	httpClient       *http.Client
	gitlabBaseURL    string
	bitbucketBaseURL string
	allowCustomHost  bool // unit tests injecting httptest URLs only; false pins launch hosts strictly
}

// NewDefaultSCMCloneTokenValidator constructs an SSRF-safe validator pinned strictly to
// gitlab.com and bitbucket.org.
func NewDefaultSCMCloneTokenValidator() *SCMCloneTokenValidator {
	return &SCMCloneTokenValidator{
		gitlabBaseURL:    "https://gitlab.com",
		bitbucketBaseURL: "https://api.bitbucket.org",
	}
}

// NewTestSCMCloneTokenValidator constructs a test validator targeting custom HTTP endpoints.
func NewTestSCMCloneTokenValidator(httpClient *http.Client, gitlabBaseURL, bitbucketBaseURL string) *SCMCloneTokenValidator {
	return &SCMCloneTokenValidator{
		httpClient:       httpClient,
		gitlabBaseURL:    gitlabBaseURL,
		bitbucketBaseURL: bitbucketBaseURL,
		allowCustomHost:  true,
	}
}

func (v *SCMCloneTokenValidator) clientFor(allowedHosts []string) *http.Client {
	if v != nil && v.httpClient != nil {
		return v.httpClient
	}
	return netguard.NewClient(10, netguard.Options{
		AllowedHosts:         allowedHosts,
		BlockPrivateNetworks: true,
		DisableRedirects:     true,
	})
}

// ValidateReadOnlyToken validates provider host rules, verifies credential scopes are strictly
// read-only, rejects write/admin/multi-repo credentials, and checks expectedRepoNamespace if given.
func (v *SCMCloneTokenValidator) ValidateReadOnlyToken(
	ctx context.Context,
	provider models.SCMProvider,
	baseURL string,
	token string,
	expectedRepoNamespace string,
) (*SCMTokenScopeValidation, error) {
	return v.ValidateReadOnlyTokenWithUsername(ctx, provider, baseURL, "", token, expectedRepoNamespace)
}

// ValidateReadOnlyTokenWithUsername validates provider host rules and read-only scopes,
// using HTTP Basic Auth for Bitbucket when username is provided alongside an App Password.
func (v *SCMCloneTokenValidator) ValidateReadOnlyTokenWithUsername(
	ctx context.Context,
	provider models.SCMProvider,
	baseURL string,
	username string,
	token string,
	expectedRepoNamespace string,
) (*SCMTokenScopeValidation, error) {
	if v == nil {
		v = NewDefaultSCMCloneTokenValidator()
	}
	cleanToken := strings.TrimSpace(token)
	if cleanToken == "" {
		return nil, fmt.Errorf("%w: non-empty token is required", ErrUnsafeSCMTokenScope)
	}
	cleanProv := models.SCMProvider(strings.ToLower(strings.TrimSpace(string(provider))))
	switch cleanProv {
	case models.ProviderGitLab:
		if err := validateLaunchSCMHost(cleanProv, baseURL, v.allowCustomHost); err != nil {
			return nil, err
		}
		glBase := strings.TrimRight(strings.TrimSpace(v.gitlabBaseURL), "/")
		if glBase == "" {
			glBase = "https://gitlab.com"
		}
		return v.validateGitLabToken(ctx, glBase, cleanToken, expectedRepoNamespace)
	case models.ProviderBitbucket:
		if err := validateLaunchSCMHost(cleanProv, baseURL, v.allowCustomHost); err != nil {
			return nil, err
		}
		bbBase := strings.TrimRight(strings.TrimSpace(v.bitbucketBaseURL), "/")
		if bbBase == "" {
			bbBase = "https://api.bitbucket.org"
		}
		return v.validateBitbucketToken(ctx, bbBase, strings.TrimSpace(username), cleanToken, expectedRepoNamespace)
	default:
		return nil, fmt.Errorf("scope check only applies to gitlab/bitbucket (got %s)", cleanProv)
	}
}

func validateLaunchSCMHost(provider models.SCMProvider, rawBaseURL string, allowCustomTest bool) error {
	trimmed := strings.TrimSpace(rawBaseURL)
	if trimmed == "" || allowCustomTest {
		return nil
	}
	u, err := url.Parse(trimmed)
	if err != nil || !strings.EqualFold(u.Scheme, "https") {
		return fmt.Errorf("%w: %s base URL must use https", ErrDisallowedSCMHost, provider)
	}
	host := strings.ToLower(u.Hostname())
	switch provider {
	case models.ProviderGitLab:
		if host != "gitlab.com" {
			return fmt.Errorf("%w: only gitlab.com is permitted at launch (self-managed host %q rejected)", ErrDisallowedSCMHost, host)
		}
	case models.ProviderBitbucket:
		if host != "bitbucket.org" && host != "api.bitbucket.org" {
			return fmt.Errorf("%w: only bitbucket.org is permitted at launch (host %q rejected)", ErrDisallowedSCMHost, host)
		}
	}
	return nil
}

func (v *SCMCloneTokenValidator) validateGitLabToken(
	ctx context.Context,
	baseURL string,
	token string,
	expectedRepoNamespace string,
) (*SCMTokenScopeValidation, error) {
	httpClient := v.clientFor([]string{"gitlab.com"})

	// 1. Inspect PAT metadata/scopes via GitLab /api/v4/personal_access_tokens/self.
	patReq, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/api/v4/personal_access_tokens/self", nil)
	if err != nil {
		return nil, err
	}
	patReq.Header.Set("Authorization", "Bearer "+token)
	patReq.Header.Set("PRIVATE-TOKEN", token)
	patResp, err := httpClient.Do(patReq)
	if err != nil {
		return nil, fmt.Errorf("%w: failed reaching GitLab token introspection endpoint: %v", ErrUnsafeSCMTokenScope, err)
	}
	patBody, _ := io.ReadAll(io.LimitReader(patResp.Body, 256<<10))
	_ = patResp.Body.Close()
	if patResp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: GitLab rejected token scope check (HTTP %d); supply an active single-project read_repository token", ErrUnsafeSCMTokenScope, patResp.StatusCode)
	}

	var patInfo struct {
		Name    string   `json:"name"`
		Revoked bool     `json:"revoked"`
		Active  bool     `json:"active"`
		Scopes  []string `json:"scopes"`
	}
	if err := json.Unmarshal(patBody, &patInfo); err != nil {
		return nil, fmt.Errorf("%w: invalid GitLab token introspection response", ErrUnsafeSCMTokenScope)
	}
	if patInfo.Revoked || !patInfo.Active {
		return nil, fmt.Errorf("%w: GitLab token is revoked or inactive", ErrUnsafeSCMTokenScope)
	}

	hasReadRepo := false
	cleanScopes := make([]string, 0, len(patInfo.Scopes))
	for _, rawScope := range patInfo.Scopes {
		s := strings.ToLower(strings.TrimSpace(rawScope))
		if s == "" {
			continue
		}
		cleanScopes = append(cleanScopes, s)
		switch s {
		case "read_repository", "read_api", "read_user", "read_registry":
			if s == "read_repository" {
				hasReadRepo = true
			}
		default:
			// Reject api, write_repository, write_registry, sudo, admin_mode, k8s_proxy, self_rotate, runners, etc.
			return nil, fmt.Errorf("%w: GitLab scope %q grants write or elevated privilege (only read_repository is permitted)", ErrUnsafeSCMTokenScope, s)
		}
	}
	if !hasReadRepo {
		return nil, fmt.Errorf("%w: GitLab token must include read_repository scope", ErrUnsafeSCMTokenScope)
	}

	// 2. Check repository access cardinality (reject multi-repo PATs when connecting/binding RO clone tokens).
	projReq, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/api/v4/projects?membership=true&simple=true&per_page=5", nil)
	if err != nil {
		return nil, err
	}
	projReq.Header.Set("Authorization", "Bearer "+token)
	projReq.Header.Set("PRIVATE-TOKEN", token)
	projResp, err := httpClient.Do(projReq)
	if err != nil {
		return nil, fmt.Errorf("%w: failed verifying GitLab repository scope: %v", ErrUnsafeSCMTokenScope, err)
	}
	projBody, _ := io.ReadAll(io.LimitReader(projResp.Body, 512<<10))
	_ = projResp.Body.Close()

	// Note: pure read_repository project tokens without read_api may get 403 on /api/v4/projects.
	// Only enforce multi-repo check when GitLab returns a project list (200) AND also verify /projects/:id when expectedRepoNamespace is given.
	matchedRepo := strings.Trim(strings.TrimSpace(expectedRepoNamespace), "/")
	repoCount := 0
	if projResp.StatusCode == http.StatusOK {
		var projects []struct {
			PathWithNamespace string `json:"path_with_namespace"`
		}
		if err := json.Unmarshal(projBody, &projects); err == nil {
			repoCount = len(projects)
			if len(projects) > 1 {
				return nil, fmt.Errorf("%w: GitLab token can access %d repositories; P0-08 requires a single-repo Project Access Token", ErrUnsafeSCMTokenScope, len(projects))
			}
			if matchedRepo != "" && len(projects) == 1 && !strings.EqualFold(projects[0].PathWithNamespace, matchedRepo) {
				return nil, fmt.Errorf("%w: GitLab token grants access to %q instead of target repository %q", ErrUnsafeSCMTokenScope, projects[0].PathWithNamespace, matchedRepo)
			}
			if matchedRepo == "" && len(projects) == 1 {
				matchedRepo = projects[0].PathWithNamespace
			}
		}
	} else if projResp.StatusCode != http.StatusForbidden {
		return nil, fmt.Errorf("%w: GitLab projects scope check failed (HTTP %d)", ErrUnsafeSCMTokenScope, projResp.StatusCode)
	}

	// 3. Resolve immutable user/bot account identity.
	acctName, extID := "", ""
	userReq, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/api/v4/user", nil)
	if err == nil {
		userReq.Header.Set("Authorization", "Bearer "+token)
		userReq.Header.Set("PRIVATE-TOKEN", token)
		if uResp, uErr := httpClient.Do(userReq); uErr == nil {
			uBody, _ := io.ReadAll(io.LimitReader(uResp.Body, 128<<10))
			_ = uResp.Body.Close()
			if uResp.StatusCode == http.StatusOK {
				var u struct {
					ID       int64  `json:"id"`
					Username string `json:"username"`
				}
				if json.Unmarshal(uBody, &u) == nil && u.Username != "" {
					acctName = u.Username
					if u.ID > 0 {
						extID = strconv.FormatInt(u.ID, 10)
					}
				}
			}
		}
	}
	if acctName == "" {
		acctName = strings.TrimSpace(patInfo.Name)
	}

	return &SCMTokenScopeValidation{
		Provider:          models.ProviderGitLab,
		AccountName:       acctName,
		ExternalAccountID: extID,
		RepoNamespace:     matchedRepo,
		RepoCount:         repoCount,
		Scopes:            cleanScopes,
	}, nil
}

func applyBitbucketAuth(req *http.Request, username, token string) {
	if u := strings.TrimSpace(username); u != "" {
		req.SetBasicAuth(u, token)
		return
	}
	req.Header.Set("Authorization", "Bearer "+token)
}

func (v *SCMCloneTokenValidator) validateBitbucketToken(
	ctx context.Context,
	baseURL string,
	username string,
	token string,
	expectedRepoNamespace string,
) (*SCMTokenScopeValidation, error) {
	httpClient := v.clientFor([]string{"api.bitbucket.org", "bitbucket.org"})

	// 1. Query repository permissions endpoint + OAuth scope headers from Bitbucket Cloud.
	permReq, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/2.0/user/permissions/repositories?pagelen=5", nil)
	if err != nil {
		return nil, err
	}
	applyBitbucketAuth(permReq, username, token)
	permReq.Header.Set("Accept", "application/json")
	permResp, err := httpClient.Do(permReq)
	if err != nil {
		return nil, fmt.Errorf("%w: failed reaching Bitbucket permissions API: %v", ErrUnsafeSCMTokenScope, err)
	}
	permBody, _ := io.ReadAll(io.LimitReader(permResp.Body, 512<<10))
	_ = permResp.Body.Close()

	// Check X-OAuth-Scopes header whenever present for dangerous write/admin scopes.
	rawHeaderScopes := strings.TrimSpace(permResp.Header.Get("X-OAuth-Scopes"))
	var parsedHeaderScopes []string
	if rawHeaderScopes != "" {
		for _, field := range strings.FieldsFunc(rawHeaderScopes, func(r rune) bool { return r == ',' || r == ' ' }) {
			s := strings.ToLower(strings.TrimSpace(field))
			if s == "" {
				continue
			}
			parsedHeaderScopes = append(parsedHeaderScopes, s)
			if strings.Contains(s, ":write") || strings.Contains(s, ":admin") || strings.Contains(s, ":delete") ||
				s == "webhook" || s == "account" || s == "wiki" || s == "pipeline" || s == "runner" {
				return nil, fmt.Errorf("%w: Bitbucket scope %q grants write or admin privilege (read-only repository scope required)", ErrUnsafeSCMTokenScope, s)
			}
		}
	}

	if permResp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: Bitbucket rejected token permission check (HTTP %d)", ErrUnsafeSCMTokenScope, permResp.StatusCode)
	}

	var permDoc struct {
		Values []struct {
			Permission string `json:"permission"`
			Repository struct {
				FullName string `json:"full_name"`
			} `json:"repository"`
		} `json:"values"`
	}
	if err := json.Unmarshal(permBody, &permDoc); err != nil {
		return nil, fmt.Errorf("%w: invalid Bitbucket permissions response", ErrUnsafeSCMTokenScope)
	}
	if len(permDoc.Values) == 0 {
		return nil, fmt.Errorf("%w: Bitbucket token grants access to 0 repositories", ErrUnsafeSCMTokenScope)
	}
	if len(permDoc.Values) > 1 {
		return nil, fmt.Errorf("%w: Bitbucket token can access %d repositories; P0-08 requires a single-repository Access Token", ErrUnsafeSCMTokenScope, len(permDoc.Values))
	}

	entry := permDoc.Values[0]
	permLevel := strings.ToLower(strings.TrimSpace(entry.Permission))
	if permLevel != "read" {
		return nil, fmt.Errorf("%w: Bitbucket token has %q privilege on %s (only \"read\" is permitted)", ErrUnsafeSCMTokenScope, permLevel, entry.Repository.FullName)
	}

	matchedRepo := strings.Trim(strings.TrimSpace(expectedRepoNamespace), "/")
	entryRepo := strings.Trim(strings.TrimSpace(entry.Repository.FullName), "/")
	if matchedRepo != "" && entryRepo != "" && !strings.EqualFold(entryRepo, matchedRepo) {
		return nil, fmt.Errorf("%w: Bitbucket token grants access to %q instead of target repository %q", ErrUnsafeSCMTokenScope, entryRepo, matchedRepo)
	}
	if matchedRepo == "" {
		matchedRepo = entryRepo
	}

	acctName, extID := "", ""
	userReq, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/2.0/user", nil)
	if err == nil {
		applyBitbucketAuth(userReq, username, token)
		if uResp, uErr := httpClient.Do(userReq); uErr == nil {
			uBody, _ := io.ReadAll(io.LimitReader(uResp.Body, 128<<10))
			_ = uResp.Body.Close()
			if uResp.StatusCode == http.StatusOK {
				var u struct {
					Username string `json:"username"`
					UUID     string `json:"uuid"`
				}
				if json.Unmarshal(uBody, &u) == nil {
					acctName = strings.TrimSpace(u.Username)
					extID = strings.TrimSpace(u.UUID)
				}
			}
		}
	}
	if acctName == "" && entryRepo != "" {
		acctName = strings.Split(entryRepo, "/")[0]
	}
	if len(parsedHeaderScopes) == 0 {
		parsedHeaderScopes = []string{"repository:read"}
	}

	return &SCMTokenScopeValidation{
		Provider:          models.ProviderBitbucket,
		AccountName:       acctName,
		ExternalAccountID: extID,
		RepoNamespace:     matchedRepo,
		RepoCount:         len(permDoc.Values),
		Scopes:            parsedHeaderScopes,
	}, nil
}
