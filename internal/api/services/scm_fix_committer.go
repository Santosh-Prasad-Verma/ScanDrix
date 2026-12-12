package services

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/platform/domain/types"
	"github.com/scandrix/backend/internal/platform/forgejo"
	"github.com/scandrix/backend/internal/platform/github"
	"github.com/scandrix/backend/internal/platform/gitlab"
	"github.com/scandrix/backend/internal/review/fixcommits"
	"github.com/scandrix/backend/pkg/models"
)

// SCMFixCommiter implements fixcommits.GitFixCommiter, fixcommits.SandboxTargetResolver,
// and fixcommits.BranchProtectionResolver against the live connected SCM adapters.
type SCMFixCommiter struct {
	resolver       *SCMContextResolver
	httpClient     *http.Client
	githubBaseURL  string
	gitlabBaseURL  string
	forgejoBaseURL string
}

// NewSCMFixCommiter constructs a live SCM fix commiter backed by SCMContextResolver.
func NewSCMFixCommiter(resolver *SCMContextResolver) *SCMFixCommiter {
	if resolver == nil {
		return nil
	}
	return &SCMFixCommiter{
		resolver:       resolver,
		httpClient:     &http.Client{Timeout: 10 * time.Second},
		githubBaseURL:  "https://api.github.com",
		gitlabBaseURL:  "https://gitlab.com/api/v4",
		forgejoBaseURL: "https://codeberg.org/api/v1",
	}
}

// WithBranchProtectionEndpoints overrides the HTTP client and provider API base URLs (for enterprise servers or tests).
func (c *SCMFixCommiter) WithBranchProtectionEndpoints(client *http.Client, githubBaseURL, gitlabBaseURL, forgejoBaseURL string) *SCMFixCommiter {
	if c == nil {
		return nil
	}
	if client != nil {
		c.httpClient = client
	}
	if strings.TrimSpace(githubBaseURL) != "" {
		c.githubBaseURL = strings.TrimRight(strings.TrimSpace(githubBaseURL), "/")
	}
	if strings.TrimSpace(gitlabBaseURL) != "" {
		c.gitlabBaseURL = strings.TrimRight(strings.TrimSpace(gitlabBaseURL), "/")
	}
	if strings.TrimSpace(forgejoBaseURL) != "" {
		c.forgejoBaseURL = strings.TrimRight(strings.TrimSpace(forgejoBaseURL), "/")
	}
	return c
}

func (c *SCMFixCommiter) resolveForTarget(ctx context.Context) (*ResolvedSCMContext, fixcommits.SCMTarget, error) {
	if c == nil || c.resolver == nil {
		return nil, fixcommits.SCMTarget{}, errors.New("SCM fix commiter unavailable")
	}
	target, ok := fixcommits.SCMTargetFromContext(ctx)
	if !ok || target.WorkspaceID == uuid.Nil {
		return nil, target, errors.New("workspace context missing for SCM fix commit")
	}
	repoUUID, err := uuid.Parse(target.RepositoryID)
	if err != nil || repoUUID == uuid.Nil {
		return nil, target, fmt.Errorf("valid repositoryId UUID required for live SCM commit (got %q)", target.RepositoryID)
	}
	resolved, err := c.resolver.Resolve(ctx, target.WorkspaceID, repoUUID)
	if err != nil {
		return nil, target, err
	}
	return resolved, target, nil
}

func (c *SCMFixCommiter) latestHeadSHA(ctx context.Context, resolved *ResolvedSCMContext, branch string) string {
	commits, err := resolved.Adapter.GetCommits(ctx, resolved.OrgData, &resolved.Descriptor, branch, "")
	if err == nil && len(commits) > 0 && commits[0] != nil && commits[0].SHA != "" {
		return commits[0].SHA
	}
	return ""
}

func (c *SCMFixCommiter) CommitToBranch(ctx context.Context, _ string, targetBranch, filePath, content, commitMsg string) (string, error) {
	resolved, _, err := c.resolveForTarget(ctx)
	if err != nil {
		return "", err
	}
	ok, err := resolved.Adapter.UploadFiles(
		ctx,
		resolved.OrgData,
		resolved.Descriptor,
		targetBranch,
		"",
		commitMsg,
		&types.GitActor{Name: "ScanDrix Bot", Email: "bot@scandrix.dev"},
		[]types.PullRequestFileChange{{Path: filePath, Content: content, Operation: "upsert"}},
	)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", errors.New("SCM provider rejected branch file commit")
	}
	return c.latestHeadSHA(ctx, resolved, targetBranch), nil
}

