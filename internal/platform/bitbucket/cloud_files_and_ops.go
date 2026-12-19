package bitbucket

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/scandrix/backend/internal/platform/domain/contracts"
	"github.com/scandrix/backend/internal/platform/domain/types"
	"github.com/scandrix/backend/pkg/models"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// -------------------------------------------------------------------------------------
// Content, Batch Files, Trees & Languages
// -------------------------------------------------------------------------------------

func (s *BitbucketCloudService) GetRepositoryContentFile(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, filePath, ref string) (*types.RepositoryFile, error) {
	ws, slug := s.parseRepoSlug(repo)
	if ws == "" || slug == "" {
		return nil, errors.New("bitbucket cloud get content: repo missing")
	}

	if ref == "" {
		ref = "HEAD"
	}

	cleanPath := strings.TrimLeft(filePath, "/")
	endpoint := fmt.Sprintf("/repositories/%s/%s/src/%s/%s", url.PathEscape(ws), url.PathEscape(slug), url.PathEscape(ref), cleanPath)
	data, _, err := s.executeRequest(ctx, orgData, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}

	return &types.RepositoryFile{
		Path:    filePath,
		Content: string(data),
		Size:    int64(len(data)),
		SHA:     ref,
	}, nil
}

func (s *BitbucketCloudService) GetRepositoryContentBatch(ctx context.Context, orgData types.OrganizationAndTeamData, repo types.RepositoryDescriptor, files []string, ref string) (map[string]*types.RepositoryFile, error) {
	result := make(map[string]*types.RepositoryFile)
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8)

	for _, f := range files {
		wg.Add(1)
		go func(pathStr string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			file, err := s.GetRepositoryContentFile(ctx, orgData, &repo, pathStr, ref)
			if err == nil && file != nil {
				mu.Lock()
				result[pathStr] = file
				mu.Unlock()
			}
		}(f)
	}

	wg.Wait()
	return result, nil
}

func (s *BitbucketCloudService) GetLanguageRepository(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor) (map[string]int, error) {
	ws, slug := s.parseRepoSlug(repo)
	if ws == "" || slug == "" {
		return nil, errors.New("bitbucket cloud get language: repo missing")
	}

	endpoint := fmt.Sprintf("/repositories/%s/%s", url.PathEscape(ws), url.PathEscape(slug))
	data, _, err := s.executeRequest(ctx, orgData, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}

	var raw struct {
		Language string `json:"language"`
	}
	if err := json.Unmarshal(data, &raw); err == nil && raw.Language != "" {
		return map[string]int{raw.Language: 100}, nil
	}

	return map[string]int{}, nil
}

func (s *BitbucketCloudService) GetRepositoryTree(ctx context.Context, orgData types.OrganizationAndTeamData, repositoryID string) ([]*types.TreeItem, error) {
	parts := strings.Split(repositoryID, "/")
	if len(parts) < 2 {
		return nil, fmt.Errorf("invalid bitbucket repositoryID: %s", repositoryID)
	}
	ws, slug := parts[0], parts[1]

	endpoint := fmt.Sprintf("/repositories/%s/%s/src/HEAD/?pagelen=100&format=meta", url.PathEscape(ws), url.PathEscape(slug))
	data, _, err := s.executeRequest(ctx, orgData, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}

	var raw struct {
		Values []struct {
			Path string `json:"path"`
			Type string `json:"type"`
			Size int64  `json:"size"`
		} `json:"values"`
	}

	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, err
	}

	tree := make([]*types.TreeItem, 0, len(raw.Values))
	for _, it := range raw.Values {
		treeType := "blob"
		if it.Type == "commit_directory" {
			treeType = "tree"
		}
		tree = append(tree, &types.TreeItem{
			Path: it.Path,
			Type: treeType,
			Size: it.Size,
		})
	}

	return tree, nil
}

