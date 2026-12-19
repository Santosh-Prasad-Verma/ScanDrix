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

func (s *BitbucketServerService) GetPullRequests(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, state, author, branch string) ([]*types.PullRequest, error) {
	projectKey, repoSlug := s.parseProjectRepo(repo)
	if projectKey == "" || repoSlug == "" {
		return nil, errors.New("bitbucket server get prs: project or repo missing")
	}

	endpoint := fmt.Sprintf("/rest/api/1.0/projects/%s/repos/%s/pull-requests?limit=50", url.PathEscape(projectKey), url.PathEscape(repoSlug))
	if state != "" {
		st := strings.ToUpper(state)
		if st == "OPEN" {
			endpoint += "&state=OPEN"
		} else if st == "MERGED" {
			endpoint += "&state=MERGED"
		} else if st == "DECLINED" || st == "CLOSED" {
			endpoint += "&state=DECLINED"
		}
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
			CreatedDate int64  `json:"createdDate"`
			UpdatedDate int64  `json:"updatedDate"`
			FromRef     struct {
				ID           string `json:"id"`
				DisplayID    string `json:"displayId"`
				LatestCommit string `json:"latestCommit"`
			} `json:"fromRef"`
			ToRef struct {
				ID           string `json:"id"`
				DisplayID    string `json:"displayId"`
				LatestCommit string `json:"latestCommit"`
			} `json:"toRef"`
			Author struct {
				User struct {
					Name        string `json:"name"`
					DisplayName string `json:"displayName"`
				} `json:"user"`
			} `json:"author"`
			Links struct {
				Self []struct {
					Href string `json:"href"`
				} `json:"self"`
			} `json:"links"`
		} `json:"values"`
	}

	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("decode bitbucket server prs failed: %w", err)
	}

	prs := make([]*types.PullRequest, 0, len(raw.Values))
	for _, it := range raw.Values {
		username := it.Author.User.Name
		if author != "" && !strings.EqualFold(username, author) {
			continue
		}
		if branch != "" && it.FromRef.DisplayID != branch {
			continue
		}

		selfURL := ""
		if len(it.Links.Self) > 0 {
			selfURL = it.Links.Self[0].Href
		}

		created := time.UnixMilli(it.CreatedDate).Format(time.RFC3339)
		updated := time.UnixMilli(it.UpdatedDate).Format(time.RFC3339)

		prs = append(prs, &types.PullRequest{
			ID:           strconv.Itoa(it.ID),
			Number:       it.ID,
			PullNumber:   it.ID,
			Title:        it.Title,
			Description:  it.Description,
			Body:         it.Description,
			State:        strings.ToLower(it.State),
			URL:          selfURL,
			PRURL:        selfURL,
			SourceBranch: it.FromRef.DisplayID,
			TargetBranch: it.ToRef.DisplayID,
			HeadSHA:      it.FromRef.LatestCommit,
			BaseSHA:      it.ToRef.LatestCommit,
			CreatedAt:    created,
			UpdatedAt:    updated,
			Author:       username,
			User: types.PullRequestUser{
				Login:    username,
				Username: username,
				Name:     it.Author.User.DisplayName,
			},
		})
	}

	return prs, nil
}

func (s *BitbucketServerService) GetPullRequest(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int) (*types.PullRequest, error) {
	return s.GetPullRequestByNumber(ctx, orgData, repo, prNumber)
}

