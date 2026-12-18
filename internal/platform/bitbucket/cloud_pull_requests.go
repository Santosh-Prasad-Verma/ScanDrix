package bitbucket

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/scandrix/backend/internal/platform/domain/types"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// -------------------------------------------------------------------------------------
// Pull Requests API
// -------------------------------------------------------------------------------------

func (s *BitbucketCloudService) GetPullRequests(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, state, author, branch string) ([]*types.PullRequest, error) {
	ws, slug := s.parseRepoSlug(repo)
	if ws == "" || slug == "" {
		return nil, errors.New("bitbucket cloud get pull requests: workspace or repository slug missing")
	}

	endpoint := fmt.Sprintf("/repositories/%s/%s/pullrequests?pagelen=50", url.PathEscape(ws), url.PathEscape(slug))
	var qParts []string

	if state != "" {
		st := strings.ToUpper(state)
		if st == "OPEN" {
			qParts = append(qParts, "state=\"OPEN\"")
		} else if st == "MERGED" {
			qParts = append(qParts, "state=\"MERGED\"")
		} else if st == "DECLINED" || st == "CLOSED" {
			qParts = append(qParts, "(state=\"DECLINED\" OR state=\"SUPERSEDED\")")
		}
	}

	if branch != "" {
		qParts = append(qParts, fmt.Sprintf("source.branch.name=\"%s\"", branch))
	}

	if len(qParts) > 0 {
		endpoint += "&q=" + url.QueryEscape(strings.Join(qParts, " AND "))
	}

	data, _, err := s.executeRequest(ctx, orgData, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}

	var raw struct {
		Values []struct {
			ID          int    `json:"id"`
			Title       string `json:"title"`
			Description string `json:"description"`
			State       string `json:"state"`
			CreatedOn   string `json:"created_on"`
			UpdatedOn   string `json:"updated_on"`
			Author      struct {
				DisplayName string `json:"display_name"`
				Nickname    string `json:"nickname"`
				AccountID   string `json:"account_id"`
				Links       struct {
					Avatar struct {
						Href string `json:"href"`
					} `json:"avatar"`
				} `json:"links"`
			} `json:"author"`
			Source struct {
				Branch struct {
					Name string `json:"name"`
				} `json:"branch"`
				Commit struct {
					Hash string `json:"hash"`
				} `json:"commit"`
			} `json:"source"`
			Destination struct {
				Branch struct {
					Name string `json:"name"`
				} `json:"branch"`
				Commit struct {
					Hash string `json:"hash"`
				} `json:"commit"`
			} `json:"destination"`
			Links struct {
				HTML struct {
					Href string `json:"href"`
				} `json:"html"`
			} `json:"links"`
		} `json:"values"`
	}

	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("decode bitbucket pull requests failed: %w", err)
	}

	prs := make([]*types.PullRequest, 0, len(raw.Values))
	for _, it := range raw.Values {
		username := it.Author.Nickname
		if username == "" {
			username = it.Author.DisplayName
		}
		if author != "" && !strings.EqualFold(username, author) {
			continue
		}

		prs = append(prs, &types.PullRequest{
			ID:           strconv.Itoa(it.ID),
			Number:       it.ID,
			PullNumber:   it.ID,
			Title:        it.Title,
			Description:  it.Description,
			Body:         it.Description,
			State:        strings.ToLower(it.State),
			URL:          it.Links.HTML.Href,
			PRURL:        it.Links.HTML.Href,
			SourceBranch: it.Source.Branch.Name,
			TargetBranch: it.Destination.Branch.Name,
			HeadSHA:      it.Source.Commit.Hash,
			BaseSHA:      it.Destination.Commit.Hash,
			CreatedAt:    it.CreatedOn,
			UpdatedAt:    it.UpdatedOn,
			Author:       username,
			User: types.PullRequestUser{
				ID:        it.Author.AccountID,
				Login:     username,
				Username:  username,
				Name:      it.Author.DisplayName,
				AvatarURL: it.Author.Links.Avatar.Href,
			},
		})
	}

	return prs, nil
}

func (s *BitbucketCloudService) GetPullRequest(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int) (*types.PullRequest, error) {
	return s.GetPullRequestByNumber(ctx, orgData, repo, prNumber)
}

