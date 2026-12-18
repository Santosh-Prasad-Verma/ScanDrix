package gitlab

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
	"sync"
	"time"
)

// -------------------------------------------------------------------------------------
// Pull Requests (Merge Requests)
// -------------------------------------------------------------------------------------

func (s *GitLabService) GetPullRequests(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, state, author, branch string) ([]*types.PullRequest, error) {
	projectID := s.encodeProjectID(repo)
	if projectID == "" {
		return nil, errors.New("missing repository ID for GetPullRequests")
	}

	q := url.Values{}
	q.Set("per_page", "50")
	if state != "" {
		switch strings.ToLower(state) {
		case "open", "opened":
			q.Set("state", "opened")
		case "closed":
			q.Set("state", "closed")
		case "merged":
			q.Set("state", "merged")
		case "all":
			q.Set("state", "all")
		default:
			q.Set("state", state)
		}
	}
	if branch != "" {
		q.Set("source_branch", branch)
	}

	apiPath := fmt.Sprintf("/projects/%s/merge_requests?%s", projectID, q.Encode())
	resp, body, err := s.doRequest(ctx, orgData, http.MethodGet, apiPath, nil)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gitlab GetPullRequests failed status %d: %s", resp.StatusCode, string(body))
	}

	var mrs []struct {
		ID             int    `json:"id"`
		IID            int    `json:"iid"`
		ProjectID      int    `json:"project_id"`
		Title          string `json:"title"`
		Description    string `json:"description"`
		State          string `json:"state"`
		CreatedAt      string `json:"created_at"`
		UpdatedAt      string `json:"updated_at"`
		MergedAt       string `json:"merged_at"`
		ClosedAt       string `json:"closed_at"`
		TargetBranch   string `json:"target_branch"`
		SourceBranch   string `json:"source_branch"`
		SHA            string `json:"sha"`
		WebURL         string `json:"web_url"`
		Draft          bool   `json:"draft"`
		WorkInProgress bool   `json:"work_in_progress"`
		DiffRefs       struct {
			BaseSHA  string `json:"base_sha"`
			HeadSHA  string `json:"head_sha"`
			StartSHA string `json:"start_sha"`
		} `json:"diff_refs"`
		Author struct {
			ID        int    `json:"id"`
			Username  string `json:"username"`
			Name      string `json:"name"`
			AvatarURL string `json:"avatar_url"`
		} `json:"author"`
	}

	if err := json.Unmarshal(body, &mrs); err != nil {
		return nil, fmt.Errorf("failed to decode gitlab merge requests: %w", err)
	}

	prs := make([]*types.PullRequest, 0, len(mrs))
	for _, mr := range mrs {
		if author != "" && !strings.EqualFold(mr.Author.Username, author) {
			continue
		}

		headSHA := mr.DiffRefs.HeadSHA
		if headSHA == "" {
			headSHA = mr.SHA
		}

		isDraft := mr.Draft || mr.WorkInProgress ||
			strings.HasPrefix(strings.ToLower(mr.Title), "draft:") ||
			strings.HasPrefix(strings.ToLower(mr.Title), "wip:")

		prs = append(prs, &types.PullRequest{
			ID:             strconv.Itoa(mr.ID),
			Number:         mr.IID,
			PullNumber:     mr.IID,
			Title:          mr.Title,
			Body:           mr.Description,
			Description:    mr.Description,
			Message:        mr.Title,
			State:          mr.State,
			CreatedAt:      mr.CreatedAt,
			UpdatedAt:      mr.UpdatedAt,
			MergedAt:       mr.MergedAt,
			ClosedAt:       mr.ClosedAt,
			SourceBranch:   mr.SourceBranch,
			TargetBranch:   mr.TargetBranch,
			SourceRefName:  mr.SourceBranch,
			TargetRefName:  mr.TargetBranch,
			HeadSHA:        headSHA,
			BaseSHA:        mr.DiffRefs.BaseSHA,
			PRURL:          mr.WebURL,
			URL:            mr.WebURL,
			OrganizationID: orgData.OrganizationID,
			RepositoryID:   strconv.Itoa(mr.ProjectID),
			IsDraft:        isDraft,
			User: types.PullRequestUser{
				ID:        strconv.Itoa(mr.Author.ID),
				Login:     mr.Author.Username,
				Username:  mr.Author.Username,
				Name:      mr.Author.Name,
				AvatarURL: mr.Author.AvatarURL,
			},
			Head: types.PullRequestBranchReference{
				Ref: mr.SourceBranch,
				SHA: headSHA,
				Repo: types.PullRequestRepoReference{
					ID: strconv.Itoa(mr.ProjectID),
				},
			},
			Base: types.PullRequestBranchReference{
				Ref: mr.TargetBranch,
				SHA: mr.DiffRefs.BaseSHA,
				Repo: types.PullRequestRepoReference{
					ID: strconv.Itoa(mr.ProjectID),
				},
			},
		})
	}

	return prs, nil
}