func (c *SCMFixCommiter) CreateBranchAndCommit(ctx context.Context, _ string, baseBranch, newBranch, filePath, content, commitMsg string) (string, error) {
	resolved, _, err := c.resolveForTarget(ctx)
	if err != nil {
		return "", err
	}
	ok, err := resolved.Adapter.UploadFiles(
		ctx,
		resolved.OrgData,
		resolved.Descriptor,
		newBranch,
		baseBranch,
		commitMsg,
		&types.GitActor{Name: "ScanDrix Bot", Email: "bot@scandrix.dev"},
		[]types.PullRequestFileChange{{Path: filePath, Content: content, Operation: "upsert"}},
	)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", errors.New("SCM provider rejected branch creation commit")
	}
	return c.latestHeadSHA(ctx, resolved, newBranch), nil
}

func (c *SCMFixCommiter) RevertCommit(ctx context.Context, _ string, targetBranch, commitSHA, msg string) (string, error) {
	resolved, target, err := c.resolveForTarget(ctx)
	if err != nil {
		return "", err
	}
	filePath := strings.TrimSpace(target.FilePath)
	if filePath == "" {
		return "", errors.New("filePath required in revert context")
	}
	// Restore file state at parent commit `<sha>~1` when it existed; otherwise remove the newly introduced file.
	prior, readErr := resolved.Adapter.GetRepositoryContentFile(ctx, resolved.OrgData, &resolved.Descriptor, filePath, commitSHA+"~1")
	change := types.PullRequestFileChange{Path: filePath, Operation: "delete"}
	if readErr == nil && prior != nil {
		change = types.PullRequestFileChange{Path: filePath, Content: prior.Content, Operation: "upsert"}
	}
	ok, err := resolved.Adapter.UploadFiles(
		ctx,
		resolved.OrgData,
		resolved.Descriptor,
		targetBranch,
		"",
		msg,
		&types.GitActor{Name: "ScanDrix Bot", Email: "bot@scandrix.dev"},
		[]types.PullRequestFileChange{change},
	)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", errors.New("SCM provider rejected fix revert commit")
	}
	return c.latestHeadSHA(ctx, resolved, targetBranch), nil
}

