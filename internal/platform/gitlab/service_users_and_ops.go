package gitlab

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
	"time"
)

// -------------------------------------------------------------------------------------
// Users, Members & Authentication
// -------------------------------------------------------------------------------------

func (s *GitLabService) VerifyConnection(ctx context.Context, orgData types.OrganizationAndTeamData) (*types.CodeManagementConnectionStatus, error) {
	user, err := s.GetCurrentUser(ctx, orgData)
	if err != nil || user == nil {
		return &types.CodeManagementConnectionStatus{
			HasConnection: false,
			IsConnected:   false,
			Message:       "Failed to authenticate with GitLab",
		}, nil
	}

	return &types.CodeManagementConnectionStatus{
		HasConnection: true,
		IsConnected:   true,
		Message:       "Successfully connected to GitLab as @" + user.Username,
	}, nil
}

func (s *GitLabService) GetCurrentUser(ctx context.Context, orgData types.OrganizationAndTeamData) (*types.PullRequestUser, error) {
	resp, body, err := s.doRequest(ctx, orgData, http.MethodGet, "/user", nil)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gitlab GetCurrentUser failed status %d: %s", resp.StatusCode, string(body))
	}

	var u struct {
		ID        int    `json:"id"`
		Username  string `json:"username"`
		Name      string `json:"name"`
		Email     string `json:"email"`
		AvatarURL string `json:"avatar_url"`
		Bot       bool   `json:"bot"`
	}

	if err := json.Unmarshal(body, &u); err != nil {
		return nil, fmt.Errorf("failed to decode gitlab user: %w", err)
	}

	return &types.PullRequestUser{
		ID:        strconv.Itoa(u.ID),
		Login:     u.Username,
		Username:  u.Username,
		Name:      u.Name,
		Email:     u.Email,
		AvatarURL: u.AvatarURL,
		IsBot:     u.Bot,
	}, nil
}

func (s *GitLabService) GetUserByUsername(ctx context.Context, orgData types.OrganizationAndTeamData, username string) (*types.PullRequestUser, error) {
	instanceHost := strings.ToLower(strings.TrimRight(s.resolveBaseURL(orgData), "/"))
	var cacheKey string
	if orgData.OrganizationID != "" {
		cacheKey = fmt.Sprintf("gitlab-user-%s-%s-%s", orgData.OrganizationID, instanceHost, strings.ToLower(username))
		if cached, ok := s.getCached(cacheKey); ok {
			return cached.(*types.PullRequestUser), nil
		}
	}

	apiPath := fmt.Sprintf("/users?username=%s", url.QueryEscape(username))
	resp, body, err := s.doRequest(ctx, orgData, http.MethodGet, apiPath, nil)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gitlab GetUserByUsername failed status %d: %s", resp.StatusCode, string(body))
	}

	var users []struct {
		ID        int    `json:"id"`
		Username  string `json:"username"`
		Name      string `json:"name"`
		AvatarURL string `json:"avatar_url"`
		Bot       bool   `json:"bot"`
	}

	if err := json.Unmarshal(body, &users); err != nil {
		return nil, fmt.Errorf("failed to decode users: %w", err)
	}
	if len(users) == 0 {
		return nil, nil
	}

	u := users[0]
	user := &types.PullRequestUser{
		ID:        strconv.Itoa(u.ID),
		Login:     u.Username,
		Username:  u.Username,
		Name:      u.Name,
		AvatarURL: u.AvatarURL,
		IsBot:     u.Bot,
	}

	if cacheKey != "" {
		s.setCached(cacheKey, user, 30*time.Minute)
	}
	return user, nil
}

func (s *GitLabService) GetUsersByUsername(ctx context.Context, orgData types.OrganizationAndTeamData, usernames []string) (map[string]*types.PullRequestUser, error) {
	result := make(map[string]*types.PullRequestUser)
	for _, username := range usernames {
		u, err := s.GetUserByUsername(ctx, orgData, username)
		if err == nil && u != nil {
			result[username] = u
		}
	}
	return result, nil
}

