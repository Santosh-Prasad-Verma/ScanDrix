package azuredevops

import (
	"context"
	"errors"
	"fmt"
	"github.com/scandrix/backend/internal/platform/domain/types"
	"github.com/scandrix/backend/pkg/models"
	"log"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

func (s *AzureDevOpsService) GetAllCommentsInPullRequest(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int) ([]*types.PullRequestReviewComment, error) {
	token := s.extractToken(orgData)
	org, project, repoID := s.parseOrgProjectRepo(orgData, repo)

	threads, err := s.requestHelper.GetPullRequestComments(ctx, org, token, project, repoID, prNumber)
	if err != nil {
		return nil, err
	}

	var results []*types.PullRequestReviewComment
	for _, t := range threads {
		if t.IsDeleted {
			continue
		}

		filePath := ""
		line := 0
		if t.ThreadContext != nil {
			filePath = strings.TrimPrefix(t.ThreadContext.FilePath, "/")
			if t.ThreadContext.RightFileEnd != nil {
				line = t.ThreadContext.RightFileEnd.Line
			}
		}

		threadIDStr := strconv.Itoa(t.ID)

		for _, c := range t.Comments {
			if c.IsDeleted {
				continue
			}

			results = append(results, &types.PullRequestReviewComment{
				ID:        strconv.Itoa(c.ID),
				ThreadID:  threadIDStr,
				Path:      filePath,
				Line:      line,
				StartLine: line,
				Body:      c.Content,
				Author: &types.PullRequestCommentAuthor{
					ID:       c.Author.ID,
					Username: c.Author.UniqueName,
					Name:     c.Author.DisplayName,
				},
				CreatedAt: c.PublishedDate.Format(time.RFC3339),
			})
		}
	}

	return results, nil
}

func (s *AzureDevOpsService) GetPullRequestReviewComments(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int) ([]*types.PullRequestReviewComment, error) {
	all, err := s.GetAllCommentsInPullRequest(ctx, orgData, repo, prNumber)
	if err != nil {
		return nil, err
	}
	var inline []*types.PullRequestReviewComment
	for _, c := range all {
		if c.Path != "" && c.Line > 0 {
			inline = append(inline, c)
		}
	}
	return inline, nil
}

func (s *AzureDevOpsService) GetPullRequestReviewThreads(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int) ([]*types.PullRequestReviewComment, error) {
	token := s.extractToken(orgData)
	org, project, repoID := s.parseOrgProjectRepo(orgData, repo)

	threads, err := s.requestHelper.GetPullRequestComments(ctx, org, token, project, repoID, prNumber)
	if err != nil {
		return nil, err
	}

	var results []*types.PullRequestReviewComment
	for _, t := range threads {
		if t.IsDeleted || len(t.Comments) == 0 {
			continue
		}
		c := t.Comments[0]
		filePath := ""
		line := 0
		if t.ThreadContext != nil {
			filePath = strings.TrimPrefix(t.ThreadContext.FilePath, "/")
			if t.ThreadContext.RightFileEnd != nil {
				line = t.ThreadContext.RightFileEnd.Line
			}
		}

		results = append(results, &types.PullRequestReviewComment{
			ID:        strconv.Itoa(c.ID),
			ThreadID:  strconv.Itoa(t.ID),
			Path:      filePath,
			Line:      line,
			StartLine: line,
			Body:      c.Content,
			Author: &types.PullRequestCommentAuthor{
				ID:       c.Author.ID,
				Username: c.Author.UniqueName,
				Name:     c.Author.DisplayName,
			},
			CreatedAt: c.PublishedDate.Format(time.RFC3339),
		})
	}

	return results, nil
}

func (s *AzureDevOpsService) GetPullRequestReviewComment(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, commentID string) (*types.PullRequestReviewComment, error) {
	token := s.extractToken(orgData)
	org, project, repoID := s.parseOrgProjectRepo(orgData, repo)

	// commentID is expected to be in format "threadID" or "threadID:commentID"
	parts := strings.SplitN(commentID, ":", 2)
	threadID, _ := strconv.Atoi(parts[0])
	targetCommentID := 0
	if len(parts) > 1 {
		targetCommentID, _ = strconv.Atoi(parts[1])
	}

	// Fetch all threads for the first open PR (commentID doesn't include prNumber)
	prs, err := s.requestHelper.GetPullRequestsByRepo(ctx, org, token, project, repoID, "active", "", "")
	if err != nil || len(prs) == 0 {
		return nil, err
	}

	for _, pr := range prs {
		threads, err := s.requestHelper.GetPullRequestComments(ctx, org, token, project, repoID, pr.PullRequestID)
		if err != nil {
			continue
		}

		for _, t := range threads {
			if t.ID != threadID {
				continue
			}
			for _, c := range t.Comments {
				if targetCommentID > 0 && c.ID != targetCommentID {
					continue
				}
				var filePath string
				if t.ThreadContext != nil {
					filePath = t.ThreadContext.FilePath
				}
				return &types.PullRequestReviewComment{
					ID:        strconv.Itoa(c.ID),
					ThreadID:  strconv.Itoa(t.ID),
					Path:      filePath,
					Body:      c.Content,
					CreatedAt: c.PublishedDate.Format(time.RFC3339),
					Author: &types.PullRequestCommentAuthor{
						ID:       c.Author.ID,
						Username: c.Author.UniqueName,
						Name:     c.Author.DisplayName,
					},
				}, nil
			}
		}
	}

	return nil, nil
}

func (s *AzureDevOpsService) CreateReviewComment(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, comment types.PullRequestReviewComment) (*types.PullRequestReviewComment, error) {
	token := s.extractToken(orgData)
	org, project, repoID := s.parseOrgProjectRepo(orgData, repo)

	thread, err := s.requestHelper.CreateReviewComment(ctx, org, token, project, repoID, prNumber, comment.Path, comment.StartLine, comment.Line, comment.Body)
	if err != nil {
		return nil, err
	}

	commentID := strconv.Itoa(thread.ID)
	if len(thread.Comments) > 0 {
		commentID = strconv.Itoa(thread.Comments[0].ID)
	}

	comment.ID = commentID
	comment.ThreadID = strconv.Itoa(thread.ID)
	return &comment, nil
}

func (s *AzureDevOpsService) CreateCommentInPullRequest(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, body string) (*types.PullRequestReviewComment, error) {
	token := s.extractToken(orgData)
	org, project, repoID := s.parseOrgProjectRepo(orgData, repo)

	thread, err := s.requestHelper.CreateGeneralThread(ctx, org, token, project, repoID, prNumber, body)
	if err != nil {
		return nil, err
	}

	commentID := strconv.Itoa(thread.ID)
	if len(thread.Comments) > 0 {
		commentID = strconv.Itoa(thread.Comments[0].ID)
	}

	return &types.PullRequestReviewComment{
		ID:       commentID,
		ThreadID: strconv.Itoa(thread.ID),
		Body:     body,
	}, nil
}

func (s *AzureDevOpsService) CreateIssueComment(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, body string) (*types.PullRequestReviewComment, error) {
	return s.CreateCommentInPullRequest(ctx, orgData, repo, prNumber, body)
}

func (s *AzureDevOpsService) CreateSingleIssueComment(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, body string) (*types.PullRequestReviewComment, error) {
	return s.CreateCommentInPullRequest(ctx, orgData, repo, prNumber, body)
}

func (s *AzureDevOpsService) CreateResponseToComment(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, parentCommentID, body string) (*types.PullRequestReviewComment, error) {
	token := s.extractToken(orgData)
	org, project, repoID := s.parseOrgProjectRepo(orgData, repo)

	threadID, _ := strconv.Atoi(parentCommentID)
	c, err := s.requestHelper.AddCommentToThread(ctx, org, token, project, repoID, prNumber, threadID, 0, body)
	if err != nil {
		return nil, err
	}

	return &types.PullRequestReviewComment{
		ID:       strconv.Itoa(c.ID),
		ThreadID: parentCommentID,
		Body:     body,
	}, nil
}

func (s *AzureDevOpsService) UpdateResponseToComment(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, parentID, commentID, body string) (*types.PullRequestReviewComment, error) {
	err := s.UpdateIssueComment(ctx, orgData, repo, commentID, body)
	if err != nil {
		return nil, err
	}
	return &types.PullRequestReviewComment{
		ID:       commentID,
		ThreadID: parentID,
		Body:     body,
	}, nil
}

func (s *AzureDevOpsService) UpdateIssueComment(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, commentID string, body string) error {
	token := s.extractToken(orgData)
	org, project, repoID := s.parseOrgProjectRepo(orgData, repo)

	// commentID is in format "threadID:commentID" or "threadID"
	parts := strings.SplitN(commentID, ":", 2)
	threadID, _ := strconv.Atoi(parts[0])
	cID := 1 // Default to first comment in thread
	if len(parts) > 1 {
		cID, _ = strconv.Atoi(parts[1])
	}

	// We need the PR number - find PRs for the repo to update comment
	prs, err := s.requestHelper.GetPullRequestsByRepo(ctx, org, token, project, repoID, "active", "", "")
	if err != nil || len(prs) == 0 {
		return fmt.Errorf("no active pull requests found to update comment")
	}

	for _, pr := range prs {
		err := s.requestHelper.UpdateCommentInThread(ctx, org, token, project, repoID, pr.PullRequestID, threadID, cID, body)
		if err == nil {
			return nil
		}
	}

	return fmt.Errorf("failed to update comment %s", commentID)
}

func (s *AzureDevOpsService) MinimizeComment(ctx context.Context, orgData types.OrganizationAndTeamData, commentID string, reason string) error {
	return nil
}

func (s *AzureDevOpsService) MarkReviewCommentAsResolved(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, threadID string) error {
	token := s.extractToken(orgData)
	org, project, repoID := s.parseOrgProjectRepo(orgData, repo)
	tID, _ := strconv.Atoi(threadID)
	return s.requestHelper.UpdateThreadStatus(ctx, org, token, project, repoID, 0, tID, "fixed")
}

func (s *AzureDevOpsService) GetListOfValidReviews(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int) ([]string, error) {
	token := s.extractToken(orgData)
	org, project, repoID := s.parseOrgProjectRepo(orgData, repo)

	reviewers, err := s.requestHelper.GetPullRequestReviewers(ctx, org, token, project, repoID, prNumber)
	if err != nil {
		return nil, err
	}

	var validIDs []string
	for _, r := range reviewers {
		// A valid review is a non-zero vote: >0 = approved variants, <0 = reject/wait
		if r.Vote != 0 {
			validIDs = append(validIDs, r.ID)
		}
	}

	return validIDs, nil
}

// -------------------------------------------------------------------------------------
// Users & Authors API
// -------------------------------------------------------------------------------------

func (s *AzureDevOpsService) GetCurrentUser(ctx context.Context, orgData types.OrganizationAndTeamData) (*types.PullRequestUser, error) {
	token := s.extractToken(orgData)
	org, _, _ := s.parseOrgProjectRepo(orgData, nil)

	userID, err := s.requestHelper.GetAuthenticatedUserID(ctx, org, token)
	if err != nil || userID == "" {
		return &types.PullRequestUser{
			Username: "azure-service",
			Login:    "azure-service",
			Name:     "Azure DevOps Service",
			ID:       "service",
		}, nil
	}

	return &types.PullRequestUser{
		Username: userID,
		Login:    userID,
		Name:     "Azure DevOps User",
		ID:       userID,
	}, nil
}

func (s *AzureDevOpsService) GetUserByUsername(ctx context.Context, orgData types.OrganizationAndTeamData, username string) (*types.PullRequestUser, error) {
	return &types.PullRequestUser{
		Username: username,
		Login:    username,
		Name:     username,
		ID:       username,
	}, nil
}

func (s *AzureDevOpsService) GetUsersByUsername(ctx context.Context, orgData types.OrganizationAndTeamData, usernames []string) (map[string]*types.PullRequestUser, error) {
	res := make(map[string]*types.PullRequestUser)
	for _, u := range usernames {
		res[u] = &types.PullRequestUser{
			Username: u,
			Login:    u,
			Name:     u,
			ID:       u,
		}
	}
	return res, nil
}

func (s *AzureDevOpsService) GetUserByEmailOrName(ctx context.Context, orgData types.OrganizationAndTeamData, email, userName string) (*types.PullRequestUser, error) {
	return s.GetUserByUsername(ctx, orgData, userName)
}

func (s *AzureDevOpsService) GetUserByID(ctx context.Context, orgData types.OrganizationAndTeamData, userID string) (*types.PullRequestUser, error) {
	return s.GetUserByUsername(ctx, orgData, userID)
}

func (s *AzureDevOpsService) GetPullRequestAuthors(ctx context.Context, orgData types.OrganizationAndTeamData, determineBots bool) ([]types.PullRequestAuthor, error) {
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

	authorsSet := make(map[string]bool)
	var authors []types.PullRequestAuthor

	for _, p := range projects {
		repos, err := s.requestHelper.GetRepositories(ctx, org, token, p.ID)
		if err != nil {
			continue
		}

		for _, r := range repos {
			prs, err := s.requestHelper.GetPullRequestsByRepo(ctx, org, token, p.ID, r.ID, "all", "", "")
			if err != nil {
				continue
			}

			for _, pr := range prs {
				userID := pr.CreatedBy.ID
				if userID == "" || authorsSet[userID] {
					continue
				}
				authorsSet[userID] = true
				authorType := "user"
				if determineBots && strings.HasPrefix(pr.CreatedBy.UniqueName, "svc.") {
					authorType = "bot"
				}
				name := pr.CreatedBy.DisplayName
				if name == "" {
					name = pr.CreatedBy.UniqueName
				}
				authors = append(authors, types.PullRequestAuthor{
					ID:   userID,
					Name: name,
					Type: authorType,
				})
			}
		}
	}

	sort.Slice(authors, func(i, j int) bool {
		return authors[i].Name < authors[j].Name
	})

	return authors, nil
}

// -------------------------------------------------------------------------------------
// Content, Batch Files, Trees & Languages
// -------------------------------------------------------------------------------------

func (s *AzureDevOpsService) GetRepositoryContentFile(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, filePath, ref string) (*types.RepositoryFile, error) {
	token := s.extractToken(orgData)
	org, project, repoID := s.parseOrgProjectRepo(orgData, repo)

	content, err := s.requestHelper.GetFileContent(ctx, org, token, project, repoID, filePath, ref)
	if err != nil {
		return nil, err
	}

	return &types.RepositoryFile{
		Path:    filePath,
		Content: content,
		Size:    int64(len(content)),
		SHA:     ref,
	}, nil
}

func (s *AzureDevOpsService) GetRepositoryContentBatch(ctx context.Context, orgData types.OrganizationAndTeamData, repo types.RepositoryDescriptor, files []string, ref string) (map[string]*types.RepositoryFile, error) {
	token := s.extractToken(orgData)
	org, project, repoID := s.parseOrgProjectRepo(orgData, &repo)

	batch, err := s.requestHelper.GetBatchItems(ctx, org, token, project, repoID, files, ref)
	if err != nil {
		// Fallback to single file requests
		result := make(map[string]*types.RepositoryFile)
		for _, f := range files {
			if file, err := s.GetRepositoryContentFile(ctx, orgData, &repo, f, ref); err == nil && file != nil {
				result[f] = file
			}
		}
		return result, nil
	}

	result := make(map[string]*types.RepositoryFile)
	for pathStr, content := range batch {
		result[pathStr] = &types.RepositoryFile{
			Path:    pathStr,
			Content: content,
			Size:    int64(len(content)),
			SHA:     ref,
		}
	}

	return result, nil
}

func (s *AzureDevOpsService) GetLanguageRepository(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor) (map[string]int, error) {
	token := s.extractToken(orgData)
	org, project, _ := s.parseOrgProjectRepo(orgData, repo)

	langs, err := s.requestHelper.GetLanguageStats(ctx, org, token, project)
	if err != nil {
		return nil, err
	}

	result := make(map[string]int)
	for _, l := range langs {
		result[l.Name] = int(l.LanguagePercentage)
	}

	return result, nil
}

func (s *AzureDevOpsService) GetRepositoryTree(ctx context.Context, orgData types.OrganizationAndTeamData, repositoryID string) ([]*types.TreeItem, error) {
	token := s.extractToken(orgData)
	org, project, _ := s.parseOrgProjectRepo(orgData, nil)

	items, err := s.requestHelper.GetItems(ctx, org, token, project, repositoryID, "", "Full", "")
	if err != nil {
		return nil, err
	}

	var result []*types.TreeItem
	for _, item := range items {
		normalizedPath := strings.TrimPrefix(item.Path, "/")
		itemType := "file"
		if item.GitObjectType == "tree" || item.IsFolder {
			itemType = "directory"
		}
		result = append(result, &types.TreeItem{
			Path: normalizedPath,
			Type: itemType,
			SHA:  item.ObjectID,
			URL:  "",
		})
	}

	return result, nil
}

func (s *AzureDevOpsService) GetRepositoryTreeByDirectory(ctx context.Context, orgData types.OrganizationAndTeamData, repositoryID, directoryPath string) ([]*types.TreeItem, error) {
	token := s.extractToken(orgData)
	org, project, _ := s.parseOrgProjectRepo(orgData, nil)

	scopePath := directoryPath
	if scopePath != "" && !strings.HasPrefix(scopePath, "/") {
		scopePath = "/" + scopePath
	}

	items, err := s.requestHelper.GetItems(ctx, org, token, project, repositoryID, scopePath, "OneLevel", "")
	if err != nil {
		return nil, err
	}

	normalizedScopePath := strings.TrimPrefix(directoryPath, "/")

	var result []*types.TreeItem
	for _, item := range items {
		normalizedPath := strings.TrimPrefix(item.Path, "/")

		// Exclude the parent directory itself to prevent loops
		if normalizedScopePath != "" && normalizedPath == normalizedScopePath {
			continue
		}

		// Only include directories
		if item.GitObjectType != "tree" || !item.IsFolder {
			continue
		}

		result = append(result, &types.TreeItem{
			Path: normalizedPath,
			Type: "directory",
			SHA:  item.ObjectID,
			URL:  "",
		})
	}

	return result, nil
}

func (s *AzureDevOpsService) GetRepositoryAllFiles(ctx context.Context, orgData types.OrganizationAndTeamData, repo types.RepositoryDescriptor, branch string, filePatterns, excludePatterns []string, maxFiles int) ([]*types.RepositoryFile, error) {
	token := s.extractToken(orgData)
	org, project, repoID := s.parseOrgProjectRepo(orgData, &repo)

	if branch == "" {
		defBranch, err := s.GetDefaultBranch(ctx, orgData, &repo)
		if err != nil || defBranch == "" {
			return nil, fmt.Errorf("could not resolve default branch for repository %s", repo.Name)
		}
		branch = defBranch
	}

	items, err := s.requestHelper.GetItems(ctx, org, token, project, repoID, "", "Full", branch)
	if err != nil {
		return nil, err
	}

	if maxFiles <= 0 {
		maxFiles = 1000
	}

	var result []*types.RepositoryFile
	for _, item := range items {
		if item.IsFolder || item.GitObjectType == "tree" {
			continue
		}

		normalizedPath := strings.TrimPrefix(item.Path, "/")
		filename := filepath.Base(normalizedPath)

		// Apply file patterns filter
		if len(filePatterns) > 0 {
			matched := false
			for _, pattern := range filePatterns {
				if ok, _ := filepath.Match(strings.ToLower(pattern), strings.ToLower(filename)); ok {
					matched = true
					break
				}
				if ok, _ := filepath.Match(strings.ToLower(pattern), strings.ToLower(normalizedPath)); ok {
					matched = true
					break
				}
			}
			if !matched {
				continue
			}
		}

		// Apply exclude patterns filter
		if len(excludePatterns) > 0 {
			excluded := false
			for _, pattern := range excludePatterns {
				if ok, _ := filepath.Match(pattern, filename); ok {
					excluded = true
					break
				}
				if ok, _ := filepath.Match(pattern, normalizedPath); ok {
					excluded = true
					break
				}
			}
			if excluded {
				continue
			}
		}

		result = append(result, &types.RepositoryFile{
			Path: normalizedPath,
			SHA:  item.ObjectID,
			Size: -1, // Size not available from Azure Items API
		})

		if len(result) >= maxFiles {
			break
		}
	}

	return result, nil
}

func (s *AzureDevOpsService) GetCloneParams(ctx context.Context, orgData types.OrganizationAndTeamData, repo types.RepositoryDescriptor) (*types.GitCloneParams, error) {
	token := s.extractToken(orgData)
	org, project, repoID := s.parseOrgProjectRepo(orgData, &repo)

	cloneURL := fmt.Sprintf("https://PAT:%s@dev.azure.com/%s/%s/_git/%s", token, org, project, repoID)

	return &types.GitCloneParams{
		URL:      cloneURL,
		Branch:   "main",
		Token:    token,
		Username: "PAT",
		Provider: models.ProviderAzure,
		Auth: &types.GitCloneAuth{
			Type:     types.AuthModePAT,
			Username: "PAT",
			Token:    token,
		},
	}, nil
}

func (s *AzureDevOpsService) GetAuthenticationOAuthToken(ctx context.Context, orgData types.OrganizationAndTeamData) (string, error) {
	token := s.extractToken(orgData)
	if token != "" {
		return token, nil
	}
	return "", errors.New("token not found")
}

// -------------------------------------------------------------------------------------
// Webhooks API
// -------------------------------------------------------------------------------------

func (s *AzureDevOpsService) IsWebhookActive(ctx context.Context, orgData types.OrganizationAndTeamData, repositoryID string) (bool, error) {
	token := s.extractToken(orgData)
	org, project, _ := s.parseOrgProjectRepo(orgData, nil)

	if project == "" {
		return false, fmt.Errorf("project ID required for webhook check")
	}

	subs, err := s.requestHelper.ListServiceHookSubscriptions(ctx, org, token, project)
	if err != nil {
		return false, err
	}

	for _, sub := range subs {
		if sub.PublisherInputs["repository"] == repositoryID && sub.Status == "enabled" {
			if url, ok := sub.ConsumerInputs["url"]; ok && strings.Contains(url, "scandrix") {
				return true, nil
			}
		}
	}

	return false, nil
}

func (s *AzureDevOpsService) DeleteWebhook(ctx context.Context, orgData types.OrganizationAndTeamData) error {
	token := s.extractToken(orgData)
	org, project, _ := s.parseOrgProjectRepo(orgData, nil)

	if project == "" {
		// Try to get all projects
		projects, err := s.requestHelper.GetProjects(ctx, org, token)
		if err != nil {
			return err
		}

		for _, p := range projects {
			if err := s.deleteWebhooksForProject(ctx, org, token, p.ID); err != nil {
				log.Printf("[scandrix] error deleting webhooks for project %s: %v", p.Name, err)
			}
		}
		return nil
	}

	return s.deleteWebhooksForProject(ctx, org, token, project)
}

// deleteWebhooksForProject removes all ScanDrix service hook subscriptions from a project.
func (s *AzureDevOpsService) deleteWebhooksForProject(ctx context.Context, org, token, projectID string) error {
	subs, err := s.requestHelper.ListServiceHookSubscriptions(ctx, org, token, projectID)
	if err != nil {
		return err
	}

	for _, sub := range subs {
		url, ok := sub.ConsumerInputs["url"]
		if !ok || !strings.Contains(url, "scandrix") {
			continue
		}

		if err := s.requestHelper.DeleteServiceHookSubscription(ctx, org, token, sub.ID); err != nil {
			log.Printf("[scandrix] failed to delete webhook subscription %s: %v", sub.ID, err)
		} else {
			log.Printf("[scandrix] deleted webhook subscription %s (event: %s)", sub.ID, sub.EventType)
		}
	}

	return nil
}

// -------------------------------------------------------------------------------------
// Reactions API
// -------------------------------------------------------------------------------------
