package forgejo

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

// -------------------------------------------------------------------------------------
// Webhooks
// -------------------------------------------------------------------------------------

func (s *ForgejoService) DeleteWebhook(ctx context.Context, orgData types.OrganizationAndTeamData) error {
	baseURL, token := s.extractCredentials(orgData)
	repos, err := s.GetRepositories(ctx, orgData, nil, "", "")
	if err != nil {
		return err
	}

	webhookURL := "https://scandrix.dev/api/webhooks/forgejo"

	for _, repo := range repos {
		owner := repo.OrganizationName
		repoName := repo.Name
		endpoint := fmt.Sprintf("/repos/%s/%s/hooks", owner, repoName)
		respBytes, statusCode, err := s.doRequest(ctx, baseURL, token, http.MethodGet, endpoint, nil)
		if err != nil || statusCode != http.StatusOK {
			continue
		}

		var hooks []struct {
			ID     int64 `json:"id"`
			Config struct {
				URL string `json:"url"`
			} `json:"config"`
		}
		if err := json.Unmarshal(respBytes, &hooks); err == nil {
			for _, h := range hooks {
				if strings.Contains(h.Config.URL, "scandrix") || h.Config.URL == webhookURL {
					delEndpoint := fmt.Sprintf("/repos/%s/%s/hooks/%d", owner, repoName, h.ID)
					_, _, _ = s.doRequest(ctx, baseURL, token, http.MethodDelete, delEndpoint, nil)
				}
			}
		}
	}
	return nil
}

func (s *ForgejoService) IsWebhookActive(ctx context.Context, orgData types.OrganizationAndTeamData, repositoryID string) (bool, error) {
	baseURL, token := s.extractCredentials(orgData)
	repos, err := s.GetRepositories(ctx, orgData, nil, "", "")
	if err != nil {
		return false, err
	}

	for _, repo := range repos {
		if repo.ID != repositoryID && repo.Name != repositoryID {
			continue
		}
		owner := repo.OrganizationName
		repoName := repo.Name
		endpoint := fmt.Sprintf("/repos/%s/%s/hooks", owner, repoName)
		respBytes, statusCode, err := s.doRequest(ctx, baseURL, token, http.MethodGet, endpoint, nil)
		if err != nil || statusCode != http.StatusOK {
			continue
		}

		var hooks []struct {
			Active bool `json:"active"`
			Config struct {
				URL string `json:"url"`
			} `json:"config"`
		}
		if err := json.Unmarshal(respBytes, &hooks); err == nil {
			for _, h := range hooks {
				if strings.Contains(h.Config.URL, "scandrix") && h.Active {
					return true, nil
				}
			}
		}
	}

	return false, nil
}

// -------------------------------------------------------------------------------------
// Tree Inspection & Formatting
// -------------------------------------------------------------------------------------

func (s *ForgejoService) GetRepositoryTree(ctx context.Context, orgData types.OrganizationAndTeamData, repositoryID string) ([]*types.TreeItem, error) {
	return s.GetRepositoryTreeByDirectory(ctx, orgData, repositoryID, "")
}

func (s *ForgejoService) GetRepositoryTreeByDirectory(
	ctx context.Context,
	orgData types.OrganizationAndTeamData,
	repositoryID, directoryPath string,
) ([]*types.TreeItem, error) {
	baseURL, token := s.extractCredentials(orgData)
	owner, repoName := "", repositoryID
	if parts := strings.Split(repositoryID, "/"); len(parts) >= 2 {
		owner = parts[0]
		repoName = parts[1]
	}

	cleanDir := strings.Trim(directoryPath, "/")
	endpoint := fmt.Sprintf("/repos/%s/%s/contents/%s", owner, repoName, cleanDir)
	respBytes, statusCode, err := s.doRequest(ctx, baseURL, token, http.MethodGet, endpoint, nil)
	if err != nil || statusCode != http.StatusOK {
		return []*types.TreeItem{}, err
	}

	var entries []struct {
		Name string `json:"name"`
		Path string `json:"path"`
		Type string `json:"type"`
		Size int64  `json:"size"`
	}
	if err := json.Unmarshal(respBytes, &entries); err != nil {
		return []*types.TreeItem{}, err
	}

	var items []*types.TreeItem
	for _, e := range entries {
		itemType := "blob"
		if e.Type == "dir" {
			itemType = "tree"
		}
		items = append(items, &types.TreeItem{
			Path: e.Path,
			Mode: "100644",
			Type: itemType,
			Size: e.Size,
		})
	}
	return items, nil
}