func (s *GitLabService) GetUserByEmailOrName(ctx context.Context, orgData types.OrganizationAndTeamData, email, userName string) (*types.PullRequestUser, error) {
	query := email
	if query == "" {
		query = userName
	}
	if query == "" {
		return nil, errors.New("empty email and username for GetUserByEmailOrName")
	}

	apiPath := fmt.Sprintf("/users?search=%s", url.QueryEscape(query))
	resp, body, err := s.doRequest(ctx, orgData, http.MethodGet, apiPath, nil)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gitlab user search failed status %d: %s", resp.StatusCode, string(body))
	}

	var users []struct {
		ID        int    `json:"id"`
		Username  string `json:"username"`
		Name      string `json:"name"`
		AvatarURL string `json:"avatar_url"`
	}

	if err := json.Unmarshal(body, &users); err != nil || len(users) == 0 {
		return nil, nil
	}

	return &types.PullRequestUser{
		ID:        strconv.Itoa(users[0].ID),
		Login:     users[0].Username,
		Username:  users[0].Username,
		Name:      users[0].Name,
		AvatarURL: users[0].AvatarURL,
	}, nil
}

func (s *GitLabService) GetUserByID(ctx context.Context, orgData types.OrganizationAndTeamData, userID string) (*types.PullRequestUser, error) {
	apiPath := fmt.Sprintf("/users/%s", url.PathEscape(userID))
	resp, body, err := s.doRequest(ctx, orgData, http.MethodGet, apiPath, nil)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gitlab GetUserByID failed status %d: %s", resp.StatusCode, string(body))
	}

	var u struct {
		ID        int    `json:"id"`
		Username  string `json:"username"`
		Name      string `json:"name"`
		AvatarURL string `json:"avatar_url"`
	}

	if err := json.Unmarshal(body, &u); err != nil {
		return nil, fmt.Errorf("failed to decode user: %w", err)
	}

	return &types.PullRequestUser{
		ID:        strconv.Itoa(u.ID),
		Login:     u.Username,
		Username:  u.Username,
		Name:      u.Name,
		AvatarURL: u.AvatarURL,
	}, nil
}

func (s *GitLabService) GetListMembers(ctx context.Context, orgData types.OrganizationAndTeamData) ([]types.PullRequestAuthor, error) {
	resp, body, err := s.doRequest(ctx, orgData, http.MethodGet, "/users?per_page=100", nil)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gitlab members failed status %d: %s", resp.StatusCode, string(body))
	}

	var users []struct {
		ID        int    `json:"id"`
		Username  string `json:"username"`
		Name      string `json:"name"`
		AvatarURL string `json:"avatar_url"`
		Bot       bool   `json:"bot"`
	}

	if err := json.Unmarshal(body, &users); err != nil {
		return nil, fmt.Errorf("failed to decode members: %w", err)
	}

	authors := make([]types.PullRequestAuthor, len(users))
	for i, u := range users {
		authors[i] = types.PullRequestAuthor{
			ID:       strconv.Itoa(u.ID),
			Username: u.Username,
			Name:     u.Name,
			IsBot:    u.Bot,
		}
	}

	return authors, nil
}

func (s *GitLabService) GetPullRequestAuthors(ctx context.Context, orgData types.OrganizationAndTeamData, determineBots bool) ([]types.PullRequestAuthor, error) {
	return s.GetListMembers(ctx, orgData)
}

func (s *GitLabService) GetAuthenticationOAuthToken(ctx context.Context, orgData types.OrganizationAndTeamData) (string, error) {
	token := s.resolveToken(orgData)
	if token == "" {
		return "", errors.New("no authentication token configured for GitLab")
	}
	return token, nil
}