func (s *GitLabService) GetPullRequest(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int) (*types.PullRequest, error) {
	projectID := s.encodeProjectID(repo)
	if projectID == "" {
		return nil, errors.New("missing repository ID for GetPullRequest")
	}

	apiPath := fmt.Sprintf("/projects/%s/merge_requests/%d", projectID, prNumber)
	resp, body, err := s.doRequest(ctx, orgData, http.MethodGet, apiPath, nil)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gitlab GetPullRequest failed status %d: %s", resp.StatusCode, string(body))
	}

	var mr struct {
		ID             int    `json:"id"`
		IID            int    `json:"iid"`
		ProjectID      int    `json:"project_id"`
		Title          string `json:"title"`
		Description    string `json:"description"`
		State          string `json:"state"`
		CreatedAt      string `json:"created_at"`
		UpdatedAt      string `json:"updated_at"`
		MergedAt       string `json:"merged_at"`
		ClosedAt       string `json:"closed_at"`
		TargetBranch   string `json:"target_branch"`
		SourceBranch   string `json:"source_branch"`
		SHA            string `json:"sha"`
		WebURL         string `json:"web_url"`
		Draft          bool   `json:"draft"`
		WorkInProgress bool   `json:"work_in_progress"`
		DiffRefs       struct {
			BaseSHA  string `json:"base_sha"`
			HeadSHA  string `json:"head_sha"`
			StartSHA string `json:"start_sha"`
		} `json:"diff_refs"`
		Author struct {
			ID        int    `json:"id"`
			Username  string `json:"username"`
			Name      string `json:"name"`
			AvatarURL string `json:"avatar_url"`
		} `json:"author"`
	}

	if err := json.Unmarshal(body, &mr); err != nil {
		return nil, fmt.Errorf("failed to decode gitlab merge request: %w", err)
	}

	headSHA := mr.DiffRefs.HeadSHA
	if headSHA == "" {
		headSHA = mr.SHA
	}

	isDraft := mr.Draft || mr.WorkInProgress ||
		strings.HasPrefix(strings.ToLower(mr.Title), "draft:") ||
		strings.HasPrefix(strings.ToLower(mr.Title), "wip:")

	return &types.PullRequest{
		ID:             strconv.Itoa(mr.ID),
		Number:         mr.IID,
		PullNumber:     mr.IID,
		Title:          mr.Title,
		Body:           mr.Description,
		Description:    mr.Description,
		Message:        mr.Title,
		State:          mr.State,
		CreatedAt:      mr.CreatedAt,
		UpdatedAt:      mr.UpdatedAt,
		MergedAt:       mr.MergedAt,
		ClosedAt:       mr.ClosedAt,
		SourceBranch:   mr.SourceBranch,
		TargetBranch:   mr.TargetBranch,
		SourceRefName:  mr.SourceBranch,
		TargetRefName:  mr.TargetBranch,
		HeadSHA:        headSHA,
		BaseSHA:        mr.DiffRefs.BaseSHA,
		PRURL:          mr.WebURL,
		URL:            mr.WebURL,
		OrganizationID: orgData.OrganizationID,
		RepositoryID:   strconv.Itoa(mr.ProjectID),
		IsDraft:        isDraft,
		User: types.PullRequestUser{
			ID:        strconv.Itoa(mr.Author.ID),
			Login:     mr.Author.Username,
			Username:  mr.Author.Username,
			Name:      mr.Author.Name,
			AvatarURL: mr.Author.AvatarURL,
		},
		Head: types.PullRequestBranchReference{
			Ref: mr.SourceBranch,
			SHA: headSHA,
			Repo: types.PullRequestRepoReference{
				ID: strconv.Itoa(mr.ProjectID),
			},
		},
		Base: types.PullRequestBranchReference{
			Ref: mr.TargetBranch,
			SHA: mr.DiffRefs.BaseSHA,
			Repo: types.PullRequestRepoReference{
				ID: strconv.Itoa(mr.ProjectID),
			},
		},
	}, nil
}

