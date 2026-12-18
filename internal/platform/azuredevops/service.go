package azuredevops

import (
	"context"
	"fmt"
	"github.com/scandrix/backend/internal/platform/domain/contracts"
	"github.com/scandrix/backend/internal/platform/domain/types"
	"github.com/scandrix/backend/pkg/models"
	"net/http"
	"strings"
	"sync"
	"time"
)

var _ contracts.ICodeManagementService = (*AzureDevOpsService)(nil)

type AzureDevOpsService struct {
	requestHelper  *AzureReposRequestHelper
	defaultTimeout time.Duration
	cacheStore     sync.Map
}

// AzureDevOpsServiceConfig configures AzureDevOpsService instances.
type AzureDevOpsServiceConfig struct {
	HTTPClient     *http.Client
	DefaultTimeout time.Duration
}

// NewAzureDevOpsService creates an enterprise Azure DevOps service adapter.
func NewAzureDevOpsService(cfg AzureDevOpsServiceConfig) *AzureDevOpsService {
	timeout := cfg.DefaultTimeout
	if timeout <= 0 {
		timeout = 45 * time.Second
	}
	helper := NewAzureReposRequestHelper(cfg.HTTPClient, timeout)

	return &AzureDevOpsService{
		requestHelper:  helper,
		defaultTimeout: timeout,
	}
}

func (s *AzureDevOpsService) Provider() models.SCMProvider {
	return models.ProviderAzure
}

// -------------------------------------------------------------------------------------
// Credential and Path Resolution Helpers
// -------------------------------------------------------------------------------------

func (s *AzureDevOpsService) extractToken(orgData types.OrganizationAndTeamData) string {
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
		if t, ok := orgData.IntegrationCredentials["pat"].(string); ok && t != "" {
			return t
		}
		if t, ok := orgData.IntegrationCredentials["accessToken"].(string); ok && t != "" {
			return t
		}
	}
	return ""
}

func (s *AzureDevOpsService) parseOrgProjectRepo(orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor) (orgName, projectID, repoID string) {
	if orgData.IntegrationCredentials != nil {
		if o, ok := orgData.IntegrationCredentials["org"].(string); ok && o != "" {
			orgName = o
		} else if o, ok := orgData.IntegrationCredentials["organization"].(string); ok && o != "" {
			orgName = o
		}
		if p, ok := orgData.IntegrationCredentials["project"].(string); ok && p != "" {
			projectID = p
		}
	}

	if repo == nil {
		return orgName, projectID, ""
	}

	repoID = repo.Name
	if repo.ID != "" {
		repoID = repo.ID
	}

	// repo.FullName may be formatted as: "org/project/repo" or "project/repo"
	parts := strings.Split(strings.Trim(repo.FullName, "/"), "/")
	if len(parts) == 3 {
		if orgName == "" {
			orgName = parts[0]
		}
		if projectID == "" {
			projectID = parts[1]
		}
		if repo.ID == "" {
			repoID = parts[2]
		}
	} else if len(parts) == 2 {
		if projectID == "" {
			projectID = parts[0]
		}
		if repo.ID == "" {
			repoID = parts[1]
		}
	}

	if repo.Owner != "" && projectID == "" {
		projectID = repo.Owner
	}

	if orgName == "" {
		orgName = orgData.OrganizationID
	}

	return orgName, projectID, repoID
}

// -------------------------------------------------------------------------------------
// Issues API (Azure DevOps uses Work Items, returns empty for generic issues)
// -------------------------------------------------------------------------------------

func (s *AzureDevOpsService) SupportsIssues(ctx context.Context, orgData types.OrganizationAndTeamData) (bool, error) {
	return false, nil
}

func (s *AzureDevOpsService) ListIssues(ctx context.Context, params types.ListIssuesParams) ([]types.CodeManagementIssue, error) {
	return []types.CodeManagementIssue{}, nil
}

func (s *AzureDevOpsService) GetIssue(ctx context.Context, params types.GetIssueParams) (*types.CodeManagementIssue, error) {
	return nil, nil
}

// -------------------------------------------------------------------------------------
// Repositories API
// -------------------------------------------------------------------------------------

