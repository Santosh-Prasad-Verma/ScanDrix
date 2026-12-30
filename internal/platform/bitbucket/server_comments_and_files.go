package bitbucket

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/scandrix/backend/internal/platform/domain/types"
	"github.com/scandrix/backend/pkg/models"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

func (s *BitbucketServerService) GetAllCommentsInPullRequest(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int) ([]*types.PullRequestReviewComment, error) {
	projectKey, repoSlug := s.parseProjectRepo(repo)
	if projectKey == "" || repoSlug == "" {
		return nil, errors.New("bitbucket server get comments: repo missing")
	}

	endpoint := fmt.Sprintf("/rest/api/1.0/projects/%s/repos/%s/pull-requests/%d/activities?limit=100", url.PathEscape(projectKey), url.PathEscape(repoSlug), prNumber)
	data, _, err := s.executeRequest(ctx, orgData, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}

	var raw struct {
		Values []struct {
			Action  string `json:"action"`
			Comment struct {
				ID          int    `json:"id"`
				Text        string `json:"text"`
				CreatedDate int64  `json:"createdDate"`
				Author      struct {
					Name        string `json:"name"`
					DisplayName string `json:"displayName"`
				} `json:"author"`
				Anchor struct {
					Line int    `json:"line"`
					Path string `json:"path"`
				} `json:"anchor"`
				Comments []struct {
					ID          int    `json:"id"`
					Text        string `json:"text"`
					CreatedDate int64  `json:"createdDate"`
					Author      struct {
						Name string `json:"name"`
					} `json:"author"`
				} `json:"comments"`
			} `json:"comment"`
		} `json:"values"`
	}

	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, err
	}

	var results []*types.PullRequestReviewComment
	for _, it := range raw.Values {
		if it.Action == "COMMENTED" && it.Comment.ID != 0 {
			threadID := strconv.Itoa(it.Comment.ID)
			created := time.UnixMilli(it.Comment.CreatedDate).Format(time.RFC3339)

			results = append(results, &types.PullRequestReviewComment{
				ID:        threadID,
				ThreadID:  threadID,
				Path:      it.Comment.Anchor.Path,
				Line:      it.Comment.Anchor.Line,
				StartLine: it.Comment.Anchor.Line,
				Body:      it.Comment.Text,
				Author: &types.PullRequestCommentAuthor{
					Username: it.Comment.Author.Name,
					Name:     it.Comment.Author.DisplayName,
				},
				CreatedAt: created,
			})

			for _, sub := range it.Comment.Comments {
				subCreated := time.UnixMilli(sub.CreatedDate).Format(time.RFC3339)
				results = append(results, &types.PullRequestReviewComment{
					ID:       strconv.Itoa(sub.ID),
					ThreadID: threadID,
					Body:     sub.Text,
					Author: &types.PullRequestCommentAuthor{
						Username: sub.Author.Name,
					},
					CreatedAt: subCreated,
				})
			}
		}
	}

	return results, nil
}

