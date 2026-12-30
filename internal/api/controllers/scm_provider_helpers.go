package controllers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	apiservices "github.com/scandrix/backend/internal/api/services"
	"github.com/scandrix/backend/internal/netguard"
	platformazuredevops "github.com/scandrix/backend/internal/platform/azuredevops"
	platformbitbucket "github.com/scandrix/backend/internal/platform/bitbucket"
	platformcontracts "github.com/scandrix/backend/internal/platform/domain/contracts"
	"github.com/scandrix/backend/internal/platform/domain/types"
	platformforgejo "github.com/scandrix/backend/internal/platform/forgejo"
	"github.com/scandrix/backend/pkg/models"
)

type scmResolvedIdentity struct {
	AccountName       string
	ExternalAccountID string
	RepoCount         int
	VerifiedScopes    string
	Meta              apiservices.SCMConnectionMetadata
}

type scmConnectFailure struct {
	Status  int
	Code    string
	Message string
}

func normalizeSCMProvider(raw string) (models.SCMProvider, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "github":
		return models.ProviderGitHub, true
	case "gitlab":
		return models.ProviderGitLab, true
	case "bitbucket":
		return models.ProviderBitbucket, true
	case "azure", "azure_repos", "azure_devops":
		return models.ProviderAzure, true
	case "forgejo", "gitea":
		return models.ProviderForgejo, true
	default:
		return "", false
	}
}

// dashboardPlatformName maps canonical backend provider IDs to the dashboard enum keys.
func dashboardPlatformName(p models.SCMProvider) string {
	if strings.EqualFold(string(p), string(models.ProviderAzure)) {
		return "AZURE_REPOS"
	}
	return strings.ToUpper(string(p))
}

func dashboardRepoProvider(p models.SCMProvider) string {
	if strings.EqualFold(string(p), string(models.ProviderAzure)) {
		return "azure_repos"
	}
	return strings.ToLower(string(p))
}

// scmValidationConfig holds test-only overrides for SCM credential validation.
// Production callers always pass nil so netguard.StrictExternalOptions and
// netguard.NewClient cannot be bypassed.
type scmValidationConfig struct {
	httpClient          *http.Client
	forgejoNetguardOpts *netguard.Options
}

func forgejoValidationNetguardOpts(cfg *scmValidationConfig) netguard.Options {
	if cfg != nil && cfg.forgejoNetguardOpts != nil {
		return *cfg.forgejoNetguardOpts
	}
	return netguard.StrictExternalOptions
}

func extractAzureOrg(orgName, baseURL string) string {
	if o := strings.Trim(strings.TrimSpace(orgName), "/"); o != "" {
		return o
	}
	raw := strings.TrimSpace(baseURL)
	if raw == "" {
		return ""
	}
	if u, err := url.Parse(raw); err == nil && strings.EqualFold(u.Hostname(), "dev.azure.com") {
		parts := strings.Split(strings.Trim(u.Path, "/"), "/")
		if len(parts) > 0 && strings.TrimSpace(parts[0]) != "" {
			return strings.TrimSpace(parts[0])
		}
	}
	return ""
}

func saveWorkspaceSCMMetadata(
	ctx context.Context,
	repo any,
	wsID uuid.UUID,
	provider models.SCMProvider,
	meta apiservices.SCMConnectionMetadata,
) {
	store, ok := repo.(pmMetadataStore)
	if !ok || store == nil || wsID == uuid.Nil {
		return
	}
	all := apiservices.LoadSCMMetadataMap(ctx, repo, wsID)
	if meta.BaseURL == "" && meta.Organization == "" && meta.Project == "" && meta.Username == "" {
		delete(all, string(provider))
	} else {
		all[string(provider)] = meta
	}
	encoded, err := json.Marshal(all)
	if err != nil {
		return
	}
	if err := store.SetOrganizationParameter(ctx, wsID, apiservices.OrgParamKeySCMMetadata, encoded, "SCM non-secret connection metadata"); err != nil {
		slog.Warn("failed persisting SCM connection metadata", "workspace_id", wsID, "provider", provider, "error", err)
	}
}

func resolveSCMValidationClient(cfg *scmValidationConfig, opts netguard.Options) *http.Client {
	if cfg != nil && cfg.httpClient != nil {
		return cfg.httpClient
	}
	return netguard.NewClient(10, opts)
}