func (s *AzureDevOpsService) FindRepositoryByName(ctx context.Context, orgData types.OrganizationAndTeamData, name string) (*types.Repository, error) {
	token := s.extractToken(orgData)
	org, project, repoSlug := s.parseOrgProjectRepo(orgData, &types.RepositoryDescriptor{FullName: name})

	repo, err := s.requestHelper.GetRepository(ctx, org, token, project, repoSlug)
	if err != nil {
		return nil, err
	}

	branch := strings.TrimPrefix(repo.DefaultBranch, "refs/heads/")
	if branch == "" {
		branch = "main"
	}

	return &types.Repository{
		ID:               repo.ID,
		Name:             repo.Name,
		FullName:         fmt.Sprintf("%s/%s", repo.Project.Name, repo.Name),
		DefaultBranch:    branch,
		HTMLURL:          repo.WebURL,
		CloneURL:         repo.RemoteURL,
		OrganizationName: repo.Project.Name,
		Provider:         models.ProviderAzure,
	}, nil
}

func (s *AzureDevOpsService) GetRepositories(ctx context.Context, orgData types.OrganizationAndTeamData, archived *bool, visibility, language string) ([]*types.Repositories, error) {
	token := s.extractToken(orgData)
	org, project, _ := s.parseOrgProjectRepo(orgData, nil)

	var projects []AzureProject
	var err error

	if project != "" {
		projects = []AzureProject{{ID: project, Name: project}}
	} else {
		projects, err = s.requestHelper.GetProjects(ctx, org, token)
		if err != nil {
			return nil, err
		}
	}

	var allRepos []*types.Repositories
	for _, p := range projects {
		repos, err := s.requestHelper.GetRepositories(ctx, org, token, p.ID)
		if err != nil {
			continue
		}

		for _, r := range repos {
			if r.IsDisabled {
				continue
			}

			branch := strings.TrimPrefix(r.DefaultBranch, "refs/heads/")
			if branch == "" {
				branch = "main"
			}

			allRepos = append(allRepos, &types.Repositories{
				ID:               r.ID,
				Name:             r.Name,
				FullName:         fmt.Sprintf("%s/%s", p.Name, r.Name),
				DefaultBranch:    branch,
				HTTPURL:          r.WebURL,
				OrganizationName: p.Name,
			})
		}
	}

	return allRepos, nil
}

func (s *AzureDevOpsService) GetOrganizations(ctx context.Context, orgData types.OrganizationAndTeamData) ([]*types.Organization, error) {
	org, _, _ := s.parseOrgProjectRepo(orgData, nil)
	return []*types.Organization{
		{
			ID:    org,
			Login: org,
			Name:  org,
		},
	}, nil
}

func (s *AzureDevOpsService) GetListMembers(ctx context.Context, orgData types.OrganizationAndTeamData) ([]types.PullRequestAuthor, error) {
	return []types.PullRequestAuthor{}, nil
}

func (s *AzureDevOpsService) VerifyConnection(ctx context.Context, orgData types.OrganizationAndTeamData) (*types.CodeManagementConnectionStatus, error) {
	token := s.extractToken(orgData)
	org, _, _ := s.parseOrgProjectRepo(orgData, nil)

	projects, err := s.requestHelper.GetProjects(ctx, org, token)
	if err != nil {
		return &types.CodeManagementConnectionStatus{
			HasConnection:   false,
			IsConnected:     false,
			IsSetupComplete: false,
			Message:         fmt.Sprintf("verification failed: %v", err),
			PlatformName:    string(models.ProviderAzure),
		}, nil
	}

	return &types.CodeManagementConnectionStatus{
		HasConnection:   true,
		IsConnected:     true,
		IsSetupComplete: true,
		Message:         fmt.Sprintf("connected to Azure DevOps (%d projects found)", len(projects)),
		PlatformName:    string(models.ProviderAzure),
	}, nil
}

func (s *AzureDevOpsService) GetDefaultBranch(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor) (string, error) {
	token := s.extractToken(orgData)
	org, project, repoID := s.parseOrgProjectRepo(orgData, repo)
	return s.requestHelper.GetDefaultBranch(ctx, org, token, project, repoID)
}

// -------------------------------------------------------------------------------------
// Pull Requests API
// -------------------------------------------------------------------------------------
