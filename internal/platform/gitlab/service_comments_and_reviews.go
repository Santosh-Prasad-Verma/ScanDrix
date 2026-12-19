package gitlab

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/scandrix/backend/internal/platform/domain/types"
	"net/http"
	"strconv"
	"strings"
)

// -------------------------------------------------------------------------------------
// Discussions & Comments (Code Review Inline Comments)
// -------------------------------------------------------------------------------------

func (s *GitLabService) CreateReviewComment(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, comment types.PullRequestReviewComment) (*types.PullRequestReviewComment, error) {
	projectID := s.encodeProjectID(repo)
	if projectID == "" {
		return nil, errors.New("missing repository ID for CreateReviewComment")
	}

	// 1. Fetch versions to acquire diff refs (base_commit_sha, start_commit_sha, head_commit_sha)
	versionsAPI := fmt.Sprintf("/projects/%s/merge_requests/%d/versions", projectID, prNumber)
	_, vBody, vErr := s.doRequest(ctx, orgData, http.MethodGet, versionsAPI, nil)
	if vErr != nil {
		return nil, fmt.Errorf("failed to fetch gitlab MR versions: %w", vErr)
	}

	var versions []struct {
		ID             int    `json:"id"`
		HeadCommitSHA  string `json:"head_commit_sha"`
		BaseCommitSHA  string `json:"base_commit_sha"`
		StartCommitSHA string `json:"start_commit_sha"`
	}
	_ = json.Unmarshal(vBody, &versions)

	var baseSHA, startSHA, headSHA string
	if len(versions) > 0 {
		baseSHA = versions[0].BaseCommitSHA
		startSHA = versions[0].StartCommitSHA
		headSHA = versions[0].HeadCommitSHA
	}
	if headSHA == "" {
		headSHA = comment.CommitID
	}

	newLine := comment.Line
	if comment.StartLine > 0 {
		newLine = comment.StartLine
	}

	position := map[string]any{
		"position_type": "text",
		"base_sha":      baseSHA,
		"start_sha":     startSHA,
		"head_sha":      headSHA,
		"new_path":      comment.Path,
		"new_line":      newLine,
	}
	if comment.StartLine > 0 && comment.Line > comment.StartLine {
		position["old_path"] = comment.Path
		position["old_line"] = comment.StartLine
	}

	discussionPayload := map[string]any{
		"body":     comment.Body,
		"position": position,
	}

	apiPath := fmt.Sprintf("/projects/%s/merge_requests/%d/discussions", projectID, prNumber)
	resp, body, err := s.doRequest(ctx, orgData, http.MethodPost, apiPath, discussionPayload)
	if err != nil {
		return nil, fmt.Errorf("failed to create gitlab discussion: %w", err)
	}

	// If position failed (e.g. line mismatch), fall back to creating a standard MR note
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return s.CreateCommentInPullRequest(ctx, orgData, repo, prNumber, fmt.Sprintf("**[%s:%d]** %s", comment.Path, comment.Line, comment.Body))
	}

	var disc struct {
		ID    string `json:"id"`
		Notes []struct {
			ID        int    `json:"id"`
			Body      string `json:"body"`
			CreatedAt string `json:"created_at"`
			UpdatedAt string `json:"updated_at"`
			Author    struct {
				ID       int    `json:"id"`
				Username string `json:"username"`
			} `json:"author"`
		} `json:"notes"`
	}

	if err := json.Unmarshal(body, &disc); err != nil || len(disc.Notes) == 0 {
		return &types.PullRequestReviewComment{
			Body: comment.Body,
			Path: comment.Path,
			Line: comment.Line,
		}, nil
	}

	firstNote := disc.Notes[0]
	return &types.PullRequestReviewComment{
		ID:        strconv.Itoa(firstNote.ID),
		ThreadID:  disc.ID,
		Body:      firstNote.Body,
		Path:      comment.Path,
		Line:      comment.Line,
		CreatedAt: firstNote.CreatedAt,
		UpdatedAt: firstNote.UpdatedAt,
		Author: &types.PullRequestCommentAuthor{
			Username: firstNote.Author.Username,
			Name:     firstNote.Author.Username,
		},
	}, nil
}

