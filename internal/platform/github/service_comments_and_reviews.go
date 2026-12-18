package github

import (
	"context"
	"fmt"
	"github.com/scandrix/backend/internal/platform/domain/types"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

// -------------------------------------------------------------------------------------
// Reviews & Comments
// -------------------------------------------------------------------------------------

func (s *GitHubService) CreateReviewComment(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, comment types.PullRequestReviewComment) (*types.PullRequestReviewComment, error) {
	token, err := s.resolveToken(ctx, orgData)
	if err != nil {
		return nil, err
	}

	owner, repoName, err := s.resolveOwnerRepo(orgData, repo)
	if err != nil {
		return nil, err
	}

	apiPath := fmt.Sprintf("/repos/%s/%s/pulls/%d/comments", owner, repoName, prNumber)

	payload := map[string]any{
		"body":      comment.Body,
		"commit_id": comment.CommitID,
		"path":      comment.Path,
		"line":      comment.Line,
		"side":      "RIGHT",
	}

	if comment.StartLine > 0 && comment.StartLine < comment.Line {
		payload["start_line"] = comment.StartLine
		payload["start_side"] = "RIGHT"
	}

	var resp struct {
		ID        int64     `json:"id"`
		Body      string    `json:"body"`
		Path      string    `json:"path"`
		Line      int       `json:"line"`
		StartLine int       `json:"start_line"`
		CommitID  string    `json:"commit_id"`
		CreatedAt time.Time `json:"created_at"`
		User      struct {
			Login string `json:"login"`
		} `json:"user"`
	}

	if err := s.executeRequest(ctx, token, http.MethodPost, apiPath, payload, &resp); err != nil {
		return nil, err
	}

	return &types.PullRequestReviewComment{
		ID:        strconv.FormatInt(resp.ID, 10),
		Body:      resp.Body,
		Path:      resp.Path,
		Line:      resp.Line,
		StartLine: resp.StartLine,
		CommitID:  resp.CommitID,
		Author: &types.PullRequestCommentAuthor{
			Username: resp.User.Login,
			Name:     resp.User.Login,
		},
		CreatedAt: resp.CreatedAt.Format(time.RFC3339),
	}, nil
}

func (s *GitHubService) CreateCommentInPullRequest(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, body string) (*types.PullRequestReviewComment, error) {
	return s.CreateIssueComment(ctx, orgData, repo, prNumber, body)
}

func (s *GitHubService) CreateIssueComment(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, body string) (*types.PullRequestReviewComment, error) {
	token, err := s.resolveToken(ctx, orgData)
	if err != nil {
		return nil, err
	}

	owner, repoName, err := s.resolveOwnerRepo(orgData, repo)
	if err != nil {
		return nil, err
	}

	apiPath := fmt.Sprintf("/repos/%s/%s/issues/%d/comments", owner, repoName, prNumber)
	payload := map[string]string{
		"body": body,
	}

	var resp struct {
		ID        int64     `json:"id"`
		Body      string    `json:"body"`
		CreatedAt time.Time `json:"created_at"`
		User      struct {
			Login string `json:"login"`
		} `json:"user"`
	}

	if err := s.executeRequest(ctx, token, http.MethodPost, apiPath, payload, &resp); err != nil {
		return nil, err
	}

	return &types.PullRequestReviewComment{
		ID:   strconv.FormatInt(resp.ID, 10),
		Body: resp.Body,
		Author: &types.PullRequestCommentAuthor{
			Username: resp.User.Login,
			Name:     resp.User.Login,
		},
		CreatedAt: resp.CreatedAt.Format(time.RFC3339),
	}, nil
}

func (s *GitHubService) CreateSingleIssueComment(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, body string) (*types.PullRequestReviewComment, error) {
	return s.CreateIssueComment(ctx, orgData, repo, prNumber, body)
}

func (s *GitHubService) UpdateIssueComment(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, commentID string, body string) error {
	token, err := s.resolveToken(ctx, orgData)
	if err != nil {
		return err
	}

	owner, repoName, err := s.resolveOwnerRepo(orgData, repo)
	if err != nil {
		return err
	}

	apiPath := fmt.Sprintf("/repos/%s/%s/issues/comments/%s", owner, repoName, commentID)
	payload := map[string]string{
		"body": body,
	}

	return s.executeRequest(ctx, token, http.MethodPatch, apiPath, payload, nil)
}

func (s *GitHubService) CreateResponseToComment(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, parentCommentID, body string) (*types.PullRequestReviewComment, error) {
	token, err := s.resolveToken(ctx, orgData)
	if err != nil {
		return nil, err
	}

	owner, repoName, err := s.resolveOwnerRepo(orgData, repo)
	if err != nil {
		return nil, err
	}

	apiPath := fmt.Sprintf("/repos/%s/%s/pulls/%d/comments/%s/replies", owner, repoName, prNumber, parentCommentID)
	payload := map[string]string{
		"body": body,
	}

	var resp struct {
		ID        int64     `json:"id"`
		Body      string    `json:"body"`
		Path      string    `json:"path"`
		Line      int       `json:"line"`
		CommitID  string    `json:"commit_id"`
		CreatedAt time.Time `json:"created_at"`
		User      struct {
			Login string `json:"login"`
		} `json:"user"`
	}

	if err := s.executeRequest(ctx, token, http.MethodPost, apiPath, payload, &resp); err != nil {
		return nil, err
	}

	return &types.PullRequestReviewComment{
		ID:       strconv.FormatInt(resp.ID, 10),
		Body:     resp.Body,
		Path:     resp.Path,
		Line:     resp.Line,
		CommitID: resp.CommitID,
		Author: &types.PullRequestCommentAuthor{
			Username: resp.User.Login,
			Name:     resp.User.Login,
		},
		CreatedAt: resp.CreatedAt.Format(time.RFC3339),
	}, nil
}

func (s *GitHubService) UpdateResponseToComment(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, parentID, commentID, body string) (*types.PullRequestReviewComment, error) {
	token, err := s.resolveToken(ctx, orgData)
	if err != nil {
		return nil, err
	}

	owner, repoName, err := s.resolveOwnerRepo(orgData, repo)
	if err != nil {
		return nil, err
	}

	apiPath := fmt.Sprintf("/repos/%s/%s/pulls/comments/%s", owner, repoName, commentID)
	payload := map[string]string{
		"body": body,
	}

	var resp struct {
		ID        int64     `json:"id"`
		Body      string    `json:"body"`
		Path      string    `json:"path"`
		Line      int       `json:"line"`
		CreatedAt time.Time `json:"created_at"`
		User      struct {
			Login string `json:"login"`
		} `json:"user"`
	}

	if err := s.executeRequest(ctx, token, http.MethodPatch, apiPath, payload, &resp); err != nil {
		return nil, err
	}

	return &types.PullRequestReviewComment{
		ID:   strconv.FormatInt(resp.ID, 10),
		Body: resp.Body,
		Path: resp.Path,
		Line: resp.Line,
		Author: &types.PullRequestCommentAuthor{
			Username: resp.User.Login,
			Name:     resp.User.Login,
		},
		CreatedAt: resp.CreatedAt.Format(time.RFC3339),
	}, nil
}

func (s *GitHubService) GetPullRequestReviewComment(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, commentID string) (*types.PullRequestReviewComment, error) {
	token, err := s.resolveToken(ctx, orgData)
	if err != nil {
		return nil, err
	}

	owner, repoName, err := s.resolveOwnerRepo(orgData, repo)
	if err != nil {
		return nil, err
	}

	apiPath := fmt.Sprintf("/repos/%s/%s/pulls/comments/%s", owner, repoName, commentID)

	var resp struct {
		ID        int64     `json:"id"`
		Body      string    `json:"body"`
		Path      string    `json:"path"`
		Line      int       `json:"line"`
		CommitID  string    `json:"commit_id"`
		CreatedAt time.Time `json:"created_at"`
		User      struct {
			Login string `json:"login"`
		} `json:"user"`
	}

	if err := s.executeRequest(ctx, token, http.MethodGet, apiPath, nil, &resp); err != nil {
		return nil, err
	}

	return &types.PullRequestReviewComment{
		ID:       strconv.FormatInt(resp.ID, 10),
		Body:     resp.Body,
		Path:     resp.Path,
		Line:     resp.Line,
		CommitID: resp.CommitID,
		Author: &types.PullRequestCommentAuthor{
			Username: resp.User.Login,
			Name:     resp.User.Login,
		},
		CreatedAt: resp.CreatedAt.Format(time.RFC3339),
	}, nil
}

func (s *GitHubService) GetPullRequestReviewComments(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int) ([]*types.PullRequestReviewComment, error) {
	token, err := s.resolveToken(ctx, orgData)
	if err != nil {
		return nil, err
	}

	owner, repoName, err := s.resolveOwnerRepo(orgData, repo)
	if err != nil {
		return nil, err
	}

	apiPath := fmt.Sprintf("/repos/%s/%s/pulls/%d/comments?per_page=100", owner, repoName, prNumber)

	var rawComments []struct {
		ID        int64     `json:"id"`
		Body      string    `json:"body"`
		Path      string    `json:"path"`
		Line      int       `json:"line"`
		CommitID  string    `json:"commit_id"`
		CreatedAt time.Time `json:"created_at"`
		User      struct {
			Login string `json:"login"`
		} `json:"user"`
	}

	if err := s.executeRequest(ctx, token, http.MethodGet, apiPath, nil, &rawComments); err != nil {
		return nil, err
	}

	results := make([]*types.PullRequestReviewComment, len(rawComments))
	for i, c := range rawComments {
		results[i] = &types.PullRequestReviewComment{
			ID:       strconv.FormatInt(c.ID, 10),
			Body:     c.Body,
			Path:     c.Path,
			Line:     c.Line,
			CommitID: c.CommitID,
			Author: &types.PullRequestCommentAuthor{
				Username: c.User.Login,
				Name:     c.User.Login,
			},
			CreatedAt: c.CreatedAt.Format(time.RFC3339),
		}
	}

	return results, nil
}

func (s *GitHubService) GetAllCommentsInPullRequest(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int) ([]*types.PullRequestReviewComment, error) {
	reviewComments, err := s.GetPullRequestReviewComments(ctx, orgData, repo, prNumber)
	if err != nil {
		return nil, err
	}

	token, err := s.resolveToken(ctx, orgData)
	if err != nil {
		return nil, err
	}

	owner, repoName, err := s.resolveOwnerRepo(orgData, repo)
	if err != nil {
		return nil, err
	}

	apiPath := fmt.Sprintf("/repos/%s/%s/issues/%d/comments?per_page=100", owner, repoName, prNumber)

	var issueComments []struct {
		ID        int64     `json:"id"`
		Body      string    `json:"body"`
		CreatedAt time.Time `json:"created_at"`
		User      struct {
			Login string `json:"login"`
		} `json:"user"`
	}

	if err := s.executeRequest(ctx, token, http.MethodGet, apiPath, nil, &issueComments); err != nil {
		return nil, err
	}

	for _, c := range issueComments {
		reviewComments = append(reviewComments, &types.PullRequestReviewComment{
			ID:   strconv.FormatInt(c.ID, 10),
			Body: c.Body,
			Author: &types.PullRequestCommentAuthor{
				Username: c.User.Login,
				Name:     c.User.Login,
			},
			CreatedAt: c.CreatedAt.Format(time.RFC3339),
		})
	}

	sort.Slice(reviewComments, func(i, j int) bool {
		return reviewComments[i].CreatedAt < reviewComments[j].CreatedAt
	})

	return reviewComments, nil
}

func (s *GitHubService) GetPullRequestReviewThreads(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int) ([]*types.PullRequestReviewComment, error) {
	return s.GetPullRequestReviewComments(ctx, orgData, repo, prNumber)
}

func (s *GitHubService) MarkReviewCommentAsResolved(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, threadID string) error {
	token, err := s.resolveToken(ctx, orgData)
	if err != nil {
		return err
	}

	// GitHub GraphQL mutation to resolve review thread
	mutation := `
		mutation($threadId: ID!) {
			resolveReviewThread(input: {threadId: $threadId}) {
				thread {
					isResolved
				}
			}
		}
	`

	payload := map[string]any{
		"query": mutation,
		"variables": map[string]any{
			"threadId": threadID,
		},
	}

	return s.executeRequest(ctx, token, http.MethodPost, s.graphqlURL, payload, nil)
}

func (s *GitHubService) MinimizeComment(ctx context.Context, orgData types.OrganizationAndTeamData, commentID string, reason string) error {
	token, err := s.resolveToken(ctx, orgData)
	if err != nil {
		return err
	}

	if reason == "" {
		reason = "OUTDATED"
	}

	mutation := `
		mutation($subjectId: ID!, $classifier: ReportedContentClassifiers!) {
			minimizeComment(input: {subjectId: $subjectId, classifier: $classifier}) {
				minimizedComment {
					isMinimized
				}
			}
		}
	`

	payload := map[string]any{
		"query": mutation,
		"variables": map[string]any{
			"subjectId":  commentID,
			"classifier": strings.ToUpper(reason),
		},
	}

	return s.executeRequest(ctx, token, http.MethodPost, s.graphqlURL, payload, nil)
}

func (s *GitHubService) ApprovePullRequest(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, message string) error {
	token, err := s.resolveToken(ctx, orgData)
	if err != nil {
		return err
	}

	owner, repoName, err := s.resolveOwnerRepo(orgData, repo)
	if err != nil {
		return err
	}

	apiPath := fmt.Sprintf("/repos/%s/%s/pulls/%d/reviews", owner, repoName, prNumber)
	payload := map[string]string{
		"event": "APPROVE",
		"body":  message,
	}

	return s.executeRequest(ctx, token, http.MethodPost, apiPath, payload, nil)
}

func (s *GitHubService) RequestChangesPullRequest(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, message string) error {
	token, err := s.resolveToken(ctx, orgData)
	if err != nil {
		return err
	}

	owner, repoName, err := s.resolveOwnerRepo(orgData, repo)
	if err != nil {
		return err
	}

	apiPath := fmt.Sprintf("/repos/%s/%s/pulls/%d/reviews", owner, repoName, prNumber)
	payload := map[string]string{
		"event": "REQUEST_CHANGES",
		"body":  message,
	}

	return s.executeRequest(ctx, token, http.MethodPost, apiPath, payload, nil)
}

func (s *GitHubService) MergePullRequest(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, method string) error {
	token, err := s.resolveToken(ctx, orgData)
	if err != nil {
		return err
	}

	owner, repoName, err := s.resolveOwnerRepo(orgData, repo)
	if err != nil {
		return err
	}

	if method == "" {
		method = "squash"
	}

	apiPath := fmt.Sprintf("/repos/%s/%s/pulls/%d/merge", owner, repoName, prNumber)
	payload := map[string]string{
		"merge_method": method,
	}

	return s.executeRequest(ctx, token, http.MethodPut, apiPath, payload, nil)
}

func (s *GitHubService) GetListOfValidReviews(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int) ([]string, error) {
	token, err := s.resolveToken(ctx, orgData)
	if err != nil {
		return nil, err
	}

	owner, repoName, err := s.resolveOwnerRepo(orgData, repo)
	if err != nil {
		return nil, err
	}

	apiPath := fmt.Sprintf("/repos/%s/%s/pulls/%d/reviews", owner, repoName, prNumber)

	var rawReviews []struct {
		State string `json:"state"`
	}

	if err := s.executeRequest(ctx, token, http.MethodGet, apiPath, nil, &rawReviews); err != nil {
		return nil, err
	}

	valid := make([]string, 0, len(rawReviews))
	for _, r := range rawReviews {
		if r.State != "DISMISSED" {
			valid = append(valid, r.State)
		}
	}

	return valid, nil
}

func (s *GitHubService) GetPullRequestsWithChangesRequested(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor) ([]types.PullRequestsWithChangesRequested, error) {
	prs, err := s.GetPullRequests(ctx, orgData, repo, "open", "", "")
	if err != nil {
		return nil, err
	}

	var results []types.PullRequestsWithChangesRequested
	for _, pr := range prs {
		reviews, err := s.GetListOfValidReviews(ctx, orgData, repo, pr.Number)
		if err != nil {
			continue
		}

		hasChangesRequested := false
		for _, r := range reviews {
			if r == "CHANGES_REQUESTED" {
				hasChangesRequested = true
				break
			}
		}

		if hasChangesRequested {
			results = append(results, types.PullRequestsWithChangesRequested{
				PullRequest:      *pr,
				ChangesRequested: true,
			})
		}
	}

	return results, nil
}

func (s *GitHubService) CheckIfPullRequestShouldBeApproved(ctx context.Context, orgData types.OrganizationAndTeamData, prNumber int, repo types.RepositoryDescriptor) (bool, error) {
	reviews, err := s.GetListOfValidReviews(ctx, orgData, &repo, prNumber)
	if err != nil {
		return false, err
	}

	approvedCount := 0
	for _, r := range reviews {
		if r == "CHANGES_REQUESTED" {
			return false, nil
		}
		if r == "APPROVED" {
			approvedCount++
		}
	}

	return approvedCount > 0, nil
}

// -------------------------------------------------------------------------------------
// Reactions
// -------------------------------------------------------------------------------------

func (s *GitHubService) CountReactions(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int) ([]types.ReactionsInComments, error) {
	token, err := s.resolveToken(ctx, orgData)
	if err != nil {
		return nil, err
	}

	owner, repoName, err := s.resolveOwnerRepo(orgData, repo)
	if err != nil {
		return nil, err
	}

	apiPath := fmt.Sprintf("/repos/%s/%s/issues/%d/reactions", owner, repoName, prNumber)

	var rawReactions []struct {
		ID      int64  `json:"id"`
		Content string `json:"content"`
		User    struct {
			Login string `json:"login"`
		} `json:"user"`
	}

	if err := s.executeRequest(ctx, token, http.MethodGet, apiPath, nil, &rawReactions); err != nil {
		return nil, err
	}

	reactionCount := make(map[string]int)
	for _, r := range rawReactions {
		reactionCount[r.Content]++
	}

	result := make([]types.ReactionsInComments, 0, len(reactionCount))
	for reaction, count := range reactionCount {
		result = append(result, types.ReactionsInComments{
			Reaction: reaction,
			Count:    count,
		})
	}

	return result, nil
}

func (s *GitHubService) AddReactionToPR(ctx context.Context, orgData types.OrganizationAndTeamData, repo types.RepositoryDescriptor, prNumber int, reaction string) error {
	token, err := s.resolveToken(ctx, orgData)
	if err != nil {
		return err
	}

	owner, repoName, err := s.resolveOwnerRepo(orgData, &repo)
	if err != nil {
		return err
	}

	apiPath := fmt.Sprintf("/repos/%s/%s/issues/%d/reactions", owner, repoName, prNumber)
	payload := map[string]string{
		"content": reaction,
	}

	return s.executeRequest(ctx, token, http.MethodPost, apiPath, payload, nil)
}

func (s *GitHubService) AddReactionToComment(ctx context.Context, orgData types.OrganizationAndTeamData, repo types.RepositoryDescriptor, prNumber int, commentID int64, reaction string) error {
	token, err := s.resolveToken(ctx, orgData)
	if err != nil {
		return err
	}

	owner, repoName, err := s.resolveOwnerRepo(orgData, &repo)
	if err != nil {
		return err
	}

	apiPath := fmt.Sprintf("/repos/%s/%s/issues/comments/%d/reactions", owner, repoName, commentID)
	payload := map[string]string{
		"content": reaction,
	}

	return s.executeRequest(ctx, token, http.MethodPost, apiPath, payload, nil)
}

func (s *GitHubService) RemoveReactionsFromPR(ctx context.Context, orgData types.OrganizationAndTeamData, repo types.RepositoryDescriptor, prNumber int, reactions []string) error {
	token, err := s.resolveToken(ctx, orgData)
	if err != nil {
		return err
	}

	owner, repoName, err := s.resolveOwnerRepo(orgData, &repo)
	if err != nil {
		return err
	}

	apiPath := fmt.Sprintf("/repos/%s/%s/issues/%d/reactions", owner, repoName, prNumber)

	var rawReactions []struct {
		ID      int64  `json:"id"`
		Content string `json:"content"`
	}

	if err := s.executeRequest(ctx, token, http.MethodGet, apiPath, nil, &rawReactions); err != nil {
		return err
	}

	filterMap := make(map[string]bool)
	for _, r := range reactions {
		filterMap[r] = true
	}

	for _, rx := range rawReactions {
		if filterMap[rx.Content] {
			delPath := fmt.Sprintf("/repos/%s/%s/issues/%d/reactions/%d", owner, repoName, prNumber, rx.ID)
			_ = s.executeRequest(ctx, token, http.MethodDelete, delPath, nil, nil)
		}
	}

	return nil
}

func (s *GitHubService) RemoveReactionsFromComment(ctx context.Context, orgData types.OrganizationAndTeamData, repo types.RepositoryDescriptor, prNumber int, commentID int64, reactions []string) error {
	token, err := s.resolveToken(ctx, orgData)
	if err != nil {
		return err
	}

	owner, repoName, err := s.resolveOwnerRepo(orgData, &repo)
	if err != nil {
		return err
	}

	apiPath := fmt.Sprintf("/repos/%s/%s/issues/comments/%d/reactions", owner, repoName, commentID)

	var rawReactions []struct {
		ID      int64  `json:"id"`
		Content string `json:"content"`
	}

	if err := s.executeRequest(ctx, token, http.MethodGet, apiPath, nil, &rawReactions); err != nil {
		return err
	}

	filterMap := make(map[string]bool)
	for _, r := range reactions {
		filterMap[r] = true
	}

	for _, rx := range rawReactions {
		if filterMap[rx.Content] {
			delPath := fmt.Sprintf("/repos/%s/%s/issues/comments/%d/reactions/%d", owner, repoName, commentID, rx.ID)
			_ = s.executeRequest(ctx, token, http.MethodDelete, delPath, nil, nil)
		}
	}

	return nil
}