func validateAndResolveSCM(
	ctx context.Context,
	httpClient *http.Client,
	validationCfg *scmValidationConfig,
	validator *SCMCloneTokenValidator,
	provider models.SCMProvider,
	baseURL, orgName, username, token, expectedNamespace string,
) (*scmResolvedIdentity, *scmConnectFailure) {
	switch provider {
	case models.ProviderGitLab, models.ProviderBitbucket:
		if validator == nil {
			validator = NewDefaultSCMCloneTokenValidator()
		}
		res, valErr := validator.ValidateReadOnlyTokenWithUsername(ctx, provider, baseURL, username, token, expectedNamespace)
		if valErr != nil {
			code := "UNSAFE_TOKEN_SCOPE"
			if errors.Is(valErr, ErrDisallowedSCMHost) {
				code = "DISALLOWED_SCM_HOST"
			}
			return nil, &scmConnectFailure{Status: http.StatusBadRequest, Code: code, Message: valErr.Error()}
		}
		return &scmResolvedIdentity{
			AccountName:       res.AccountName,
			ExternalAccountID: res.ExternalAccountID,
			RepoCount:         res.RepoCount,
			VerifiedScopes:    strings.Join(res.Scopes, ","),
			Meta: apiservices.SCMConnectionMetadata{
				BaseURL:  strings.TrimRight(strings.TrimSpace(baseURL), "/"),
				Username: strings.TrimSpace(username),
			},
		}, nil

	case models.ProviderAzure:
		org := extractAzureOrg(orgName, baseURL)
		if org == "" {
			return nil, &scmConnectFailure{
				Status:  http.StatusBadRequest,
				Code:    "AZURE_ORG_REQUIRED",
				Message: "Azure DevOps organization name is required",
			}
		}
		client := resolveSCMValidationClient(validationCfg, netguard.Options{
			AllowedHosts:         []string{"dev.azure.com"},
			BlockPrivateNetworks: true,
			DisableRedirects:     true,
		})
		apiURL := "https://dev.azure.com/" + url.PathEscape(org) + "/_apis/projects?api-version=7.0"
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
		if err != nil {
			return nil, &scmConnectFailure{Status: http.StatusBadRequest, Code: "INVALID_AZURE_ORG", Message: "invalid Azure DevOps organization"}
		}
		req.SetBasicAuth("", token)
		req.Header.Set("Accept", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			return nil, &scmConnectFailure{Status: http.StatusUnprocessableEntity, Code: "INVALID_CREDENTIALS", Message: "unable to reach Azure DevOps API with supplied organization and PAT"}
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, &scmConnectFailure{Status: http.StatusUnprocessableEntity, Code: "INVALID_CREDENTIALS", Message: fmt.Sprintf("Azure DevOps rejected credentials (HTTP %d)", resp.StatusCode)}
		}
		var projList struct {
			Count int   `json:"count"`
			Value []any `json:"value"`
		}
		_ = json.Unmarshal(body, &projList)
		count := projList.Count
		if count == 0 {
			count = len(projList.Value)
		}
		return &scmResolvedIdentity{
			AccountName:       org,
			ExternalAccountID: "azure:" + strings.ToLower(org),
			RepoCount:         count,
			Meta: apiservices.SCMConnectionMetadata{
				BaseURL:      "https://dev.azure.com/" + org,
				Organization: org,
			},
		}, nil

	case models.ProviderForgejo:
		cleanURL := strings.TrimRight(strings.TrimSpace(baseURL), "/")
		if cleanURL == "" {
			return nil, &scmConnectFailure{Status: http.StatusBadRequest, Code: "FORGEJO_URL_REQUIRED", Message: "Forgejo/Gitea instance base URL is required"}
		}
		opts := forgejoValidationNetguardOpts(validationCfg)
		parsed, vErr := netguard.Validate(cleanURL, opts)
		if vErr != nil {
			return nil, &scmConnectFailure{Status: http.StatusBadRequest, Code: "DISALLOWED_SCM_HOST", Message: vErr.Error()}
		}
		if parsed.RawQuery != "" || parsed.Fragment != "" || parsed.Opaque != "" || parsed.User != nil {
			return nil, &scmConnectFailure{Status: http.StatusBadRequest, Code: "INVALID_BASE_URL", Message: "Forgejo/Gitea base URL must not include credentials, query strings, or fragments"}
		}
		cleanURL = strings.TrimRight(parsed.String(), "/")
		userEndpoint := url.URL{
			Scheme: parsed.Scheme,
			Host:   parsed.Host,
			Path:   strings.TrimRight(parsed.Path, "/") + "/api/v1/user",
		}
		if _, epErr := netguard.Validate(userEndpoint.String(), opts); epErr != nil {
			return nil, &scmConnectFailure{Status: http.StatusBadRequest, Code: "DISALLOWED_SCM_HOST", Message: epErr.Error()}
		}
		client := resolveSCMValidationClient(validationCfg, opts)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, userEndpoint.String(), nil)
		if err != nil {
			return nil, &scmConnectFailure{Status: http.StatusBadRequest, Code: "INVALID_BASE_URL", Message: "invalid Forgejo instance URL"}
		}
		req.Header.Set("Authorization", "token "+token)
		req.Header.Set("Accept", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			return nil, &scmConnectFailure{Status: http.StatusUnprocessableEntity, Code: "INVALID_CREDENTIALS", Message: "unable to reach Forgejo/Gitea instance with supplied URL and token"}
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 128<<10))
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, &scmConnectFailure{Status: http.StatusUnprocessableEntity, Code: "INVALID_CREDENTIALS", Message: fmt.Sprintf("Forgejo/Gitea rejected token (HTTP %d)", resp.StatusCode)}
		}
		var u struct {
			ID       int64  `json:"id"`
			Username string `json:"username"`
			Login    string `json:"login"`
		}
		if json.Unmarshal(body, &u) != nil {
			return nil, &scmConnectFailure{Status: http.StatusUnprocessableEntity, Code: "INVALID_CREDENTIALS", Message: "unexpected response from Forgejo/Gitea user API"}
		}
		acct := strings.TrimSpace(u.Username)
		if acct == "" {
			acct = strings.TrimSpace(u.Login)
		}
		if acct == "" {
			return nil, &scmConnectFailure{Status: http.StatusUnprocessableEntity, Code: "INVALID_CREDENTIALS", Message: "unable to resolve Forgejo account username"}
		}
		extID := ""
		if u.ID > 0 {
			extID = "forgejo:" + strings.ToLower(parsed.Hostname()) + ":" + strconv.FormatInt(u.ID, 10)
		}
		return &scmResolvedIdentity{
			AccountName:       acct,
			ExternalAccountID: extID,
			Meta: apiservices.SCMConnectionMetadata{
				BaseURL: cleanURL,
			},
		}, nil

	case models.ProviderGitHub:
		acct, extID, count := resolveSCMTokenIdentity(ctx, httpClient, models.ProviderGitHub, token)
		return &scmResolvedIdentity{
			AccountName:       acct,
			ExternalAccountID: extID,
			RepoCount:         count,
		}, nil
	}

	return nil, &scmConnectFailure{Status: http.StatusBadRequest, Code: "UNSUPPORTED_PROVIDER", Message: "unsupported SCM provider"}
}