func (s *GitLabService) GetPullRequestByNumber(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int) (*types.PullRequest, error) {
	return s.GetPullRequest(ctx, orgData, repo, prNumber)
}

func (s *GitLabService) GetPullRequestsByRepository(ctx context.Context, orgData types.OrganizationAndTeamData, repo types.RepositoryDescriptor) ([]*types.PullRequest, error) {
	return s.GetPullRequests(ctx, orgData, &repo, "opened", "", "")
}

func (s *GitLabService) GetPullRequestsWithFiles(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor) ([]*types.PullRequestWithFiles, error) {
	prs, err := s.GetPullRequests(ctx, orgData, repo, "opened", "", "")
	if err != nil {
		return nil, err
	}

	result := make([]*types.PullRequestWithFiles, len(prs))
	for i, pr := range prs {
		files, err := s.GetFilesByPullRequestId(ctx, orgData, repo, pr.Number)
		if err != nil {
			files = []*types.PullRequestFile{}
		}
		result[i] = &types.PullRequestWithFiles{
			PullRequest: *pr,
			Files:       files,
		}
	}

	return result, nil
}

func (s *GitLabService) GetPullRequestsForRTTM(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor) ([]*types.PullRequestCodeReviewTime, error) {
	prs, err := s.GetPullRequests(ctx, orgData, repo, "merged", "", "")
	if err != nil {
		return nil, err
	}

	rttm := make([]*types.PullRequestCodeReviewTime, 0, len(prs))
	for _, pr := range prs {
		if pr.CreatedAt != "" && pr.MergedAt != "" {
			cTime, err1 := time.Parse(time.RFC3339, pr.CreatedAt)
			mTime, err2 := time.Parse(time.RFC3339, pr.MergedAt)
			if err1 == nil && err2 == nil {
				durationSeconds := mTime.Sub(cTime).Seconds()
				rttm = append(rttm, &types.PullRequestCodeReviewTime{
					PRNumber:       pr.Number,
					ReviewDuration: durationSeconds,
					CreatedAt:      cTime,
					MergedAt:       &mTime,
					Author:         pr.User.Username,
				})
			}
		}
	}

	return rttm, nil
}

func (s *GitLabService) IsDraftPullRequest(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int) (bool, error) {
	pr, err := s.GetPullRequest(ctx, orgData, repo, prNumber)
	if err != nil {
		return false, err
	}
	if pr == nil {
		return false, nil
	}
	return pr.IsDraft, nil
}

// -------------------------------------------------------------------------------------
// Branch Management & Pull Request Creation with Files
// -------------------------------------------------------------------------------------

