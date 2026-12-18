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
)

// -------------------------------------------------------------------------------------
// Comments & Reviews API
// -------------------------------------------------------------------------------------

func (s *BitbucketCloudService) GetAllCommentsInPullRequest(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int) ([]*types.PullRequestReviewComment, error) {
	ws, slug := s.parseRepoSlug(repo)
	if ws == "" || slug == "" {
		return nil, errors.New("bitbucket cloud get all comments: repo missing")
	}

	endpoint := fmt.Sprintf("/repositories/%s/%s/pullrequests/%d/comments?pagelen=100", url.PathEscape(ws), url.PathEscape(slug), prNumber)
	var allComments []*types.PullRequestReviewComment

	for endpoint != "" {
		data, _, err := s.executeRequest(ctx, orgData, http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, err
		}

		var page struct {
			Next   string `json:"next"`
			Values []struct {
				ID        int    `json:"id"`
				CreatedOn string `json:"created_on"`
				UpdatedOn string `json:"updated_on"`
				Content   struct {
					Raw string `json:"raw"`
				} `json:"content"`
				User struct {
					Nickname    string `json:"nickname"`
					DisplayName string `json:"display_name"`
					AccountID   string `json:"account_id"`
				} `json:"user"`
				Parent struct {
					ID int `json:"id"`
				} `json:"parent"`
				Inline struct {
					Path string `json:"path"`
					To   *int   `json:"to"`
					From *int   `json:"from"`
				} `json:"inline"`
			} `json:"values"`
		}

		if err := json.Unmarshal(data, &page); err != nil {
			return nil, err
		}

		for _, it := range page.Values {
			line := 0
			if it.Inline.To != nil {
				line = *it.Inline.To
			} else if it.Inline.From != nil {
				line = *it.Inline.From
			}

			username := it.User.Nickname
			if username == "" {
				username = it.User.DisplayName
			}

			threadID := strconv.Itoa(it.ID)
			if it.Parent.ID != 0 {
				threadID = strconv.Itoa(it.Parent.ID)
			}

			allComments = append(allComments, &types.PullRequestReviewComment{
				ID:        strconv.Itoa(it.ID),
				ThreadID:  threadID,
				Path:      it.Inline.Path,
				Line:      line,
				StartLine: line,
				Body:      it.Content.Raw,
				Author: &types.PullRequestCommentAuthor{
					ID:       it.User.AccountID,
					Username: username,
					Name:     it.User.DisplayName,
				},
				CreatedAt: it.CreatedOn,
				UpdatedAt: it.UpdatedOn,
			})
		}

		endpoint = page.Next
	}

	return allComments, nil
}

func (s *BitbucketCloudService) GetPullRequestReviewComments(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int) ([]*types.PullRequestReviewComment, error) {
	all, err := s.GetAllCommentsInPullRequest(ctx, orgData, repo, prNumber)
	if err != nil {
		return nil, err
	}
	var inlineOnly []*types.PullRequestReviewComment
	for _, c := range all {
		if c.Path != "" && c.Line > 0 {
			inlineOnly = append(inlineOnly, c)
		}
	}
	return inlineOnly, nil
}

