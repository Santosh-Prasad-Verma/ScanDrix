package bitbucket

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/scandrix/backend/internal/platform/domain/contracts"
	"github.com/scandrix/backend/internal/platform/domain/types"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

func (s *BitbucketServerService) CountReactions(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int) ([]types.ReactionsInComments, error) {
	return []types.ReactionsInComments{}, nil
}

func (s *BitbucketServerService) AddReactionToPR(ctx context.Context, orgData types.OrganizationAndTeamData, repo types.RepositoryDescriptor, prNumber int, reaction string) error {
	return nil
}

func (s *BitbucketServerService) AddReactionToComment(ctx context.Context, orgData types.OrganizationAndTeamData, repo types.RepositoryDescriptor, prNumber int, commentID int64, reaction string) error {
	return nil
}

func (s *BitbucketServerService) RemoveReactionsFromPR(ctx context.Context, orgData types.OrganizationAndTeamData, repo types.RepositoryDescriptor, prNumber int, reactions []string) error {
	return nil
}

func (s *BitbucketServerService) RemoveReactionsFromComment(ctx context.Context, orgData types.OrganizationAndTeamData, repo types.RepositoryDescriptor, prNumber int, commentID int64, reactions []string) error {
	return nil
}

// -------------------------------------------------------------------------------------
// Comment Formatting
// -------------------------------------------------------------------------------------