func (s *GitLabService) CreatePullRequestWithFiles(ctx context.Context, orgData types.OrganizationAndTeamData, repo types.RepositoryDescriptor, sourceBranch, targetBranch, title, description, commitMessage string, author *types.GitActor, files []types.PullRequestFileChange) (*types.PullRequest, error) {
	projectID := s.encodeProjectID(&repo)
	if projectID == "" {
		return nil, errors.New("missing repository ID for CreatePullRequestWithFiles")
	}

	// 1. Ensure source branch exists or create it from targetBranch
	branchAPI := fmt.Sprintf("/projects/%s/repository/branches/%s", projectID, url.PathEscape(sourceBranch))
	resp, _, err := s.doRequest(ctx, orgData, http.MethodGet, branchAPI, nil)
	if err == nil && resp.StatusCode == http.StatusNotFound {
		// Create source branch
		createBranchPayload := map[string]string{
			"branch": sourceBranch,
			"ref":    targetBranch,
		}
		createBranchAPI := fmt.Sprintf("/projects/%s/repository/branches", projectID)
		bResp, bBody, bErr := s.doRequest(ctx, orgData, http.MethodPost, createBranchAPI, createBranchPayload)
		if bErr != nil {
			return nil, fmt.Errorf("failed to create gitlab source branch %s: %w", sourceBranch, bErr)
		}
		if bResp.StatusCode != http.StatusCreated && bResp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("failed to create branch %s status %d: %s", sourceBranch, bResp.StatusCode, string(bBody))
		}
	}

	// 2. Commit files to sourceBranch
	if len(files) > 0 {
		ok, err := s.UploadFiles(ctx, orgData, repo, sourceBranch, targetBranch, commitMessage, author, files)
		if err != nil || !ok {
			return nil, fmt.Errorf("failed to commit files to branch %s: %w", sourceBranch, err)
		}
	}

	// 3. Create Merge Request
	mrPayload := map[string]any{
		"source_branch": sourceBranch,
		"target_branch": targetBranch,
		"title":         title,
		"description":   description,
	}
	createMRAPI := fmt.Sprintf("/projects/%s/merge_requests", projectID)
	mrResp, mrBody, mrErr := s.doRequest(ctx, orgData, http.MethodPost, createMRAPI, mrPayload)
	if mrErr != nil {
		return nil, fmt.Errorf("failed to create gitlab merge request: %w", mrErr)
	}
	if mrResp.StatusCode != http.StatusCreated && mrResp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("failed to create merge request status %d: %s", mrResp.StatusCode, string(mrBody))
	}

	var createdMR struct {
		IID int `json:"iid"`
	}
	if err := json.Unmarshal(mrBody, &createdMR); err != nil {
		return nil, fmt.Errorf("failed to parse created MR response: %w", err)
	}

	return s.GetPullRequest(ctx, orgData, &repo, createdMR.IID)
}

func (s *GitLabService) UploadFiles(ctx context.Context, orgData types.OrganizationAndTeamData, repo types.RepositoryDescriptor, branchName, baseBranch, message string, author *types.GitActor, files []types.PullRequestFileChange) (bool, error) {
	projectID := s.encodeProjectID(&repo)
	if projectID == "" {
		return false, errors.New("missing repository ID for UploadFiles")
	}

	actions := make([]map[string]any, 0, len(files))
	for _, f := range files {
		action := "create"
		if strings.EqualFold(f.Operation, "delete") {
			action = "delete"
		} else {
			// Check if file exists to choose create vs update
			filePathAPI := fmt.Sprintf("/projects/%s/repository/files/%s?ref=%s", projectID, url.PathEscape(f.Path), url.QueryEscape(branchName))
			checkResp, _, _ := s.doRequest(ctx, orgData, http.MethodHead, filePathAPI, nil)
			if checkResp != nil && checkResp.StatusCode == http.StatusOK {
				action = "update"
			}
		}

		item := map[string]any{
			"action":    action,
			"file_path": f.Path,
		}
		if action != "delete" {
			item["content"] = f.Content
		}
		actions = append(actions, item)
	}

	commitPayload := map[string]any{
		"branch":         branchName,
		"commit_message": message,
		"actions":        actions,
	}
	if author != nil {
		if author.Name != "" {
			commitPayload["author_name"] = author.Name
		}
		if author.Email != "" {
			commitPayload["author_email"] = author.Email
		}
	}

	apiPath := fmt.Sprintf("/projects/%s/repository/commits", projectID)
	resp, body, err := s.doRequest(ctx, orgData, http.MethodPost, apiPath, commitPayload)
	if err != nil {
		return false, fmt.Errorf("gitlab commit creation failed: %w", err)
	}
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("gitlab commit creation status %d: %s", resp.StatusCode, string(body))
	}

	return true, nil
}

// -------------------------------------------------------------------------------------
// Diff, Commits & File Contents
// -------------------------------------------------------------------------------------