func (s *BitbucketCloudService) GetPullRequestByNumber(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int) (*types.PullRequest, error) {
	ws, slug := s.parseRepoSlug(repo)
	if ws == "" || slug == "" {
		return nil, errors.New("bitbucket cloud get pull request: workspace or repository slug missing")
	}

	endpoint := fmt.Sprintf("/repositories/%s/%s/pullrequests/%d", url.PathEscape(ws), url.PathEscape(slug), prNumber)
	data, _, err := s.executeRequest(ctx, orgData, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}

	var it struct {
		ID          int    `json:"id"`
		Title       string `json:"title"`
		Description string `json:"description"`
		State       string `json:"state"`
		CreatedOn   string `json:"created_on"`
		UpdatedOn   string `json:"updated_on"`
		Author      struct {
			DisplayName string `json:"display_name"`
			Nickname    string `json:"nickname"`
			AccountID   string `json:"account_id"`
			Links       struct {
				Avatar struct {
					Href string `json:"href"`
				} `json:"avatar"`
			} `json:"links"`
		} `json:"author"`
		Source struct {
			Branch struct {
				Name string `json:"name"`
			} `json:"branch"`
			Commit struct {
				Hash string `json:"hash"`
			} `json:"commit"`
		} `json:"source"`
		Destination struct {
			Branch struct {
				Name string `json:"name"`
			} `json:"branch"`
			Commit struct {
				Hash string `json:"hash"`
			} `json:"commit"`
		} `json:"destination"`
		Links struct {
			HTML struct {
				Href string `json:"href"`
			} `json:"html"`
		} `json:"links"`
	}

	if err := json.Unmarshal(data, &it); err != nil {
		return nil, fmt.Errorf("decode bitbucket pull request failed: %w", err)
	}

	username := it.Author.Nickname
	if username == "" {
		username = it.Author.DisplayName
	}

	return &types.PullRequest{
		ID:           strconv.Itoa(it.ID),
		Number:       it.ID,
		PullNumber:   it.ID,
		Title:        it.Title,
		Description:  it.Description,
		Body:         it.Description,
		State:        strings.ToLower(it.State),
		URL:          it.Links.HTML.Href,
		PRURL:        it.Links.HTML.Href,
		SourceBranch: it.Source.Branch.Name,
		TargetBranch: it.Destination.Branch.Name,
		HeadSHA:      it.Source.Commit.Hash,
		BaseSHA:      it.Destination.Commit.Hash,
		CreatedAt:    it.CreatedOn,
		UpdatedAt:    it.UpdatedOn,
		Author:       username,
		User: types.PullRequestUser{
			ID:        it.Author.AccountID,
			Login:     username,
			Username:  username,
			Name:      it.Author.DisplayName,
			AvatarURL: it.Author.Links.Avatar.Href,
		},
	}, nil
}

func (s *BitbucketCloudService) GetPullRequestsByRepository(ctx context.Context, orgData types.OrganizationAndTeamData, repo types.RepositoryDescriptor) ([]*types.PullRequest, error) {
	return s.GetPullRequests(ctx, orgData, &repo, "open", "", "")
}

func (s *BitbucketCloudService) GetPullRequestsWithFiles(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor) ([]*types.PullRequestWithFiles, error) {
	prs, err := s.GetPullRequests(ctx, orgData, repo, "open", "", "")
	if err != nil {
		return nil, err
	}

	results := make([]*types.PullRequestWithFiles, 0, len(prs))
	for _, pr := range prs {
		files, err := s.GetFilesByPullRequestId(ctx, orgData, repo, pr.Number)
		if err != nil {
			files = []*types.PullRequestFile{}
		}
		results = append(results, &types.PullRequestWithFiles{
			PullRequest:      *pr,
			PullNumber:       pr.Number,
			State:            pr.State,
			Title:            pr.Title,
			PullRequestFiles: files,
			Files:            files,
		})
	}

	return results, nil
}