func (s *BitbucketServerService) FormatReviewCommentBody(suggestion any, repoLanguage string, includeHeader, includeFooter bool) string {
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

func (s *BitbucketServerService) ResolveMrAuthorFromWebhookPayload(ctx context.Context, orgData types.OrganizationAndTeamData, payload any) (*types.PullRequestUser, error) {
	if m, ok := payload.(map[string]any); ok {
		if pr, ok := m["pullRequest"].(map[string]any); ok {
			if author, ok := pr["author"].(map[string]any); ok {
				if user, ok := author["user"].(map[string]any); ok {
					var idStr string
					if id, ok := user["id"].(float64); ok {
						idStr = strconv.FormatInt(int64(id), 10)
					}
					name, _ := user["name"].(string)
					displayName, _ := user["displayName"].(string)
					email, _ := user["emailAddress"].(string)
					return &types.PullRequestUser{
						ID:       idStr,
						Login:    name,
						Username: name,
						Name:     displayName,
						Email:    email,
					}, nil
				}
			}
		}
	}
	return nil, nil
}

func (s *BitbucketServerService) GetRecentRepositoryComments(ctx context.Context, orgData types.OrganizationAndTeamData, repo types.RepositoryDescriptor, limit int) ([]*types.PullRequestReviewComment, error) {
	if limit <= 0 {
		limit = 100
	}
	prs, err := s.GetPullRequests(ctx, orgData, &repo, "all", "", "")
	if err != nil {
		return nil, err
	}

	var results []*types.PullRequestReviewComment
	for _, pr := range prs {
		if len(results) >= limit {
			break
		}
		comments, err := s.GetPullRequestReviewComments(ctx, orgData, &repo, pr.Number)
		if err != nil {
			continue
		}
		for _, c := range comments {
			results = append(results, c)
			if len(results) >= limit {
				break
			}
		}
	}
	return results, nil
}

// -------------------------------------------------------------------------------------
// Wave 6 Triage & Verify SCM Extensions
// -------------------------------------------------------------------------------------

func withBitbucketServerTokenOverride(orgData types.OrganizationAndTeamData, tokenOverride string) types.OrganizationAndTeamData {
	if strings.TrimSpace(tokenOverride) != "" {
		orgData.AuthToken = tokenOverride
	}
	return orgData
}

func (s *BitbucketServerService) ClosePullRequest(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, tokenOverride string) error {
	projectKey, repoSlug := s.parseProjectRepo(repo)
	if projectKey == "" || repoSlug == "" {
		return errors.New("bitbucket server close pr: repo missing")
	}
	effectiveOrg := withBitbucketServerTokenOverride(orgData, tokenOverride)

	prEndpoint := fmt.Sprintf("/rest/api/1.0/projects/%s/repos/%s/pull-requests/%d", url.PathEscape(projectKey), url.PathEscape(repoSlug), prNumber)
	raw, _, err := s.executeRequest(ctx, effectiveOrg, http.MethodGet, prEndpoint, nil)
	if err != nil {
		return err
	}
	var prMeta struct {
		Version int `json:"version"`
	}
	if err := json.Unmarshal(raw, &prMeta); err != nil {
		return fmt.Errorf("failed to decode bitbucket server pr version: %w", err)
	}

	declineEndpoint := fmt.Sprintf("/rest/api/1.0/projects/%s/repos/%s/pull-requests/%d/decline?version=%d", url.PathEscape(projectKey), url.PathEscape(repoSlug), prNumber, prMeta.Version)
	_, _, err = s.executeRequest(ctx, effectiveOrg, http.MethodPost, declineEndpoint, nil)
	return err
}

func (s *BitbucketServerService) AddLabels(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, labels []string, tokenOverride string) error {
	return fmt.Errorf("%w: bitbucket server does not support PR labels", contracts.ErrCapabilityUnsupported)
}

func (s *BitbucketServerService) RemoveLabels(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, labels []string, tokenOverride string) error {
	return fmt.Errorf("%w: bitbucket server does not support PR labels", contracts.ErrCapabilityUnsupported)
}

func (s *BitbucketServerService) ListCheckRuns(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, headSHA string, tokenOverride string) (types.CheckRollupResult, error) {
	if strings.TrimSpace(headSHA) == "" {
		return types.CheckRollupResult{State: "unknown"}, errors.New("headSHA is required")
	}
	effectiveOrg := withBitbucketServerTokenOverride(orgData, tokenOverride)
	const maxPages = 5
	start := 0
	var checks []types.CheckRunDetail
	truncated := false

	for page := 1; page <= maxPages; page++ {
		endpoint := fmt.Sprintf("/rest/build-status/1.0/commits/%s?limit=100&start=%d", url.PathEscape(headSHA), start)
		raw, _, err := s.executeRequest(ctx, effectiveOrg, http.MethodGet, endpoint, nil)
		if err != nil {
			return types.CheckRollupResult{State: "unknown"}, err
		}
		var resp struct {
			Values []struct {
				Key       string `json:"key"`
				Name      string `json:"name"`
				State     string `json:"state"`
				URL       string `json:"url"`
				DateAdded int64  `json:"dateAdded"`
			} `json:"values"`
			IsLastPage    bool `json:"isLastPage"`
			NextPageStart int  `json:"nextPageStart"`
		}
		if err := json.Unmarshal(raw, &resp); err != nil {
			return types.CheckRollupResult{State: "unknown"}, fmt.Errorf("failed to decode bitbucket server build statuses: %w", err)
		}
		for _, v := range resp.Values {
			runStatus := "completed"
			conclusion := ""
			switch strings.ToUpper(v.State) {
			case "INPROGRESS":
				runStatus = "in_progress"
			case "SUCCESSFUL":
				conclusion = "success"
			case "FAILED":
				conclusion = "failure"
			}
			name := v.Name
			if name == "" {
				name = v.Key
			}
			var started *time.Time
			if v.DateAdded > 0 {
				t := time.UnixMilli(v.DateAdded).UTC()
				started = &t
			}
			checks = append(checks, types.CheckRunDetail{
				ID:         v.Key,
				Name:       name,
				Status:     runStatus,
				Conclusion: conclusion,
				DetailsURL: v.URL,
				StartedAt:  started,
			})
		}
		if resp.IsLastPage || len(resp.Values) == 0 {
			break
		}
		if page == maxPages {
			truncated = true
			break
		}
		start = resp.NextPageStart
	}

	hasFail, hasPending, hasPass := false, false, false
	for _, c := range checks {
		switch c.Conclusion {
		case "failure":
			hasFail = true
		case "success":
			hasPass = true
		}
		if c.Status != "completed" {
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

	return types.CheckRollupResult{
		State:     state,
		Truncated: truncated,
		Total:     len(checks),
		Checks:    checks,
	}, nil
}

func (s *BitbucketServerService) EnqueueMergeQueue(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, headSHA string, tokenOverride string) (types.MergeQueueResult, error) {
	return types.MergeQueueResult{}, fmt.Errorf("%w: bitbucket server does not support merge queue", contracts.ErrCapabilityUnsupported)
}

func (s *BitbucketServerService) CompareCommits(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, baseRef, headSHA string, checkPaths []string, tokenOverride string) (types.CommitCompareResult, error) {
	projectKey, repoSlug := s.parseProjectRepo(repo)
	if projectKey == "" || repoSlug == "" {
		return types.CommitCompareResult{}, errors.New("bitbucket server CompareCommits: repo missing")
	}
	effectiveOrg := withBitbucketServerTokenOverride(orgData, tokenOverride)

	aheadQ := url.Values{}
	aheadQ.Set("since", baseRef)
	aheadQ.Set("until", headSHA)
	aheadQ.Set("limit", "100")
	aheadEndpoint := fmt.Sprintf("/rest/api/1.0/projects/%s/repos/%s/commits?%s",
		url.PathEscape(projectKey), url.PathEscape(repoSlug), aheadQ.Encode())
	aheadRaw, _, err := s.executeRequest(ctx, effectiveOrg, http.MethodGet, aheadEndpoint, nil)
	if err != nil {
		return types.CommitCompareResult{}, err
	}
	var aheadResp struct {
		Values []json.RawMessage `json:"values"`
	}
	if err := json.Unmarshal(aheadRaw, &aheadResp); err != nil {
		return types.CommitCompareResult{}, fmt.Errorf("failed decoding bitbucket server ahead commits: %w", err)
	}

	behindQ := url.Values{}
	behindQ.Set("since", headSHA)
	behindQ.Set("until", baseRef)
	behindQ.Set("limit", "100")
	behindEndpoint := fmt.Sprintf("/rest/api/1.0/projects/%s/repos/%s/commits?%s",
		url.PathEscape(projectKey), url.PathEscape(repoSlug), behindQ.Encode())
	behindRaw, _, err := s.executeRequest(ctx, effectiveOrg, http.MethodGet, behindEndpoint, nil)
	if err != nil {
		return types.CommitCompareResult{}, err
	}
	var behindResp struct {
		Values []json.RawMessage `json:"values"`
	}
	if err := json.Unmarshal(behindRaw, &behindResp); err != nil {
		return types.CommitCompareResult{}, fmt.Errorf("failed decoding bitbucket server behind commits: %w", err)
	}

	var missing []string
	for _, p := range checkPaths {
		trimmed := strings.TrimPrefix(strings.TrimSpace(p), "/")
		if trimmed == "" {
			continue
		}
		bq := url.Values{}
		bq.Set("at", baseRef)
		browseEndpoint := fmt.Sprintf("/rest/api/1.0/projects/%s/repos/%s/browse/%s?%s",
			url.PathEscape(projectKey), url.PathEscape(repoSlug), trimmed, bq.Encode())
		if _, statusCode, fErr := s.executeRequest(ctx, effectiveOrg, http.MethodGet, browseEndpoint, nil); fErr != nil {
			if statusCode == http.StatusNotFound {
				missing = append(missing, p)
				continue
			}
			return types.CommitCompareResult{}, fErr
		}
	}

	aheadBy := len(aheadResp.Values)
	behindBy := len(behindResp.Values)
	status := "identical"
	switch {
	case aheadBy > 0 && behindBy > 0:
		status = "diverged"
	case aheadBy > 0:
		status = "ahead"
	case behindBy > 0:
		status = "behind"
	}
	return types.CommitCompareResult{
		AheadBy:          aheadBy,
		BehindBy:         behindBy,
		Status:           status,
		BaseFilesMissing: missing,
	}, nil
}

func (s *BitbucketServerService) GetFileCommitHistory(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, branch string, paths []string, limit int, tokenOverride string) ([]types.FileCommitAuthor, error) {
	projectKey, repoSlug := s.parseProjectRepo(repo)
	if projectKey == "" || repoSlug == "" {
		return nil, errors.New("bitbucket server GetFileCommitHistory: repo missing")
	}
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}
	effectiveOrg := withBitbucketServerTokenOverride(orgData, tokenOverride)

	var out []types.FileCommitAuthor
	for _, p := range paths {
		trimmed := strings.TrimPrefix(strings.TrimSpace(p), "/")
		if trimmed == "" {
			continue
		}
		q := url.Values{}
		q.Set("path", trimmed)
		if strings.TrimSpace(branch) != "" {
			q.Set("until", strings.TrimSpace(branch))
		}
		q.Set("limit", strconv.Itoa(limit))
		endpoint := fmt.Sprintf("/rest/api/1.0/projects/%s/repos/%s/commits?%s",
			url.PathEscape(projectKey), url.PathEscape(repoSlug), q.Encode())
		raw, _, err := s.executeRequest(ctx, effectiveOrg, http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, err
		}
		var resp struct {
			Values []struct {
				AuthorTimestamp int64 `json:"authorTimestamp"`
				Author          struct {
					Name         string `json:"name"`
					EmailAddress string `json:"emailAddress"`
					DisplayName  string `json:"displayName"`
				} `json:"author"`
			} `json:"values"`
		}
		if err := json.Unmarshal(raw, &resp); err != nil {
			return nil, fmt.Errorf("failed decoding bitbucket server commit history: %w", err)
		}

		byAuthor := make(map[string]*types.FileCommitAuthor)
		for _, c := range resp.Values {
			login := strings.TrimSpace(c.Author.Name)
			email := strings.TrimSpace(c.Author.EmailAddress)
			name := strings.TrimSpace(c.Author.DisplayName)
			if name == "" {
				name = login
			}
			key := login
			if key == "" {
				key = email
			}
			if key == "" {
				continue
			}
			agg, exists := byAuthor[key]
			if !exists {
				agg = &types.FileCommitAuthor{
					Path:        strings.TrimSpace(p),
					AuthorLogin: login,
					AuthorName:  name,
					AuthorEmail: email,
				}
				byAuthor[key] = agg
			}
			agg.CommitCount++
			if c.AuthorTimestamp > 0 {
				ts := time.UnixMilli(c.AuthorTimestamp).UTC()
				if ts.After(agg.LastCommit) {
					agg.LastCommit = ts
				}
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

func (s *BitbucketServerService) ListAccessibleRepositories(ctx context.Context, userOAuthToken string) ([]string, error) {
	return nil, fmt.Errorf("%w: bitbucket server base URL cannot be inferred from OAuth token", contracts.ErrCapabilityUnsupported)
}