func (s *GitLabService) GetFilesByPullRequestId(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int) ([]*types.PullRequestFile, error) {
	projectID := s.encodeProjectID(repo)
	if projectID == "" {
		return nil, errors.New("missing repository ID for GetFilesByPullRequestId")
	}

	apiPath := fmt.Sprintf("/projects/%s/merge_requests/%d/diffs?per_page=100", projectID, prNumber)
	resp, body, err := s.doRequest(ctx, orgData, http.MethodGet, apiPath, nil)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gitlab GetFilesByPullRequestId failed status %d: %s", resp.StatusCode, string(body))
	}

	var diffs []struct {
		OldPath     string `json:"old_path"`
		NewPath     string `json:"new_path"`
		AMode       string `json:"a_mode"`
		BMode       string `json:"b_mode"`
		NewFile     bool   `json:"new_file"`
		RenamedFile bool   `json:"renamed_file"`
		DeletedFile bool   `json:"deleted_file"`
		Diff        string `json:"diff"`
	}

	if err := json.Unmarshal(body, &diffs); err != nil {
		return nil, fmt.Errorf("failed to decode gitlab diffs: %w", err)
	}

	files := make([]*types.PullRequestFile, len(diffs))
	for i, d := range diffs {
		status := "modified"
		if d.NewFile {
			status = "added"
		} else if d.DeletedFile {
			status = "deleted"
		} else if d.RenamedFile {
			status = "renamed"
		}

		filename := d.NewPath
		if filename == "" {
			filename = d.OldPath
		}

		adds := 0
		deletes := 0
		if d.Diff != "" {
			lines := strings.Split(d.Diff, "\n")
			for _, line := range lines {
				if strings.HasPrefix(line, "+") && !strings.HasPrefix(line, "+++") {
					adds++
				} else if strings.HasPrefix(line, "-") && !strings.HasPrefix(line, "---") {
					deletes++
				}
			}
		}

		files[i] = &types.PullRequestFile{
			Filename:  filename,
			Status:    status,
			Patch:     d.Diff,
			Additions: adds,
			Deletions: deletes,
			Changes:   adds + deletes,
		}
	}

	return files, nil
}

func (s *GitLabService) GetChangedFilesSinceLastCommit(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, baseSHA, headSHA string) ([]string, error) {
	projectID := s.encodeProjectID(repo)
	if projectID == "" {
		return nil, errors.New("missing repository ID for GetChangedFilesSinceLastCommit")
	}

	apiPath := fmt.Sprintf("/projects/%s/repository/compare?from=%s&to=%s", projectID, url.QueryEscape(baseSHA), url.QueryEscape(headSHA))
	resp, body, err := s.doRequest(ctx, orgData, http.MethodGet, apiPath, nil)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gitlab compare failed status %d: %s", resp.StatusCode, string(body))
	}

	var comparison struct {
		Diffs []struct {
			OldPath string `json:"old_path"`
			NewPath string `json:"new_path"`
		} `json:"diffs"`
	}

	if err := json.Unmarshal(body, &comparison); err != nil {
		return nil, fmt.Errorf("failed to decode gitlab comparison: %w", err)
	}

	paths := make([]string, 0, len(comparison.Diffs))
	for _, d := range comparison.Diffs {
		if d.NewPath != "" {
			paths = append(paths, d.NewPath)
		} else if d.OldPath != "" {
			paths = append(paths, d.OldPath)
		}
	}

	return paths, nil
}

func (s *GitLabService) GetCommits(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, branch, author string) ([]*types.Commit, error) {
	projectID := s.encodeProjectID(repo)
	if projectID == "" {
		return nil, errors.New("missing repository ID for GetCommits")
	}

	q := url.Values{}
	q.Set("per_page", "50")
	if branch != "" {
		q.Set("ref_name", branch)
	}

	apiPath := fmt.Sprintf("/projects/%s/repository/commits?%s", projectID, q.Encode())
	resp, body, err := s.doRequest(ctx, orgData, http.MethodGet, apiPath, nil)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gitlab GetCommits failed status %d: %s", resp.StatusCode, string(body))
	}

	var commitsRaw []struct {
		ID             string `json:"id"`
		ShortID        string `json:"short_id"`
		Title          string `json:"title"`
		Message        string `json:"message"`
		AuthorName     string `json:"author_name"`
		AuthorEmail    string `json:"author_email"`
		AuthoredDate   string `json:"authored_date"`
		CommitterName  string `json:"committer_name"`
		CommitterEmail string `json:"committer_email"`
		CommittedDate  string `json:"committed_date"`
		WebURL         string `json:"web_url"`
	}

	if err := json.Unmarshal(body, &commitsRaw); err != nil {
		return nil, fmt.Errorf("failed to decode gitlab commits: %w", err)
	}

	commits := make([]*types.Commit, 0, len(commitsRaw))
	for _, c := range commitsRaw {
		if author != "" && !strings.EqualFold(c.AuthorName, author) && !strings.EqualFold(c.AuthorEmail, author) {
			continue
		}
		date, _ := time.Parse(time.RFC3339, c.AuthoredDate)
		commits = append(commits, &types.Commit{
			SHA:         c.ID,
			Message:     c.Message,
			AuthorName:  c.AuthorName,
			AuthorEmail: c.AuthorEmail,
			Date:        date,
			URL:         c.WebURL,
		})
	}

	return commits, nil
}