func (s *BitbucketCloudService) GetPullRequestsForRTTM(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor) ([]*types.PullRequestCodeReviewTime, error) {
	ws, slug := s.parseRepoSlug(repo)
	if ws == "" || slug == "" {
		return nil, errors.New("bitbucket cloud get prs for rttm: workspace or repository slug missing")
	}

	endpoint := fmt.Sprintf("/repositories/%s/%s/pullrequests?state=MERGED&pagelen=50", url.PathEscape(ws), url.PathEscape(slug))
	data, _, err := s.executeRequest(ctx, orgData, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}

	var raw struct {
		Values []struct {
			ID        int    `json:"id"`
			CreatedOn string `json:"created_on"`
			UpdatedOn string `json:"updated_on"`
			Author    struct {
				Nickname string `json:"nickname"`
			} `json:"author"`
		} `json:"values"`
	}

	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, err
	}

	rttm := make([]*types.PullRequestCodeReviewTime, 0, len(raw.Values))
	for _, it := range raw.Values {
		created, _ := time.Parse(time.RFC3339, it.CreatedOn)
		merged, _ := time.Parse(time.RFC3339, it.UpdatedOn)
		duration := merged.Sub(created).Seconds()
		if duration < 0 {
			duration = 0
		}

		rttm = append(rttm, &types.PullRequestCodeReviewTime{
			PRNumber:       it.ID,
			ReviewDuration: duration,
			CreatedAt:      created,
			MergedAt:       &merged,
			Author:         it.Author.Nickname,
		})
	}

	return rttm, nil
}

func (s *BitbucketCloudService) GetPullRequestsWithChangesRequested(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor) ([]types.PullRequestsWithChangesRequested, error) {
	ws, slug := s.parseRepoSlug(repo)
	if ws == "" || slug == "" {
		return nil, errors.New("bitbucket cloud get changes requested: workspace or repo missing")
	}

	endpoint := fmt.Sprintf("/repositories/%s/%s/pullrequests?state=OPEN&pagelen=50", url.PathEscape(ws), url.PathEscape(slug))
	data, _, err := s.executeRequest(ctx, orgData, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}

	var raw struct {
		Values []struct {
			ID           int    `json:"id"`
			Title        string `json:"title"`
			Participants []struct {
				Role     string `json:"role"`
				Approved bool   `json:"approved"`
				State    string `json:"state"`
				User     struct {
					Nickname string `json:"nickname"`
				} `json:"user"`
			} `json:"participants"`
		} `json:"values"`
	}

	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, err
	}

	var results []types.PullRequestsWithChangesRequested
	for _, it := range raw.Values {
		for _, p := range it.Participants {
			if strings.EqualFold(p.State, "changes_requested") {
				results = append(results, types.PullRequestsWithChangesRequested{
					Title:            it.Title,
					Number:           it.ID,
					ReviewDecision:   types.PullRequestReviewStateChangesRequested,
					ChangesRequested: true,
				})
				break
			}
		}
	}

	return results, nil
}

func (s *BitbucketCloudService) IsDraftPullRequest(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int) (bool, error) {
	pr, err := s.GetPullRequestByNumber(ctx, orgData, repo, prNumber)
	if err != nil {
		return false, err
	}
	title := strings.ToLower(pr.Title)
	return strings.HasPrefix(title, "[wip]") || strings.HasPrefix(title, "wip:") || strings.HasPrefix(title, "[draft]"), nil
}

func (s *BitbucketCloudService) GetReviewStatusByPullRequest(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int) (types.PullRequestReviewState, error) {
	ws, slug := s.parseRepoSlug(repo)
	if ws == "" || slug == "" {
		return types.PullRequestReviewStatePending, errors.New("bitbucket cloud get review status: repo missing")
	}

	endpoint := fmt.Sprintf("/repositories/%s/%s/pullrequests/%d", url.PathEscape(ws), url.PathEscape(slug), prNumber)
	data, _, err := s.executeRequest(ctx, orgData, http.MethodGet, endpoint, nil)
	if err != nil {
		return types.PullRequestReviewStatePending, err
	}

	var raw struct {
		Participants []struct {
			Role     string `json:"role"`
			Approved bool   `json:"approved"`
			State    string `json:"state"`
		} `json:"participants"`
	}

	if err := json.Unmarshal(data, &raw); err != nil {
		return types.PullRequestReviewStatePending, err
	}

	hasApproval := false
	for _, p := range raw.Participants {
		if strings.EqualFold(p.State, "changes_requested") {
			return types.PullRequestReviewStateChangesRequested, nil
		}
		if p.Approved {
			hasApproval = true
		}
	}

	if hasApproval {
		return types.PullRequestReviewStateApproved, nil
	}

	return types.PullRequestReviewStatePending, nil
}