func (s *GitLabService) CreateCommentInPullRequest(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, body string) (*types.PullRequestReviewComment, error) {
	projectID := s.encodeProjectID(repo)
	if projectID == "" {
		return nil, errors.New("missing repository ID for CreateCommentInPullRequest")
	}

	apiPath := fmt.Sprintf("/projects/%s/merge_requests/%d/notes", projectID, prNumber)
	resp, respBody, err := s.doRequest(ctx, orgData, http.MethodPost, apiPath, map[string]string{"body": body})
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gitlab CreateCommentInPullRequest failed status %d: %s", resp.StatusCode, string(respBody))
	}

	var note struct {
		ID        int    `json:"id"`
		Body      string `json:"body"`
		CreatedAt string `json:"created_at"`
		UpdatedAt string `json:"updated_at"`
		Author    struct {
			Username string `json:"username"`
		} `json:"author"`
	}
	if err := json.Unmarshal(respBody, &note); err != nil {
		return nil, fmt.Errorf("failed to decode note response: %w", err)
	}

	return &types.PullRequestReviewComment{
		ID:        strconv.Itoa(note.ID),
		Body:      note.Body,
		CreatedAt: note.CreatedAt,
		UpdatedAt: note.UpdatedAt,
		Author: &types.PullRequestCommentAuthor{
			Username: note.Author.Username,
			Name:     note.Author.Username,
		},
	}, nil
}

func (s *GitLabService) CreateIssueComment(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, body string) (*types.PullRequestReviewComment, error) {
	return s.CreateCommentInPullRequest(ctx, orgData, repo, prNumber, body)
}

func (s *GitLabService) CreateSingleIssueComment(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, body string) (*types.PullRequestReviewComment, error) {
	return s.CreateCommentInPullRequest(ctx, orgData, repo, prNumber, body)
}

func (s *GitLabService) UpdateIssueComment(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, commentID, body string) error {
	projectID := s.encodeProjectID(repo)
	if projectID == "" {
		return errors.New("missing repository ID for UpdateIssueComment")
	}

	// GitLab note update endpoint: PUT /projects/:id/merge_requests/:mr_iid/notes/:note_id
	// Or PUT /projects/:id/notes/:note_id
	apiPath := fmt.Sprintf("/projects/%s/notes/%s", projectID, commentID)
	resp, respBody, err := s.doRequest(ctx, orgData, http.MethodPut, apiPath, map[string]string{"body": body})
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("gitlab UpdateIssueComment failed status %d: %s", resp.StatusCode, string(respBody))
	}

	return nil
}

func (s *GitLabService) MinimizeComment(ctx context.Context, orgData types.OrganizationAndTeamData, commentID, reason string) error {
	// GitLab does not have a native "minimize comment" API like GitHub;
	// We wrap the comment in a collapsible <details> tag with reason.
	wrappedBody := fmt.Sprintf("<details>\n<summary><em>Marked as %s</em></summary>\n\n*(Content minimized)*\n</details>", reason)
	return s.UpdateIssueComment(ctx, orgData, nil, commentID, wrappedBody)
}

func (s *GitLabService) GetPullRequestReviewComment(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, commentID string) (*types.PullRequestReviewComment, error) {
	projectID := s.encodeProjectID(repo)
	if projectID == "" {
		return nil, errors.New("missing repository ID for GetPullRequestReviewComment")
	}

	apiPath := fmt.Sprintf("/projects/%s/notes/%s", projectID, commentID)
	resp, body, err := s.doRequest(ctx, orgData, http.MethodGet, apiPath, nil)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gitlab GetPullRequestReviewComment failed status %d: %s", resp.StatusCode, string(body))
	}

	var note struct {
		ID        int    `json:"id"`
		Body      string `json:"body"`
		CreatedAt string `json:"created_at"`
		UpdatedAt string `json:"updated_at"`
		Author    struct {
			Username string `json:"username"`
		} `json:"author"`
	}

	if err := json.Unmarshal(body, &note); err != nil {
		return nil, fmt.Errorf("failed to decode gitlab note: %w", err)
	}

	return &types.PullRequestReviewComment{
		ID:        strconv.Itoa(note.ID),
		Body:      note.Body,
		CreatedAt: note.CreatedAt,
		UpdatedAt: note.UpdatedAt,
		Author: &types.PullRequestCommentAuthor{
			Username: note.Author.Username,
			Name:     note.Author.Username,
		},
	}, nil
}