func (s *GitLabService) GetCloneParams(ctx context.Context, orgData types.OrganizationAndTeamData, repo types.RepositoryDescriptor) (*types.GitCloneParams, error) {
	token := s.resolveToken(orgData)
	if token == "" {
		return nil, errors.New("gitlab authentication details not found")
	}

	baseURL := s.resolveBaseURL(orgData)
	projectPath := repo.FullName
	if projectPath == "" {
		projectPath = repo.Name
	}

	fullURL := fmt.Sprintf("%s/%s.git", baseURL, strings.TrimPrefix(projectPath, "/"))

	return &types.GitCloneParams{
		OrganizationID: orgData.OrganizationID,
		RepositoryID:   repo.ID,
		RepositoryName: repo.Name,
		URL:            fullURL,
		Provider:       models.ProviderGitLab,
		Branch:         "main",
		Auth: &types.GitCloneAuth{
			Type:  types.AuthModePAT,
			Token: token,
		},
	}, nil
}

// -------------------------------------------------------------------------------------
// Award Emojis (Reactions)
// -------------------------------------------------------------------------------------

func (s *GitLabService) CountReactions(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int) ([]types.ReactionsInComments, error) {
	comments, err := s.GetPullRequestReviewComments(ctx, orgData, repo, prNumber)
	if err != nil {
		return nil, err
	}

	projectID := s.encodeProjectID(repo)
	result := make([]types.ReactionsInComments, 0, len(comments))

	for _, c := range comments {
		if c.ID == "" {
			continue
		}
		apiPath := fmt.Sprintf("/projects/%s/merge_requests/%d/notes/%s/award_emoji", projectID, prNumber, c.ID)
		resp, body, err := s.doRequest(ctx, orgData, http.MethodGet, apiPath, nil)
		if err != nil || resp.StatusCode != http.StatusOK {
			continue
		}

		var awards []struct {
			ID   int    `json:"id"`
			Name string `json:"name"`
		}
		_ = json.Unmarshal(body, &awards)

		thumbsUp := 0
		thumbsDown := 0
		for _, a := range awards {
			if strings.HasPrefix(a.Name, "thumbsup") || a.Name == "+1" {
				thumbsUp++
			} else if strings.HasPrefix(a.Name, "thumbsdown") || a.Name == "-1" {
				thumbsDown++
			}
		}

		var r types.ReactionsInComments
		r.Reaction = "+1"
		r.Count = thumbsUp
		r.Reactions.ThumbsUp = thumbsUp
		r.Reactions.ThumbsDown = thumbsDown
		r.Comment.ID = c.ID
		result = append(result, r)
	}

	return result, nil
}

func (s *GitLabService) AddReactionToPR(ctx context.Context, orgData types.OrganizationAndTeamData, repo types.RepositoryDescriptor, prNumber int, reaction string) error {
	projectID := s.encodeProjectID(&repo)
	if projectID == "" {
		return errors.New("missing repository ID for AddReactionToPR")
	}

	emojiName := "thumbsup"
	if reaction == "-1" || strings.Contains(strings.ToLower(reaction), "down") {
		emojiName = "thumbsdown"
	}

	apiPath := fmt.Sprintf("/projects/%s/merge_requests/%d/award_emoji", projectID, prNumber)
	resp, body, err := s.doRequest(ctx, orgData, http.MethodPost, apiPath, map[string]string{"name": emojiName})
	if err != nil {
		return err
	}
	// 404/409 means already awarded
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusConflict {
		return fmt.Errorf("gitlab AddReactionToPR failed status %d: %s", resp.StatusCode, string(body))
	}

	return nil
}

func (s *GitLabService) AddReactionToComment(ctx context.Context, orgData types.OrganizationAndTeamData, repo types.RepositoryDescriptor, prNumber int, commentID int64, reaction string) error {
	projectID := s.encodeProjectID(&repo)
	if projectID == "" {
		return errors.New("missing repository ID for AddReactionToComment")
	}

	emojiName := "thumbsup"
	if reaction == "-1" || strings.Contains(strings.ToLower(reaction), "down") {
		emojiName = "thumbsdown"
	}

	apiPath := fmt.Sprintf("/projects/%s/merge_requests/%d/notes/%d/award_emoji", projectID, prNumber, commentID)
	resp, body, err := s.doRequest(ctx, orgData, http.MethodPost, apiPath, map[string]string{"name": emojiName})
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusConflict {
		return fmt.Errorf("gitlab AddReactionToComment failed status %d: %s", resp.StatusCode, string(body))
	}

	return nil
}

