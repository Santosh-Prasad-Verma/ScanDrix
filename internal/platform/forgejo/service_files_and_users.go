package forgejo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/scandrix/backend/internal/platform/domain/types"
	"github.com/scandrix/backend/pkg/models"
	"net/http"
	"net/url"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// -------------------------------------------------------------------------------------
// Commits & Content
// -------------------------------------------------------------------------------------

func (s *ForgejoService) GetCommits(
	ctx context.Context,
	orgData types.OrganizationAndTeamData,
	repo *types.RepositoryDescriptor,
	branch, author string,
) ([]*types.Commit, error) {
	baseURL, token := s.extractCredentials(orgData)
	owner, repoName := s.parseOwnerAndRepo(repo)
	if owner == "" || repoName == "" {
		return nil, errors.New("repository descriptor required")
	}

	endpoint := fmt.Sprintf("/repos/%s/%s/commits?limit=50", owner, repoName)
	if branch != "" {
		endpoint += fmt.Sprintf("&sha=%s", url.QueryEscape(branch))
	}

	respBytes, statusCode, err := s.doRequest(ctx, baseURL, token, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	if statusCode < 200 || statusCode >= 300 {
		return nil, fmt.Errorf("forgejo get commits returned status %d: %s", statusCode, string(respBytes))
	}

	var rawCommits []struct {
		SHA    string `json:"sha"`
		Commit struct {
			Message string `json:"message"`
			Author  struct {
				Name  string    `json:"name"`
				Email string    `json:"email"`
				Date  time.Time `json:"date"`
			} `json:"author"`
		} `json:"commit"`
	}
	if err := json.Unmarshal(respBytes, &rawCommits); err != nil {
		return nil, fmt.Errorf("decode commits: %w", err)
	}

	var commits []*types.Commit
	for _, c := range rawCommits {
		if author != "" && c.Commit.Author.Name != author && c.Commit.Author.Email != author {
			continue
		}
		commits = append(commits, &types.Commit{
			SHA:         c.SHA,
			Message:     c.Commit.Message,
			AuthorName:  c.Commit.Author.Name,
			AuthorLogin: c.Commit.Author.Name,
			Date:        c.Commit.Author.Date,
			Author: types.GitActor{
				Name:  c.Commit.Author.Name,
				Email: c.Commit.Author.Email,
			},
		})
	}
	return commits, nil
}

func (s *ForgejoService) GetCommitsForPullRequestForCodeReview(
	ctx context.Context,
	orgData types.OrganizationAndTeamData,
	repo *types.RepositoryDescriptor,
	prNumber int,
) ([]*types.Commit, error) {
	baseURL, token := s.extractCredentials(orgData)
	owner, repoName := s.parseOwnerAndRepo(repo)
	if owner == "" || repoName == "" {
		return nil, errors.New("repository descriptor required")
	}

	endpoint := fmt.Sprintf("/repos/%s/%s/pulls/%d/commits?limit=100", owner, repoName, prNumber)
	respBytes, statusCode, err := s.doRequest(ctx, baseURL, token, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	if statusCode < 200 || statusCode >= 300 {
		return nil, fmt.Errorf("forgejo get pr commits returned status %d: %s", statusCode, string(respBytes))
	}

	var rawCommits []struct {
		SHA    string `json:"sha"`
		Commit struct {
			Message string `json:"message"`
			Author  struct {
				Name  string    `json:"name"`
				Email string    `json:"email"`
				Date  time.Time `json:"date"`
			} `json:"author"`
		} `json:"commit"`
	}
	if err := json.Unmarshal(respBytes, &rawCommits); err != nil {
		return nil, fmt.Errorf("decode pr commits: %w", err)
	}

	var commits []*types.Commit
	for _, c := range rawCommits {
		commits = append(commits, &types.Commit{
			SHA:         c.SHA,
			Message:     c.Commit.Message,
			AuthorName:  c.Commit.Author.Name,
			AuthorLogin: c.Commit.Author.Name,
			Date:        c.Commit.Author.Date,
			Author: types.GitActor{
				Name:  c.Commit.Author.Name,
				Email: c.Commit.Author.Email,
			},
		})
	}

	sort.Slice(commits, func(i, j int) bool {
		return commits[i].Date.Before(commits[j].Date)
	})

	return commits, nil
}

func (s *ForgejoService) GetRepositoryContentFile(
	ctx context.Context,
	orgData types.OrganizationAndTeamData,
	repo *types.RepositoryDescriptor,
	filePath, ref string,
) (*types.RepositoryFile, error) {
	baseURL, token := s.extractCredentials(orgData)
	owner, repoName := s.parseOwnerAndRepo(repo)
	if owner == "" || repoName == "" {
		return nil, errors.New("repository descriptor required")
	}

	cleanPath := strings.TrimPrefix(filePath, "/")
	endpoint := fmt.Sprintf("/repos/%s/%s/raw/%s", owner, repoName, cleanPath)
	if ref != "" {
		endpoint += fmt.Sprintf("?ref=%s", url.QueryEscape(ref))
	}

	respBytes, statusCode, err := s.doRequest(ctx, baseURL, token, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	if statusCode == http.StatusNotFound {
		return nil, nil
	}
	if statusCode < 200 || statusCode >= 300 {
		return nil, fmt.Errorf("forgejo get raw content returned status %d: %s", statusCode, string(respBytes))
	}

	return &types.RepositoryFile{
		Path:    cleanPath,
		Content: string(respBytes),
		Size:    int64(len(respBytes)),
	}, nil
}

func (s *ForgejoService) GetRepositoryContentBatch(
	ctx context.Context,
	orgData types.OrganizationAndTeamData,
	repo types.RepositoryDescriptor,
	files []string,
	ref string,
) (map[string]*types.RepositoryFile, error) {
	result := make(map[string]*types.RepositoryFile)
	for _, f := range files {
		rf, err := s.GetRepositoryContentFile(ctx, orgData, &repo, f, ref)
		if err == nil && rf != nil {
			result[f] = rf
		}
	}
	return result, nil
}

func (s *ForgejoService) GetRepositoryAllFiles(
	ctx context.Context,
	orgData types.OrganizationAndTeamData,
	repo types.RepositoryDescriptor,
	branch string,
	filePatterns, excludePatterns []string,
	maxFiles int,
) ([]*types.RepositoryFile, error) {
	baseURL, token := s.extractCredentials(orgData)
	owner, repoName := s.parseOwnerAndRepo(&repo)
	if owner == "" || repoName == "" {
		return nil, errors.New("repository descriptor required")
	}

	if branch == "" {
		branch = "main"
	}
	if maxFiles <= 0 {
		maxFiles = 200
	}

	endpoint := fmt.Sprintf("/repos/%s/%s/git/trees/%s?recursive=1", owner, repoName, url.PathEscape(branch))
	respBytes, statusCode, err := s.doRequest(ctx, baseURL, token, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	if statusCode < 200 || statusCode >= 300 {
		return nil, fmt.Errorf("forgejo get tree returned status %d: %s", statusCode, string(respBytes))
	}

	var rawTree struct {
		Tree []struct {
			Path string `json:"path"`
			Type string `json:"type"`
			Size int64  `json:"size"`
		} `json:"tree"`
	}
	if err := json.Unmarshal(respBytes, &rawTree); err != nil {
		return nil, fmt.Errorf("decode tree: %w", err)
	}

	var files []*types.RepositoryFile
	for _, item := range rawTree.Tree {
		if item.Type != "blob" {
			continue
		}
		if len(files) >= maxFiles {
			break
		}

		matched := true
		if len(filePatterns) > 0 {
			matched = false
			for _, pat := range filePatterns {
				if ok, _ := filepath.Match(pat, item.Path); ok || strings.HasSuffix(item.Path, pat) {
					matched = true
					break
				}
			}
		}
		if !matched {
			continue
		}

		excluded := false
		for _, ex := range excludePatterns {
			if ok, _ := filepath.Match(ex, item.Path); ok || strings.Contains(item.Path, ex) {
				excluded = true
				break
			}
		}
		if excluded {
			continue
		}

		contentFile, err := s.GetRepositoryContentFile(ctx, orgData, &repo, item.Path, branch)
		if err == nil && contentFile != nil {
			files = append(files, contentFile)
		}
	}

	return files, nil
}

func (s *ForgejoService) GetDefaultBranch(
	ctx context.Context,
	orgData types.OrganizationAndTeamData,
	repo *types.RepositoryDescriptor,
) (string, error) {
	baseURL, token := s.extractCredentials(orgData)
	owner, repoName := s.parseOwnerAndRepo(repo)
	if owner == "" || repoName == "" {
		return "main", nil
	}

	endpoint := fmt.Sprintf("/repos/%s/%s", owner, repoName)
	respBytes, statusCode, err := s.doRequest(ctx, baseURL, token, http.MethodGet, endpoint, nil)
	if err != nil || statusCode != http.StatusOK {
		return "main", nil
	}

	var raw struct {
		DefaultBranch string `json:"default_branch"`
	}
	if err := json.Unmarshal(respBytes, &raw); err == nil && raw.DefaultBranch != "" {
		return raw.DefaultBranch, nil
	}

	return "main", nil
}

func (s *ForgejoService) GetLanguageRepository(
	ctx context.Context,
	orgData types.OrganizationAndTeamData,
	repo *types.RepositoryDescriptor,
) (map[string]int, error) {
	baseURL, token := s.extractCredentials(orgData)
	owner, repoName := s.parseOwnerAndRepo(repo)
	if owner == "" || repoName == "" {
		return map[string]int{}, nil
	}

	endpoint := fmt.Sprintf("/repos/%s/%s/languages", owner, repoName)
	respBytes, statusCode, err := s.doRequest(ctx, baseURL, token, http.MethodGet, endpoint, nil)
	if err != nil || statusCode != http.StatusOK {
		return map[string]int{}, nil
	}

	var langs map[string]int
	_ = json.Unmarshal(respBytes, &langs)
	if langs == nil {
		langs = make(map[string]int)
	}
	return langs, nil
}

func (s *ForgejoService) GetCloneParams(
	ctx context.Context,
	orgData types.OrganizationAndTeamData,
	repo types.RepositoryDescriptor,
) (*types.GitCloneParams, error) {
	baseURL, token := s.extractCredentials(orgData)
	owner, repoName := s.parseOwnerAndRepo(&repo)
	fullName := repo.FullName
	if fullName == "" {
		fullName = fmt.Sprintf("%s/%s", owner, repoName)
	}

	cloneURL := fmt.Sprintf("%s/%s.git", baseURL, fullName)
	defaultBranch, _ := s.GetDefaultBranch(ctx, orgData, &repo)

	return &types.GitCloneParams{
		URL:            cloneURL,
		Provider:       models.ProviderForgejo,
		OrganizationID: orgData.OrganizationID,
		RepositoryID:   repo.ID,
		RepositoryName: repoName,
		Branch:         defaultBranch,
		Auth: &types.GitCloneAuth{
			Type:     types.AuthModePAT,
			Username: "oauth2",
			Token:    token,
		},
	}, nil
}

// -------------------------------------------------------------------------------------
// Users & Authentication
// -------------------------------------------------------------------------------------

func (s *ForgejoService) GetCurrentUser(ctx context.Context, orgData types.OrganizationAndTeamData) (*types.PullRequestUser, error) {
	baseURL, token := s.extractCredentials(orgData)
	endpoint := "/user"
	respBytes, statusCode, err := s.doRequest(ctx, baseURL, token, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	if statusCode < 200 || statusCode >= 300 {
		return nil, fmt.Errorf("forgejo get current user returned status %d: %s", statusCode, string(respBytes))
	}

	var raw struct {
		ID       int64  `json:"id"`
		Login    string `json:"login"`
		FullName string `json:"full_name"`
		Email    string `json:"email"`
	}
	if err := json.Unmarshal(respBytes, &raw); err != nil {
		return nil, fmt.Errorf("decode user: %w", err)
	}

	name := raw.FullName
	if name == "" {
		name = raw.Login
	}

	return &types.PullRequestUser{
		ID:    strconv.FormatInt(raw.ID, 10),
		Login: raw.Login,
		Name:  name,
		Email: raw.Email,
	}, nil
}

func (s *ForgejoService) GetUserByUsername(ctx context.Context, orgData types.OrganizationAndTeamData, username string) (*types.PullRequestUser, error) {
	baseURL, token := s.extractCredentials(orgData)
	endpoint := fmt.Sprintf("/users/%s", url.PathEscape(username))
	respBytes, statusCode, err := s.doRequest(ctx, baseURL, token, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	if statusCode == http.StatusNotFound {
		return nil, nil
	}
	if statusCode < 200 || statusCode >= 300 {
		return nil, fmt.Errorf("forgejo get user returned status %d: %s", statusCode, string(respBytes))
	}

	var raw struct {
		ID       int64  `json:"id"`
		Login    string `json:"login"`
		FullName string `json:"full_name"`
		Email    string `json:"email"`
	}
	if err := json.Unmarshal(respBytes, &raw); err != nil {
		return nil, fmt.Errorf("decode user: %w", err)
	}

	name := raw.FullName
	if name == "" {
		name = raw.Login
	}

	return &types.PullRequestUser{
		ID:    strconv.FormatInt(raw.ID, 10),
		Login: raw.Login,
		Name:  name,
		Email: raw.Email,
	}, nil
}

func (s *ForgejoService) GetUsersByUsername(ctx context.Context, orgData types.OrganizationAndTeamData, usernames []string) (map[string]*types.PullRequestUser, error) {
	result := make(map[string]*types.PullRequestUser)
	for _, u := range usernames {
		user, err := s.GetUserByUsername(ctx, orgData, u)
		if err == nil && user != nil {
			result[u] = user
		}
	}
	return result, nil
}

func (s *ForgejoService) GetUserByEmailOrName(ctx context.Context, orgData types.OrganizationAndTeamData, email, userName string) (*types.PullRequestUser, error) {
	query := userName
	if query == "" {
		query = email
	}
	if query == "" {
		return nil, errors.New("email or username required")
	}

	baseURL, token := s.extractCredentials(orgData)
	endpoint := fmt.Sprintf("/users/search?q=%s&limit=5", url.QueryEscape(query))
	respBytes, statusCode, err := s.doRequest(ctx, baseURL, token, http.MethodGet, endpoint, nil)
	if err != nil || statusCode != http.StatusOK {
		return nil, err
	}

	var searchResp struct {
		Data []struct {
			ID       int64  `json:"id"`
			Login    string `json:"login"`
			FullName string `json:"full_name"`
			Email    string `json:"email"`
		} `json:"data"`
	}
	if err := json.Unmarshal(respBytes, &searchResp); err == nil && len(searchResp.Data) > 0 {
		first := searchResp.Data[0]
		name := first.FullName
		if name == "" {
			name = first.Login
		}
		return &types.PullRequestUser{
			ID:    strconv.FormatInt(first.ID, 10),
			Login: first.Login,
			Name:  name,
			Email: first.Email,
		}, nil
	}

	return nil, nil
}

func (s *ForgejoService) GetUserByID(ctx context.Context, orgData types.OrganizationAndTeamData, userID string) (*types.PullRequestUser, error) {
	baseURL, token := s.extractCredentials(orgData)
	endpoint := fmt.Sprintf("/users/%s", userID)
	respBytes, statusCode, err := s.doRequest(ctx, baseURL, token, http.MethodGet, endpoint, nil)
	if err != nil || statusCode != http.StatusOK {
		return nil, err
	}

	var raw struct {
		ID       int64  `json:"id"`
		Login    string `json:"login"`
		FullName string `json:"full_name"`
		Email    string `json:"email"`
	}
	if err := json.Unmarshal(respBytes, &raw); err != nil {
		return nil, err
	}

	name := raw.FullName
	if name == "" {
		name = raw.Login
	}

	return &types.PullRequestUser{
		ID:    strconv.FormatInt(raw.ID, 10),
		Login: raw.Login,
		Name:  name,
		Email: raw.Email,
	}, nil
}

func (s *ForgejoService) GetPullRequestAuthors(
	ctx context.Context,
	orgData types.OrganizationAndTeamData,
	determineBots bool,
) ([]types.PullRequestAuthor, error) {
	members, err := s.GetListMembers(ctx, orgData)
	if err != nil {
		return []types.PullRequestAuthor{}, err
	}
	return members, nil
}

func (s *ForgejoService) GetAuthenticationOAuthToken(ctx context.Context, orgData types.OrganizationAndTeamData) (string, error) {
	_, token := s.extractCredentials(orgData)
	if token == "" {
		return "", errors.New("no auth token configured")
	}
	return token, nil
}

// -------------------------------------------------------------------------------------
// Reactions
// -------------------------------------------------------------------------------------

func (s *ForgejoService) CountReactions(
	ctx context.Context,
	orgData types.OrganizationAndTeamData,
	repo *types.RepositoryDescriptor,
	prNumber int,
) ([]types.ReactionsInComments, error) {
	baseURL, token := s.extractCredentials(orgData)
	owner, repoName := s.parseOwnerAndRepo(repo)
	if owner == "" || repoName == "" {
		return []types.ReactionsInComments{}, nil
	}

	endpoint := fmt.Sprintf("/repos/%s/%s/issues/%d/reactions", owner, repoName, prNumber)
	respBytes, statusCode, err := s.doRequest(ctx, baseURL, token, http.MethodGet, endpoint, nil)
	if err != nil || statusCode != http.StatusOK {
		return []types.ReactionsInComments{}, nil
	}

	var rawReactions []struct {
		Content string `json:"content"`
	}
	_ = json.Unmarshal(respBytes, &rawReactions)

	counts := make(map[string]int)
	for _, r := range rawReactions {
		if r.Content != "" {
			counts[r.Content]++
		}
	}

	var result []types.ReactionsInComments
	for r, count := range counts {
		result = append(result, types.ReactionsInComments{
			Reaction: r,
			Count:    count,
		})
	}
	return result, nil
}

func (s *ForgejoService) AddReactionToPR(
	ctx context.Context,
	orgData types.OrganizationAndTeamData,
	repo types.RepositoryDescriptor,
	prNumber int,
	reaction string,
) error {
	baseURL, token := s.extractCredentials(orgData)
	owner, repoName := s.parseOwnerAndRepo(&repo)
	if owner == "" || repoName == "" {
		return errors.New("repository descriptor required")
	}

	payload := map[string]string{"content": reaction}
	endpoint := fmt.Sprintf("/repos/%s/%s/issues/%d/reactions", owner, repoName, prNumber)
	_, _, err := s.doRequest(ctx, baseURL, token, http.MethodPost, endpoint, payload)
	return err
}

func (s *ForgejoService) AddReactionToComment(
	ctx context.Context,
	orgData types.OrganizationAndTeamData,
	repo types.RepositoryDescriptor,
	prNumber int,
	commentID int64,
	reaction string,
) error {
	baseURL, token := s.extractCredentials(orgData)
	owner, repoName := s.parseOwnerAndRepo(&repo)
	if owner == "" || repoName == "" {
		return errors.New("repository descriptor required")
	}

	payload := map[string]string{"content": reaction}
	endpoint := fmt.Sprintf("/repos/%s/%s/issues/comments/%d/reactions", owner, repoName, commentID)
	_, _, err := s.doRequest(ctx, baseURL, token, http.MethodPost, endpoint, payload)
	return err
}

func (s *ForgejoService) RemoveReactionsFromPR(
	ctx context.Context,
	orgData types.OrganizationAndTeamData,
	repo types.RepositoryDescriptor,
	prNumber int,
	reactions []string,
) error {
	baseURL, token := s.extractCredentials(orgData)
	owner, repoName := s.parseOwnerAndRepo(&repo)
	if owner == "" || repoName == "" {
		return errors.New("repository descriptor required")
	}

	for _, reaction := range reactions {
		payload := map[string]string{"content": reaction}
		endpoint := fmt.Sprintf("/repos/%s/%s/issues/%d/reactions", owner, repoName, prNumber)
		_, _, _ = s.doRequest(ctx, baseURL, token, http.MethodDelete, endpoint, payload)
	}
	return nil
}

func (s *ForgejoService) RemoveReactionsFromComment(
	ctx context.Context,
	orgData types.OrganizationAndTeamData,
	repo types.RepositoryDescriptor,
	prNumber int,
	commentID int64,
	reactions []string,
) error {
	baseURL, token := s.extractCredentials(orgData)
	owner, repoName := s.parseOwnerAndRepo(&repo)
	if owner == "" || repoName == "" {
		return errors.New("repository descriptor required")
	}

	for _, reaction := range reactions {
		payload := map[string]string{"content": reaction}
		endpoint := fmt.Sprintf("/repos/%s/%s/issues/comments/%d/reactions", owner, repoName, commentID)
		_, _, _ = s.doRequest(ctx, baseURL, token, http.MethodDelete, endpoint, payload)
	}
	return nil
}
