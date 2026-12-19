package forgejo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/scandrix/backend/internal/platform/domain/types"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// -------------------------------------------------------------------------------------
// Reviews, Comments, and Discussions
// -------------------------------------------------------------------------------------

func (s *ForgejoService) CreateReviewComment(
	ctx context.Context,
	orgData types.OrganizationAndTeamData,
	repo *types.RepositoryDescriptor,
	prNumber int,
	comment types.PullRequestReviewComment,
) (*types.PullRequestReviewComment, error) {
	baseURL, token := s.extractCredentials(orgData)
	owner, repoName := s.parseOwnerAndRepo(repo)
	if owner == "" || repoName == "" {
		return nil, errors.New("repository descriptor required")
	}

	line := comment.Line
	if line <= 0 && comment.StartLine > 0 {
		line = comment.StartLine
	}
	if line <= 0 {
		line = 1
	}

	body := comment.Body
	if !strings.Contains(body, defaultReviewCommentMarker) {
		body = s.FormatReviewCommentBody(body, "", true, true)
	}

	payload := map[string]any{
		"body":  "",
		"event": "COMMENT",
		"comments": []map[string]any{
			{
				"path":         comment.Path,
				"body":         body,
				"new_position": line,
			},
		},
	}

	endpoint := fmt.Sprintf("/repos/%s/%s/pulls/%d/reviews", owner, repoName, prNumber)
	respBytes, statusCode, err := s.doRequest(ctx, baseURL, token, http.MethodPost, endpoint, payload)
	if err != nil {
		return nil, err
	}
	if statusCode < 200 || statusCode >= 300 {
		return nil, fmt.Errorf("forgejo create review comment failed (status %d): %s", statusCode, string(respBytes))
	}

	var rawReview struct {
		ID       int64 `json:"id"`
		Comments []struct {
			ID        int64     `json:"id"`
			Body      string    `json:"body"`
			Path      string    `json:"path"`
			CreatedAt time.Time `json:"created_at"`
		} `json:"comments"`
	}
	if err := json.Unmarshal(respBytes, &rawReview); err != nil {
		return nil, fmt.Errorf("decode review comment response: %w", err)
	}

	commentID := strconv.FormatInt(rawReview.ID, 10)
	createdAt := time.Now().Format(time.RFC3339)
	if len(rawReview.Comments) > 0 {
		commentID = strconv.FormatInt(rawReview.Comments[0].ID, 10)
		createdAt = rawReview.Comments[0].CreatedAt.Format(time.RFC3339)
	}

	return &types.PullRequestReviewComment{
		ID:        commentID,
		ThreadID:  strconv.FormatInt(rawReview.ID, 10),
		Path:      comment.Path,
		Line:      line,
		Body:      body,
		CreatedAt: createdAt,
	}, nil
}

func (s *ForgejoService) CreateCommentInPullRequest(
	ctx context.Context,
	orgData types.OrganizationAndTeamData,
	repo *types.RepositoryDescriptor,
	prNumber int,
	body string,
) (*types.PullRequestReviewComment, error) {
	return s.CreateIssueComment(ctx, orgData, repo, prNumber, body)
}

