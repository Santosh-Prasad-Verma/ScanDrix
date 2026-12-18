package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/scandrix/backend/internal/platform/domain/types"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// -------------------------------------------------------------------------------------
// Review Comment Formatting
// -------------------------------------------------------------------------------------

func (s *GitHubService) FormatReviewCommentBody(suggestion any, repoLanguage string, includeHeader, includeFooter bool) string {
	var sb strings.Builder

	if includeHeader {
		sb.WriteString("<!-- drixy-codereview -->\n")
		sb.WriteString("### 🛡️ ScanDrix AI Review Suggestion\n\n")
	}

	if text, ok := suggestion.(string); ok {
		sb.WriteString(text)
	} else if data, err := json.MarshalIndent(suggestion, "", "  "); err == nil {
		sb.WriteString("```json\n")
		sb.WriteString(string(data))
		sb.WriteString("\n```")
	}

	if includeFooter {
		sb.WriteString("\n\n---\n*Automated review by [ScanDrix](https://scandrix.dev)*")
	}

	return sb.String()
}

func (s *GitHubService) ResolveMrAuthorFromWebhookPayload(ctx context.Context, orgData types.OrganizationAndTeamData, payload any) (*types.PullRequestUser, error) {
	if m, ok := payload.(map[string]any); ok {
		if pr, ok := m["pull_request"].(map[string]any); ok {
			if u, ok := pr["user"].(map[string]any); ok {
				var idStr string
				if id, ok := u["id"].(float64); ok {
					idStr = strconv.FormatInt(int64(id), 10)
				}
				login, _ := u["login"].(string)
				avatar, _ := u["avatar_url"].(string)
				return &types.PullRequestUser{
					ID:        idStr,
					Login:     login,
					Username:  login,
					AvatarURL: avatar,
				}, nil
			}
		}
	}
	return nil, nil
}

func (s *GitHubService) GetRecentRepositoryComments(ctx context.Context, orgData types.OrganizationAndTeamData, repo types.RepositoryDescriptor, limit int) ([]*types.PullRequestReviewComment, error) {
	if limit <= 0 {
		limit = 100
	}
	token, err := s.resolveToken(ctx, orgData)
	if err != nil {
		return nil, err
	}

	owner, repoName, _ := s.resolveOwnerRepo(orgData, &repo)
	apiPath := fmt.Sprintf("/repos/%s/%s/pulls/comments?sort=created&direction=desc&per_page=%d", owner, repoName, limit)

	var rawComments []struct {
		ID        int64     `json:"id"`
		Body      string    `json:"body"`
		Path      string    `json:"path"`
		CreatedAt time.Time `json:"created_at"`
		User      struct {
			Login     string `json:"login"`
			AvatarURL string `json:"avatar_url"`
		} `json:"user"`
	}

	if err := s.executeRequest(ctx, token, http.MethodGet, apiPath, nil, &rawComments); err != nil {
		return nil, err
	}

	results := make([]*types.PullRequestReviewComment, len(rawComments))
	for i, rc := range rawComments {
		results[i] = &types.PullRequestReviewComment{
			ID:   strconv.FormatInt(rc.ID, 10),
			Body: rc.Body,
			Path: rc.Path,
			Author: &types.PullRequestCommentAuthor{
				Username: rc.User.Login,
				Name:     rc.User.Login,
			},
			CreatedAt: rc.CreatedAt.Format(time.RFC3339),
		}
	}

	return results, nil
}

// -------------------------------------------------------------------------------------
// Wave 6 Triage & Verify SCM Extensions
// -------------------------------------------------------------------------------------

func (s *GitHubService) ClosePullRequest(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, tokenOverride string) error {
	token, err := s.resolveToken(ctx, withTokenOverride(orgData, tokenOverride))
	if err != nil {
		return err
	}
	owner, repoName, err := s.resolveOwnerRepo(orgData, repo)
	if err != nil {
		return err
	}
	apiPath := fmt.Sprintf("/repos/%s/%s/pulls/%d", owner, repoName, prNumber)
	return s.executeRequest(ctx, token, http.MethodPatch, apiPath, map[string]string{"state": "closed"}, nil)
}

func (s *GitHubService) AddLabels(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, labels []string, tokenOverride string) error {
	if len(labels) == 0 {
		return nil
	}
	token, err := s.resolveToken(ctx, withTokenOverride(orgData, tokenOverride))
	if err != nil {
		return err
	}
	owner, repoName, err := s.resolveOwnerRepo(orgData, repo)
	if err != nil {
		return err
	}
	apiPath := fmt.Sprintf("/repos/%s/%s/issues/%d/labels", owner, repoName, prNumber)
	return s.executeRequest(ctx, token, http.MethodPost, apiPath, map[string][]string{"labels": labels}, nil)
}