func (s *GitLabService) CreateResponseToComment(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, parentCommentID, body string) (*types.PullRequestReviewComment, error) {
	projectID := s.encodeProjectID(repo)
	if projectID == "" {
		return nil, errors.New("missing repository ID for CreateResponseToComment")
	}

	apiPath := fmt.Sprintf("/projects/%s/merge_requests/%d/discussions/%s/notes", projectID, prNumber, parentCommentID)
	resp, respBody, err := s.doRequest(ctx, orgData, http.MethodPost, apiPath, map[string]string{"body": body})
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		// Fall back to top-level note
		return s.CreateCommentInPullRequest(ctx, orgData, repo, prNumber, body)
	}

	var note struct {
		ID        int    `json:"id"`
		Body      string `json:"body"`
		CreatedAt string `json:"created_at"`
		UpdatedAt string `json:"updated_at"`
		Author    struct {
			Username string `json:"username"`
		} `json:"author"`
	}

	if err := json.Unmarshal(respBody, &note); err != nil {
		return nil, fmt.Errorf("failed to decode note response: %w", err)
	}

	return &types.PullRequestReviewComment{
		ID:        strconv.Itoa(note.ID),
		ThreadID:  parentCommentID,
		Body:      note.Body,
		CreatedAt: note.CreatedAt,
		UpdatedAt: note.UpdatedAt,
		Author: &types.PullRequestCommentAuthor{
			Username: note.Author.Username,
			Name:     note.Author.Username,
		},
	}, nil
}

func (s *GitLabService) UpdateResponseToComment(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, parentID, commentID, body string) (*types.PullRequestReviewComment, error) {
	projectID := s.encodeProjectID(repo)
	if projectID == "" {
		return nil, errors.New("missing repository ID for UpdateResponseToComment")
	}

	apiPath := fmt.Sprintf("/projects/%s/merge_requests/%d/discussions/%s/notes/%s", projectID, prNumber, parentID, commentID)
	resp, respBody, err := s.doRequest(ctx, orgData, http.MethodPut, apiPath, map[string]string{"body": body})
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gitlab UpdateResponseToComment failed status %d: %s", resp.StatusCode, string(respBody))
	}

	var note struct {
		ID        int    `json:"id"`
		Body      string `json:"body"`
		CreatedAt string `json:"created_at"`
		UpdatedAt string `json:"updated_at"`
		Author    struct {
			Username string `json:"username"`
		} `json:"author"`
	}

	if err := json.Unmarshal(respBody, &note); err != nil {
		return nil, fmt.Errorf("failed to decode updated note response: %w", err)
	}

	return &types.PullRequestReviewComment{
		ID:        strconv.Itoa(note.ID),
		ThreadID:  parentID,
		Body:      note.Body,
		CreatedAt: note.CreatedAt,
		UpdatedAt: note.UpdatedAt,
		Author: &types.PullRequestCommentAuthor{
			Username: note.Author.Username,
			Name:     note.Author.Username,
		},
	}, nil
}

func (s *GitLabService) MarkReviewCommentAsResolved(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, threadID string) error {
	projectID := s.encodeProjectID(repo)
	if projectID == "" {
		return errors.New("missing repository ID for MarkReviewCommentAsResolved")
	}

	apiPath := fmt.Sprintf("/projects/%s/merge_requests/discussions/%s?resolved=true", projectID, threadID)
	resp, respBody, err := s.doRequest(ctx, orgData, http.MethodPut, apiPath, nil)
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("gitlab MarkReviewCommentAsResolved failed status %d: %s", resp.StatusCode, string(respBody))
	}

	return nil
}

func (s *GitLabService) GetAllCommentsInPullRequest(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int) ([]*types.PullRequestReviewComment, error) {
	projectID := s.encodeProjectID(repo)
	if projectID == "" {
		return nil, errors.New("missing repository ID for GetAllCommentsInPullRequest")
	}

	apiPath := fmt.Sprintf("/projects/%s/merge_requests/%d/notes?per_page=100", projectID, prNumber)
	resp, body, err := s.doRequest(ctx, orgData, http.MethodGet, apiPath, nil)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gitlab GetAllCommentsInPullRequest failed status %d: %s", resp.StatusCode, string(body))
	}

	var notes []struct {
		ID        int    `json:"id"`
		Body      string `json:"body"`
		System    bool   `json:"system"`
		CreatedAt string `json:"created_at"`
		UpdatedAt string `json:"updated_at"`
		Author    struct {
			ID       int    `json:"id"`
			Username string `json:"username"`
		} `json:"author"`
	}

	if err := json.Unmarshal(body, &notes); err != nil {
		return nil, fmt.Errorf("failed to decode gitlab notes: %w", err)
	}

	comments := make([]*types.PullRequestReviewComment, 0, len(notes))
	for _, n := range notes {
		if n.System {
			continue // filter out system audit notes
		}
		comments = append(comments, &types.PullRequestReviewComment{
			ID:        strconv.Itoa(n.ID),
			Body:      n.Body,
			CreatedAt: n.CreatedAt,
			UpdatedAt: n.UpdatedAt,
			Author: &types.PullRequestCommentAuthor{
				Username: n.Author.Username,
				Name:     n.Author.Username,
			},
		})
	}

	return comments, nil
}