func (s *BitbucketCloudService) UpdateDescriptionInPullRequest(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, description string) error {
	ws, slug := s.parseRepoSlug(repo)
	if ws == "" || slug == "" {
		return errors.New("bitbucket cloud update description: repo missing")
	}

	endpoint := fmt.Sprintf("/repositories/%s/%s/pullrequests/%d", url.PathEscape(ws), url.PathEscape(slug), prNumber)
	body := map[string]any{
		"description": description,
	}

	_, _, err := s.executeRequest(ctx, orgData, http.MethodPut, endpoint, body)
	return err
}

func (s *BitbucketCloudService) MergePullRequest(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, method string) error {
	ws, slug := s.parseRepoSlug(repo)
	if ws == "" || slug == "" {
		return errors.New("bitbucket cloud merge pull request: repo missing")
	}

	endpoint := fmt.Sprintf("/repositories/%s/%s/pullrequests/%d/merge", url.PathEscape(ws), url.PathEscape(slug), prNumber)
	body := map[string]any{
		"merge_strategy": "merge_commit",
	}
	if method == "squash" {
		body["merge_strategy"] = "squash"
	} else if method == "fast_forward" {
		body["merge_strategy"] = "fast_forward"
	}

	_, _, err := s.executeRequest(ctx, orgData, http.MethodPost, endpoint, body)
	return err
}

func (s *BitbucketCloudService) ApprovePullRequest(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, message string) error {
	ws, slug := s.parseRepoSlug(repo)
	if ws == "" || slug == "" {
		return errors.New("bitbucket cloud approve pull request: repo missing")
	}

	endpoint := fmt.Sprintf("/repositories/%s/%s/pullrequests/%d/approve", url.PathEscape(ws), url.PathEscape(slug), prNumber)
	_, _, err := s.executeRequest(ctx, orgData, http.MethodPost, endpoint, nil)
	if err != nil {
		return err
	}

	if message != "" {
		_, _ = s.CreateCommentInPullRequest(ctx, orgData, repo, prNumber, message)
	}

	return nil
}

func (s *BitbucketCloudService) RequestChangesPullRequest(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, message string) error {
	ws, slug := s.parseRepoSlug(repo)
	if ws == "" || slug == "" {
		return errors.New("bitbucket cloud request changes: repo missing")
	}

	endpoint := fmt.Sprintf("/repositories/%s/%s/pullrequests/%d/request-changes", url.PathEscape(ws), url.PathEscape(slug), prNumber)
	_, _, err := s.executeRequest(ctx, orgData, http.MethodPost, endpoint, nil)
	if err != nil {
		return err
	}

	if message != "" {
		_, _ = s.CreateCommentInPullRequest(ctx, orgData, repo, prNumber, message)
	}

	return nil
}

func (s *BitbucketCloudService) CheckIfPullRequestShouldBeApproved(ctx context.Context, orgData types.OrganizationAndTeamData, prNumber int, repo types.RepositoryDescriptor) (bool, error) {
	status, err := s.GetReviewStatusByPullRequest(ctx, orgData, &repo, prNumber)
	if err != nil {
		return false, err
	}
	return status == types.PullRequestReviewStateApproved, nil
}

