package azuredevops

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

func (s *AzureDevOpsService) CountReactions(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int) ([]types.ReactionsInComments, error) {
	token := s.extractToken(orgData)
	org, project, repoID := s.parseOrgProjectRepo(orgData, repo)

	threads, err := s.requestHelper.GetPullRequestComments(ctx, org, token, project, repoID, prNumber)
	if err != nil {
		return nil, err
	}

	// Azure DevOps doesn't have native reactions; count "likes" from comment votes
	// Track thumbs up/down code blocks in comment bodies as a proxy
	reactionCounts := make(map[string]int)
	for _, t := range threads {
		for _, c := range t.Comments {
			if strings.Contains(c.Content, "👍") {
				reactionCounts["thumbsUp"]++
			}
			if strings.Contains(c.Content, "👎") {
				reactionCounts["thumbsDown"]++
			}
		}
	}

	var result []types.ReactionsInComments
	for reaction, count := range reactionCounts {
		result = append(result, types.ReactionsInComments{
			Reaction: reaction,
			Count:    count,
		})
	}

	return result, nil
}

func (s *AzureDevOpsService) AddReactionToPR(ctx context.Context, orgData types.OrganizationAndTeamData, repo types.RepositoryDescriptor, prNumber int, reaction string) error {
	return nil
}

func (s *AzureDevOpsService) AddReactionToComment(ctx context.Context, orgData types.OrganizationAndTeamData, repo types.RepositoryDescriptor, prNumber int, commentID int64, reaction string) error {
	return nil
}

func (s *AzureDevOpsService) RemoveReactionsFromPR(ctx context.Context, orgData types.OrganizationAndTeamData, repo types.RepositoryDescriptor, prNumber int, reactions []string) error {
	return nil
}

func (s *AzureDevOpsService) RemoveReactionsFromComment(ctx context.Context, orgData types.OrganizationAndTeamData, repo types.RepositoryDescriptor, prNumber int, commentID int64, reactions []string) error {
	return nil
}

// -------------------------------------------------------------------------------------
// Comment Formatting
// -------------------------------------------------------------------------------------