func (s *BitbucketServerService) GetPullRequestReviewComments(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int) ([]*types.PullRequestReviewComment, error) {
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

func (s *BitbucketServerService) GetPullRequestReviewThreads(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int) ([]*types.PullRequestReviewComment, error) {
	all, err := s.GetAllCommentsInPullRequest(ctx, orgData, repo, prNumber)
	if err != nil {
		return nil, err
	}
	var threads []*types.PullRequestReviewComment
	for _, c := range all {
		if c.ThreadID == c.ID {
			threads = append(threads, c)
		}
	}
	return threads, nil
}

func (s *BitbucketServerService) GetPullRequestReviewComment(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, commentID string) (*types.PullRequestReviewComment, error) {
	projectKey, repoSlug := s.parseProjectRepo(repo)
	if projectKey == "" || repoSlug == "" {
		return nil, errors.New("bitbucket server get comment: repo missing")
	}

	endpoint := fmt.Sprintf("/rest/api/1.0/projects/%s/repos/%s/pull-requests/comments/%s", url.PathEscape(projectKey), url.PathEscape(repoSlug), commentID)
	data, _, err := s.executeRequest(ctx, orgData, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}

	var it struct {
		ID          int    `json:"id"`
		Text        string `json:"text"`
		CreatedDate int64  `json:"createdDate"`
		Author      struct {
			Name        string `json:"name"`
			DisplayName string `json:"displayName"`
		} `json:"author"`
		Anchor struct {
			Line int    `json:"line"`
			Path string `json:"path"`
		} `json:"anchor"`
	}

	if err := json.Unmarshal(data, &it); err != nil {
		return nil, err
	}

	return &types.PullRequestReviewComment{
		ID:        strconv.Itoa(it.ID),
		Path:      it.Anchor.Path,
		Line:      it.Anchor.Line,
		StartLine: it.Anchor.Line,
		Body:      it.Text,
		Author: &types.PullRequestCommentAuthor{
			Username: it.Author.Name,
			Name:     it.Author.DisplayName,
		},
		CreatedAt: time.UnixMilli(it.CreatedDate).Format(time.RFC3339),
	}, nil
}

func (s *BitbucketServerService) CreateReviewComment(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, comment types.PullRequestReviewComment) (*types.PullRequestReviewComment, error) {
	projectKey, repoSlug := s.parseProjectRepo(repo)
	if projectKey == "" || repoSlug == "" {
		return nil, errors.New("bitbucket server create review comment: repo missing")
	}

	endpoint := fmt.Sprintf("/rest/api/1.0/projects/%s/repos/%s/pull-requests/%d/comments", url.PathEscape(projectKey), url.PathEscape(repoSlug), prNumber)
	body := map[string]any{
		"text": comment.Body,
	}

	if comment.Path != "" && comment.Line > 0 {
		body["anchor"] = map[string]any{
			"line":     comment.Line,
			"lineType": "ADDED",
			"fileType": "TO",
			"path":     comment.Path,
		}
	}

	data, _, err := s.executeRequest(ctx, orgData, http.MethodPost, endpoint, body)
	if err != nil {
		return nil, err
	}

	var it struct {
		ID int `json:"id"`
	}
	if err := json.Unmarshal(data, &it); err != nil {
		return nil, err
	}

	comment.ID = strconv.Itoa(it.ID)
	return &comment, nil
}

func (s *BitbucketServerService) CreateCommentInPullRequest(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, body string) (*types.PullRequestReviewComment, error) {
	return s.CreateReviewComment(ctx, orgData, repo, prNumber, types.PullRequestReviewComment{
		Body: body,
	})
}

func (s *BitbucketServerService) CreateIssueComment(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, body string) (*types.PullRequestReviewComment, error) {
	return s.CreateCommentInPullRequest(ctx, orgData, repo, prNumber, body)
}

func (s *BitbucketServerService) CreateSingleIssueComment(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, body string) (*types.PullRequestReviewComment, error) {
	return s.CreateCommentInPullRequest(ctx, orgData, repo, prNumber, body)
}

func (s *BitbucketServerService) CreateResponseToComment(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, parentCommentID, body string) (*types.PullRequestReviewComment, error) {
	projectKey, repoSlug := s.parseProjectRepo(repo)
	if projectKey == "" || repoSlug == "" {
		return nil, errors.New("bitbucket server reply comment: repo missing")
	}

	parentInt, _ := strconv.Atoi(parentCommentID)
	endpoint := fmt.Sprintf("/rest/api/1.0/projects/%s/repos/%s/pull-requests/%d/comments", url.PathEscape(projectKey), url.PathEscape(repoSlug), prNumber)
	reqBody := map[string]any{
		"text": body,
		"parent": map[string]any{
			"id": parentInt,
		},
	}

	data, _, err := s.executeRequest(ctx, orgData, http.MethodPost, endpoint, reqBody)
	if err != nil {
		return nil, err
	}

	var it struct {
		ID int `json:"id"`
	}
	if err := json.Unmarshal(data, &it); err != nil {
		return nil, err
	}

	return &types.PullRequestReviewComment{
		ID:       strconv.Itoa(it.ID),
		ThreadID: parentCommentID,
		Body:     body,
	}, nil
}

func (s *BitbucketServerService) UpdateResponseToComment(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, parentID, commentID, body string) (*types.PullRequestReviewComment, error) {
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

func (s *BitbucketServerService) UpdateIssueComment(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, commentID string, body string) error {
	projectKey, repoSlug := s.parseProjectRepo(repo)
	if projectKey == "" || repoSlug == "" {
		return errors.New("bitbucket server update comment: repo missing")
	}

	endpoint := fmt.Sprintf("/rest/api/1.0/projects/%s/repos/%s/pull-requests/comments/%s", url.PathEscape(projectKey), url.PathEscape(repoSlug), commentID)
	reqBody := map[string]any{
		"version": 1,
		"text":    body,
	}

	_, _, err := s.executeRequest(ctx, orgData, http.MethodPut, endpoint, reqBody)
	return err
}

func (s *BitbucketServerService) MinimizeComment(ctx context.Context, orgData types.OrganizationAndTeamData, commentID string, reason string) error {
	return nil
}

func (s *BitbucketServerService) MarkReviewCommentAsResolved(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, threadID string) error {
	return nil
}

func (s *BitbucketServerService) GetListOfValidReviews(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int) ([]string, error) {
	return []string{}, nil
}

// -------------------------------------------------------------------------------------
// Users & Authors API
// -------------------------------------------------------------------------------------

func (s *BitbucketServerService) GetCurrentUser(ctx context.Context, orgData types.OrganizationAndTeamData) (*types.PullRequestUser, error) {
	token := s.extractToken(orgData)
	return &types.PullRequestUser{
		Username: "service-user",
		Login:    "service-user",
		Name:     "Service User",
		ID:       token,
	}, nil
}

func (s *BitbucketServerService) GetUserByUsername(ctx context.Context, orgData types.OrganizationAndTeamData, username string) (*types.PullRequestUser, error) {
	endpoint := fmt.Sprintf("/rest/api/1.0/users/%s", url.PathEscape(username))
	data, _, err := s.executeRequest(ctx, orgData, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}

	var raw struct {
		ID           int    `json:"id"`
		Name         string `json:"name"`
		DisplayName  string `json:"displayName"`
		EmailAddress string `json:"emailAddress"`
	}

	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, err
	}

	return &types.PullRequestUser{
		ID:       strconv.Itoa(raw.ID),
		Username: raw.Name,
		Login:    raw.Name,
		Name:     raw.DisplayName,
		Email:    raw.EmailAddress,
	}, nil
}

func (s *BitbucketServerService) GetUsersByUsername(ctx context.Context, orgData types.OrganizationAndTeamData, usernames []string) (map[string]*types.PullRequestUser, error) {
	res := make(map[string]*types.PullRequestUser)
	for _, u := range usernames {
		if user, err := s.GetUserByUsername(ctx, orgData, u); err == nil && user != nil {
			res[u] = user
		}
	}
	return res, nil
}

func (s *BitbucketServerService) GetUserByEmailOrName(ctx context.Context, orgData types.OrganizationAndTeamData, email, userName string) (*types.PullRequestUser, error) {
	if userName != "" {
		return s.GetUserByUsername(ctx, orgData, userName)
	}
	return nil, errors.New("user not found by email in bitbucket server")
}

func (s *BitbucketServerService) GetUserByID(ctx context.Context, orgData types.OrganizationAndTeamData, userID string) (*types.PullRequestUser, error) {
	return s.GetUserByUsername(ctx, orgData, userID)
}

func (s *BitbucketServerService) GetPullRequestAuthors(ctx context.Context, orgData types.OrganizationAndTeamData, determineBots bool) ([]types.PullRequestAuthor, error) {
	return s.GetListMembers(ctx, orgData)
}

// -------------------------------------------------------------------------------------
// Content, Batch Files, Trees & Languages
// -------------------------------------------------------------------------------------

func (s *BitbucketServerService) GetRepositoryContentFile(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, filePath, ref string) (*types.RepositoryFile, error) {
	projectKey, repoSlug := s.parseProjectRepo(repo)
	if projectKey == "" || repoSlug == "" {
		return nil, errors.New("bitbucket server get content: repo missing")
	}

	cleanPath := strings.TrimLeft(filePath, "/")
	endpoint := fmt.Sprintf("/rest/api/1.0/projects/%s/repos/%s/raw/%s", url.PathEscape(projectKey), url.PathEscape(repoSlug), cleanPath)
	if ref != "" {
		endpoint += "?at=" + url.QueryEscape(ref)
	}

	data, _, err := s.executeRequest(ctx, orgData, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}

	return &types.RepositoryFile{
		Path:    filePath,
		Content: string(data),
		Size:    int64(len(data)),
		SHA:     ref,
	}, nil
}

func (s *BitbucketServerService) GetRepositoryContentBatch(ctx context.Context, orgData types.OrganizationAndTeamData, repo types.RepositoryDescriptor, files []string, ref string) (map[string]*types.RepositoryFile, error) {
	result := make(map[string]*types.RepositoryFile)
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8)

	for _, f := range files {
		wg.Add(1)
		go func(pathStr string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			file, err := s.GetRepositoryContentFile(ctx, orgData, &repo, pathStr, ref)
			if err == nil && file != nil {
				mu.Lock()
				result[pathStr] = file
				mu.Unlock()
			}
		}(f)
	}

	wg.Wait()
	return result, nil
}