func buildAdapterForProvider(
	httpClient *http.Client,
	provider models.SCMProvider,
	conn *models.IntegrationConnection,
	meta apiservices.SCMConnectionMetadata,
) (platformcontracts.ICodeManagementService, types.OrganizationAndTeamData) {
	var customClient *http.Client
	if httpClient != nil && httpClient.Transport != nil {
		customClient = httpClient
	}
	creds := map[string]any{
		"token": conn.AccessTokenEnc,
		"org":   conn.AccountName,
	}
	if meta.BaseURL != "" {
		creds["host"] = meta.BaseURL
		creds["baseURL"] = meta.BaseURL
	}
	if meta.Organization != "" {
		creds["org"] = meta.Organization
		creds["organization"] = meta.Organization
	}
	if meta.Project != "" {
		creds["project"] = meta.Project
	}
	if meta.Username != "" {
		creds["username"] = meta.Username
		creds["appPassword"] = conn.AccessTokenEnc
	}
	orgData := types.OrganizationAndTeamData{
		OrganizationID:         conn.WorkspaceID.String(),
		WorkspaceID:            conn.WorkspaceID,
		Provider:               string(provider),
		AuthToken:              conn.AccessTokenEnc,
		IntegrationCredentials: creds,
	}

	switch provider {
	case models.ProviderBitbucket:
		cloud := platformbitbucket.NewBitbucketCloudService(platformbitbucket.BitbucketCloudConfig{
			HTTPClient:     customClient,
			DefaultTimeout: 15 * time.Second,
		})
		server := platformbitbucket.NewBitbucketServerService(platformbitbucket.BitbucketServerConfig{
			BaseURL:        meta.BaseURL,
			HTTPClient:     customClient,
			DefaultTimeout: 15 * time.Second,
		})
		return platformbitbucket.NewBitbucketService(cloud, server), orgData
	case models.ProviderAzure:
		return platformazuredevops.NewAzureDevOpsService(platformazuredevops.AzureDevOpsServiceConfig{
			HTTPClient:     customClient,
			DefaultTimeout: 15 * time.Second,
		}), orgData
	case models.ProviderForgejo:
		return platformforgejo.NewForgejoService(platformforgejo.ForgejoServiceConfig{
			BaseURL:        meta.BaseURL,
			HTTPClient:     customClient,
			DefaultTimeout: 15 * time.Second,
		}), orgData
	default:
		return nil, orgData
	}
}