func (s *GitLabService) RemoveReactionsFromPR(ctx context.Context, orgData types.OrganizationAndTeamData, repo types.RepositoryDescriptor, prNumber int, reactions []string) error {
	projectID := s.encodeProjectID(&repo)
	if projectID == "" {
		return errors.New("missing repository ID for RemoveReactionsFromPR")
	}

	apiPath := fmt.Sprintf("/projects/%s/merge_requests/%d/award_emoji", projectID, prNumber)
	resp, body, err := s.doRequest(ctx, orgData, http.MethodGet, apiPath, nil)
	if err != nil || resp.StatusCode != http.StatusOK {
		return nil
	}

	var awards []struct {
		ID   int    `json:"id"`
		Name string `json:"name"`
	}
	_ = json.Unmarshal(body, &awards)

	for _, a := range awards {
		for _, target := range reactions {
			if strings.EqualFold(a.Name, target) || (target == "+1" && strings.HasPrefix(a.Name, "thumbsup")) {
				delPath := fmt.Sprintf("/projects/%s/merge_requests/%d/award_emoji/%d", projectID, prNumber, a.ID)
				_, _, _ = s.doRequest(ctx, orgData, http.MethodDelete, delPath, nil)
			}
		}
	}

	return nil
}

func (s *GitLabService) RemoveReactionsFromComment(ctx context.Context, orgData types.OrganizationAndTeamData, repo types.RepositoryDescriptor, prNumber int, commentID int64, reactions []string) error {
	projectID := s.encodeProjectID(&repo)
	if projectID == "" {
		return errors.New("missing repository ID for RemoveReactionsFromComment")
	}

	apiPath := fmt.Sprintf("/projects/%s/merge_requests/%d/notes/%d/award_emoji", projectID, prNumber, commentID)
	resp, body, err := s.doRequest(ctx, orgData, http.MethodGet, apiPath, nil)
	if err != nil || resp.StatusCode != http.StatusOK {
		return nil
	}

	var awards []struct {
		ID   int    `json:"id"`
		Name string `json:"name"`
	}
	_ = json.Unmarshal(body, &awards)

	for _, a := range awards {
		for _, target := range reactions {
			if strings.EqualFold(a.Name, target) || (target == "+1" && strings.HasPrefix(a.Name, "thumbsup")) {
				delPath := fmt.Sprintf("/projects/%s/merge_requests/%d/notes/%d/award_emoji/%d", projectID, prNumber, commentID, a.ID)
				_, _, _ = s.doRequest(ctx, orgData, http.MethodDelete, delPath, nil)
			}
		}
	}

	return nil
}

// -------------------------------------------------------------------------------------
// Webhooks Lifecycle
// -------------------------------------------------------------------------------------

func (s *GitLabService) DeleteWebhook(ctx context.Context, orgData types.OrganizationAndTeamData) error {
	// List all accessible repositories
	repos, err := s.GetRepositories(ctx, orgData, nil, "", "")
	if err != nil {
		return fmt.Errorf("failed to list repos for webhook cleanup: %w", err)
	}

	for _, repo := range repos {
		encodedID := url.PathEscape(repo.ID)
		apiPath := fmt.Sprintf("/projects/%s/hooks", encodedID)

		resp, body, err := s.doRequest(ctx, orgData, http.MethodGet, apiPath, nil)
		if err != nil || resp.StatusCode != http.StatusOK {
			continue
		}

		var hooks []struct {
			ID  int    `json:"id"`
			URL string `json:"url"`
		}
		if err := json.Unmarshal(body, &hooks); err != nil {
			continue
		}

		for _, hook := range hooks {
			if strings.Contains(hook.URL, "scandrix") {
				delPath := fmt.Sprintf("/projects/%s/hooks/%d", encodedID, hook.ID)
				_, _, _ = s.doRequest(ctx, orgData, http.MethodDelete, delPath, nil)
			}
		}
	}

	return nil
}