func (s *GitLabService) GetPullRequestReviewComments(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int) ([]*types.PullRequestReviewComment, error) {
	projectID := s.encodeProjectID(repo)
	if projectID == "" {
		return nil, errors.New("missing repository ID for GetPullRequestReviewComments")
	}

	apiPath := fmt.Sprintf("/projects/%s/merge_requests/%d/discussions?per_page=100", projectID, prNumber)
	resp, body, err := s.doRequest(ctx, orgData, http.MethodGet, apiPath, nil)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gitlab GetPullRequestReviewComments failed status %d: %s", resp.StatusCode, string(body))
	}

	var discussions []struct {
		ID    string `json:"id"`
		Notes []struct {
			ID        int    `json:"id"`
			Body      string `json:"body"`
			System    bool   `json:"system"`
			CreatedAt string `json:"created_at"`
			UpdatedAt string `json:"updated_at"`
			Position  struct {
				NewPath string `json:"new_path"`
				NewLine int    `json:"new_line"`
			} `json:"position"`
			Author struct {
				Username string `json:"username"`
			} `json:"author"`
		} `json:"notes"`
	}

	if err := json.Unmarshal(body, &discussions); err != nil {
		return nil, fmt.Errorf("failed to decode gitlab discussions: %w", err)
	}

	comments := make([]*types.PullRequestReviewComment, 0)
	for _, d := range discussions {
		for _, n := range d.Notes {
			if n.System {
				continue
			}
			comments = append(comments, &types.PullRequestReviewComment{
				ID:        strconv.Itoa(n.ID),
				ThreadID:  d.ID,
				Body:      n.Body,
				Path:      n.Position.NewPath,
				Line:      n.Position.NewLine,
				CreatedAt: n.CreatedAt,
				UpdatedAt: n.UpdatedAt,
				Author: &types.PullRequestCommentAuthor{
					Username: n.Author.Username,
					Name:     n.Author.Username,
				},
			})
		}
	}

	return comments, nil
}

func (s *GitLabService) GetPullRequestReviewThreads(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int) ([]*types.PullRequestReviewComment, error) {
	return s.GetPullRequestReviewComments(ctx, orgData, repo, prNumber)
}

func (s *GitLabService) UpdateDescriptionInPullRequest(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, description string) error {
	projectID := s.encodeProjectID(repo)
	if projectID == "" {
		return errors.New("missing repository ID for UpdateDescriptionInPullRequest")
	}

	apiPath := fmt.Sprintf("/projects/%s/merge_requests/%d", projectID, prNumber)
	payload := map[string]string{"description": description}
	resp, body, err := s.doRequest(ctx, orgData, http.MethodPut, apiPath, payload)
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("gitlab UpdateDescriptionInPullRequest failed status %d: %s", resp.StatusCode, string(body))
	}

	return nil
}

// -------------------------------------------------------------------------------------
// Approvals & Merge
// -------------------------------------------------------------------------------------

func (s *GitLabService) MergePullRequest(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, method string) error {
	projectID := s.encodeProjectID(repo)
	if projectID == "" {
		return errors.New("missing repository ID for MergePullRequest")
	}

	payload := map[string]any{
		"should_remove_source_branch": true,
	}
	if strings.EqualFold(method, "squash") {
		payload["squash"] = true
	}

	apiPath := fmt.Sprintf("/projects/%s/merge_requests/%d/merge", projectID, prNumber)
	resp, body, err := s.doRequest(ctx, orgData, http.MethodPut, apiPath, payload)
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("gitlab MergePullRequest failed status %d: %s", resp.StatusCode, string(body))
	}

	return nil
}