func (c *CodeManagementController) fetchAdapterRepositories(
	ctx context.Context,
	wsID uuid.UUID,
	provider models.SCMProvider,
	tracked map[string]bool,
) ([]WebRepositoryItem, int) {
	if c.repo == nil || wsID == uuid.Nil {
		return nil, http.StatusOK
	}
	conn, err := c.repo.GetIntegrationConnection(ctx, wsID, provider)
	if err != nil || conn == nil || !conn.IsConnected || strings.TrimSpace(conn.AccessTokenEnc) == "" {
		return nil, http.StatusOK
	}
	meta := apiservices.LoadSCMMetadataMap(ctx, c.repo, wsID)[string(provider)]
	adapter, orgData := buildAdapterForProvider(c.httpClient, provider, conn, meta)
	if adapter == nil {
		return nil, http.StatusOK
	}
	rawRepos, err := adapter.GetRepositories(ctx, orgData, nil, "", "")
	if err != nil {
		errMsg := strings.ToLower(err.Error())
		if strings.Contains(errMsg, "401") || strings.Contains(errMsg, "403") {
			return nil, http.StatusUnauthorized
		}
		return nil, http.StatusBadGateway
	}

	provTag := dashboardRepoProvider(provider)
	items := make([]WebRepositoryItem, 0, len(rawRepos))
	for _, r := range rawRepos {
		if r == nil {
			continue
		}
		fullName := strings.TrimSpace(r.FullName)
		if fullName == "" {
			fullName = strings.TrimSpace(r.Name)
		}
		defBranch := strings.TrimSpace(r.DefaultBranch)
		if defBranch == "" {
			defBranch = "main"
		}
		idStr := strings.TrimSpace(r.ID)
		if idStr == "" {
			idStr = fullName
		}
		vis := r.Visibility
		if vis == "" {
			if r.Private {
				vis = "private"
			} else {
				vis = "public"
			}
		}
		org := strings.TrimSpace(r.OrganizationName)
		if org == "" && strings.Contains(fullName, "/") {
			org = strings.SplitN(fullName, "/", 2)[0]
		}
		items = append(items, WebRepositoryItem{
			ID:               idStr,
			Provider:         provTag,
			Name:             r.Name,
			FullName:         fullName,
			DefaultBranch:    defBranch,
			HTTPUrl:          r.HTTPURL,
			AvatarURL:        r.AvatarURL,
			Language:         r.Language,
			OrganizationName: org,
			Visibility:       vis,
			WorkspaceID:      wsID.String(),
			Selected:         tracked[fullName] || tracked[idStr],
			LastActivityAt:   r.LastActivityAt,
		})
	}
	return items, http.StatusOK
}

func (c *CodeManagementController) fetchAdapterPullRequests(
	ctx context.Context,
	wsID uuid.UUID,
	provider models.SCMProvider,
	repoNamespace, repoID, state string,
) []WebPullRequestItem {
	if c.repo == nil || wsID == uuid.Nil {
		return nil
	}
	conn, err := c.repo.GetIntegrationConnection(ctx, wsID, provider)
	if err != nil || conn == nil || !conn.IsConnected || strings.TrimSpace(conn.AccessTokenEnc) == "" {
		return nil
	}
	meta := apiservices.LoadSCMMetadataMap(ctx, c.repo, wsID)[string(provider)]
	adapter, orgData := buildAdapterForProvider(c.httpClient, provider, conn, meta)
	if adapter == nil {
		return nil
	}
	owner, name := "", repoNamespace
	if parts := strings.SplitN(strings.Trim(repoNamespace, "/"), "/", 2); len(parts) == 2 {
		owner, name = parts[0], parts[1]
	}
	prs, err := adapter.GetPullRequests(ctx, orgData, &types.RepositoryDescriptor{
		ID:       repoID,
		Owner:    owner,
		Name:     name,
		FullName: repoNamespace,
	}, state, "", "")
	if err != nil {
		return nil
	}
	out := make([]WebPullRequestItem, 0, len(prs))
	for _, pr := range prs {
		if pr == nil {
			continue
		}
		num := pr.PullNumber
		if num == 0 {
			num = pr.Number
		}
		prURL := pr.URL
		if prURL == "" {
			prURL = pr.PRURL
		}
		author := pr.Author
		if author == "" {
			author = pr.User.Login
		}
		src := pr.SourceBranch
		if src == "" {
			src = pr.SourceRefName
		}
		tgt := pr.TargetBranch
		if tgt == "" {
			tgt = pr.TargetRefName
		}
		out = append(out, WebPullRequestItem{
			ID:         pr.ID,
			PullNumber: num,
			Repository: WebRepoRef{
				ID:   repoID,
				Name: repoNamespace,
			},
			Title:          pr.Title,
			State:          pr.State,
			Author:         author,
			SourceBranch:   src,
			TargetBranch:   tgt,
			URL:            prURL,
			LastActivityAt: pr.UpdatedAt,
		})
	}
	return out
}