func (s *BitbucketCloudService) GetPullRequestReviewThreads(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int) ([]*types.PullRequestReviewComment, error) {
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

func (s *BitbucketCloudService) GetPullRequestReviewComment(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, commentID string) (*types.PullRequestReviewComment, error) {
	ws, slug := s.parseRepoSlug(repo)
	if ws == "" || slug == "" {
		return nil, errors.New("bitbucket cloud get review comment: repo missing")
	}

	endpoint := fmt.Sprintf("/repositories/%s/%s/pullrequests/comments/%s", url.PathEscape(ws), url.PathEscape(slug), commentID)
	data, _, err := s.executeRequest(ctx, orgData, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}

	var it struct {
		ID        int    `json:"id"`
		CreatedOn string `json:"created_on"`
		Content   struct {
			Raw string `json:"raw"`
		} `json:"content"`
		User struct {
			Nickname    string `json:"nickname"`
			DisplayName string `json:"display_name"`
		} `json:"user"`
		Inline struct {
			Path string `json:"path"`
			To   *int   `json:"to"`
		} `json:"inline"`
	}

	if err := json.Unmarshal(data, &it); err != nil {
		return nil, err
	}

	line := 0
	if it.Inline.To != nil {
		line = *it.Inline.To
	}

	return &types.PullRequestReviewComment{
		ID:        strconv.Itoa(it.ID),
		Path:      it.Inline.Path,
		Line:      line,
		StartLine: line,
		Body:      it.Content.Raw,
		Author: &types.PullRequestCommentAuthor{
			Username: it.User.Nickname,
			Name:     it.User.DisplayName,
		},
		CreatedAt: it.CreatedOn,
	}, nil
}

func (s *BitbucketCloudService) CreateReviewComment(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, comment types.PullRequestReviewComment) (*types.PullRequestReviewComment, error) {
	ws, slug := s.parseRepoSlug(repo)
	if ws == "" || slug == "" {
		return nil, errors.New("bitbucket cloud create review comment: repo missing")
	}

	endpoint := fmt.Sprintf("/repositories/%s/%s/pullrequests/%d/comments", url.PathEscape(ws), url.PathEscape(slug), prNumber)
	body := map[string]any{
		"content": map[string]any{
			"raw": comment.Body,
		},
	}

	if comment.Path != "" && comment.Line > 0 {
		body["inline"] = map[string]any{
			"path": comment.Path,
			"to":   comment.Line,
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

func (s *BitbucketCloudService) CreateCommentInPullRequest(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, body string) (*types.PullRequestReviewComment, error) {
	return s.CreateReviewComment(ctx, orgData, repo, prNumber, types.PullRequestReviewComment{
		Body: body,
	})
}

func (s *BitbucketCloudService) CreateIssueComment(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, body string) (*types.PullRequestReviewComment, error) {
	return s.CreateCommentInPullRequest(ctx, orgData, repo, prNumber, body)
}

func (s *BitbucketCloudService) CreateSingleIssueComment(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, body string) (*types.PullRequestReviewComment, error) {
	return s.CreateCommentInPullRequest(ctx, orgData, repo, prNumber, body)
}

func (s *BitbucketCloudService) CreateResponseToComment(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, parentCommentID, body string) (*types.PullRequestReviewComment, error) {
	ws, slug := s.parseRepoSlug(repo)
	if ws == "" || slug == "" {
		return nil, errors.New("bitbucket cloud reply comment: repo missing")
	}

	parentInt, _ := strconv.Atoi(parentCommentID)
	endpoint := fmt.Sprintf("/repositories/%s/%s/pullrequests/%d/comments", url.PathEscape(ws), url.PathEscape(slug), prNumber)
	reqBody := map[string]any{
		"content": map[string]any{
			"raw": body,
		},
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

func (s *BitbucketCloudService) UpdateResponseToComment(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, parentID, commentID, body string) (*types.PullRequestReviewComment, error) {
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

func (s *BitbucketCloudService) UpdateIssueComment(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, commentID string, body string) error {
	ws, slug := s.parseRepoSlug(repo)
	if ws == "" || slug == "" {
		return errors.New("bitbucket cloud update comment: repo missing")
	}

	endpoint := fmt.Sprintf("/repositories/%s/%s/pullrequests/comments/%s", url.PathEscape(ws), url.PathEscape(slug), commentID)
	reqBody := map[string]any{
		"content": map[string]any{
			"raw": body,
		},
	}

	_, _, err := s.executeRequest(ctx, orgData, http.MethodPut, endpoint, reqBody)
	return err
}

func (s *BitbucketCloudService) MinimizeComment(ctx context.Context, orgData types.OrganizationAndTeamData, commentID string, reason string) error {
	return nil
}

func (s *BitbucketCloudService) MarkReviewCommentAsResolved(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, threadID string) error {
	// Bitbucket Cloud doesn't have a native "resolve comment" API like GitHub/GitLab.
	// The closest equivalent is to update the comment status or leave it as-is.
	// The TS SDK uses bitbucketAPI.pullrequests.resolveComment which is only available
	// in the Bitbucket SDK wrapper. Via REST we cannot resolve comments directly.
	// This is a known limitation - return nil to indicate no-op.
	return nil
}

func (s *BitbucketCloudService) GetListOfValidReviews(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int) ([]string, error) {
	ws, slug := s.parseRepoSlug(repo)

	endpoint := fmt.Sprintf("/repositories/%s/%s/pullrequests/%d",
		url.PathEscape(ws), url.PathEscape(slug), prNumber)

	data, _, err := s.executeRequest(ctx, orgData, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}

	var raw struct {
		Participants []struct {
			Role     string `json:"role"`
			Approved bool   `json:"approved"`
			User     struct {
				UUID        string `json:"uuid"`
				DisplayName string `json:"display_name"`
			} `json:"user"`
		} `json:"participants"`
	}

	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, err
	}

	var validIDs []string
	for _, p := range raw.Participants {
		if p.Approved && p.Role == "REVIEWER" {
			validIDs = append(validIDs, p.User.UUID)
		}
	}

	return validIDs, nil
}

// -------------------------------------------------------------------------------------
// Users & Authors API
// -------------------------------------------------------------------------------------

func (s *BitbucketCloudService) GetCurrentUser(ctx context.Context, orgData types.OrganizationAndTeamData) (*types.PullRequestUser, error) {
	data, _, err := s.executeRequest(ctx, orgData, http.MethodGet, "/user", nil)
	if err != nil {
		return nil, err
	}

	var raw struct {
		UUID        string `json:"uuid"`
		DisplayName string `json:"display_name"`
		Nickname    string `json:"nickname"`
		AccountID   string `json:"account_id"`
		Links       struct {
			Avatar struct {
				Href string `json:"href"`
			} `json:"avatar"`
		} `json:"links"`
	}

	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, err
	}

	name := raw.Nickname
	if name == "" {
		name = raw.DisplayName
	}

	return &types.PullRequestUser{
		ID:        raw.AccountID,
		Username:  name,
		Login:     name,
		Name:      raw.DisplayName,
		AvatarURL: raw.Links.Avatar.Href,
	}, nil
}

func (s *BitbucketCloudService) GetUserByUsername(ctx context.Context, orgData types.OrganizationAndTeamData, username string) (*types.PullRequestUser, error) {
	endpoint := fmt.Sprintf("/users/%s", url.PathEscape(username))
	data, _, err := s.executeRequest(ctx, orgData, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}

	var raw struct {
		DisplayName string `json:"display_name"`
		Nickname    string `json:"nickname"`
		AccountID   string `json:"account_id"`
		Links       struct {
			Avatar struct {
				Href string `json:"href"`
			} `json:"avatar"`
		} `json:"links"`
	}

	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, err
	}

	name := raw.Nickname
	if name == "" {
		name = raw.DisplayName
	}

	return &types.PullRequestUser{
		ID:        raw.AccountID,
		Username:  name,
		Login:     name,
		Name:      raw.DisplayName,
		AvatarURL: raw.Links.Avatar.Href,
	}, nil
}

func (s *BitbucketCloudService) GetUsersByUsername(ctx context.Context, orgData types.OrganizationAndTeamData, usernames []string) (map[string]*types.PullRequestUser, error) {
	res := make(map[string]*types.PullRequestUser)
	for _, u := range usernames {
		if user, err := s.GetUserByUsername(ctx, orgData, u); err == nil && user != nil {
			res[u] = user
		}
	}
	return res, nil
}

func (s *BitbucketCloudService) GetUserByEmailOrName(ctx context.Context, orgData types.OrganizationAndTeamData, email, userName string) (*types.PullRequestUser, error) {
	if userName != "" {
		return s.GetUserByUsername(ctx, orgData, userName)
	}
	return nil, errors.New("user not found by email in bitbucket cloud")
}

func (s *BitbucketCloudService) GetUserByID(ctx context.Context, orgData types.OrganizationAndTeamData, userID string) (*types.PullRequestUser, error) {
	return s.GetUserByUsername(ctx, orgData, userID)
}

func (s *BitbucketCloudService) GetPullRequestAuthors(ctx context.Context, orgData types.OrganizationAndTeamData, determineBots bool) ([]types.PullRequestAuthor, error) {
	return s.GetListMembers(ctx, orgData)
}