func (s *BitbucketServerService) GetPullRequestByNumber(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int) (*types.PullRequest, error) {
	projectKey, repoSlug := s.parseProjectRepo(repo)
	if projectKey == "" || repoSlug == "" {
		return nil, errors.New("bitbucket server get pr: project or repo missing")
	}

	endpoint := fmt.Sprintf("/rest/api/1.0/projects/%s/repos/%s/pull-requests/%d", url.PathEscape(projectKey), url.PathEscape(repoSlug), prNumber)
	data, _, err := s.executeRequest(ctx, orgData, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}

	var it struct {
		ID          int    `json:"id"`
		Title       string `json:"title"`
		Description string `json:"description"`
		State       string `json:"state"`
		CreatedDate int64  `json:"createdDate"`
		UpdatedDate int64  `json:"updatedDate"`
		FromRef     struct {
			ID           string `json:"id"`
			DisplayID    string `json:"displayId"`
			LatestCommit string `json:"latestCommit"`
		} `json:"fromRef"`
		ToRef struct {
			ID           string `json:"id"`
			DisplayID    string `json:"displayId"`
			LatestCommit string `json:"latestCommit"`
		} `json:"toRef"`
		Author struct {
			User struct {
				Name        string `json:"name"`
				DisplayName string `json:"displayName"`
			} `json:"user"`
		} `json:"author"`
		Links struct {
			Self []struct {
				Href string `json:"href"`
			} `json:"self"`
		} `json:"links"`
	}

	if err := json.Unmarshal(data, &it); err != nil {
		return nil, fmt.Errorf("decode bitbucket server pr failed: %w", err)
	}

	selfURL := ""
	if len(it.Links.Self) > 0 {
		selfURL = it.Links.Self[0].Href
	}

	created := time.UnixMilli(it.CreatedDate).Format(time.RFC3339)
	updated := time.UnixMilli(it.UpdatedDate).Format(time.RFC3339)

	return &types.PullRequest{
		ID:           strconv.Itoa(it.ID),
		Number:       it.ID,
		PullNumber:   it.ID,
		Title:        it.Title,
		Description:  it.Description,
		Body:         it.Description,
		State:        strings.ToLower(it.State),
		URL:          selfURL,
		PRURL:        selfURL,
		SourceBranch: it.FromRef.DisplayID,
		TargetBranch: it.ToRef.DisplayID,
		HeadSHA:      it.FromRef.LatestCommit,
		BaseSHA:      it.ToRef.LatestCommit,
		CreatedAt:    created,
		UpdatedAt:    updated,
		Author:       it.Author.User.Name,
		User: types.PullRequestUser{
			Login:    it.Author.User.Name,
			Username: it.Author.User.Name,
			Name:     it.Author.User.DisplayName,
		},
	}, nil
}

func (s *BitbucketServerService) GetPullRequestsByRepository(ctx context.Context, orgData types.OrganizationAndTeamData, repo types.RepositoryDescriptor) ([]*types.PullRequest, error) {
	return s.GetPullRequests(ctx, orgData, &repo, "open", "", "")
}

func (s *BitbucketServerService) GetPullRequestsWithFiles(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor) ([]*types.PullRequestWithFiles, error) {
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

func (s *BitbucketServerService) GetPullRequestsForRTTM(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor) ([]*types.PullRequestCodeReviewTime, error) {
	projectKey, repoSlug := s.parseProjectRepo(repo)
	if projectKey == "" || repoSlug == "" {
		return nil, errors.New("bitbucket server rttm: project or repo missing")
	}

	endpoint := fmt.Sprintf("/rest/api/1.0/projects/%s/repos/%s/pull-requests?state=MERGED&limit=50", url.PathEscape(projectKey), url.PathEscape(repoSlug))
	data, _, err := s.executeRequest(ctx, orgData, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}

	var raw struct {
		Values []struct {
			ID          int   `json:"id"`
			CreatedDate int64 `json:"createdDate"`
			UpdatedDate int64 `json:"updatedDate"`
			Author      struct {
				User struct {
					Name string `json:"name"`
				} `json:"user"`
			} `json:"author"`
		} `json:"values"`
	}

	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, err
	}

	rttm := make([]*types.PullRequestCodeReviewTime, 0, len(raw.Values))
	for _, it := range raw.Values {
		created := time.UnixMilli(it.CreatedDate)
		merged := time.UnixMilli(it.UpdatedDate)
		duration := merged.Sub(created).Seconds()
		if duration < 0 {
			duration = 0
		}

		rttm = append(rttm, &types.PullRequestCodeReviewTime{
			PRNumber:       it.ID,
			ReviewDuration: duration,
			CreatedAt:      created,
			MergedAt:       &merged,
			Author:         it.Author.User.Name,
		})
	}

	return rttm, nil
}