func (s *BitbucketServerService) GetLanguageRepository(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor) (map[string]int, error) {
	return map[string]int{}, nil
}

func (s *BitbucketServerService) GetRepositoryTree(ctx context.Context, orgData types.OrganizationAndTeamData, repositoryID string) ([]*types.TreeItem, error) {
	parts := strings.Split(repositoryID, "/")
	if len(parts) < 2 {
		return nil, fmt.Errorf("invalid repositoryID: %s", repositoryID)
	}
	projectKey, repoSlug := parts[0], parts[1]

	endpoint := fmt.Sprintf("/rest/api/1.0/projects/%s/repos/%s/files?limit=500", url.PathEscape(projectKey), url.PathEscape(repoSlug))
	data, _, err := s.executeRequest(ctx, orgData, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}

	var raw struct {
		Values []string `json:"values"`
	}

	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, err
	}

	tree := make([]*types.TreeItem, 0, len(raw.Values))
	for _, p := range raw.Values {
		tree = append(tree, &types.TreeItem{
			Path: p,
			Type: "blob",
		})
	}

	return tree, nil
}

func (s *BitbucketServerService) GetRepositoryTreeByDirectory(ctx context.Context, orgData types.OrganizationAndTeamData, repositoryID, directoryPath string) ([]*types.TreeItem, error) {
	tree, err := s.GetRepositoryTree(ctx, orgData, repositoryID)
	if err != nil {
		return nil, err
	}

	cleanDir := strings.Trim(directoryPath, "/")
	var subTree []*types.TreeItem
	for _, it := range tree {
		if strings.HasPrefix(it.Path, cleanDir) {
			subTree = append(subTree, it)
		}
	}

	return subTree, nil
}