func (s *BitbucketCloudService) CreatePullRequestWithFiles(ctx context.Context, orgData types.OrganizationAndTeamData, repo types.RepositoryDescriptor, sourceBranch, targetBranch, title, description, commitMessage string, author *types.GitActor, files []types.PullRequestFileChange) (*types.PullRequest, error) {
	ws, slug := s.parseRepoSlug(&repo)
	if ws == "" || slug == "" {
		return nil, errors.New("bitbucket cloud create pr with files: repo missing")
	}

	if len(files) > 0 {
		ok, err := s.UploadFiles(ctx, orgData, repo, sourceBranch, targetBranch, commitMessage, author, files)
		if err != nil || !ok {
			return nil, fmt.Errorf("upload files failed: %w", err)
		}
	}

	endpoint := fmt.Sprintf("/repositories/%s/%s/pullrequests", url.PathEscape(ws), url.PathEscape(slug))
	body := map[string]any{
		"title":       title,
		"description": description,
		"source": map[string]any{
			"branch": map[string]any{
				"name": sourceBranch,
			},
		},
		"destination": map[string]any{
			"branch": map[string]any{
				"name": targetBranch,
			},
		},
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

	return s.GetPullRequestByNumber(ctx, orgData, &repo, it.ID)
}

func (s *BitbucketCloudService) UploadFiles(ctx context.Context, orgData types.OrganizationAndTeamData, repo types.RepositoryDescriptor, branchName, baseBranch, message string, author *types.GitActor, files []types.PullRequestFileChange) (bool, error) {
	ws, slug := s.parseRepoSlug(&repo)
	if ws == "" || slug == "" {
		return false, errors.New("bitbucket cloud upload files: repo missing")
	}

	endpoint := fmt.Sprintf("/repositories/%s/%s/src", url.PathEscape(ws), url.PathEscape(slug))
	form := url.Values{}
	form.Set("message", message)
	form.Set("branch", branchName)
	if baseBranch != "" {
		form.Set("parents", baseBranch)
	}
	if author != nil && author.Name != "" {
		form.Set("author", fmt.Sprintf("%s <%s>", author.Name, author.Email))
	}

	for _, f := range files {
		form.Set(f.Path, f.Content)
	}

	reqURL := s.baseURL + "/" + strings.TrimLeft(endpoint, "/")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, reqURL, strings.NewReader(form.Encode()))
	if err != nil {
		return false, err
	}

	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	token := s.extractToken(orgData)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()

	return resp.StatusCode >= 200 && resp.StatusCode < 300, nil
}

// -------------------------------------------------------------------------------------
// Commits & Diffs API
// -------------------------------------------------------------------------------------

func (s *BitbucketCloudService) GetCommits(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, branch, author string) ([]*types.Commit, error) {
	ws, slug := s.parseRepoSlug(repo)
	if ws == "" || slug == "" {
		return nil, errors.New("bitbucket cloud get commits: repo missing")
	}

	endpoint := fmt.Sprintf("/repositories/%s/%s/commits", url.PathEscape(ws), url.PathEscape(slug))
	if branch != "" {
		endpoint += "/" + url.PathEscape(branch)
	}
	endpoint += "?pagelen=50"

	data, _, err := s.executeRequest(ctx, orgData, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}

	var raw struct {
		Values []struct {
			Hash    string `json:"hash"`
			Message string `json:"message"`
			Date    string `json:"date"`
			Author  struct {
				Raw  string `json:"raw"`
				User struct {
					Nickname    string `json:"nickname"`
					DisplayName string `json:"display_name"`
				} `json:"user"`
			} `json:"author"`
		} `json:"values"`
	}

	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, err
	}

	commits := make([]*types.Commit, 0, len(raw.Values))
	for _, it := range raw.Values {
		username := it.Author.User.Nickname
		if username == "" {
			username = it.Author.User.DisplayName
		}
		if author != "" && !strings.EqualFold(username, author) {
			continue
		}

		commitDate, _ := time.Parse(time.RFC3339, it.Date)
		commits = append(commits, &types.Commit{
			SHA:     it.Hash,
			Message: it.Message,
			Author: types.GitActor{
				Name: username,
			},
			AuthorName:  username,
			AuthorLogin: username,
			Date:        commitDate,
		})
	}

	return commits, nil
}