func (s *BitbucketCloudService) GetRepositoryTreeByDirectory(ctx context.Context, orgData types.OrganizationAndTeamData, repositoryID, directoryPath string) ([]*types.TreeItem, error) {
	parts := strings.Split(repositoryID, "/")
	if len(parts) < 2 {
		return nil, fmt.Errorf("invalid bitbucket repositoryID: %s", repositoryID)
	}
	ws, slug := parts[0], parts[1]

	cleanDir := strings.Trim(directoryPath, "/")
	endpoint := fmt.Sprintf("/repositories/%s/%s/src/HEAD/%s/?pagelen=100&format=meta", url.PathEscape(ws), url.PathEscape(slug), cleanDir)
	data, _, err := s.executeRequest(ctx, orgData, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}

	var raw struct {
		Values []struct {
			Path string `json:"path"`
			Type string `json:"type"`
			Size int64  `json:"size"`
		} `json:"values"`
	}

	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, err
	}

	tree := make([]*types.TreeItem, 0, len(raw.Values))
	for _, it := range raw.Values {
		treeType := "blob"
		if it.Type == "commit_directory" {
			treeType = "tree"
		}
		tree = append(tree, &types.TreeItem{
			Path: it.Path,
			Type: treeType,
			Size: it.Size,
		})
	}

	return tree, nil
}

func (s *BitbucketCloudService) GetRepositoryAllFiles(ctx context.Context, orgData types.OrganizationAndTeamData, repo types.RepositoryDescriptor, branch string, filePatterns, excludePatterns []string, maxFiles int) ([]*types.RepositoryFile, error) {
	ws, slug := s.parseRepoSlug(&repo)
	if ws == "" || slug == "" {
		return nil, errors.New("bitbucket cloud get all files: repo missing")
	}

	if branch == "" {
		branch = "HEAD"
	}

	tree, err := s.GetRepositoryTree(ctx, orgData, ws+"/"+slug)
	if err != nil {
		return nil, err
	}

	var matchedPaths []string
	for _, it := range tree {
		if it.Type == "blob" {
			matchedPaths = append(matchedPaths, it.Path)
			if maxFiles > 0 && len(matchedPaths) >= maxFiles {
				break
			}
		}
	}

	batch, err := s.GetRepositoryContentBatch(ctx, orgData, repo, matchedPaths, branch)
	if err != nil {
		return nil, err
	}

	var result []*types.RepositoryFile
	for _, f := range batch {
		result = append(result, f)
	}

	return result, nil
}

func (s *BitbucketCloudService) GetCloneParams(ctx context.Context, orgData types.OrganizationAndTeamData, repo types.RepositoryDescriptor) (*types.GitCloneParams, error) {
	ws, slug := s.parseRepoSlug(&repo)
	if ws == "" || slug == "" {
		return nil, errors.New("bitbucket cloud get clone params: repo missing")
	}

	token := s.extractToken(orgData)
	cloneURL := fmt.Sprintf("https://x-token-auth:%s@bitbucket.org/%s/%s.git", token, ws, slug)

	return &types.GitCloneParams{
		URL:      cloneURL,
		Branch:   "main",
		Token:    token,
		Provider: models.ProviderBitbucket,
		Auth: &types.GitCloneAuth{
			Type:  types.AuthModePAT,
			Token: token,
		},
	}, nil
}

func (s *BitbucketCloudService) GetAuthenticationOAuthToken(ctx context.Context, orgData types.OrganizationAndTeamData) (string, error) {
	token := s.extractToken(orgData)
	if token != "" {
		return token, nil
	}
	return "", errors.New("oauth token not found")
}

// -------------------------------------------------------------------------------------
// Webhooks API
// -------------------------------------------------------------------------------------