func (s *GitLabService) GetCommitsForPullRequestForCodeReview(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int) ([]*types.Commit, error) {
	projectID := s.encodeProjectID(repo)
	if projectID == "" {
		return nil, errors.New("missing repository ID for GetCommitsForPullRequestForCodeReview")
	}

	apiPath := fmt.Sprintf("/projects/%s/merge_requests/%d/commits?per_page=100", projectID, prNumber)
	resp, body, err := s.doRequest(ctx, orgData, http.MethodGet, apiPath, nil)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gitlab MR commits failed status %d: %s", resp.StatusCode, string(body))
	}

	var commitsRaw []struct {
		ID           string `json:"id"`
		Title        string `json:"title"`
		Message      string `json:"message"`
		AuthorName   string `json:"author_name"`
		AuthorEmail  string `json:"author_email"`
		AuthoredDate string `json:"authored_date"`
		WebURL       string `json:"web_url"`
	}

	if err := json.Unmarshal(body, &commitsRaw); err != nil {
		return nil, fmt.Errorf("failed to decode gitlab MR commits: %w", err)
	}

	commits := make([]*types.Commit, len(commitsRaw))
	for i, c := range commitsRaw {
		date, _ := time.Parse(time.RFC3339, c.AuthoredDate)
		commits[i] = &types.Commit{
			SHA:         c.ID,
			Message:     c.Message,
			AuthorName:  c.AuthorName,
			AuthorEmail: c.AuthorEmail,
			Date:        date,
			URL:         c.WebURL,
		}
	}

	return commits, nil
}

func (s *GitLabService) GetRepositoryContentFile(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, filePath, ref string) (*types.RepositoryFile, error) {
	projectID := s.encodeProjectID(repo)
	if projectID == "" {
		return nil, errors.New("missing repository ID for GetRepositoryContentFile")
	}

	if ref == "" {
		ref = "main"
	}

	encodedPath := url.PathEscape(filePath)
	apiPath := fmt.Sprintf("/projects/%s/repository/files/%s/raw?ref=%s", projectID, encodedPath, url.QueryEscape(ref))
	resp, body, err := s.doRequest(ctx, orgData, http.MethodGet, apiPath, nil)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gitlab GetRepositoryContentFile failed status %d: %s", resp.StatusCode, string(body))
	}

	return &types.RepositoryFile{
		Path:    filePath,
		Content: string(body),
		SHA:     ref,
		Size:    int64(len(body)),
	}, nil
}

func (s *GitLabService) GetRepositoryContentBatch(ctx context.Context, orgData types.OrganizationAndTeamData, repo types.RepositoryDescriptor, files []string, ref string) (map[string]*types.RepositoryFile, error) {
	result := make(map[string]*types.RepositoryFile)
	var mu sync.Mutex
	var wg sync.WaitGroup
	semaphore := make(chan struct{}, 8) // Concurrency limit

	for _, f := range files {
		wg.Add(1)
		go func(path string) {
			defer wg.Done()
			semaphore <- struct{}{}
			defer func() { <-semaphore }()

			content, err := s.GetRepositoryContentFile(ctx, orgData, &repo, path, ref)
			if err == nil && content != nil {
				mu.Lock()
				result[path] = content
				mu.Unlock()
			}
		}(f)
	}

	wg.Wait()
	return result, nil
}

func (s *GitLabService) GetRepositoryTree(ctx context.Context, orgData types.OrganizationAndTeamData, repositoryID string) ([]*types.TreeItem, error) {
	encodedID := url.PathEscape(repositoryID)
	apiPath := fmt.Sprintf("/projects/%s/repository/tree?recursive=true&per_page=100", encodedID)

	resp, body, err := s.doRequest(ctx, orgData, http.MethodGet, apiPath, nil)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gitlab GetRepositoryTree failed status %d: %s", resp.StatusCode, string(body))
	}

	var items []struct {
		ID   string `json:"id"`
		Name string `json:"name"`
		Type string `json:"type"`
		Path string `json:"path"`
		Mode string `json:"mode"`
	}

	if err := json.Unmarshal(body, &items); err != nil {
		return nil, fmt.Errorf("failed to decode gitlab tree items: %w", err)
	}

	tree := make([]*types.TreeItem, len(items))
	for i, item := range items {
		treeType := "file"
		if item.Type == "tree" {
			treeType = "directory"
		}
		tree[i] = &types.TreeItem{
			Path: item.Path,
			Mode: item.Mode,
			Type: treeType,
			SHA:  item.ID,
		}
	}

	return tree, nil
}