func (s *ForgejoService) CreateIssueComment(
	ctx context.Context,
	orgData types.OrganizationAndTeamData,
	repo *types.RepositoryDescriptor,
	prNumber int,
	body string,
) (*types.PullRequestReviewComment, error) {
	baseURL, token := s.extractCredentials(orgData)
	owner, repoName := s.parseOwnerAndRepo(repo)
	if owner == "" || repoName == "" {
		return nil, errors.New("repository descriptor required")
	}

	payload := map[string]string{
		"body": body,
	}

	endpoint := fmt.Sprintf("/repos/%s/%s/issues/%d/comments", owner, repoName, prNumber)
	respBytes, statusCode, err := s.doRequest(ctx, baseURL, token, http.MethodPost, endpoint, payload)
	if err != nil {
		return nil, err
	}
	if statusCode < 200 || statusCode >= 300 {
		return nil, fmt.Errorf("forgejo create issue comment returned status %d: %s", statusCode, string(respBytes))
	}

	var rawComment struct {
		ID        int64     `json:"id"`
		Body      string    `json:"body"`
		CreatedAt time.Time `json:"created_at"`
		UpdatedAt time.Time `json:"updated_at"`
	}
	if err := json.Unmarshal(respBytes, &rawComment); err != nil {
		return nil, fmt.Errorf("decode issue comment: %w", err)
	}

	return &types.PullRequestReviewComment{
		ID:        strconv.FormatInt(rawComment.ID, 10),
		ThreadID:  strconv.FormatInt(rawComment.ID, 10),
		Body:      rawComment.Body,
		CreatedAt: rawComment.CreatedAt.Format(time.RFC3339),
		UpdatedAt: rawComment.UpdatedAt.Format(time.RFC3339),
	}, nil
}

func (s *ForgejoService) CreateSingleIssueComment(
	ctx context.Context,
	orgData types.OrganizationAndTeamData,
	repo *types.RepositoryDescriptor,
	prNumber int,
	body string,
) (*types.PullRequestReviewComment, error) {
	return s.CreateIssueComment(ctx, orgData, repo, prNumber, body)
}

func (s *ForgejoService) UpdateIssueComment(
	ctx context.Context,
	orgData types.OrganizationAndTeamData,
	repo *types.RepositoryDescriptor,
	commentID string,
	body string,
) error {
	baseURL, token := s.extractCredentials(orgData)
	owner, repoName := s.parseOwnerAndRepo(repo)
	if owner == "" || repoName == "" {
		return errors.New("repository descriptor required")
	}

	payload := map[string]string{
		"body": body,
	}

	endpoint := fmt.Sprintf("/repos/%s/%s/issues/comments/%s", owner, repoName, commentID)
	respBytes, statusCode, err := s.doRequest(ctx, baseURL, token, http.MethodPatch, endpoint, payload)
	if err != nil {
		return err
	}
	if statusCode < 200 || statusCode >= 300 {
		return fmt.Errorf("forgejo update comment returned status %d: %s", statusCode, string(respBytes))
	}
	return nil
}

func (s *ForgejoService) MinimizeComment(ctx context.Context, orgData types.OrganizationAndTeamData, commentID string, reason string) error {
	// Forgejo API does not support minimizing comments yet - return nil as documented in ScanDrix platform specs
	return nil
}