func (s *GitHubService) RemoveLabels(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, labels []string, tokenOverride string) error {
	if len(labels) == 0 {
		return nil
	}
	token, err := s.resolveToken(ctx, withTokenOverride(orgData, tokenOverride))
	if err != nil {
		return err
	}
	owner, repoName, err := s.resolveOwnerRepo(orgData, repo)
	if err != nil {
		return err
	}
	for _, label := range labels {
		if strings.TrimSpace(label) == "" {
			continue
		}
		apiPath := fmt.Sprintf("/repos/%s/%s/issues/%d/labels/%s", owner, repoName, prNumber, url.PathEscape(label))
		if err := s.executeRequest(ctx, token, http.MethodDelete, apiPath, nil, nil); err != nil {
			var apiErr *githubAPIError
			if errors.As(err, &apiErr) && apiErr.statusCode == http.StatusNotFound {
				continue
			}
			return err
		}
	}
	return nil
}

func (s *GitHubService) ListCheckRuns(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, headSHA string, tokenOverride string) (types.CheckRollupResult, error) {
	if strings.TrimSpace(headSHA) == "" {
		return types.CheckRollupResult{State: "unknown"}, errors.New("headSHA is required")
	}
	token, err := s.resolveToken(ctx, withTokenOverride(orgData, tokenOverride))
	if err != nil {
		return types.CheckRollupResult{State: "unknown"}, err
	}
	owner, repoName, err := s.resolveOwnerRepo(orgData, repo)
	if err != nil {
		return types.CheckRollupResult{State: "unknown"}, err
	}

	const maxPages = 5
	var checks []types.CheckRunDetail
	totalCheckRuns := 0
	truncated := false

	for page := 1; page <= maxPages; page++ {
		apiPath := fmt.Sprintf("/repos/%s/%s/commits/%s/check-runs?per_page=100&page=%d", owner, repoName, url.PathEscape(headSHA), page)
		var resp struct {
			TotalCount int `json:"total_count"`
			CheckRuns  []struct {
				ID          int64      `json:"id"`
				Name        string     `json:"name"`
				Status      string     `json:"status"`
				Conclusion  string     `json:"conclusion"`
				DetailsURL  string     `json:"details_url"`
				HTMLURL     string     `json:"html_url"`
				StartedAt   *time.Time `json:"started_at"`
				CompletedAt *time.Time `json:"completed_at"`
			} `json:"check_runs"`
		}
		if err := s.executeRequest(ctx, token, http.MethodGet, apiPath, nil, &resp); err != nil {
			return types.CheckRollupResult{State: "unknown"}, err
		}
		totalCheckRuns = resp.TotalCount
		for _, cr := range resp.CheckRuns {
			detailsURL := cr.DetailsURL
			if detailsURL == "" {
				detailsURL = cr.HTMLURL
			}
			checks = append(checks, types.CheckRunDetail{
				ID:          strconv.FormatInt(cr.ID, 10),
				Name:        cr.Name,
				Status:      cr.Status,
				Conclusion:  cr.Conclusion,
				DetailsURL:  detailsURL,
				StartedAt:   cr.StartedAt,
				CompletedAt: cr.CompletedAt,
			})
		}
		if len(resp.CheckRuns) == 0 || (totalCheckRuns > 0 && len(checks) >= totalCheckRuns) || len(resp.CheckRuns) < 100 {
			break
		}
		if page == maxPages {
			truncated = true
		}
	}
	if totalCheckRuns > len(checks) {
		truncated = true
	}

	statusPath := fmt.Sprintf("/repos/%s/%s/commits/%s/status?per_page=100", owner, repoName, url.PathEscape(headSHA))
	var statusResp struct {
		Statuses []struct {
			ID        int64     `json:"id"`
			Context   string    `json:"context"`
			State     string    `json:"state"`
			TargetURL string    `json:"target_url"`
			UpdatedAt time.Time `json:"updated_at"`
		} `json:"statuses"`
	}
	if err := s.executeRequest(ctx, token, http.MethodGet, statusPath, nil, &statusResp); err != nil {
		return types.CheckRollupResult{State: "unknown"}, err
	}
	for _, st := range statusResp.Statuses {
		runStatus := "completed"
		conclusion := st.State
		switch strings.ToLower(st.State) {
		case "pending":
			runStatus = "in_progress"
			conclusion = ""
		case "error":
			conclusion = "failure"
		}
		updatedAt := st.UpdatedAt
		checks = append(checks, types.CheckRunDetail{
			ID:          "status-" + strconv.FormatInt(st.ID, 10),
			Name:        st.Context,
			Status:      runStatus,
			Conclusion:  conclusion,
			DetailsURL:  st.TargetURL,
			CompletedAt: &updatedAt,
		})
	}

	hasFail, hasPending, hasPass := false, false, false
	for _, c := range checks {
		concl := strings.ToLower(c.Conclusion)
		st := strings.ToLower(c.Status)
		switch concl {
		case "failure", "timed_out", "action_required", "startup_failure", "stale":
			hasFail = true
		case "success", "neutral", "skipped":
			hasPass = true
		}
		if st != "completed" {
			hasPending = true
		}
	}

	state := "unknown"
	switch {
	case hasFail:
		state = "fail"
	case truncated:
		state = "truncated"
	case hasPending:
		state = "pending"
	case hasPass:
		state = "pass"
	}

	total := totalCheckRuns + len(statusResp.Statuses)
	if total < len(checks) {
		total = len(checks)
	}

	return types.CheckRollupResult{
		State:     state,
		Truncated: truncated,
		Total:     total,
		Checks:    checks,
	}, nil
}