func (s *GitLabService) GetRepositoryTreeByDirectory(ctx context.Context, orgData types.OrganizationAndTeamData, repositoryID, directoryPath string) ([]*types.TreeItem, error) {
	encodedID := url.PathEscape(repositoryID)
	q := url.Values{}
	q.Set("recursive", "false")
	q.Set("per_page", "100")
	if directoryPath != "" {
		q.Set("path", directoryPath)
	}

	apiPath := fmt.Sprintf("/projects/%s/repository/tree?%s", encodedID, q.Encode())
	resp, body, err := s.doRequest(ctx, orgData, http.MethodGet, apiPath, nil)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gitlab GetRepositoryTreeByDirectory failed status %d: %s", resp.StatusCode, string(body))
	}

	var items []struct {
		ID   string `json:"id"`
		Name string `json:"name"`
		Type string `json:"type"`
		Path string `json:"path"`
		Mode string `json:"mode"`
	}

	if err := json.Unmarshal(body, &items); err != nil {
		return nil, fmt.Errorf("failed to decode gitlab directory items: %w", err)
	}

	tree := make([]*types.TreeItem, len(items))
	for i, item := range items {
		treeType := "file"
		if item.Type == "tree" {
			treeType = "directory"
		}
		tree[i] = &types.TreeItem{
			Path: item.Path,
			Mode: item.Mode,
			Type: treeType,
			SHA:  item.ID,
		}
	}

	return tree, nil
}

func (s *GitLabService) GetRepositoryAllFiles(ctx context.Context, orgData types.OrganizationAndTeamData, repo types.RepositoryDescriptor, branch string, filePatterns, excludePatterns []string, maxFiles int) ([]*types.RepositoryFile, error) {
	tree, err := s.GetRepositoryTree(ctx, orgData, repo.ID)
	if err != nil {
		return nil, err
	}

	if maxFiles <= 0 {
		maxFiles = 100
	}

	var matchedPaths []string
	for _, item := range tree {
		if item.Type == "directory" {
			continue
		}
		if len(excludePatterns) > 0 {
			excluded := false
			for _, pat := range excludePatterns {
				if strings.Contains(item.Path, pat) {
					excluded = true
					break
				}
			}
			if excluded {
				continue
			}
		}
		if len(filePatterns) > 0 {
			matched := false
			for _, pat := range filePatterns {
				if strings.HasSuffix(item.Path, pat) || strings.Contains(item.Path, pat) {
					matched = true
					break
				}
			}
			if !matched {
				continue
			}
		}

		matchedPaths = append(matchedPaths, item.Path)
		if len(matchedPaths) >= maxFiles {
			break
		}
	}

	filesMap, err := s.GetRepositoryContentBatch(ctx, orgData, repo, matchedPaths, branch)
	if err != nil {
		return nil, err
	}

	result := make([]*types.RepositoryFile, 0, len(filesMap))
	for _, f := range filesMap {
		result = append(result, f)
	}

	return result, nil
}

func (s *GitLabService) GetLanguageRepository(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor) (map[string]int, error) {
	projectID := s.encodeProjectID(repo)
	if projectID == "" {
		return nil, errors.New("missing repository ID for GetLanguageRepository")
	}

	apiPath := fmt.Sprintf("/projects/%s/languages", projectID)
	resp, body, err := s.doRequest(ctx, orgData, http.MethodGet, apiPath, nil)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gitlab languages failed status %d: %s", resp.StatusCode, string(body))
	}

	var rawLangs map[string]float64
	if err := json.Unmarshal(body, &rawLangs); err != nil {
		return nil, fmt.Errorf("failed to decode gitlab languages: %w", err)
	}

	langs := make(map[string]int, len(rawLangs))
	for lang, pct := range rawLangs {
		langs[lang] = int(pct * 100)
	}

	return langs, nil
}