func (s *AzureDevOpsService) FormatReviewCommentBody(suggestion any, repoLanguage string, includeHeader, includeFooter bool) string {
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

func (s *AzureDevOpsService) ResolveMrAuthorFromWebhookPayload(ctx context.Context, orgData types.OrganizationAndTeamData, payload any) (*types.PullRequestUser, error) {
	if m, ok := payload.(map[string]any); ok {
		if res, ok := m["resource"].(map[string]any); ok {
			if createdBy, ok := res["createdBy"].(map[string]any); ok {
				idStr, _ := createdBy["id"].(string)
				displayName, _ := createdBy["displayName"].(string)
				uniqueName, _ := createdBy["uniqueName"].(string)
				var avatar string
				if links, ok := createdBy["_links"].(map[string]any); ok {
					if av, ok := links["avatar"].(map[string]any); ok {
						avatar, _ = av["href"].(string)
					}
				}
				return &types.PullRequestUser{
					ID:        idStr,
					Login:     uniqueName,
					Username:  uniqueName,
					Name:      displayName,
					AvatarURL: avatar,
				}, nil
			}
		}
	}
	return nil, nil
}

func (s *AzureDevOpsService) GetRecentRepositoryComments(ctx context.Context, orgData types.OrganizationAndTeamData, repo types.RepositoryDescriptor, limit int) ([]*types.PullRequestReviewComment, error) {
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

func (s *AzureDevOpsService) ClosePullRequest(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, tokenOverride string) error {
	if strings.TrimSpace(tokenOverride) != "" {
		orgData.AuthToken = tokenOverride
	}
	token := s.extractToken(orgData)
	org, project, repoID := s.parseOrgProjectRepo(orgData, repo)
	if org == "" || project == "" || repoID == "" {
		return errors.New("azure devops ClosePullRequest: org/project/repo required")
	}
	return s.requestHelper.AbandonPullRequest(ctx, org, token, project, repoID, prNumber)
}

func (s *AzureDevOpsService) AddLabels(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, labels []string, tokenOverride string) error {
	if strings.TrimSpace(tokenOverride) != "" {
		orgData.AuthToken = tokenOverride
	}
	token := s.extractToken(orgData)
	org, project, repoID := s.parseOrgProjectRepo(orgData, repo)
	if org == "" || project == "" || repoID == "" {
		return errors.New("azure devops AddLabels: org/project/repo required")
	}
	for _, raw := range labels {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		apiPath := fmt.Sprintf("/%s/_apis/git/repositories/%s/pullRequests/%d/labels?api-version=7.1",
			url.PathEscape(project), url.PathEscape(repoID), prNumber)
		_, statusCode, err := s.requestHelper.doRequest(ctx, org, token, http.MethodPost, apiPath, map[string]string{"name": name})
		if err != nil && statusCode != http.StatusConflict {
			return err
		}
	}
	return nil
}

func (s *AzureDevOpsService) RemoveLabels(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, labels []string, tokenOverride string) error {
	if strings.TrimSpace(tokenOverride) != "" {
		orgData.AuthToken = tokenOverride
	}
	token := s.extractToken(orgData)
	org, project, repoID := s.parseOrgProjectRepo(orgData, repo)
	if org == "" || project == "" || repoID == "" {
		return errors.New("azure devops RemoveLabels: org/project/repo required")
	}
	want := make(map[string]bool)
	for _, raw := range labels {
		if trimmed := strings.TrimSpace(raw); trimmed != "" {
			want[strings.ToLower(trimmed)] = true
		}
	}
	if len(want) == 0 {
		return nil
	}
	listPath := fmt.Sprintf("/%s/_apis/git/repositories/%s/pullRequests/%d/labels?api-version=7.1",
		url.PathEscape(project), url.PathEscape(repoID), prNumber)
	data, _, err := s.requestHelper.doRequest(ctx, org, token, http.MethodGet, listPath, nil)
	if err != nil {
		return err
	}
	var resp struct {
		Value []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"value"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return fmt.Errorf("failed decoding azure devops PR labels: %w", err)
	}
	for _, lbl := range resp.Value {
		if !want[strings.ToLower(strings.TrimSpace(lbl.Name))] {
			continue
		}
		targetID := lbl.ID
		if targetID == "" {
			targetID = lbl.Name
		}
		delPath := fmt.Sprintf("/%s/_apis/git/repositories/%s/pullRequests/%d/labels/%s?api-version=7.1",
			url.PathEscape(project), url.PathEscape(repoID), prNumber, url.PathEscape(targetID))
		_, statusCode, dErr := s.requestHelper.doRequest(ctx, org, token, http.MethodDelete, delPath, nil)
		if dErr != nil && statusCode != http.StatusNotFound {
			return dErr
		}
	}
	return nil
}

func (s *AzureDevOpsService) ListCheckRuns(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, headSHA string, tokenOverride string) (types.CheckRollupResult, error) {
	if strings.TrimSpace(headSHA) == "" {
		return types.CheckRollupResult{State: "unknown"}, errors.New("headSHA is required")
	}
	if strings.TrimSpace(tokenOverride) != "" {
		orgData.AuthToken = tokenOverride
	}
	token := s.extractToken(orgData)
	org, project, repoID := s.parseOrgProjectRepo(orgData, repo)
	if org == "" || project == "" || repoID == "" {
		return types.CheckRollupResult{State: "unknown"}, errors.New("azure devops ListCheckRuns: org/project/repo required")
	}

	apiPath := fmt.Sprintf("/%s/_apis/git/repositories/%s/commits/%s/statuses?api-version=7.1",
		url.PathEscape(project), url.PathEscape(repoID), url.PathEscape(headSHA))
	data, _, err := s.requestHelper.doRequest(ctx, org, token, http.MethodGet, apiPath, nil)
	if err != nil {
		return types.CheckRollupResult{State: "unknown"}, err
	}
	var resp struct {
		Value []struct {
			ID           int       `json:"id"`
			State        string    `json:"state"`
			Description  string    `json:"description"`
			TargetURL    string    `json:"targetUrl"`
			CreationDate time.Time `json:"creationDate"`
			UpdatedDate  time.Time `json:"updatedDate"`
			Context      struct {
				Name  string `json:"name"`
				Genre string `json:"genre"`
			} `json:"context"`
		} `json:"value"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return types.CheckRollupResult{State: "unknown"}, fmt.Errorf("failed decoding azure devops commit statuses: %w", err)
	}

	var checks []types.CheckRunDetail
	hasFail, hasPending, hasPass := false, false, false
	for _, st := range resp.Value {
		runStatus := "completed"
		conclusion := ""
		switch strings.ToLower(strings.TrimSpace(st.State)) {
		case "succeeded":
			conclusion = "success"
			hasPass = true
		case "failed", "error":
			conclusion = "failure"
			hasFail = true
		case "pending", "notset", "notapplicable", "":
			runStatus = "in_progress"
			hasPending = true
		default:
			runStatus = "in_progress"
			hasPending = true
		}
		name := strings.TrimSpace(st.Context.Name)
		if name == "" {
			name = strings.TrimSpace(st.Description)
		}
		if name == "" {
			name = fmt.Sprintf("azure-status-%d", st.ID)
		}
		started := st.CreationDate
		updated := st.UpdatedDate
		checks = append(checks, types.CheckRunDetail{
			ID:          strconv.Itoa(st.ID),
			Name:        name,
			Status:      runStatus,
			Conclusion:  conclusion,
			DetailsURL:  st.TargetURL,
			StartedAt:   &started,
			CompletedAt: &updated,
		})
	}
	state := "unknown"
	switch {
	case hasFail:
		state = "fail"
	case hasPending:
		state = "pending"
	case hasPass:
		state = "pass"
	}
	return types.CheckRollupResult{
		State:  state,
		Total:  len(checks),
		Checks: checks,
	}, nil
}

func (s *AzureDevOpsService) EnqueueMergeQueue(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, headSHA string, tokenOverride string) (types.MergeQueueResult, error) {
	return types.MergeQueueResult{}, fmt.Errorf("%w: azure devops does not support merge queue", contracts.ErrCapabilityUnsupported)
}

func azureVersionType(ref string) string {
	trimmed := strings.TrimSpace(ref)
	if len(trimmed) == 40 {
		hexOnly := true
		for _, r := range trimmed {
			if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F')) {
				hexOnly = false
				break
			}
		}
		if hexOnly {
			return "commit"
		}
	}
	return "branch"
}

func (s *AzureDevOpsService) CompareCommits(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, baseRef, headSHA string, checkPaths []string, tokenOverride string) (types.CommitCompareResult, error) {
	if strings.TrimSpace(tokenOverride) != "" {
		orgData.AuthToken = tokenOverride
	}
	token := s.extractToken(orgData)
	org, project, repoID := s.parseOrgProjectRepo(orgData, repo)
	if org == "" || project == "" || repoID == "" {
		return types.CommitCompareResult{}, errors.New("azure devops CompareCommits: org/project/repo required")
	}

	q := url.Values{}
	q.Set("baseVersion", baseRef)
	q.Set("baseVersionType", azureVersionType(baseRef))
	q.Set("targetVersion", headSHA)
	q.Set("targetVersionType", azureVersionType(headSHA))
	q.Set("api-version", "7.1")
	apiPath := fmt.Sprintf("/%s/_apis/git/repositories/%s/diffs/commits?%s",
		url.PathEscape(project), url.PathEscape(repoID), q.Encode())
	data, _, err := s.requestHelper.doRequest(ctx, org, token, http.MethodGet, apiPath, nil)
	if err != nil {
		return types.CommitCompareResult{}, err
	}
	var diffResp struct {
		AheadCount  int `json:"aheadCount"`
		BehindCount int `json:"behindCount"`
	}
	if err := json.Unmarshal(data, &diffResp); err != nil {
		return types.CommitCompareResult{}, fmt.Errorf("failed decoding azure devops commit diff: %w", err)
	}

	var missing []string
	for _, p := range checkPaths {
		trimmed := strings.TrimPrefix(strings.TrimSpace(p), "/")
		if trimmed == "" {
			continue
		}
		iq := url.Values{}
		iq.Set("path", "/"+trimmed)
		iq.Set("versionDescriptor.version", baseRef)
		iq.Set("versionDescriptor.versionType", azureVersionType(baseRef))
		iq.Set("api-version", "7.1")
		itemPath := fmt.Sprintf("/%s/_apis/git/repositories/%s/items?%s",
			url.PathEscape(project), url.PathEscape(repoID), iq.Encode())
		if _, statusCode, iErr := s.requestHelper.doRequest(ctx, org, token, http.MethodGet, itemPath, nil); iErr != nil {
			if statusCode == http.StatusNotFound {
				missing = append(missing, p)
				continue
			}
			return types.CommitCompareResult{}, iErr
		}
	}

	status := "identical"
	switch {
	case diffResp.AheadCount > 0 && diffResp.BehindCount > 0:
		status = "diverged"
	case diffResp.AheadCount > 0:
		status = "ahead"
	case diffResp.BehindCount > 0:
		status = "behind"
	}
	return types.CommitCompareResult{
		AheadBy:          diffResp.AheadCount,
		BehindBy:         diffResp.BehindCount,
		Status:           status,
		BaseFilesMissing: missing,
	}, nil
}

func (s *AzureDevOpsService) GetFileCommitHistory(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, branch string, paths []string, limit int, tokenOverride string) ([]types.FileCommitAuthor, error) {
	if strings.TrimSpace(tokenOverride) != "" {
		orgData.AuthToken = tokenOverride
	}
	token := s.extractToken(orgData)
	org, project, repoID := s.parseOrgProjectRepo(orgData, repo)
	if org == "" || project == "" || repoID == "" {
		return nil, errors.New("azure devops GetFileCommitHistory: org/project/repo required")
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
		q.Set("searchCriteria.itemPath", trimmed)
		if strings.TrimSpace(branch) != "" {
			q.Set("searchCriteria.itemVersion.version", strings.TrimSpace(branch))
			q.Set("searchCriteria.itemVersion.versionType", "branch")
		}
		q.Set("$top", strconv.Itoa(limit))
		q.Set("api-version", "7.1")
		apiPath := fmt.Sprintf("/%s/_apis/git/repositories/%s/commits?%s",
			url.PathEscape(project), url.PathEscape(repoID), q.Encode())
		data, _, err := s.requestHelper.doRequest(ctx, org, token, http.MethodGet, apiPath, nil)
		if err != nil {
			return nil, err
		}
		var resp struct {
			Value []AzureCommitModel `json:"value"`
		}
		if err := json.Unmarshal(data, &resp); err != nil {
			return nil, fmt.Errorf("failed decoding azure devops commit history: %w", err)
		}

		byAuthor := make(map[string]*types.FileCommitAuthor)
		for _, c := range resp.Value {
			email := strings.TrimSpace(c.Author.Email)
			name := strings.TrimSpace(c.Author.Name)
			key := email
			if key == "" {
				key = name
			}
			if key == "" {
				continue
			}
			agg, exists := byAuthor[key]
			if !exists {
				agg = &types.FileCommitAuthor{
					Path:        trimmed,
					AuthorLogin: email,
					AuthorName:  name,
					AuthorEmail: email,
				}
				byAuthor[key] = agg
			}
			agg.CommitCount++
			if c.Author.Date.After(agg.LastCommit) {
				agg.LastCommit = c.Author.Date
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

func (s *AzureDevOpsService) ListAccessibleRepositories(ctx context.Context, userOAuthToken string) ([]string, error) {
	return nil, fmt.Errorf("%w: azure devops organization cannot be inferred from OAuth token", contracts.ErrCapabilityUnsupported)
}