func (s *GitLabService) IsWebhookActive(ctx context.Context, orgData types.OrganizationAndTeamData, repositoryID string) (bool, error) {
	encodedID := url.PathEscape(repositoryID)
	apiPath := fmt.Sprintf("/projects/%s/hooks", encodedID)
	resp, body, err := s.doRequest(ctx, orgData, http.MethodGet, apiPath, nil)
	if err != nil {
		return false, err
	}
	if resp.StatusCode != http.StatusOK {
		return false, nil
	}

	var hooks []struct {
		ID int `json:"id"`
	}
	if err := json.Unmarshal(body, &hooks); err == nil && len(hooks) > 0 {
		return true, nil
	}

	return false, nil
}

// -------------------------------------------------------------------------------------
// Comment Formatting
// -------------------------------------------------------------------------------------

func (s *GitLabService) FormatReviewCommentBody(suggestion any, repoLanguage string, includeHeader, includeFooter bool) string {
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

func (s *GitLabService) ResolveMrAuthorFromWebhookPayload(ctx context.Context, orgData types.OrganizationAndTeamData, payload any) (*types.PullRequestUser, error) {
	var authorID int64
	switch p := payload.(type) {
	case map[string]any:
		if mr, ok := p["merge_request"].(map[string]any); ok {
			if id, ok := mr["author_id"].(float64); ok {
				authorID = int64(id)
			}
		}
		if authorID == 0 {
			if oa, ok := p["object_attributes"].(map[string]any); ok {
				if id, ok := oa["author_id"].(float64); ok {
					authorID = int64(id)
				}
			}
		}
	}

	if authorID == 0 || orgData.OrganizationID == "" {
		return nil, nil
	}

	cacheKey := fmt.Sprintf("gitlab-mr-author-%s-%d", orgData.OrganizationID, authorID)
	if cached, ok := s.getCached(cacheKey); ok {
		return cached.(*types.PullRequestUser), nil
	}

	author, err := s.GetUserByID(ctx, orgData, strconv.FormatInt(authorID, 10))
	if err != nil {
		return nil, err
	}

	if author != nil {
		s.setCached(cacheKey, author, 30*time.Minute)
	}

	return author, nil
}

func (s *GitLabService) GetRecentRepositoryComments(ctx context.Context, orgData types.OrganizationAndTeamData, repo types.RepositoryDescriptor, limit int) ([]*types.PullRequestReviewComment, error) {
	if limit <= 0 {
		limit = 100
	}
	// Fetch recent PRs for repo and collect review comments up to limit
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

func withGitLabTokenOverride(orgData types.OrganizationAndTeamData, tokenOverride string) types.OrganizationAndTeamData {
	if strings.TrimSpace(tokenOverride) != "" {
		orgData.AuthToken = tokenOverride
	}
	return orgData
}

func (s *GitLabService) ClosePullRequest(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, tokenOverride string) error {
	projectID := s.encodeProjectID(repo)
	if projectID == "" {
		return errors.New("missing repository ID for ClosePullRequest")
	}
	apiPath := fmt.Sprintf("/projects/%s/merge_requests/%d", projectID, prNumber)
	resp, body, err := s.doRequest(ctx, withGitLabTokenOverride(orgData, tokenOverride), http.MethodPut, apiPath, map[string]string{"state_event": "close"})
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("gitlab ClosePullRequest failed status %d: %s", resp.StatusCode, string(body))
	}
	return nil
}

func (s *GitLabService) AddLabels(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, labels []string, tokenOverride string) error {
	if len(labels) == 0 {
		return nil
	}
	projectID := s.encodeProjectID(repo)
	if projectID == "" {
		return errors.New("missing repository ID for AddLabels")
	}
	apiPath := fmt.Sprintf("/projects/%s/merge_requests/%d", projectID, prNumber)
	resp, body, err := s.doRequest(ctx, withGitLabTokenOverride(orgData, tokenOverride), http.MethodPut, apiPath, map[string]string{"add_labels": strings.Join(labels, ",")})
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("gitlab AddLabels failed status %d: %s", resp.StatusCode, string(body))
	}
	return nil
}

