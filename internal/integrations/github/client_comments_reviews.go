package github

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// IssueCommentSummary represents a PR issue conversation comment returned by GitHub.
type IssueCommentSummary struct {
	ID   int64  `json:"id"`
	Body string `json:"body"`
	User struct {
		Login string `json:"login"`
		Type  string `json:"type"`
	} `json:"user"`
}

// PullReviewSummary represents an existing PR review returned by GitHub.
type PullReviewSummary struct {
	ID          int64  `json:"id"`
	State       string `json:"state"`
	Body        string `json:"body"`
	CommitID    string `json:"commit_id"`
	SubmittedAt string `json:"submitted_at"`
	User        struct {
		Login string `json:"login"`
		Type  string `json:"type"`
	} `json:"user"`
}

// InstallationRepositorySummary describes a repository accessible to a GitHub App installation.
type InstallationRepositorySummary struct {
	ID            int64  `json:"id"`
	FullName      string `json:"full_name"`
	DefaultBranch string `json:"default_branch"`
	Private       bool   `json:"private"`
}

// ListIssueComments returns issue comments across up to 5 pages (500 comments max) so sticky comments
// can always be discovered and updated in-place even on busy PRs.
func (c *Client) ListIssueComments(ctx context.Context, owner, repo string, pullNumber int) ([]IssueCommentSummary, error) {
	var all []IssueCommentSummary
	for page := 1; page <= 5; page++ {
		url := fmt.Sprintf("%s/repos/%s/%s/issues/%d/comments?per_page=100&page=%d", strings.TrimRight(c.baseURL, "/"), owner, repo, pullNumber, page)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return nil, fmt.Errorf("failed creating list issue comments request: %w", err)
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		if c.token != "" {
			req.Header.Set("Authorization", "Bearer "+c.token)
		}
		req.Header.Set("X-GitHub-Api-Version", "2022-11-28")

		resp, err := c.httpClient.Do(req)
		if err != nil {
			return nil, fmt.Errorf("github list issue comments failed: %w", err)
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			resp.Body.Close()
			return nil, fmt.Errorf("github list issue comments rejected (HTTP %d): %s", resp.StatusCode, string(body))
		}
		var pageComments []IssueCommentSummary
		decErr := json.NewDecoder(resp.Body).Decode(&pageComments)
		resp.Body.Close()
		if decErr != nil {
			return nil, fmt.Errorf("failed decoding issue comments: %w", decErr)
		}
		all = append(all, pageComments...)
		if len(pageComments) < 100 {
			break
		}
	}
	return all, nil
}

// FindStickyIssueCommentID locates the earliest existing comment containing marker (e.g. stickyProgressMarker)
// so follow-up runs update the same thread in-place rather than spamming new comments.
func (c *Client) FindStickyIssueCommentID(ctx context.Context, owner, repo string, pullNumber int, marker string) (int64, error) {
	if strings.TrimSpace(marker) == "" {
		return 0, nil
	}
	comments, err := c.ListIssueComments(ctx, owner, repo, pullNumber)
	if err != nil {
		return 0, err
	}
	for _, cm := range comments {
		if strings.Contains(cm.Body, marker) {
			return cm.ID, nil
		}
	}
	return 0, nil
}

// ListPullRequestReviews fetches submitted PR reviews for duplicate/idempotency verification.
func (c *Client) ListPullRequestReviews(ctx context.Context, owner, repo string, pullNumber int) ([]PullReviewSummary, error) {
	var all []PullReviewSummary
	for page := 1; page <= 3; page++ {
		url := fmt.Sprintf("%s/repos/%s/%s/pulls/%d/reviews?per_page=100&page=%d", strings.TrimRight(c.baseURL, "/"), owner, repo, pullNumber, page)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return nil, fmt.Errorf("failed creating list reviews request: %w", err)
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		if c.token != "" {
			req.Header.Set("Authorization", "Bearer "+c.token)
		}
		req.Header.Set("X-GitHub-Api-Version", "2022-11-28")

		resp, err := c.httpClient.Do(req)
		if err != nil {
			return nil, fmt.Errorf("github list reviews failed: %w", err)
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			resp.Body.Close()
			return nil, fmt.Errorf("github list reviews rejected (HTTP %d): %s", resp.StatusCode, string(body))
		}
		var pageReviews []PullReviewSummary
		decErr := json.NewDecoder(resp.Body).Decode(&pageReviews)
		resp.Body.Close()
		if decErr != nil {
			return nil, fmt.Errorf("failed decoding pull reviews: %w", decErr)
		}
		all = append(all, pageReviews...)
		if len(pageReviews) < 100 {
			break
		}
	}
	return all, nil
}

// ListInstallationRepositories returns repositories accessible under the current installation token.
func (c *Client) ListInstallationRepositories(ctx context.Context) ([]InstallationRepositorySummary, error) {
	var repos []InstallationRepositorySummary
	for page := 1; page <= 5; page++ {
		url := fmt.Sprintf("%s/installation/repositories?per_page=100&page=%d", strings.TrimRight(c.baseURL, "/"), page)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return nil, fmt.Errorf("failed creating list installation repositories request: %w", err)
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		if c.token != "" {
			req.Header.Set("Authorization", "Bearer "+c.token)
		}
		req.Header.Set("X-GitHub-Api-Version", "2022-11-28")

		resp, err := c.httpClient.Do(req)
		if err != nil {
			return nil, fmt.Errorf("github list installation repositories failed: %w", err)
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			resp.Body.Close()
			return nil, fmt.Errorf("github list installation repositories rejected (HTTP %d): %s", resp.StatusCode, string(body))
		}
		var payload struct {
			Repositories []InstallationRepositorySummary `json:"repositories"`
		}
		decErr := json.NewDecoder(resp.Body).Decode(&payload)
		resp.Body.Close()
		if decErr != nil {
			return nil, fmt.Errorf("failed decoding installation repositories: %w", decErr)
		}
		repos = append(repos, payload.Repositories...)
		if len(payload.Repositories) < 100 {
			break
		}
	}
	return repos, nil
}