// -------------------------------------------------------------------------------------
// Review Comment Formatting
// -------------------------------------------------------------------------------------

func (s *ForgejoService) FormatReviewCommentBody(suggestion any, repoLanguage string, includeHeader, includeFooter bool) string {
	var sb strings.Builder

	if includeHeader {
		sb.WriteString(defaultReviewCommentMarker)
		sb.WriteString("\n### 🛡️ ScanDrix AI Review Suggestion\n\n")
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

func (s *ForgejoService) ResolveMrAuthorFromWebhookPayload(ctx context.Context, orgData types.OrganizationAndTeamData, payload any) (*types.PullRequestUser, error) {
	if m, ok := payload.(map[string]any); ok {
		if pr, ok := m["pull_request"].(map[string]any); ok {
			if u, ok := pr["user"].(map[string]any); ok {
				var idStr string
				if id, ok := u["id"].(float64); ok {
					idStr = strconv.FormatInt(int64(id), 10)
				}
				login, _ := u["login"].(string)
				fullName, _ := u["full_name"].(string)
				avatar, _ := u["avatar_url"].(string)
				return &types.PullRequestUser{
					ID:        idStr,
					Login:     login,
					Username:  login,
					Name:      fullName,
					AvatarURL: avatar,
				}, nil
			}
		}
	}
	return nil, nil
}

func (s *ForgejoService) GetRecentRepositoryComments(ctx context.Context, orgData types.OrganizationAndTeamData, repo types.RepositoryDescriptor, limit int) ([]*types.PullRequestReviewComment, error) {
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

func withForgejoTokenOverride(orgData types.OrganizationAndTeamData, tokenOverride string) types.OrganizationAndTeamData {
	if strings.TrimSpace(tokenOverride) != "" {
		orgData.AuthToken = tokenOverride
	}
	return orgData
}

func (s *ForgejoService) ClosePullRequest(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, tokenOverride string) error {
	baseURL, token := s.extractCredentials(withForgejoTokenOverride(orgData, tokenOverride))
	owner, repoName := s.parseOwnerAndRepo(repo)
	if owner == "" || repoName == "" {
		return errors.New("repository descriptor required")
	}
	endpoint := fmt.Sprintf("/repos/%s/%s/pulls/%d", url.PathEscape(owner), url.PathEscape(repoName), prNumber)
	respBytes, statusCode, err := s.doRequest(ctx, baseURL, token, http.MethodPatch, endpoint, map[string]string{"state": "closed"})
	if err != nil {
		return err
	}
	if statusCode < 200 || statusCode >= 300 {
		return fmt.Errorf("forgejo ClosePullRequest failed (status %d): %s", statusCode, string(respBytes))
	}
	return nil
}

func (s *ForgejoService) resolveRepoLabelIDs(ctx context.Context, baseURL, token, owner, repoName string) (map[string]int64, error) {
	endpoint := fmt.Sprintf("/repos/%s/%s/labels?limit=100", url.PathEscape(owner), url.PathEscape(repoName))
	respBytes, statusCode, err := s.doRequest(ctx, baseURL, token, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	if statusCode < 200 || statusCode >= 300 {
		return nil, fmt.Errorf("forgejo list labels failed (status %d): %s", statusCode, string(respBytes))
	}
	var raw []struct {
		ID   int64  `json:"id"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(respBytes, &raw); err != nil {
		return nil, fmt.Errorf("failed to decode forgejo labels: %w", err)
	}
	byName := make(map[string]int64, len(raw))
	for _, l := range raw {
		byName[strings.ToLower(strings.TrimSpace(l.Name))] = l.ID
	}
	return byName, nil
}

func (s *ForgejoService) AddLabels(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, labels []string, tokenOverride string) error {
	if len(labels) == 0 {
		return nil
	}
	baseURL, token := s.extractCredentials(withForgejoTokenOverride(orgData, tokenOverride))
	owner, repoName := s.parseOwnerAndRepo(repo)
	if owner == "" || repoName == "" {
		return errors.New("repository descriptor required")
	}
	labelIDs, err := s.resolveRepoLabelIDs(ctx, baseURL, token, owner, repoName)
	if err != nil {
		return err
	}
	ids := make([]int64, 0, len(labels))
	for _, name := range labels {
		id, ok := labelIDs[strings.ToLower(strings.TrimSpace(name))]
		if !ok {
			return fmt.Errorf("%w: forgejo label %q not found", contracts.ErrCapabilityUnsupported, name)
		}
		ids = append(ids, id)
	}
	endpoint := fmt.Sprintf("/repos/%s/%s/issues/%d/labels", url.PathEscape(owner), url.PathEscape(repoName), prNumber)
	respBytes, statusCode, err := s.doRequest(ctx, baseURL, token, http.MethodPost, endpoint, map[string][]int64{"labels": ids})
	if err != nil {
		return err
	}
	if statusCode < 200 || statusCode >= 300 {
		return fmt.Errorf("forgejo AddLabels failed (status %d): %s", statusCode, string(respBytes))
	}
	return nil
}

func (s *ForgejoService) RemoveLabels(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, labels []string, tokenOverride string) error {
	if len(labels) == 0 {
		return nil
	}
	baseURL, token := s.extractCredentials(withForgejoTokenOverride(orgData, tokenOverride))
	owner, repoName := s.parseOwnerAndRepo(repo)
	if owner == "" || repoName == "" {
		return errors.New("repository descriptor required")
	}
	labelIDs, err := s.resolveRepoLabelIDs(ctx, baseURL, token, owner, repoName)
	if err != nil {
		return err
	}
	for _, name := range labels {
		id, ok := labelIDs[strings.ToLower(strings.TrimSpace(name))]
		if !ok {
			continue
		}
		endpoint := fmt.Sprintf("/repos/%s/%s/issues/%d/labels/%d", url.PathEscape(owner), url.PathEscape(repoName), prNumber, id)
		respBytes, statusCode, err := s.doRequest(ctx, baseURL, token, http.MethodDelete, endpoint, nil)
		if err != nil {
			return err
		}
		if statusCode == http.StatusNotFound {
			continue
		}
		if statusCode < 200 || statusCode >= 300 {
			return fmt.Errorf("forgejo RemoveLabels failed (status %d): %s", statusCode, string(respBytes))
		}
	}
	return nil
}

func (s *ForgejoService) ListCheckRuns(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, headSHA string, tokenOverride string) (types.CheckRollupResult, error) {
	if strings.TrimSpace(headSHA) == "" {
		return types.CheckRollupResult{State: "unknown"}, errors.New("headSHA is required")
	}
	baseURL, token := s.extractCredentials(withForgejoTokenOverride(orgData, tokenOverride))
	owner, repoName := s.parseOwnerAndRepo(repo)
	if owner == "" || repoName == "" {
		return types.CheckRollupResult{State: "unknown"}, errors.New("repository descriptor required")
	}

	const maxPages = 5
	var checks []types.CheckRunDetail
	truncated := false
	for page := 1; page <= maxPages; page++ {
		endpoint := fmt.Sprintf("/repos/%s/%s/commits/%s/statuses?limit=100&page=%d", url.PathEscape(owner), url.PathEscape(repoName), url.PathEscape(headSHA), page)
		respBytes, statusCode, err := s.doRequest(ctx, baseURL, token, http.MethodGet, endpoint, nil)
		if err != nil {
			return types.CheckRollupResult{State: "unknown"}, err
		}
		if statusCode < 200 || statusCode >= 300 {
			return types.CheckRollupResult{State: "unknown"}, fmt.Errorf("forgejo ListCheckRuns failed (status %d): %s", statusCode, string(respBytes))
		}
		var statuses []struct {
			ID        int64     `json:"id"`
			Context   string    `json:"context"`
			Status    string    `json:"status"`
			TargetURL string    `json:"target_url"`
			UpdatedAt time.Time `json:"updated_at"`
		}
		if err := json.Unmarshal(respBytes, &statuses); err != nil {
			return types.CheckRollupResult{State: "unknown"}, fmt.Errorf("failed to decode forgejo commit statuses: %w", err)
		}
		for _, st := range statuses {
			runStatus := "completed"
			conclusion := ""
			switch strings.ToLower(st.Status) {
			case "pending":
				runStatus = "in_progress"
			case "success":
				conclusion = "success"
			case "error", "failure":
				conclusion = "failure"
			case "warning":
				conclusion = "neutral"
			}
			ts := st.UpdatedAt
			checks = append(checks, types.CheckRunDetail{
				ID:          strconv.FormatInt(st.ID, 10),
				Name:        st.Context,
				Status:      runStatus,
				Conclusion:  conclusion,
				DetailsURL:  st.TargetURL,
				CompletedAt: &ts,
			})
		}
		if len(statuses) < 100 {
			break
		}
		if page == maxPages {
			truncated = true
		}
	}

	hasFail, hasPending, hasPass := false, false, false
	for _, c := range checks {
		switch c.Conclusion {
		case "failure":
			hasFail = true
		case "success", "neutral":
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

func (s *ForgejoService) EnqueueMergeQueue(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, headSHA string, tokenOverride string) (types.MergeQueueResult, error) {
	return types.MergeQueueResult{}, fmt.Errorf("%w: forgejo does not support merge queue", contracts.ErrCapabilityUnsupported)
}

func (s *ForgejoService) CompareCommits(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, baseRef, headSHA string, checkPaths []string, tokenOverride string) (types.CommitCompareResult, error) {
	baseURL, token := s.extractCredentials(withForgejoTokenOverride(orgData, tokenOverride))
	owner, repoName := s.parseOwnerAndRepo(repo)
	if owner == "" || repoName == "" {
		return types.CommitCompareResult{}, errors.New("repository descriptor required")
	}

	aheadEndpoint := fmt.Sprintf("/repos/%s/%s/compare/%s...%s",
		url.PathEscape(owner), url.PathEscape(repoName), url.PathEscape(baseRef), url.PathEscape(headSHA))
	aheadRaw, statusCode, err := s.doRequest(ctx, baseURL, token, http.MethodGet, aheadEndpoint, nil)
	if err != nil {
		return types.CommitCompareResult{}, err
	}
	if statusCode < 200 || statusCode >= 300 {
		return types.CommitCompareResult{}, fmt.Errorf("forgejo CompareCommits failed (status %d): %s", statusCode, string(aheadRaw))
	}
	var aheadResp struct {
		TotalCommits int               `json:"total_commits"`
		Commits      []json.RawMessage `json:"commits"`
	}
	if err := json.Unmarshal(aheadRaw, &aheadResp); err != nil {
		return types.CommitCompareResult{}, fmt.Errorf("failed decoding forgejo compare response: %w", err)
	}
	aheadBy := aheadResp.TotalCommits
	if aheadBy == 0 && len(aheadResp.Commits) > 0 {
		aheadBy = len(aheadResp.Commits)
	}

	behindEndpoint := fmt.Sprintf("/repos/%s/%s/compare/%s...%s",
		url.PathEscape(owner), url.PathEscape(repoName), url.PathEscape(headSHA), url.PathEscape(baseRef))
	behindRaw, bStatus, bErr := s.doRequest(ctx, baseURL, token, http.MethodGet, behindEndpoint, nil)
	if bErr != nil {
		return types.CommitCompareResult{}, bErr
	}
	if bStatus < 200 || bStatus >= 300 {
		return types.CommitCompareResult{}, fmt.Errorf("forgejo CompareCommits behind check failed (status %d): %s", bStatus, string(behindRaw))
	}
	var behindResp struct {
		TotalCommits int               `json:"total_commits"`
		Commits      []json.RawMessage `json:"commits"`
	}
	if err := json.Unmarshal(behindRaw, &behindResp); err != nil {
		return types.CommitCompareResult{}, fmt.Errorf("failed decoding forgejo behind compare response: %w", err)
	}
	behindBy := behindResp.TotalCommits
	if behindBy == 0 && len(behindResp.Commits) > 0 {
		behindBy = len(behindResp.Commits)
	}

	var missing []string
	for _, p := range checkPaths {
		trimmed := strings.TrimPrefix(strings.TrimSpace(p), "/")
		if trimmed == "" {
			continue
		}
		contentEndpoint := fmt.Sprintf("/repos/%s/%s/contents/%s?ref=%s",
			url.PathEscape(owner), url.PathEscape(repoName), trimmed, url.QueryEscape(baseRef))
		_, fStatus, fErr := s.doRequest(ctx, baseURL, token, http.MethodGet, contentEndpoint, nil)
		if fStatus == http.StatusNotFound {
			missing = append(missing, p)
			continue
		}
		if fErr != nil {
			return types.CommitCompareResult{}, fErr
		}
		if fStatus < 200 || fStatus >= 300 {
			return types.CommitCompareResult{}, fmt.Errorf("forgejo base path lookup failed (status %d)", fStatus)
		}
	}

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

func (s *ForgejoService) GetFileCommitHistory(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, branch string, paths []string, limit int, tokenOverride string) ([]types.FileCommitAuthor, error) {
	baseURL, token := s.extractCredentials(withForgejoTokenOverride(orgData, tokenOverride))
	owner, repoName := s.parseOwnerAndRepo(repo)
	if owner == "" || repoName == "" {
		return nil, errors.New("repository descriptor required")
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
		q.Set("limit", strconv.Itoa(limit))
		endpoint := fmt.Sprintf("/repos/%s/%s/commits?%s", url.PathEscape(owner), url.PathEscape(repoName), q.Encode())
		respBytes, statusCode, err := s.doRequest(ctx, baseURL, token, http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, err
		}
		if statusCode < 200 || statusCode >= 300 {
			return nil, fmt.Errorf("forgejo GetFileCommitHistory failed (status %d): %s", statusCode, string(respBytes))
		}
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
		if err := json.Unmarshal(respBytes, &rawCommits); err != nil {
			return nil, fmt.Errorf("failed to decode forgejo commits: %w", err)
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

func (s *ForgejoService) ListAccessibleRepositories(ctx context.Context, userOAuthToken string) ([]string, error) {
	token := strings.TrimSpace(userOAuthToken)
	if token == "" {
		return nil, errors.New("user OAuth token is required")
	}
	const maxPages = 20
	var repos []string
	for page := 1; page <= maxPages; page++ {
		endpoint := fmt.Sprintf("/user/repos?limit=100&page=%d", page)
		respBytes, statusCode, err := s.doRequest(ctx, s.baseURL, token, http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, err
		}
		if statusCode < 200 || statusCode >= 300 {
			return nil, fmt.Errorf("forgejo ListAccessibleRepositories failed (status %d): %s", statusCode, string(respBytes))
		}
		var rawRepos []struct {
			FullName string `json:"full_name"`
			Archived bool   `json:"archived"`
		}
		if err := json.Unmarshal(respBytes, &rawRepos); err != nil {
			return nil, fmt.Errorf("failed to decode forgejo repos: %w", err)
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