func (s *BitbucketServerService) GetRepositoryAllFiles(ctx context.Context, orgData types.OrganizationAndTeamData, repo types.RepositoryDescriptor, branch string, filePatterns, excludePatterns []string, maxFiles int) ([]*types.RepositoryFile, error) {
	projectKey, repoSlug := s.parseProjectRepo(&repo)
	if projectKey == "" || repoSlug == "" {
		return nil, errors.New("bitbucket server all files: repo missing")
	}

	tree, err := s.GetRepositoryTree(ctx, orgData, projectKey+"/"+repoSlug)
	if err != nil {
		return nil, err
	}

	var paths []string
	for _, it := range tree {
		paths = append(paths, it.Path)
		if maxFiles > 0 && len(paths) >= maxFiles {
			break
		}
	}

	batch, err := s.GetRepositoryContentBatch(ctx, orgData, repo, paths, branch)
	if err != nil {
		return nil, err
	}

	var result []*types.RepositoryFile
	for _, f := range batch {
		result = append(result, f)
	}

	return result, nil
}

func (s *BitbucketServerService) GetCloneParams(ctx context.Context, orgData types.OrganizationAndTeamData, repo types.RepositoryDescriptor) (*types.GitCloneParams, error) {
	projectKey, repoSlug := s.parseProjectRepo(&repo)
	if projectKey == "" || repoSlug == "" {
		return nil, errors.New("bitbucket server clone params: repo missing")
	}

	baseURL := s.resolveBaseURL(orgData)
	u, err := url.Parse(baseURL)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, errors.New("bitbucket server clone params: invalid or missing base URL")
	}
	token := s.extractToken(orgData)
	user, _ := s.extractBasicAuth(orgData)
	if user == "" {
		user = "git"
	}

	// Credentials stay in Auth/Token/Username rather than embedded in the URL.
	cloneURL := fmt.Sprintf("%s://%s/scm/%s/%s.git",
		u.Scheme,
		u.Host,
		url.PathEscape(strings.ToLower(projectKey)),
		url.PathEscape(strings.ToLower(repoSlug)),
	)

	return &types.GitCloneParams{
		URL:      cloneURL,
		Branch:   "main",
		Token:    token,
		Username: user,
		Provider: models.ProviderBitbucket,
		Auth: &types.GitCloneAuth{
			Type:     types.AuthModeBasic,
			Username: user,
			Token:    token,
		},
	}, nil
}

func (s *BitbucketServerService) GetAuthenticationOAuthToken(ctx context.Context, orgData types.OrganizationAndTeamData) (string, error) {
	token := s.extractToken(orgData)
	if token != "" {
		return token, nil
	}
	return "", errors.New("token not found")
}

// -------------------------------------------------------------------------------------
// Webhooks API
// -------------------------------------------------------------------------------------

func (s *BitbucketServerService) IsWebhookActive(ctx context.Context, orgData types.OrganizationAndTeamData, repositoryID string) (bool, error) {
	return true, nil
}

func (s *BitbucketServerService) DeleteWebhook(ctx context.Context, orgData types.OrganizationAndTeamData) error {
	return nil
}

// -------------------------------------------------------------------------------------
// Reactions API
// -------------------------------------------------------------------------------------