func (s *BitbucketCloudService) IsWebhookActive(ctx context.Context, orgData types.OrganizationAndTeamData, repositoryID string) (bool, error) {
	parts := strings.Split(repositoryID, "/")
	if len(parts) < 2 {
		return false, fmt.Errorf("invalid repositoryID: %s", repositoryID)
	}
	ws, slug := parts[0], parts[1]

	endpoint := fmt.Sprintf("/repositories/%s/%s/hooks", url.PathEscape(ws), url.PathEscape(slug))
	data, _, err := s.executeRequest(ctx, orgData, http.MethodGet, endpoint, nil)
	if err != nil {
		return false, err
	}

	var raw struct {
		Values []struct {
			Active bool   `json:"active"`
			URL    string `json:"url"`
		} `json:"values"`
	}

	if err := json.Unmarshal(data, &raw); err != nil {
		return false, err
	}

	for _, h := range raw.Values {
		if h.Active && strings.Contains(h.URL, "scandrix.dev") {
			return true, nil
		}
	}

	return len(raw.Values) > 0, nil
}

func (s *BitbucketCloudService) DeleteWebhook(ctx context.Context, orgData types.OrganizationAndTeamData) error {
	// List all accessible repositories and clean up ScanDrix webhooks
	repos, err := s.GetRepositories(ctx, orgData, nil, "", "")
	if err != nil {
		return fmt.Errorf("failed to list repos for webhook cleanup: %w", err)
	}

	for _, repo := range repos {
		parts := strings.Split(repo.FullName, "/")
		if len(parts) < 2 {
			continue
		}
		ws, slug := parts[0], parts[1]

		endpoint := fmt.Sprintf("/repositories/%s/%s/hooks?pagelen=50",
			url.PathEscape(ws), url.PathEscape(slug))

		data, _, err := s.executeRequest(ctx, orgData, http.MethodGet, endpoint, nil)
		if err != nil {
			continue
		}

		var raw struct {
			Values []struct {
				UUID string `json:"uuid"`
				URL  string `json:"url"`
			} `json:"values"`
		}

		if err := json.Unmarshal(data, &raw); err != nil {
			continue
		}

		for _, hook := range raw.Values {
			if strings.Contains(hook.URL, "scandrix") {
				delEndpoint := fmt.Sprintf("/repositories/%s/%s/hooks/%s",
					url.PathEscape(ws), url.PathEscape(slug), url.PathEscape(hook.UUID))
				_, _, _ = s.executeRequest(ctx, orgData, http.MethodDelete, delEndpoint, nil)
			}
		}
	}

	return nil
}

// -------------------------------------------------------------------------------------
// Reactions API
// -------------------------------------------------------------------------------------

func (s *BitbucketCloudService) CountReactions(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int) ([]types.ReactionsInComments, error) {
	return []types.ReactionsInComments{}, nil
}

func (s *BitbucketCloudService) AddReactionToPR(ctx context.Context, orgData types.OrganizationAndTeamData, repo types.RepositoryDescriptor, prNumber int, reaction string) error {
	return nil
}

func (s *BitbucketCloudService) AddReactionToComment(ctx context.Context, orgData types.OrganizationAndTeamData, repo types.RepositoryDescriptor, prNumber int, commentID int64, reaction string) error {
	return nil
}

func (s *BitbucketCloudService) RemoveReactionsFromPR(ctx context.Context, orgData types.OrganizationAndTeamData, repo types.RepositoryDescriptor, prNumber int, reactions []string) error {
	return nil
}

func (s *BitbucketCloudService) RemoveReactionsFromComment(ctx context.Context, orgData types.OrganizationAndTeamData, repo types.RepositoryDescriptor, prNumber int, commentID int64, reactions []string) error {
	return nil
}

// -------------------------------------------------------------------------------------
// Comment Formatting
// -------------------------------------------------------------------------------------