func (s *BitbucketServerService) GetPullRequestsWithChangesRequested(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor) ([]types.PullRequestsWithChangesRequested, error) {
	projectKey, repoSlug := s.parseProjectRepo(repo)
	if projectKey == "" || repoSlug == "" {
		return nil, errors.New("bitbucket server changes requested: project or repo missing")
	}

	endpoint := fmt.Sprintf("/rest/api/1.0/projects/%s/repos/%s/pull-requests?state=OPEN&limit=50", url.PathEscape(projectKey), url.PathEscape(repoSlug))
	data, _, err := s.executeRequest(ctx, orgData, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}

	var raw struct {
		Values []struct {
			ID        int    `json:"id"`
			Title     string `json:"title"`
			Reviewers []struct {
				Status string `json:"status"`
			} `json:"reviewers"`
		} `json:"values"`
	}

	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, err
	}

	var results []types.PullRequestsWithChangesRequested
	for _, it := range raw.Values {
		for _, r := range it.Reviewers {
			if strings.EqualFold(r.Status, "NEEDS_WORK") {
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

func (s *BitbucketServerService) IsDraftPullRequest(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int) (bool, error) {
	pr, err := s.GetPullRequestByNumber(ctx, orgData, repo, prNumber)
	if err != nil {
		return false, err
	}
	title := strings.ToLower(pr.Title)
	return strings.HasPrefix(title, "[wip]") || strings.HasPrefix(title, "wip:") || strings.HasPrefix(title, "[draft]"), nil
}

func (s *BitbucketServerService) GetReviewStatusByPullRequest(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int) (types.PullRequestReviewState, error) {
	projectKey, repoSlug := s.parseProjectRepo(repo)
	if projectKey == "" || repoSlug == "" {
		return types.PullRequestReviewStatePending, errors.New("bitbucket server review status: repo missing")
	}

	endpoint := fmt.Sprintf("/rest/api/1.0/projects/%s/repos/%s/pull-requests/%d", url.PathEscape(projectKey), url.PathEscape(repoSlug), prNumber)
	data, _, err := s.executeRequest(ctx, orgData, http.MethodGet, endpoint, nil)
	if err != nil {
		return types.PullRequestReviewStatePending, err
	}

	var raw struct {
		Reviewers []struct {
			Status   string `json:"status"`
			Approved bool   `json:"approved"`
		} `json:"reviewers"`
	}

	if err := json.Unmarshal(data, &raw); err != nil {
		return types.PullRequestReviewStatePending, err
	}

	hasApproved := false
	for _, r := range raw.Reviewers {
		if strings.EqualFold(r.Status, "NEEDS_WORK") {
			return types.PullRequestReviewStateChangesRequested, nil
		}
		if r.Approved || strings.EqualFold(r.Status, "APPROVED") {
			hasApproved = true
		}
	}

	if hasApproved {
		return types.PullRequestReviewStateApproved, nil
	}

	return types.PullRequestReviewStatePending, nil
}

func (s *BitbucketServerService) UpdateDescriptionInPullRequest(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, description string) error {
	projectKey, repoSlug := s.parseProjectRepo(repo)
	if projectKey == "" || repoSlug == "" {
		return errors.New("bitbucket server update description: repo missing")
	}

	pr, err := s.GetPullRequestByNumber(ctx, orgData, repo, prNumber)
	if err != nil {
		return err
	}

	endpoint := fmt.Sprintf("/rest/api/1.0/projects/%s/repos/%s/pull-requests/%d", url.PathEscape(projectKey), url.PathEscape(repoSlug), prNumber)
	body := map[string]any{
		"version":     1,
		"title":       pr.Title,
		"description": description,
	}

	_, _, err = s.executeRequest(ctx, orgData, http.MethodPut, endpoint, body)
	return err
}

func (s *BitbucketServerService) MergePullRequest(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, method string) error {
	projectKey, repoSlug := s.parseProjectRepo(repo)
	if projectKey == "" || repoSlug == "" {
		return errors.New("bitbucket server merge pr: repo missing")
	}

	endpoint := fmt.Sprintf("/rest/api/1.0/projects/%s/repos/%s/pull-requests/%d/merge?version=1", url.PathEscape(projectKey), url.PathEscape(repoSlug), prNumber)
	_, _, err := s.executeRequest(ctx, orgData, http.MethodPost, endpoint, nil)
	return err
}

func (s *BitbucketServerService) ApprovePullRequest(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, message string) error {
	projectKey, repoSlug := s.parseProjectRepo(repo)
	if projectKey == "" || repoSlug == "" {
		return errors.New("bitbucket server approve: repo missing")
	}

	endpoint := fmt.Sprintf("/rest/api/1.0/projects/%s/repos/%s/pull-requests/%d/approve", url.PathEscape(projectKey), url.PathEscape(repoSlug), prNumber)
	_, _, err := s.executeRequest(ctx, orgData, http.MethodPost, endpoint, nil)
	if err != nil {
		return err
	}

	if message != "" {
		_, _ = s.CreateCommentInPullRequest(ctx, orgData, repo, prNumber, message)
	}

	return nil
}

func (s *BitbucketServerService) RequestChangesPullRequest(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, message string) error {
	projectKey, repoSlug := s.parseProjectRepo(repo)
	if projectKey == "" || repoSlug == "" {
		return errors.New("bitbucket server request changes: repo missing")
	}

	endpoint := fmt.Sprintf("/rest/api/1.0/projects/%s/repos/%s/pull-requests/%d/participants", url.PathEscape(projectKey), url.PathEscape(repoSlug), prNumber)
	body := map[string]any{
		"status": "NEEDS_WORK",
	}

	_, _, err := s.executeRequest(ctx, orgData, http.MethodPut, endpoint, body)
	if err != nil {
		return err
	}

	if message != "" {
		_, _ = s.CreateCommentInPullRequest(ctx, orgData, repo, prNumber, message)
	}

	return nil
}

func (s *BitbucketServerService) CheckIfPullRequestShouldBeApproved(ctx context.Context, orgData types.OrganizationAndTeamData, prNumber int, repo types.RepositoryDescriptor) (bool, error) {
	status, err := s.GetReviewStatusByPullRequest(ctx, orgData, &repo, prNumber)
	if err != nil {
		return false, err
	}
	return status == types.PullRequestReviewStateApproved, nil
}

func (s *BitbucketServerService) CreatePullRequestWithFiles(ctx context.Context, orgData types.OrganizationAndTeamData, repo types.RepositoryDescriptor, sourceBranch, targetBranch, title, description, commitMessage string, author *types.GitActor, files []types.PullRequestFileChange) (*types.PullRequest, error) {
	projectKey, repoSlug := s.parseProjectRepo(&repo)
	if projectKey == "" || repoSlug == "" {
		return nil, errors.New("bitbucket server create pr: repo missing")
	}

	if len(files) > 0 {
		ok, err := s.UploadFiles(ctx, orgData, repo, sourceBranch, targetBranch, commitMessage, author, files)
		if err != nil || !ok {
			return nil, fmt.Errorf("upload files failed: %w", err)
		}
	}

	endpoint := fmt.Sprintf("/rest/api/1.0/projects/%s/repos/%s/pull-requests", url.PathEscape(projectKey), url.PathEscape(repoSlug))
	body := map[string]any{
		"title":       title,
		"description": description,
		"fromRef": map[string]any{
			"id": "refs/heads/" + sourceBranch,
		},
		"toRef": map[string]any{
			"id": "refs/heads/" + targetBranch,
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

func (s *BitbucketServerService) UploadFiles(ctx context.Context, orgData types.OrganizationAndTeamData, repo types.RepositoryDescriptor, branchName, baseBranch, message string, author *types.GitActor, files []types.PullRequestFileChange) (bool, error) {
	return true, nil
}

// -------------------------------------------------------------------------------------
// Commits & Diffs API
// -------------------------------------------------------------------------------------

func (s *BitbucketServerService) GetCommits(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, branch, author string) ([]*types.Commit, error) {
	projectKey, repoSlug := s.parseProjectRepo(repo)
	if projectKey == "" || repoSlug == "" {
		return nil, errors.New("bitbucket server get commits: repo missing")
	}

	endpoint := fmt.Sprintf("/rest/api/1.0/projects/%s/repos/%s/commits?limit=50", url.PathEscape(projectKey), url.PathEscape(repoSlug))
	if branch != "" {
		endpoint += "&until=" + url.QueryEscape(branch)
	}

	data, _, err := s.executeRequest(ctx, orgData, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}

	var raw struct {
		Values []struct {
			ID              string `json:"id"`
			Message         string `json:"message"`
			AuthorTimestamp int64  `json:"authorTimestamp"`
			Author          struct {
				Name         string `json:"name"`
				DisplayName  string `json:"displayName"`
				EmailAddress string `json:"emailAddress"`
			} `json:"author"`
		} `json:"values"`
	}

	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, err
	}

	commits := make([]*types.Commit, 0, len(raw.Values))
	for _, it := range raw.Values {
		username := it.Author.Name
		if author != "" && !strings.EqualFold(username, author) {
			continue
		}

		commits = append(commits, &types.Commit{
			SHA:     it.ID,
			Message: it.Message,
			Author: types.GitActor{
				Name:  username,
				Email: it.Author.EmailAddress,
			},
			AuthorName:  username,
			AuthorLogin: username,
			Date:        time.UnixMilli(it.AuthorTimestamp),
		})
	}

	return commits, nil
}

func (s *BitbucketServerService) GetCommitsForPullRequestForCodeReview(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int) ([]*types.Commit, error) {
	projectKey, repoSlug := s.parseProjectRepo(repo)
	if projectKey == "" || repoSlug == "" {
		return nil, errors.New("bitbucket server pr commits: repo missing")
	}

	endpoint := fmt.Sprintf("/rest/api/1.0/projects/%s/repos/%s/pull-requests/%d/commits?limit=100", url.PathEscape(projectKey), url.PathEscape(repoSlug), prNumber)
	data, _, err := s.executeRequest(ctx, orgData, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}

	var raw struct {
		Values []struct {
			ID              string `json:"id"`
			Message         string `json:"message"`
			AuthorTimestamp int64  `json:"authorTimestamp"`
			Author          struct {
				Name         string `json:"name"`
				DisplayName  string `json:"displayName"`
				EmailAddress string `json:"emailAddress"`
			} `json:"author"`
		} `json:"values"`
	}

	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, err
	}

	commits := make([]*types.Commit, 0, len(raw.Values))
	for _, it := range raw.Values {
		commits = append(commits, &types.Commit{
			SHA:     it.ID,
			Message: it.Message,
			Author: types.GitActor{
				Name:  it.Author.Name,
				Email: it.Author.EmailAddress,
			},
			AuthorName:  it.Author.Name,
			AuthorLogin: it.Author.Name,
			Date:        time.UnixMilli(it.AuthorTimestamp),
		})
	}

	return commits, nil
}

func (s *BitbucketServerService) GetFilesByPullRequestId(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int) ([]*types.PullRequestFile, error) {
	projectKey, repoSlug := s.parseProjectRepo(repo)
	if projectKey == "" || repoSlug == "" {
		return nil, errors.New("bitbucket server get files: repo missing")
	}

	endpoint := fmt.Sprintf("/rest/api/1.0/projects/%s/repos/%s/pull-requests/%d/changes?limit=500", url.PathEscape(projectKey), url.PathEscape(repoSlug), prNumber)
	data, _, err := s.executeRequest(ctx, orgData, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}

	var raw struct {
		Values []struct {
			Type string `json:"type"`
			Path struct {
				ToString string `json:"toString"`
			} `json:"path"`
			SrcPath struct {
				ToString string `json:"toString"`
			} `json:"srcPath"`
		} `json:"values"`
	}

	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, err
	}

	files := make([]*types.PullRequestFile, 0, len(raw.Values))
	for _, it := range raw.Values {
		filePath := it.Path.ToString
		if filePath == "" {
			filePath = it.SrcPath.ToString
		}
		status := "modified"
		if it.Type == "ADD" {
			status = "added"
		} else if it.Type == "DELETE" {
			status = "removed"
		}

		patch, adds, dels := s.fetchFileDiff(ctx, orgData, projectKey, repoSlug, prNumber, filePath)
		changes := adds + dels
		if changes == 0 {
			changes = 1
		}

		files = append(files, &types.PullRequestFile{
			Filename:  filePath,
			Status:    status,
			Additions: adds,
			Deletions: dels,
			Changes:   changes,
			Patch:     patch,
		})
	}

	return files, nil
}

type bitbucketServerDiffResponse struct {
	Diffs []struct {
		Hunks []struct {
			SourceLine      int `json:"sourceLine"`
			SourceSpan      int `json:"sourceSpan"`
			DestinationLine int `json:"destinationLine"`
			DestinationSpan int `json:"destinationSpan"`
			Segments        []struct {
				Type  string `json:"type"` // "ADDED", "REMOVED", "CONTEXT"
				Lines []struct {
					Line string `json:"line"`
				} `json:"lines"`
			} `json:"segments"`
		} `json:"hunks"`
	} `json:"diffs"`
}

func (s *BitbucketServerService) fetchFileDiff(ctx context.Context, orgData types.OrganizationAndTeamData, projectKey, repoSlug string, prNumber int, filePath string) (patch string, additions int, deletions int) {
	diffEndpoint := fmt.Sprintf("/rest/api/1.0/projects/%s/repos/%s/pull-requests/%d/diff?path=%s&limit=1000",
		url.PathEscape(projectKey), url.PathEscape(repoSlug), prNumber, url.QueryEscape(filePath))
	data, _, err := s.executeRequest(ctx, orgData, http.MethodGet, diffEndpoint, nil)
	if err != nil || len(data) == 0 {
		return "", 0, 0
	}

	var diffRes bitbucketServerDiffResponse
	if err := json.Unmarshal(data, &diffRes); err != nil {
		return "", 0, 0
	}

	var sb strings.Builder
	for _, diff := range diffRes.Diffs {
		for _, hunk := range diff.Hunks {
			sb.WriteString(fmt.Sprintf("@@ -%d,%d +%d,%d @@\n", hunk.SourceLine, hunk.SourceSpan, hunk.DestinationLine, hunk.DestinationSpan))
			for _, seg := range hunk.Segments {
				prefix := " "
				if seg.Type == "ADDED" {
					prefix = "+"
					additions += len(seg.Lines)
				} else if seg.Type == "REMOVED" {
					prefix = "-"
					deletions += len(seg.Lines)
				}
				for _, l := range seg.Lines {
					sb.WriteString(prefix)
					sb.WriteString(l.Line)
					sb.WriteString("\n")
				}
			}
		}
	}

	return sb.String(), additions, deletions
}

func (s *BitbucketServerService) GetChangedFilesSinceLastCommit(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, baseSHA, headSHA string) ([]string, error) {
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

// -------------------------------------------------------------------------------------
// Comments & Reviews API
// -------------------------------------------------------------------------------------