func (s *GitLabService) RemoveLabels(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, labels []string, tokenOverride string) error {
	if len(labels) == 0 {
		return nil
	}
	projectID := s.encodeProjectID(repo)
	if projectID == "" {
		return errors.New("missing repository ID for RemoveLabels")
	}
	apiPath := fmt.Sprintf("/projects/%s/merge_requests/%d", projectID, prNumber)
	resp, body, err := s.doRequest(ctx, withGitLabTokenOverride(orgData, tokenOverride), http.MethodPut, apiPath, map[string]string{"remove_labels": strings.Join(labels, ",")})
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("gitlab RemoveLabels failed status %d: %s", resp.StatusCode, string(body))
	}
	return nil
}

func (s *GitLabService) ListCheckRuns(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, headSHA string, tokenOverride string) (types.CheckRollupResult, error) {
	if strings.TrimSpace(headSHA) == "" {
		return types.CheckRollupResult{State: "unknown"}, errors.New("headSHA is required")
	}
	projectID := s.encodeProjectID(repo)
	if projectID == "" {
		return types.CheckRollupResult{State: "unknown"}, errors.New("missing repository ID for ListCheckRuns")
	}

	const maxPages = 5
	var checks []types.CheckRunDetail
	truncated := false
	effectiveOrg := withGitLabTokenOverride(orgData, tokenOverride)

	for page := 1; page <= maxPages; page++ {
		apiPath := fmt.Sprintf("/projects/%s/repository/commits/%s/statuses?per_page=100&page=%d", projectID, url.PathEscape(headSHA), page)
		resp, body, err := s.doRequest(ctx, effectiveOrg, http.MethodGet, apiPath, nil)
		if err != nil {
			return types.CheckRollupResult{State: "unknown"}, err
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return types.CheckRollupResult{State: "unknown"}, fmt.Errorf("gitlab ListCheckRuns failed status %d: %s", resp.StatusCode, string(body))
		}
		var statuses []struct {
			ID         int64      `json:"id"`
			Name       string     `json:"name"`
			Status     string     `json:"status"`
			TargetURL  string     `json:"target_url"`
			StartedAt  *time.Time `json:"started_at"`
			FinishedAt *time.Time `json:"finished_at"`
		}
		if err := json.Unmarshal(body, &statuses); err != nil {
			return types.CheckRollupResult{State: "unknown"}, fmt.Errorf("failed to decode gitlab commit statuses: %w", err)
		}
		for _, st := range statuses {
			runStatus := "completed"
			conclusion := ""
			switch strings.ToLower(st.Status) {
			case "pending":
				runStatus = "queued"
			case "running":
				runStatus = "in_progress"
			case "success":
				conclusion = "success"
			case "failed":
				conclusion = "failure"
			case "canceled", "cancelled":
				conclusion = "cancelled"
			case "skipped":
				conclusion = "skipped"
			}
			checks = append(checks, types.CheckRunDetail{
				ID:          strconv.FormatInt(st.ID, 10),
				Name:        st.Name,
				Status:      runStatus,
				Conclusion:  conclusion,
				DetailsURL:  st.TargetURL,
				StartedAt:   st.StartedAt,
				CompletedAt: st.FinishedAt,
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
		case "success", "skipped":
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

func (s *GitLabService) EnqueueMergeQueue(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, headSHA string, tokenOverride string) (types.MergeQueueResult, error) {
	projectID := s.encodeProjectID(repo)
	if projectID == "" {
		return types.MergeQueueResult{}, errors.New("missing repository ID for EnqueueMergeQueue")
	}
	apiPath := fmt.Sprintf("/projects/%s/merge_trains/merge_requests?merge_request_iid=%d", projectID, prNumber)
	resp, body, err := s.doRequest(ctx, withGitLabTokenOverride(orgData, tokenOverride), http.MethodPost, apiPath, nil)
	if err != nil {
		return types.MergeQueueResult{}, err
	}
	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusNotImplemented {
		return types.MergeQueueResult{State: "rejected", Message: string(body)}, fmt.Errorf("%w: gitlab merge train unavailable (status %d)", contracts.ErrCapabilityUnsupported, resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return types.MergeQueueResult{State: "rejected", Message: string(body)}, fmt.Errorf("gitlab EnqueueMergeQueue failed status %d: %s", resp.StatusCode, string(body))
	}
	return types.MergeQueueResult{Queued: true, State: "queued"}, nil
}

func (s *GitLabService) CompareCommits(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, baseRef, headSHA string, checkPaths []string, tokenOverride string) (types.CommitCompareResult, error) {
	projectID := s.encodeProjectID(repo)
	if projectID == "" {
		return types.CommitCompareResult{}, errors.New("missing repository ID for CompareCommits")
	}
	effectiveOrg := withGitLabTokenOverride(orgData, tokenOverride)

	aheadPath := fmt.Sprintf("/projects/%s/repository/compare?from=%s&to=%s", projectID, url.QueryEscape(baseRef), url.QueryEscape(headSHA))
	resp, body, err := s.doRequest(ctx, effectiveOrg, http.MethodGet, aheadPath, nil)
	if err != nil {
		return types.CommitCompareResult{}, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return types.CommitCompareResult{}, fmt.Errorf("gitlab CompareCommits failed status %d: %s", resp.StatusCode, string(body))
	}
	var aheadResp struct {
		Commits []json.RawMessage `json:"commits"`
	}
	if err := json.Unmarshal(body, &aheadResp); err != nil {
		return types.CommitCompareResult{}, fmt.Errorf("failed to decode gitlab compare response: %w", err)
	}

	behindPath := fmt.Sprintf("/projects/%s/repository/compare?from=%s&to=%s", projectID, url.QueryEscape(headSHA), url.QueryEscape(baseRef))
	bResp, bBody, err := s.doRequest(ctx, effectiveOrg, http.MethodGet, behindPath, nil)
	if err != nil {
		return types.CommitCompareResult{}, err
	}
	if bResp.StatusCode < 200 || bResp.StatusCode >= 300 {
		return types.CommitCompareResult{}, fmt.Errorf("gitlab CompareCommits behind check failed status %d: %s", bResp.StatusCode, string(bBody))
	}
	var behindResp struct {
		Commits []json.RawMessage `json:"commits"`
	}
	if err := json.Unmarshal(bBody, &behindResp); err != nil {
		return types.CommitCompareResult{}, fmt.Errorf("failed to decode gitlab behind compare response: %w", err)
	}

	var missing []string
	for _, p := range checkPaths {
		trimmed := strings.TrimPrefix(strings.TrimSpace(p), "/")
		if trimmed == "" {
			continue
		}
		filePath := fmt.Sprintf("/projects/%s/repository/files/%s?ref=%s", projectID, url.PathEscape(trimmed), url.QueryEscape(baseRef))
		fResp, fBody, err := s.doRequest(ctx, effectiveOrg, http.MethodGet, filePath, nil)
		if err != nil {
			return types.CommitCompareResult{}, err
		}
		if fResp.StatusCode == http.StatusNotFound {
			missing = append(missing, p)
			continue
		}
		if fResp.StatusCode < 200 || fResp.StatusCode >= 300 {
			return types.CommitCompareResult{}, fmt.Errorf("gitlab file existence check failed status %d: %s", fResp.StatusCode, string(fBody))
		}
	}

	status := "identical"
	if len(aheadResp.Commits) > 0 && len(behindResp.Commits) > 0 {
		status = "diverged"
	} else if len(aheadResp.Commits) > 0 {
		status = "ahead"
	} else if len(behindResp.Commits) > 0 {
		status = "behind"
	}

	return types.CommitCompareResult{
		AheadBy:          len(aheadResp.Commits),
		BehindBy:         len(behindResp.Commits),
		Status:           status,
		BaseFilesMissing: missing,
	}, nil
}

func (s *GitLabService) GetFileCommitHistory(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, branch string, paths []string, limit int, tokenOverride string) ([]types.FileCommitAuthor, error) {
	projectID := s.encodeProjectID(repo)
	if projectID == "" {
		return nil, errors.New("missing repository ID for GetFileCommitHistory")
	}
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}
	effectiveOrg := withGitLabTokenOverride(orgData, tokenOverride)

	var out []types.FileCommitAuthor
	for _, p := range paths {
		trimmed := strings.TrimSpace(p)
		if trimmed == "" {
			continue
		}
		q := url.Values{}
		if strings.TrimSpace(branch) != "" {
			q.Set("ref_name", branch)
		}
		q.Set("path", trimmed)
		q.Set("per_page", strconv.Itoa(limit))
		apiPath := fmt.Sprintf("/projects/%s/repository/commits?%s", projectID, q.Encode())
		resp, body, err := s.doRequest(ctx, effectiveOrg, http.MethodGet, apiPath, nil)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, fmt.Errorf("gitlab GetFileCommitHistory failed status %d: %s", resp.StatusCode, string(body))
		}
		var commits []struct {
			AuthorName    string    `json:"author_name"`
			AuthorEmail   string    `json:"author_email"`
			AuthoredDate  time.Time `json:"authored_date"`
			CommittedDate time.Time `json:"committed_date"`
		}
		if err := json.Unmarshal(body, &commits); err != nil {
			return nil, fmt.Errorf("failed to decode gitlab commits: %w", err)
		}

		byAuthor := make(map[string]*types.FileCommitAuthor)
		for _, c := range commits {
			key := c.AuthorEmail
			if key == "" {
				key = c.AuthorName
			}
			agg, exists := byAuthor[key]
			if !exists {
				agg = &types.FileCommitAuthor{
					Path:        trimmed,
					AuthorLogin: c.AuthorName,
					AuthorName:  c.AuthorName,
					AuthorEmail: c.AuthorEmail,
				}
				byAuthor[key] = agg
			}
			agg.CommitCount++
			ts := c.CommittedDate
			if ts.IsZero() {
				ts = c.AuthoredDate
			}
			if ts.After(agg.LastCommit) {
				agg.LastCommit = ts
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

func (s *GitLabService) ListAccessibleRepositories(ctx context.Context, userOAuthToken string) ([]string, error) {
	token := strings.TrimSpace(userOAuthToken)
	if token == "" {
		return nil, errors.New("user OAuth token is required")
	}
	orgData := types.OrganizationAndTeamData{AuthToken: token}
	const maxPages = 20
	var repos []string
	for page := 1; page <= maxPages; page++ {
		apiPath := fmt.Sprintf("/projects?membership=true&archived=false&per_page=100&page=%d", page)
		resp, body, err := s.doRequest(ctx, orgData, http.MethodGet, apiPath, nil)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, fmt.Errorf("gitlab ListAccessibleRepositories failed status %d: %s", resp.StatusCode, string(body))
		}
		var projects []struct {
			PathWithNamespace string `json:"path_with_namespace"`
			Archived          bool   `json:"archived"`
		}
		if err := json.Unmarshal(body, &projects); err != nil {
			return nil, fmt.Errorf("failed to decode gitlab projects: %w", err)
		}
		for _, p := range projects {
			if p.Archived || p.PathWithNamespace == "" {
				continue
			}
			repos = append(repos, p.PathWithNamespace)
		}
		if len(projects) < 100 {
			break
		}
	}
	return repos, nil
}