func (s *GitHubService) EnqueueMergeQueue(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, headSHA string, tokenOverride string) (types.MergeQueueResult, error) {
	token, err := s.resolveToken(ctx, withTokenOverride(orgData, tokenOverride))
	if err != nil {
		return types.MergeQueueResult{}, err
	}
	owner, repoName, err := s.resolveOwnerRepo(orgData, repo)
	if err != nil {
		return types.MergeQueueResult{}, err
	}

	var prIDResp struct {
		Data struct {
			Repository struct {
				PullRequest struct {
					ID string `json:"id"`
				} `json:"pullRequest"`
			} `json:"repository"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	idQuery := `query($owner:String!,$name:String!,$num:Int!){repository(owner:$owner,name:$name){pullRequest(number:$num){id}}}`
	if err := s.executeRequest(ctx, token, http.MethodPost, s.graphqlURL, map[string]any{
		"query":     idQuery,
		"variables": map[string]any{"owner": owner, "name": repoName, "num": prNumber},
	}, &prIDResp); err != nil {
		return types.MergeQueueResult{}, err
	}
	if len(prIDResp.Errors) > 0 {
		return types.MergeQueueResult{State: "rejected", Message: prIDResp.Errors[0].Message}, fmt.Errorf("github graphql error: %s", prIDResp.Errors[0].Message)
	}
	prNodeID := prIDResp.Data.Repository.PullRequest.ID
	if prNodeID == "" {
		return types.MergeQueueResult{State: "rejected", Message: "pull request node id not found"}, errors.New("github pull request node id not found")
	}

	mutQuery := `mutation($prId:ID!){enqueuePullRequest(input:{pullRequestId:$prId}){mergeQueueEntry{state position}}}`
	vars := map[string]any{"prId": prNodeID}
	if strings.TrimSpace(headSHA) != "" {
		mutQuery = `mutation($prId:ID!,$headOid:GitObjectID){enqueuePullRequest(input:{pullRequestId:$prId,expectedHeadOid:$headOid}){mergeQueueEntry{state position}}}`
		vars["headOid"] = headSHA
	}

	var mutResp struct {
		Data struct {
			EnqueuePullRequest struct {
				MergeQueueEntry struct {
					State    string `json:"state"`
					Position int    `json:"position"`
				} `json:"mergeQueueEntry"`
			} `json:"enqueuePullRequest"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := s.executeRequest(ctx, token, http.MethodPost, s.graphqlURL, map[string]any{
		"query":     mutQuery,
		"variables": vars,
	}, &mutResp); err != nil {
		return types.MergeQueueResult{}, err
	}
	if len(mutResp.Errors) > 0 {
		return types.MergeQueueResult{State: "rejected", Message: mutResp.Errors[0].Message}, fmt.Errorf("github enqueue merge queue failed: %s", mutResp.Errors[0].Message)
	}

	entry := mutResp.Data.EnqueuePullRequest.MergeQueueEntry
	state := strings.ToLower(entry.State)
	if state == "" {
		state = "queued"
	}
	return types.MergeQueueResult{
		Queued:   state == "queued" || state == "awaiting_checks" || state == "mergeable",
		State:    state,
		Position: entry.Position,
	}, nil
}

func (s *GitHubService) CompareCommits(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, baseRef, headSHA string, checkPaths []string, tokenOverride string) (types.CommitCompareResult, error) {
	token, err := s.resolveToken(ctx, withTokenOverride(orgData, tokenOverride))
	if err != nil {
		return types.CommitCompareResult{}, err
	}
	owner, repoName, err := s.resolveOwnerRepo(orgData, repo)
	if err != nil {
		return types.CommitCompareResult{}, err
	}

	apiPath := fmt.Sprintf("/repos/%s/%s/compare/%s...%s", owner, repoName, url.PathEscape(baseRef), url.PathEscape(headSHA))
	var comp struct {
		AheadBy  int    `json:"ahead_by"`
		BehindBy int    `json:"behind_by"`
		Status   string `json:"status"`
	}
	if err := s.executeRequest(ctx, token, http.MethodGet, apiPath, nil, &comp); err != nil {
		return types.CommitCompareResult{}, err
	}

	var missing []string
	for _, p := range checkPaths {
		trimmed := strings.TrimPrefix(strings.TrimSpace(p), "/")
		if trimmed == "" {
			continue
		}
		contentPath := fmt.Sprintf("/repos/%s/%s/contents/%s?ref=%s", owner, repoName, trimmed, url.QueryEscape(baseRef))
		if err := s.executeRequest(ctx, token, http.MethodGet, contentPath, nil, nil); err != nil {
			var apiErr *githubAPIError
			if errors.As(err, &apiErr) && apiErr.statusCode == http.StatusNotFound {
				missing = append(missing, p)
				continue
			}
			return types.CommitCompareResult{}, err
		}
	}

	return types.CommitCompareResult{
		AheadBy:          comp.AheadBy,
		BehindBy:         comp.BehindBy,
		Status:           comp.Status,
		BaseFilesMissing: missing,
	}, nil
}

func (s *GitHubService) GetFileCommitHistory(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, branch string, paths []string, limit int, tokenOverride string) ([]types.FileCommitAuthor, error) {
	token, err := s.resolveToken(ctx, withTokenOverride(orgData, tokenOverride))
	if err != nil {
		return nil, err
	}
	owner, repoName, err := s.resolveOwnerRepo(orgData, repo)
	if err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}

	var out []types.FileCommitAuthor
	for _, p := range paths {
		trimmed := strings.TrimSpace(p)
		if trimmed == "" {
			continue
		}
		q := url.Values{}
		if strings.TrimSpace(branch) != "" {
			q.Set("sha", branch)
		}
		q.Set("path", trimmed)
		q.Set("per_page", strconv.Itoa(limit))
		apiPath := fmt.Sprintf("/repos/%s/%s/commits?%s", owner, repoName, q.Encode())

		var rawCommits []struct {
			Commit struct {
				Author struct {
					Name  string    `json:"name"`
					Email string    `json:"email"`
					Date  time.Time `json:"date"`
				} `json:"author"`
			} `json:"commit"`
			Author *struct {
				Login string `json:"login"`
			} `json:"author"`
		}
		if err := s.executeRequest(ctx, token, http.MethodGet, apiPath, nil, &rawCommits); err != nil {
			return nil, err
		}

		byAuthor := make(map[string]*types.FileCommitAuthor)
		for _, c := range rawCommits {
			login := ""
			if c.Author != nil {
				login = c.Author.Login
			}
			key := login
			if key == "" {
				key = c.Commit.Author.Email
			}
			if key == "" {
				key = c.Commit.Author.Name
			}
			agg, exists := byAuthor[key]
			if !exists {
				agg = &types.FileCommitAuthor{
					Path:        trimmed,
					AuthorLogin: login,
					AuthorName:  c.Commit.Author.Name,
					AuthorEmail: c.Commit.Author.Email,
				}
				byAuthor[key] = agg
			}
			agg.CommitCount++
			if c.Commit.Author.Date.After(agg.LastCommit) {
				agg.LastCommit = c.Commit.Author.Date
			}
		}
		for _, agg := range byAuthor {
			out = append(out, *agg)
		}
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].Path != out[j].Path {
			return out[i].Path < out[j].Path
		}
		if out[i].CommitCount != out[j].CommitCount {
			return out[i].CommitCount > out[j].CommitCount
		}
		return out[i].LastCommit.After(out[j].LastCommit)
	})
	return out, nil
}

func (s *GitHubService) ListAccessibleRepositories(ctx context.Context, userOAuthToken string) ([]string, error) {
	token := strings.TrimSpace(userOAuthToken)
	if token == "" {
		return nil, errors.New("user OAuth token is required")
	}

	const maxPages = 20
	var repos []string
	for page := 1; page <= maxPages; page++ {
		apiPath := fmt.Sprintf("/user/repos?per_page=100&affiliation=owner,collaborator,organization_member&page=%d", page)
		var rawRepos []struct {
			FullName string `json:"full_name"`
			Archived bool   `json:"archived"`
		}
		if err := s.executeRequest(ctx, token, http.MethodGet, apiPath, nil, &rawRepos); err != nil {
			return nil, err
		}
		for _, r := range rawRepos {
			if r.Archived || r.FullName == "" {
				continue
			}
			repos = append(repos, r.FullName)
		}
		if len(rawRepos) < 100 {
			break
		}
	}
	return repos, nil
}