// IsBranchProtected resolves server-side protected branch status via stored tracked
// repository configuration and the live connected SCM provider API.
func (c *SCMFixCommiter) IsBranchProtected(ctx context.Context, branch string) (bool, error) {
	trimmedBranch := strings.TrimSpace(branch)
	if trimmedBranch == "" {
		return false, nil
	}
	lowerBranch := strings.ToLower(trimmedBranch)
	if lowerBranch == "main" || lowerBranch == "master" || lowerBranch == "production" || lowerBranch == "prod" {
		return true, nil
	}

	resolved, _, err := c.resolveForTarget(ctx)
	if err != nil {
		return false, err
	}
	if resolved.Tracked != nil && resolved.Tracked.DefaultBranch != "" &&
		strings.EqualFold(strings.TrimSpace(resolved.Tracked.DefaultBranch), trimmedBranch) {
		return true, nil
	}
	if resolved.Adapter != nil {
		if def, defErr := resolved.Adapter.GetDefaultBranch(ctx, resolved.OrgData, &resolved.Descriptor); defErr == nil &&
			strings.TrimSpace(def) != "" && strings.EqualFold(strings.TrimSpace(def), trimmedBranch) {
			return true, nil
		}
	}

	token, _ := resolved.OrgData.IntegrationCredentials["token"].(string)
	token = strings.TrimSpace(token)
	if token == "" {
		return false, fmt.Errorf("%w: no SCM token available to verify branch protection", fixcommits.ErrProtectionLookupIndeterminate)
	}

	var provider models.SCMProvider
	if resolved.Tracked != nil && resolved.Tracked.Provider != "" {
		provider = resolved.Tracked.Provider
	} else {
		provider = models.SCMProvider(strings.TrimSpace(resolved.OrgData.Provider))
	}

	client := c.httpClient
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}

	switch provider {
	case models.ProviderGitHub:
		if resolved.Descriptor.Owner == "" || resolved.Descriptor.Name == "" {
			return false, fmt.Errorf("%w: missing GitHub repository owner/name", fixcommits.ErrProtectionLookupIndeterminate)
		}
		ghBase := c.githubBaseURL
		if ghBase == "" {
			ghBase = "https://api.github.com"
		}
		rules, bpErr := github.NewGitHubAdvancedService(client, ghBase).
			GetBranchProtection(ctx, token, resolved.Descriptor.Owner, resolved.Descriptor.Name, trimmedBranch)
		if bpErr != nil {
			return false, fmt.Errorf("%w: %v", fixcommits.ErrProtectionLookupIndeterminate, bpErr)
		}
		return rules != nil && rules.Enabled, nil

	case models.ProviderGitLab:
		projectID := strings.TrimSpace(resolved.Descriptor.ID)
		if projectID == "" {
			projectID = url.PathEscape(strings.TrimPrefix(resolved.Descriptor.FullName, "/"))
		}
		glBase := c.gitlabBaseURL
		if glBase == "" {
			glBase = "https://gitlab.com/api/v4"
		}
		rules, glErr := gitlab.NewGitLabAdvancedService(nil, client, glBase).
			GetProtectedBranches(ctx, token, projectID)
		if glErr != nil {
			return false, fmt.Errorf("%w: %v", fixcommits.ErrProtectionLookupIndeterminate, glErr)
		}
		for _, rule := range rules {
			ruleName := strings.TrimSpace(rule.Name)
			if strings.EqualFold(ruleName, trimmedBranch) {
				return true, nil
			}
			if matched, mErr := path.Match(ruleName, trimmedBranch); mErr == nil && matched {
				return true, nil
			}
		}
		return false, nil

	case models.ProviderForgejo:
		if resolved.Descriptor.Owner == "" || resolved.Descriptor.Name == "" {
			return false, fmt.Errorf("%w: missing Forgejo repository owner/name", fixcommits.ErrProtectionLookupIndeterminate)
		}
		fjBase := c.forgejoBaseURL
		if fjBase == "" {
			fjBase = "https://codeberg.org/api/v1"
		}
		bp, fjErr := forgejo.NewForgejoAdvancedService(client, fjBase).
			GetBranchProtection(ctx, token, resolved.Descriptor.Owner, resolved.Descriptor.Name, trimmedBranch)
		if fjErr != nil {
			if strings.Contains(fjErr.Error(), "status 404") {
				return false, nil
			}
			return false, fmt.Errorf("%w: %v", fixcommits.ErrProtectionLookupIndeterminate, fjErr)
		}
		return bp != nil, nil
	}

	return false, nil
}

// ResolveSandboxCloneTarget provides live SCM clone URL and ephemeral installation token for fix verification sandboxes.
func (c *SCMFixCommiter) ResolveSandboxCloneTarget(ctx context.Context) (*fixcommits.SandboxCloneTarget, error) {
	resolved, _, err := c.resolveForTarget(ctx)
	if err != nil {
		return nil, err
	}
	var ns string
	var provider models.SCMProvider
	if resolved.Tracked != nil {
		ns = strings.TrimPrefix(strings.TrimSpace(resolved.Tracked.NamespacePath), "/")
		provider = resolved.Tracked.Provider
	} else {
		ns = strings.TrimPrefix(strings.TrimSpace(resolved.Descriptor.FullName), "/")
		provider = models.SCMProvider(strings.TrimSpace(resolved.OrgData.Provider))
	}
	token, _ := resolved.OrgData.IntegrationCredentials["token"].(string)
	var cloneURL string
	switch provider {
	case models.ProviderGitLab:
		cloneURL = fmt.Sprintf("https://gitlab.com/%s.git", ns)
	case models.ProviderBitbucket:
		cloneURL = fmt.Sprintf("https://bitbucket.org/%s.git", ns)
	default:
		cloneURL = fmt.Sprintf("https://github.com/%s.git", ns)
	}
	return &fixcommits.SandboxCloneTarget{
		CloneURL:  cloneURL,
		AuthToken: token,
		Platform:  provider,
	}, nil
}