func (s *GitLabService) ApprovePullRequest(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, message string) error {
	projectID := s.encodeProjectID(repo)
	if projectID == "" {
		return errors.New("missing repository ID for ApprovePullRequest")
	}

	apiPath := fmt.Sprintf("/projects/%s/merge_requests/%d/approve", projectID, prNumber)
	resp, body, err := s.doRequest(ctx, orgData, http.MethodPost, apiPath, nil)
	if err != nil {
		return err
	}
	// 401/409 means already approved, treat as idempotent success
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusUnauthorized && resp.StatusCode != http.StatusConflict {
		return fmt.Errorf("gitlab ApprovePullRequest failed status %d: %s", resp.StatusCode, string(body))
	}

	if message != "" {
		_, _ = s.CreateCommentInPullRequest(ctx, orgData, repo, prNumber, message)
	}

	return nil
}

func (s *GitLabService) RequestChangesPullRequest(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, message string) error {
	projectID := s.encodeProjectID(repo)
	if projectID == "" {
		return errors.New("missing repository ID for RequestChangesPullRequest")
	}

	// In GitLab, unapproving retracts approval.
	apiPath := fmt.Sprintf("/projects/%s/merge_requests/%d/unapprove", projectID, prNumber)
	_, _, _ = s.doRequest(ctx, orgData, http.MethodPost, apiPath, nil)

	if message != "" {
		_, err := s.CreateCommentInPullRequest(ctx, orgData, repo, prNumber, message)
		return err
	}

	return nil
}

func (s *GitLabService) GetReviewStatusByPullRequest(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int) (types.PullRequestReviewState, error) {
	projectID := s.encodeProjectID(repo)
	if projectID == "" {
		return types.PullRequestReviewStateCommented, errors.New("missing repository ID for GetReviewStatusByPullRequest")
	}

	apiPath := fmt.Sprintf("/projects/%s/merge_requests/%d/approval_state", projectID, prNumber)
	resp, body, err := s.doRequest(ctx, orgData, http.MethodGet, apiPath, nil)
	if err != nil {
		return types.PullRequestReviewStateCommented, err
	}
	if resp.StatusCode != http.StatusOK {
		return types.PullRequestReviewStateCommented, nil
	}

	var state struct {
		Rules []struct {
			Approved bool `json:"approved"`
		} `json:"rules"`
	}

	if err := json.Unmarshal(body, &state); err == nil && len(state.Rules) > 0 {
		allApproved := true
		for _, r := range state.Rules {
			if !r.Approved {
				allApproved = false
				break
			}
		}
		if allApproved {
			return types.PullRequestReviewStateApproved, nil
		}
	}

	return types.PullRequestReviewStateCommented, nil
}

func (s *GitLabService) CheckIfPullRequestShouldBeApproved(ctx context.Context, orgData types.OrganizationAndTeamData, prNumber int, repo types.RepositoryDescriptor) (bool, error) {
	status, err := s.GetReviewStatusByPullRequest(ctx, orgData, &repo, prNumber)
	if err != nil {
		return false, err
	}
	return status == types.PullRequestReviewStateApproved, nil
}

func (s *GitLabService) GetListOfValidReviews(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int) ([]string, error) {
	projectID := s.encodeProjectID(repo)
	if projectID == "" {
		return nil, errors.New("missing repository ID for GetListOfValidReviews")
	}

	apiPath := fmt.Sprintf("/projects/%s/merge_requests/%d/approvals", projectID, prNumber)
	resp, body, err := s.doRequest(ctx, orgData, http.MethodGet, apiPath, nil)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gitlab approvals list failed status %d: %s", resp.StatusCode, string(body))
	}

	var approvals struct {
		ApprovedBy []struct {
			User struct {
				Username string `json:"username"`
			} `json:"user"`
		} `json:"approved_by"`
	}

	if err := json.Unmarshal(body, &approvals); err != nil {
		return nil, fmt.Errorf("failed to decode gitlab approvals: %w", err)
	}

	reviewers := make([]string, len(approvals.ApprovedBy))
	for i, a := range approvals.ApprovedBy {
		reviewers[i] = a.User.Username
	}

	return reviewers, nil
}

func (s *GitLabService) GetPullRequestsWithChangesRequested(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor) ([]types.PullRequestsWithChangesRequested, error) {
	// In GitLab CE/EE without approvals, return empty
	return []types.PullRequestsWithChangesRequested{}, nil
}