func (s *BitbucketCloudService) FormatReviewCommentBody(suggestion any, repoLanguage string, includeHeader, includeFooter bool) string {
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

func (s *BitbucketCloudService) ResolveMrAuthorFromWebhookPayload(ctx context.Context, orgData types.OrganizationAndTeamData, payload any) (*types.PullRequestUser, error) {
	if m, ok := payload.(map[string]any); ok {
		if pr, ok := m["pullrequest"].(map[string]any); ok {
			if author, ok := pr["author"].(map[string]any); ok {
				uuidStr, _ := author["uuid"].(string)
				nickname, _ := author["nickname"].(string)
				displayName, _ := author["display_name"].(string)
				if nickname == "" {
					nickname = displayName
				}
				var avatar string
				if links, ok := author["links"].(map[string]any); ok {
					if av, ok := links["avatar"].(map[string]any); ok {
						avatar, _ = av["href"].(string)
					}
				}
				return &types.PullRequestUser{
					ID:        uuidStr,
					Login:     nickname,
					Username:  nickname,
					Name:      displayName,
					AvatarURL: avatar,
				}, nil
			}
		}
	}
	return nil, nil
}

func (s *BitbucketCloudService) GetRecentRepositoryComments(ctx context.Context, orgData types.OrganizationAndTeamData, repo types.RepositoryDescriptor, limit int) ([]*types.PullRequestReviewComment, error) {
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

func withBitbucketCloudTokenOverride(orgData types.OrganizationAndTeamData, tokenOverride string) types.OrganizationAndTeamData {
	if strings.TrimSpace(tokenOverride) != "" {
		orgData.AuthToken = tokenOverride
	}
	return orgData
}

func (s *BitbucketCloudService) ClosePullRequest(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, tokenOverride string) error {
	ws, slug := s.parseRepoSlug(repo)
	if ws == "" || slug == "" {
		return errors.New("bitbucket cloud close pull request: repo missing")
	}
	endpoint := fmt.Sprintf("/repositories/%s/%s/pullrequests/%d/decline", url.PathEscape(ws), url.PathEscape(slug), prNumber)
	_, _, err := s.executeRequest(ctx, withBitbucketCloudTokenOverride(orgData, tokenOverride), http.MethodPost, endpoint, nil)
	return err
}

func (s *BitbucketCloudService) AddLabels(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, labels []string, tokenOverride string) error {
	return fmt.Errorf("%w: bitbucket cloud does not support PR labels", contracts.ErrCapabilityUnsupported)
}

func (s *BitbucketCloudService) RemoveLabels(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, labels []string, tokenOverride string) error {
	return fmt.Errorf("%w: bitbucket cloud does not support PR labels", contracts.ErrCapabilityUnsupported)
}

func (s *BitbucketCloudService) ListCheckRuns(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, headSHA string, tokenOverride string) (types.CheckRollupResult, error) {
	if strings.TrimSpace(headSHA) == "" {
		return types.CheckRollupResult{State: "unknown"}, errors.New("headSHA is required")
	}
	ws, slug := s.parseRepoSlug(repo)
	if ws == "" || slug == "" {
		return types.CheckRollupResult{State: "unknown"}, errors.New("bitbucket cloud list check runs: repo missing")
	}

	effectiveOrg := withBitbucketCloudTokenOverride(orgData, tokenOverride)
	nextURL := fmt.Sprintf("/repositories/%s/%s/commit/%s/statuses?pagelen=100", url.PathEscape(ws), url.PathEscape(slug), url.PathEscape(headSHA))
	const maxPages = 5
	var checks []types.CheckRunDetail
	truncated := false

	for page := 1; page <= maxPages && nextURL != ""; page++ {
		raw, _, err := s.executeRequest(ctx, effectiveOrg, http.MethodGet, nextURL, nil)
		if err != nil {
			return types.CheckRollupResult{State: "unknown"}, err
		}
		var resp struct {
			Values []struct {
				UUID      string    `json:"uuid"`
				Key       string    `json:"key"`
				Name      string    `json:"name"`
				State     string    `json:"state"`
				URL       string    `json:"url"`
				CreatedOn time.Time `json:"created_on"`
				UpdatedOn time.Time `json:"updated_on"`
			} `json:"values"`
			Next string `json:"next"`
		}
		if err := json.Unmarshal(raw, &resp); err != nil {
			return types.CheckRollupResult{State: "unknown"}, fmt.Errorf("failed to decode bitbucket cloud statuses: %w", err)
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
			case "STOPPED":
				conclusion = "cancelled"
			}
			name := v.Name
			if name == "" {
				name = v.Key
			}
			id := v.UUID
			if id == "" {
				id = v.Key
			}
			started := v.CreatedOn
			updated := v.UpdatedOn
			checks = append(checks, types.CheckRunDetail{
				ID:          id,
				Name:        name,
				Status:      runStatus,
				Conclusion:  conclusion,
				DetailsURL:  v.URL,
				StartedAt:   &started,
				CompletedAt: &updated,
			})
		}
		nextURL = resp.Next
		if page == maxPages && nextURL != "" {
			truncated = true
		}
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

func (s *BitbucketCloudService) EnqueueMergeQueue(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, headSHA string, tokenOverride string) (types.MergeQueueResult, error) {
	return types.MergeQueueResult{}, fmt.Errorf("%w: bitbucket cloud does not support merge queue", contracts.ErrCapabilityUnsupported)
}

func (s *BitbucketCloudService) CompareCommits(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, baseRef, headSHA string, checkPaths []string, tokenOverride string) (types.CommitCompareResult, error) {
	ws, slug := s.parseRepoSlug(repo)
	if ws == "" || slug == "" {
		return types.CommitCompareResult{}, errors.New("bitbucket cloud CompareCommits: repo missing")
	}
	effectiveOrg := withBitbucketCloudTokenOverride(orgData, tokenOverride)

	// Forward commits reachable from headSHA excluding baseRef => AheadBy
	aheadURL := fmt.Sprintf("/repositories/%s/%s/commits/%s?exclude=%s&pagelen=100",
		url.PathEscape(ws), url.PathEscape(slug), url.PathEscape(headSHA), url.QueryEscape(baseRef))
	aheadRaw, _, err := s.executeRequest(ctx, effectiveOrg, http.MethodGet, aheadURL, nil)
	if err != nil {
		return types.CommitCompareResult{}, err
	}
	var aheadResp struct {
		Values []json.RawMessage `json:"values"`
	}
	if err := json.Unmarshal(aheadRaw, &aheadResp); err != nil {
		return types.CommitCompareResult{}, fmt.Errorf("failed decoding bitbucket cloud ahead commits: %w", err)
	}

	// Reverse commits reachable from baseRef excluding headSHA => BehindBy
	behindURL := fmt.Sprintf("/repositories/%s/%s/commits/%s?exclude=%s&pagelen=100",
		url.PathEscape(ws), url.PathEscape(slug), url.PathEscape(baseRef), url.QueryEscape(headSHA))
	behindRaw, _, err := s.executeRequest(ctx, effectiveOrg, http.MethodGet, behindURL, nil)
	if err != nil {
		return types.CommitCompareResult{}, err
	}
	var behindResp struct {
		Values []json.RawMessage `json:"values"`
	}
	if err := json.Unmarshal(behindRaw, &behindResp); err != nil {
		return types.CommitCompareResult{}, fmt.Errorf("failed decoding bitbucket cloud behind commits: %w", err)
	}

	var missing []string
	for _, p := range checkPaths {
		trimmed := strings.TrimPrefix(strings.TrimSpace(p), "/")
		if trimmed == "" {
			continue
		}
		srcURL := fmt.Sprintf("/repositories/%s/%s/src/%s/%s",
			url.PathEscape(ws), url.PathEscape(slug), url.PathEscape(baseRef), trimmed)
		if _, statusCode, fErr := s.executeRequest(ctx, effectiveOrg, http.MethodGet, srcURL, nil); fErr != nil {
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

func (s *BitbucketCloudService) GetFileCommitHistory(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, branch string, paths []string, limit int, tokenOverride string) ([]types.FileCommitAuthor, error) {
	ws, slug := s.parseRepoSlug(repo)
	if ws == "" || slug == "" {
		return nil, errors.New("bitbucket cloud GetFileCommitHistory: repo missing")
	}
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}
	effectiveOrg := withBitbucketCloudTokenOverride(orgData, tokenOverride)

	var out []types.FileCommitAuthor
	for _, p := range paths {
		trimmed := strings.TrimPrefix(strings.TrimSpace(p), "/")
		if trimmed == "" {
			continue
		}
		ref := strings.TrimSpace(branch)
		q := url.Values{}
		q.Set("path", trimmed)
		q.Set("pagelen", strconv.Itoa(limit))
		endpoint := fmt.Sprintf("/repositories/%s/%s/commits", url.PathEscape(ws), url.PathEscape(slug))
		if ref != "" {
			endpoint += "/" + url.PathEscape(ref)
		}
		endpoint += "?" + q.Encode()

		raw, _, err := s.executeRequest(ctx, effectiveOrg, http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, err
		}
		var resp struct {
			Values []struct {
				Date   time.Time `json:"date"`
				Author struct {
					Raw  string `json:"raw"`
					User *struct {
						DisplayName string `json:"display_name"`
						Nickname    string `json:"nickname"`
					} `json:"user"`
				} `json:"author"`
			} `json:"values"`
		}
		if err := json.Unmarshal(raw, &resp); err != nil {
			return nil, fmt.Errorf("failed decoding bitbucket cloud commit history: %w", err)
		}

		byAuthor := make(map[string]*types.FileCommitAuthor)
		for _, c := range resp.Values {
			name, email := parseGitAuthorRaw(c.Author.Raw)
			login := ""
			if c.Author.User != nil {
				if c.Author.User.Nickname != "" {
					login = c.Author.User.Nickname
				}
				if name == "" {
					name = c.Author.User.DisplayName
				}
			}
			key := login
			if key == "" {
				key = email
			}
			if key == "" {
				key = name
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
			if c.Date.After(agg.LastCommit) {
				agg.LastCommit = c.Date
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

func parseGitAuthorRaw(raw string) (name, email string) {
	trimmed := strings.TrimSpace(raw)
	if start := strings.Index(trimmed, "<"); start >= 0 {
		if end := strings.Index(trimmed[start+1:], ">"); end >= 0 {
			name = strings.TrimSpace(trimmed[:start])
			email = strings.TrimSpace(trimmed[start+1 : start+1+end])
			return name, email
		}
	}
	return trimmed, ""
}

func (s *BitbucketCloudService) ListAccessibleRepositories(ctx context.Context, userOAuthToken string) ([]string, error) {
	token := strings.TrimSpace(userOAuthToken)
	if token == "" {
		return nil, errors.New("user OAuth token is required")
	}
	orgData := types.OrganizationAndTeamData{AuthToken: token}
	nextURL := "/repositories?role=member&pagelen=100"
	const maxPages = 20
	var repos []string
	for page := 1; page <= maxPages && nextURL != ""; page++ {
		raw, _, err := s.executeRequest(ctx, orgData, http.MethodGet, nextURL, nil)
		if err != nil {
			return nil, err
		}
		var resp struct {
			Values []struct {
				FullName string `json:"full_name"`
			} `json:"values"`
			Next string `json:"next"`
		}
		if err := json.Unmarshal(raw, &resp); err != nil {
			return nil, fmt.Errorf("failed to decode bitbucket cloud repositories: %w", err)
		}
		for _, r := range resp.Values {
			if r.FullName != "" {
				repos = append(repos, r.FullName)
			}
		}
		nextURL = resp.Next
	}
	return repos, nil
}