func (s *ForgejoService) GetPullRequestReviewComment(
	ctx context.Context,
	orgData types.OrganizationAndTeamData,
	repo *types.RepositoryDescriptor,
	commentID string,
) (*types.PullRequestReviewComment, error) {
	baseURL, token := s.extractCredentials(orgData)
	owner, repoName := s.parseOwnerAndRepo(repo)
	if owner == "" || repoName == "" {
		return nil, errors.New("repository descriptor required")
	}

	endpoint := fmt.Sprintf("/repos/%s/%s/issues/comments/%s", owner, repoName, commentID)
	respBytes, statusCode, err := s.doRequest(ctx, baseURL, token, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	if statusCode == http.StatusNotFound {
		return nil, nil
	}
	if statusCode < 200 || statusCode >= 300 {
		return nil, fmt.Errorf("forgejo get comment returned status %d: %s", statusCode, string(respBytes))
	}

	var raw struct {
		ID        int64     `json:"id"`
		Body      string    `json:"body"`
		CreatedAt time.Time `json:"created_at"`
		UpdatedAt time.Time `json:"updated_at"`
		User      struct {
			Login string `json:"login"`
		} `json:"user"`
	}
	if err := json.Unmarshal(respBytes, &raw); err != nil {
		return nil, fmt.Errorf("decode comment: %w", err)
	}

	return &types.PullRequestReviewComment{
		ID:        strconv.FormatInt(raw.ID, 10),
		ThreadID:  strconv.FormatInt(raw.ID, 10),
		Body:      raw.Body,
		CreatedAt: raw.CreatedAt.Format(time.RFC3339),
		UpdatedAt: raw.UpdatedAt.Format(time.RFC3339),
		Author: &types.PullRequestCommentAuthor{
			Username: raw.User.Login,
		},
	}, nil
}

func (s *ForgejoService) CreateResponseToComment(
	ctx context.Context,
	orgData types.OrganizationAndTeamData,
	repo *types.RepositoryDescriptor,
	prNumber int,
	parentCommentID, body string,
) (*types.PullRequestReviewComment, error) {
	// Post as issue comment or review reply
	return s.CreateIssueComment(ctx, orgData, repo, prNumber, body)
}

func (s *ForgejoService) UpdateDescriptionInPullRequest(
	ctx context.Context,
	orgData types.OrganizationAndTeamData,
	repo *types.RepositoryDescriptor,
	prNumber int,
	description string,
) error {
	baseURL, token := s.extractCredentials(orgData)
	owner, repoName := s.parseOwnerAndRepo(repo)
	if owner == "" || repoName == "" {
		return errors.New("repository descriptor required")
	}

	payload := map[string]string{
		"body": description,
	}

	endpoint := fmt.Sprintf("/repos/%s/%s/pulls/%d", owner, repoName, prNumber)
	respBytes, statusCode, err := s.doRequest(ctx, baseURL, token, http.MethodPatch, endpoint, payload)
	if err != nil {
		return err
	}
	if statusCode < 200 || statusCode >= 300 {
		return fmt.Errorf("forgejo update pr description returned status %d: %s", statusCode, string(respBytes))
	}
	return nil
}

func (s *ForgejoService) UpdateResponseToComment(
	ctx context.Context,
	orgData types.OrganizationAndTeamData,
	repo *types.RepositoryDescriptor,
	prNumber int,
	parentID, commentID, body string,
) (*types.PullRequestReviewComment, error) {
	if err := s.UpdateIssueComment(ctx, orgData, repo, commentID, body); err != nil {
		return nil, err
	}
	return s.GetPullRequestReviewComment(ctx, orgData, repo, commentID)
}

func (s *ForgejoService) GetAllCommentsInPullRequest(
	ctx context.Context,
	orgData types.OrganizationAndTeamData,
	repo *types.RepositoryDescriptor,
	prNumber int,
) ([]*types.PullRequestReviewComment, error) {
	baseURL, token := s.extractCredentials(orgData)
	owner, repoName := s.parseOwnerAndRepo(repo)
	if owner == "" || repoName == "" {
		return nil, errors.New("repository descriptor required")
	}

	endpoint := fmt.Sprintf("/repos/%s/%s/issues/%d/comments?limit=100", owner, repoName, prNumber)
	respBytes, statusCode, err := s.doRequest(ctx, baseURL, token, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	if statusCode < 200 || statusCode >= 300 {
		return nil, fmt.Errorf("forgejo get pr comments returned status %d: %s", statusCode, string(respBytes))
	}

	var rawComments []struct {
		ID        int64     `json:"id"`
		Body      string    `json:"body"`
		CreatedAt time.Time `json:"created_at"`
		UpdatedAt time.Time `json:"updated_at"`
		User      struct {
			Login string `json:"login"`
		} `json:"user"`
	}
	if err := json.Unmarshal(respBytes, &rawComments); err != nil {
		return nil, fmt.Errorf("decode comments: %w", err)
	}

	var comments []*types.PullRequestReviewComment
	for _, c := range rawComments {
		comments = append(comments, &types.PullRequestReviewComment{
			ID:        strconv.FormatInt(c.ID, 10),
			ThreadID:  strconv.FormatInt(c.ID, 10),
			Body:      c.Body,
			CreatedAt: c.CreatedAt.Format(time.RFC3339),
			UpdatedAt: c.UpdatedAt.Format(time.RFC3339),
			Author: &types.PullRequestCommentAuthor{
				Username: c.User.Login,
			},
		})
	}
	return comments, nil
}

func (s *ForgejoService) GetPullRequestReviewComments(
	ctx context.Context,
	orgData types.OrganizationAndTeamData,
	repo *types.RepositoryDescriptor,
	prNumber int,
) ([]*types.PullRequestReviewComment, error) {
	baseURL, token := s.extractCredentials(orgData)
	owner, repoName := s.parseOwnerAndRepo(repo)
	if owner == "" || repoName == "" {
		return nil, errors.New("repository descriptor required")
	}

	endpoint := fmt.Sprintf("/repos/%s/%s/pulls/%d/reviews?limit=50", owner, repoName, prNumber)
	respBytes, statusCode, err := s.doRequest(ctx, baseURL, token, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	if statusCode < 200 || statusCode >= 300 {
		return nil, fmt.Errorf("forgejo get reviews returned status %d: %s", statusCode, string(respBytes))
	}

	var rawReviews []struct {
		ID       int64  `json:"id"`
		State    string `json:"state"`
		Comments []struct {
			ID        int64     `json:"id"`
			Body      string    `json:"body"`
			Path      string    `json:"path"`
			Line      int       `json:"line"`
			CreatedAt time.Time `json:"created_at"`
			UpdatedAt time.Time `json:"updated_at"`
			User      struct {
				Login string `json:"login"`
			} `json:"user"`
		} `json:"comments"`
	}
	if err := json.Unmarshal(respBytes, &rawReviews); err != nil {
		return nil, fmt.Errorf("decode reviews: %w", err)
	}

	var comments []*types.PullRequestReviewComment
	for _, r := range rawReviews {
		// Fetch review comments if not inlined
		rComments := r.Comments
		if len(rComments) == 0 {
			reviewCommentsURL := fmt.Sprintf("/repos/%s/%s/pulls/%d/reviews/%d/comments", owner, repoName, prNumber, r.ID)
			rcBytes, rcStatus, rcErr := s.doRequest(ctx, baseURL, token, http.MethodGet, reviewCommentsURL, nil)
			if rcErr == nil && rcStatus == http.StatusOK {
				_ = json.Unmarshal(rcBytes, &rComments)
			}
		}

		for _, c := range rComments {
			comments = append(comments, &types.PullRequestReviewComment{
				ID:        strconv.FormatInt(c.ID, 10),
				ThreadID:  strconv.FormatInt(r.ID, 10),
				Path:      c.Path,
				Line:      c.Line,
				Body:      c.Body,
				CreatedAt: c.CreatedAt.Format(time.RFC3339),
				UpdatedAt: c.UpdatedAt.Format(time.RFC3339),
				Author: &types.PullRequestCommentAuthor{
					Username: c.User.Login,
				},
			})
		}
	}

	return comments, nil
}

func (s *ForgejoService) GetPullRequestReviewThreads(
	ctx context.Context,
	orgData types.OrganizationAndTeamData,
	repo *types.RepositoryDescriptor,
	prNumber int,
) ([]*types.PullRequestReviewComment, error) {
	return s.GetPullRequestReviewComments(ctx, orgData, repo, prNumber)
}

func (s *ForgejoService) MarkReviewCommentAsResolved(
	ctx context.Context,
	orgData types.OrganizationAndTeamData,
	repo *types.RepositoryDescriptor,
	threadID string,
) error {
	// Not supported in current Forgejo API versions
	return nil
}

// -------------------------------------------------------------------------------------
// PR Review Decision & Actions
// -------------------------------------------------------------------------------------

func (s *ForgejoService) ApprovePullRequest(
	ctx context.Context,
	orgData types.OrganizationAndTeamData,
	repo *types.RepositoryDescriptor,
	prNumber int,
	message string,
) error {
	baseURL, token := s.extractCredentials(orgData)
	owner, repoName := s.parseOwnerAndRepo(repo)
	if owner == "" || repoName == "" {
		return errors.New("repository descriptor required")
	}

	payload := map[string]string{
		"event": "APPROVED",
		"body":  message,
	}

	endpoint := fmt.Sprintf("/repos/%s/%s/pulls/%d/reviews", owner, repoName, prNumber)
	respBytes, statusCode, err := s.doRequest(ctx, baseURL, token, http.MethodPost, endpoint, payload)
	if err != nil {
		return err
	}
	if statusCode < 200 || statusCode >= 300 {
		return fmt.Errorf("forgejo approve PR failed (status %d): %s", statusCode, string(respBytes))
	}
	return nil
}

func (s *ForgejoService) RequestChangesPullRequest(
	ctx context.Context,
	orgData types.OrganizationAndTeamData,
	repo *types.RepositoryDescriptor,
	prNumber int,
	message string,
) error {
	baseURL, token := s.extractCredentials(orgData)
	owner, repoName := s.parseOwnerAndRepo(repo)
	if owner == "" || repoName == "" {
		return errors.New("repository descriptor required")
	}

	body := message
	if body == "" {
		body = "# Found critical issues please review the requested changes\n\nAutomated review by ScanDrix."
	}

	payload := map[string]string{
		"event": "REQUEST_CHANGES",
		"body":  body,
	}

	endpoint := fmt.Sprintf("/repos/%s/%s/pulls/%d/reviews", owner, repoName, prNumber)
	respBytes, statusCode, err := s.doRequest(ctx, baseURL, token, http.MethodPost, endpoint, payload)
	if err != nil {
		return err
	}
	if statusCode < 200 || statusCode >= 300 {
		return fmt.Errorf("forgejo request changes failed (status %d): %s", statusCode, string(respBytes))
	}
	return nil
}

func (s *ForgejoService) MergePullRequest(
	ctx context.Context,
	orgData types.OrganizationAndTeamData,
	repo *types.RepositoryDescriptor,
	prNumber int,
	method string,
) error {
	baseURL, token := s.extractCredentials(orgData)
	owner, repoName := s.parseOwnerAndRepo(repo)
	if owner == "" || repoName == "" {
		return errors.New("repository descriptor required")
	}

	doType := "merge"
	switch method {
	case "squash":
		doType = "squash"
	case "rebase":
		doType = "rebase"
	}

	payload := map[string]any{
		"Do":                        doType,
		"delete_branch_after_merge": true,
	}

	endpoint := fmt.Sprintf("/repos/%s/%s/pulls/%d/merge", owner, repoName, prNumber)
	respBytes, statusCode, err := s.doRequest(ctx, baseURL, token, http.MethodPost, endpoint, payload)
	if err != nil {
		return err
	}
	if statusCode < 200 || statusCode >= 300 {
		return fmt.Errorf("forgejo merge PR failed (status %d): %s", statusCode, string(respBytes))
	}
	return nil
}

func (s *ForgejoService) GetListOfValidReviews(
	ctx context.Context,
	orgData types.OrganizationAndTeamData,
	repo *types.RepositoryDescriptor,
	prNumber int,
) ([]string, error) {
	baseURL, token := s.extractCredentials(orgData)
	owner, repoName := s.parseOwnerAndRepo(repo)
	if owner == "" || repoName == "" {
		return nil, errors.New("repository descriptor required")
	}

	endpoint := fmt.Sprintf("/repos/%s/%s/pulls/%d/reviews", owner, repoName, prNumber)
	respBytes, statusCode, err := s.doRequest(ctx, baseURL, token, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	if statusCode < 200 || statusCode >= 300 {
		return nil, fmt.Errorf("forgejo get reviews returned status %d: %s", statusCode, string(respBytes))
	}

	var rawReviews []struct {
		State string `json:"state"`
	}
	if err := json.Unmarshal(respBytes, &rawReviews); err != nil {
		return nil, fmt.Errorf("decode reviews: %w", err)
	}

	var states []string
	for _, r := range rawReviews {
		if r.State != "" {
			states = append(states, r.State)
		}
	}
	return states, nil
}

func (s *ForgejoService) GetPullRequestsWithChangesRequested(
	ctx context.Context,
	orgData types.OrganizationAndTeamData,
	repo *types.RepositoryDescriptor,
) ([]types.PullRequestsWithChangesRequested, error) {
	prs, err := s.GetPullRequests(ctx, orgData, repo, "open", "", "")
	if err != nil {
		return nil, err
	}

	baseURL, token := s.extractCredentials(orgData)
	owner, repoName := s.parseOwnerAndRepo(repo)

	var result []types.PullRequestsWithChangesRequested
	for _, pr := range prs {
		endpoint := fmt.Sprintf("/repos/%s/%s/pulls/%d/reviews", owner, repoName, pr.Number)
		respBytes, statusCode, err := s.doRequest(ctx, baseURL, token, http.MethodGet, endpoint, nil)
		if err != nil || statusCode != http.StatusOK {
			continue
		}

		var reviews []struct {
			State string `json:"state"`
		}
		if err := json.Unmarshal(respBytes, &reviews); err == nil && len(reviews) > 0 {
			latest := reviews[len(reviews)-1]
			if latest.State == "REQUEST_CHANGES" {
				result = append(result, types.PullRequestsWithChangesRequested{
					Title:          pr.Title,
					Number:         pr.Number,
					ReviewDecision: types.PullRequestReviewStateChangesRequested,
				})
			}
		}
	}

	return result, nil
}

func (s *ForgejoService) GetReviewStatusByPullRequest(
	ctx context.Context,
	orgData types.OrganizationAndTeamData,
	repo *types.RepositoryDescriptor,
	prNumber int,
) (types.PullRequestReviewState, error) {
	baseURL, token := s.extractCredentials(orgData)
	owner, repoName := s.parseOwnerAndRepo(repo)
	if owner == "" || repoName == "" {
		return types.PullRequestReviewStatePending, errors.New("repository descriptor required")
	}

	endpoint := fmt.Sprintf("/repos/%s/%s/pulls/%d/reviews", owner, repoName, prNumber)
	respBytes, statusCode, err := s.doRequest(ctx, baseURL, token, http.MethodGet, endpoint, nil)
	if err != nil || statusCode != http.StatusOK {
		return types.PullRequestReviewStatePending, nil
	}

	var reviews []struct {
		State string `json:"state"`
	}
	if err := json.Unmarshal(respBytes, &reviews); err != nil || len(reviews) == 0 {
		return types.PullRequestReviewStatePending, nil
	}

	latest := reviews[len(reviews)-1]
	switch latest.State {
	case "APPROVED":
		return types.PullRequestReviewStateApproved, nil
	case "REQUEST_CHANGES":
		return types.PullRequestReviewStateChangesRequested, nil
	default:
		return types.PullRequestReviewStatePending, nil
	}
}

func (s *ForgejoService) CheckIfPullRequestShouldBeApproved(
	ctx context.Context,
	orgData types.OrganizationAndTeamData,
	prNumber int,
	repo types.RepositoryDescriptor,
) (bool, error) {
	status, err := s.GetReviewStatusByPullRequest(ctx, orgData, &repo, prNumber)
	if err != nil {
		return false, err
	}
	return status == types.PullRequestReviewStateApproved, nil
}

func (s *ForgejoService) IsDraftPullRequest(
	ctx context.Context,
	orgData types.OrganizationAndTeamData,
	repo *types.RepositoryDescriptor,
	prNumber int,
) (bool, error) {
	pr, err := s.GetPullRequest(ctx, orgData, repo, prNumber)
	if err != nil || pr == nil {
		return false, err
	}
	return pr.IsDraft, nil
}