func (s *BitbucketCloudService) GetCommitsForPullRequestForCodeReview(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int) ([]*types.Commit, error) {
	ws, slug := s.parseRepoSlug(repo)
	if ws == "" || slug == "" {
		return nil, errors.New("bitbucket cloud get pr commits: repo missing")
	}

	endpoint := fmt.Sprintf("/repositories/%s/%s/pullrequests/%d/commits?pagelen=100", url.PathEscape(ws), url.PathEscape(slug), prNumber)
	data, _, err := s.executeRequest(ctx, orgData, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}

	var raw struct {
		Values []struct {
			Hash    string `json:"hash"`
			Message string `json:"message"`
			Date    string `json:"date"`
			Author  struct {
				User struct {
					Nickname    string `json:"nickname"`
					DisplayName string `json:"display_name"`
				} `json:"user"`
			} `json:"author"`
		} `json:"values"`
	}

	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, err
	}

	commits := make([]*types.Commit, 0, len(raw.Values))
	for _, it := range raw.Values {
		name := it.Author.User.Nickname
		if name == "" {
			name = it.Author.User.DisplayName
		}
		commitDate, _ := time.Parse(time.RFC3339, it.Date)
		commits = append(commits, &types.Commit{
			SHA:     it.Hash,
			Message: it.Message,
			Author: types.GitActor{
				Name: name,
			},
			AuthorName:  name,
			AuthorLogin: name,
			Date:        commitDate,
		})
	}

	return commits, nil
}

func (s *BitbucketCloudService) GetFilesByPullRequestId(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int) ([]*types.PullRequestFile, error) {
	ws, slug := s.parseRepoSlug(repo)
	if ws == "" || slug == "" {
		return nil, errors.New("bitbucket cloud get files: repo missing")
	}

	endpoint := fmt.Sprintf("/repositories/%s/%s/pullrequests/%d/diffstat?pagelen=500", url.PathEscape(ws), url.PathEscape(slug), prNumber)
	data, _, err := s.executeRequest(ctx, orgData, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}

	var raw struct {
		Values []struct {
			Status       string `json:"status"`
			LinesAdded   int    `json:"lines_added"`
			LinesRemoved int    `json:"lines_removed"`
			Old          struct {
				Path string `json:"path"`
			} `json:"old"`
			New struct {
				Path string `json:"path"`
			} `json:"new"`
		} `json:"values"`
	}

	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, err
	}

	// Attempt to fetch full PR diff to populate patches
	diffEndpoint := fmt.Sprintf("/repositories/%s/%s/pullrequests/%d/diff", url.PathEscape(ws), url.PathEscape(slug), prNumber)
	diffData, _, diffErr := s.executeRequest(ctx, orgData, http.MethodGet, diffEndpoint, nil)
	var patchMap map[string]string
	if diffErr == nil && len(diffData) > 0 {
		patchMap = s.parseUnifiedDiff(string(diffData))
	}

	files := make([]*types.PullRequestFile, 0, len(raw.Values))
	for _, it := range raw.Values {
		filePath := it.New.Path
		if filePath == "" {
			filePath = it.Old.Path
		}
		status := "modified"
		if it.Status == "added" {
			status = "added"
		} else if it.Status == "removed" {
			status = "removed"
		}

		patch := ""
		if patchMap != nil {
			if p, ok := patchMap[filePath]; ok {
				patch = p
			}
		}

		files = append(files, &types.PullRequestFile{
			Filename:  filePath,
			Status:    status,
			Additions: it.LinesAdded,
			Deletions: it.LinesRemoved,
			Changes:   it.LinesAdded + it.LinesRemoved,
			Patch:     patch,
		})
	}

	return files, nil
}

func (s *BitbucketCloudService) parseUnifiedDiff(diffContent string) map[string]string {
	patchMap := make(map[string]string)
	if diffContent == "" {
		return patchMap
	}

	sections := strings.Split(diffContent, "diff --git ")
	for _, section := range sections {
		if strings.TrimSpace(section) == "" {
			continue
		}
		lines := strings.Split(section, "\n")
		if len(lines) == 0 {
			continue
		}

		header := lines[0]
		parts := strings.Split(header, " ")
		if len(parts) < 2 {
			continue
		}
		bPath := strings.TrimPrefix(parts[1], "b/")

		idx := strings.Index(section, "@@")
		if idx == -1 {
			patchMap[bPath] = ""
			continue
		}
		patchMap[bPath] = strings.TrimSpace(section[idx:])
	}

	return patchMap
}

func (s *BitbucketCloudService) GetChangedFilesSinceLastCommit(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, baseSHA, headSHA string) ([]string, error) {
	files, err := s.GetFilesByPullRequestId(ctx, orgData, repo, prNumber)
	if err != nil {
		return nil, err
	}
	filenames := make([]string, 0, len(files))
	for _, f := range files {
		filenames = append(filenames, f.Filename)
	}
	return filenames, nil
}
