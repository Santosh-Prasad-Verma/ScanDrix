package forgejo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/scandrix/backend/internal/platform/domain/types"
	"github.com/scandrix/backend/pkg/models"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// -------------------------------------------------------------------------------------
// Pull Requests
// -------------------------------------------------------------------------------------

func (s *ForgejoService) GetPullRequests(
	ctx context.Context,
	orgData types.OrganizationAndTeamData,
	repo *types.RepositoryDescriptor,
	state, author, branch string,
) ([]*types.PullRequest, error) {
	baseURL, token := s.extractCredentials(orgData)
	owner, repoName := s.parseOwnerAndRepo(repo)
	if owner == "" || repoName == "" {
		return nil, errors.New("repository descriptor required")
	}

	queryState := "all"
	if state != "" && state != "all" {
		queryState = state
	}

	endpoint := fmt.Sprintf("/repos/%s/%s/pulls?state=%s&limit=50", owner, repoName, queryState)
	respBytes, statusCode, err := s.doRequest(ctx, baseURL, token, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	if statusCode == http.StatusNotFound {
		return []*types.PullRequest{}, nil
	}
	if statusCode < 200 || statusCode >= 300 {
		return nil, fmt.Errorf("forgejo list pull requests returned status %d: %s", statusCode, string(respBytes))
	}

	var rawPRs []forgejoPullRequestJSON
	if err := json.Unmarshal(respBytes, &rawPRs); err != nil {
		return nil, fmt.Errorf("decode prs response: %w", err)
	}

	var result []*types.PullRequest
	for _, raw := range rawPRs {
		pr := s.transformPullRequest(raw, owner, repoName, orgData)
		if author != "" && pr.User.Login != author && pr.User.Name != author {
			continue
		}
		if branch != "" && pr.SourceRefName != branch && pr.TargetRefName != branch {
			continue
		}
		result = append(result, pr)
	}

	return result, nil
}

func (s *ForgejoService) GetPullRequest(
	ctx context.Context,
	orgData types.OrganizationAndTeamData,
	repo *types.RepositoryDescriptor,
	prNumber int,
) (*types.PullRequest, error) {
	baseURL, token := s.extractCredentials(orgData)
	owner, repoName := s.parseOwnerAndRepo(repo)
	if owner == "" || repoName == "" {
		return nil, errors.New("repository descriptor required")
	}

	endpoint := fmt.Sprintf("/repos/%s/%s/pulls/%d", owner, repoName, prNumber)
	respBytes, statusCode, err := s.doRequest(ctx, baseURL, token, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	if statusCode == http.StatusNotFound {
		return nil, nil
	}
	if statusCode < 200 || statusCode >= 300 {
		return nil, fmt.Errorf("forgejo get pull request returned status %d: %s", statusCode, string(respBytes))
	}

	var raw forgejoPullRequestJSON
	if err := json.Unmarshal(respBytes, &raw); err != nil {
		return nil, fmt.Errorf("decode pr response: %w", err)
	}

	return s.transformPullRequest(raw, owner, repoName, orgData), nil
}

func (s *ForgejoService) GetPullRequestByNumber(
	ctx context.Context,
	orgData types.OrganizationAndTeamData,
	repo *types.RepositoryDescriptor,
	prNumber int,
) (*types.PullRequest, error) {
	return s.GetPullRequest(ctx, orgData, repo, prNumber)
}

func (s *ForgejoService) GetPullRequestsByRepository(
	ctx context.Context,
	orgData types.OrganizationAndTeamData,
	repo types.RepositoryDescriptor,
) ([]*types.PullRequest, error) {
	return s.GetPullRequests(ctx, orgData, &repo, "open", "", "")
}

type forgejoPullRequestJSON struct {
	ID        int64      `json:"id"`
	Number    int        `json:"number"`
	Title     string     `json:"title"`
	Body      string     `json:"body"`
	State     string     `json:"state"`
	Merged    bool       `json:"merged"`
	Draft     bool       `json:"draft"`
	HTMLURL   string     `json:"html_url"`
	CreatedAt time.Time  `json:"created_at"`
	UpdatedAt time.Time  `json:"updated_at"`
	ClosedAt  *time.Time `json:"closed_at"`
	MergedAt  *time.Time `json:"merged_at"`
	User      struct {
		ID       int64  `json:"id"`
		Login    string `json:"login"`
		FullName string `json:"full_name"`
	} `json:"user"`
	Head struct {
		Ref  string `json:"ref"`
		SHA  string `json:"sha"`
		Repo struct {
			ID            int64  `json:"id"`
			Name          string `json:"name"`
			FullName      string `json:"full_name"`
			DefaultBranch string `json:"default_branch"`
		} `json:"repo"`
	} `json:"head"`
	Base struct {
		Ref  string `json:"ref"`
		SHA  string `json:"sha"`
		Repo struct {
			ID            int64  `json:"id"`
			Name          string `json:"name"`
			FullName      string `json:"full_name"`
			DefaultBranch string `json:"default_branch"`
		} `json:"repo"`
	} `json:"base"`
}

func (s *ForgejoService) transformPullRequest(
	raw forgejoPullRequestJSON,
	owner, repoName string,
	orgData types.OrganizationAndTeamData,
) *types.PullRequest {
	state := "open"
	if raw.Merged {
		state = "merged"
	} else if raw.State == "closed" {
		state = "closed"
	}

	fullName := fmt.Sprintf("%s/%s", owner, repoName)
	if raw.Base.Repo.FullName != "" {
		fullName = raw.Base.Repo.FullName
	}

	isDraft := raw.Draft
	titleLower := strings.ToLower(raw.Title)
	if strings.HasPrefix(titleLower, "wip:") || strings.HasPrefix(titleLower, "[wip]") ||
		strings.HasPrefix(titleLower, "draft:") || strings.HasPrefix(titleLower, "[draft]") {
		isDraft = true
	}

	userName := raw.User.FullName
	if userName == "" {
		userName = raw.User.Login
	}

	closedAtStr := ""
	if raw.ClosedAt != nil {
		closedAtStr = raw.ClosedAt.Format(time.RFC3339)
	}
	mergedAtStr := ""
	if raw.MergedAt != nil {
		mergedAtStr = raw.MergedAt.Format(time.RFC3339)
	}

	return &types.PullRequest{
		ID:             strconv.FormatInt(raw.ID, 10),
		Number:         raw.Number,
		PullNumber:     raw.Number,
		OrganizationID: orgData.OrganizationID,
		Title:          raw.Title,
		Body:           raw.Body,
		State:          state,
		PRURL:          raw.HTMLURL,
		Repository:     fullName,
		RepositoryID:   strconv.FormatInt(raw.Base.Repo.ID, 10),
		SourceRefName:  raw.Head.Ref,
		TargetRefName:  raw.Base.Ref,
		CreatedAt:      raw.CreatedAt.Format(time.RFC3339),
		UpdatedAt:      raw.UpdatedAt.Format(time.RFC3339),
		ClosedAt:       closedAtStr,
		MergedAt:       mergedAtStr,
		IsDraft:        isDraft,
		User: types.PullRequestUser{
			ID:    strconv.FormatInt(raw.User.ID, 10),
			Login: raw.User.Login,
			Name:  userName,
		},
		Head: types.PullRequestBranchReference{
			Ref: raw.Head.Ref,
			SHA: raw.Head.SHA,
			Repo: types.PullRequestRepoReference{
				ID:            strconv.FormatInt(raw.Head.Repo.ID, 10),
				Name:          raw.Head.Repo.Name,
				FullName:      raw.Head.Repo.FullName,
				DefaultBranch: raw.Head.Repo.DefaultBranch,
			},
		},
		Base: types.PullRequestBranchReference{
			Ref: raw.Base.Ref,
			SHA: raw.Base.SHA,
			Repo: types.PullRequestRepoReference{
				ID:            strconv.FormatInt(raw.Base.Repo.ID, 10),
				Name:          raw.Base.Repo.Name,
				FullName:      fullName,
				DefaultBranch: raw.Base.Repo.DefaultBranch,
			},
		},
	}
}

// -------------------------------------------------------------------------------------
// Repositories & Organizations
// -------------------------------------------------------------------------------------

func (s *ForgejoService) GetRepositories(
	ctx context.Context,
	orgData types.OrganizationAndTeamData,
	archived *bool,
	visibility, language string,
) ([]*types.Repositories, error) {
	baseURL, token := s.extractCredentials(orgData)
	var repos []*types.Repositories
	seenIDs := make(map[string]bool)

	// 1. Current user repos
	userEndpoint := "/user/repos?limit=50"
	respBytes, statusCode, err := s.doRequest(ctx, baseURL, token, http.MethodGet, userEndpoint, nil)
	if err == nil && statusCode == http.StatusOK {
		var rawUserRepos []forgejoRepoJSON
		if err := json.Unmarshal(respBytes, &rawUserRepos); err == nil {
			for _, r := range rawUserRepos {
				idStr := strconv.FormatInt(r.ID, 10)
				if !seenIDs[idStr] {
					seenIDs[idStr] = true
					repos = append(repos, s.transformRepository(r))
				}
			}
		}
	}

	// 2. Organization repos
	orgsEndpoint := "/user/orgs?limit=50"
	respBytes, statusCode, err = s.doRequest(ctx, baseURL, token, http.MethodGet, orgsEndpoint, nil)
	if err == nil && statusCode == http.StatusOK {
		var orgs []struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(respBytes, &orgs); err == nil {
			for _, org := range orgs {
				if org.Name == "" {
					continue
				}
				orgReposEndpoint := fmt.Sprintf("/orgs/%s/repos?limit=50", org.Name)
				rBytes, rStatus, rErr := s.doRequest(ctx, baseURL, token, http.MethodGet, orgReposEndpoint, nil)
				if rErr == nil && rStatus == http.StatusOK {
					var rawOrgRepos []forgejoRepoJSON
					if err := json.Unmarshal(rBytes, &rawOrgRepos); err == nil {
						for _, r := range rawOrgRepos {
							idStr := strconv.FormatInt(r.ID, 10)
							if !seenIDs[idStr] {
								seenIDs[idStr] = true
								repos = append(repos, s.transformRepository(r))
							}
						}
					}
				}
			}
		}
	}

	// Filtering
	var filtered []*types.Repositories
	for _, r := range repos {
		if visibility != "" && r.Visibility != visibility {
			continue
		}
		if language != "" && !strings.EqualFold(r.Language, language) {
			continue
		}
		filtered = append(filtered, r)
	}

	return filtered, nil
}

type forgejoRepoJSON struct {
	ID            int64     `json:"id"`
	Name          string    `json:"name"`
	FullName      string    `json:"full_name"`
	CloneURL      string    `json:"clone_url"`
	HTMLURL       string    `json:"html_url"`
	AvatarURL     string    `json:"avatar_url"`
	DefaultBranch string    `json:"default_branch"`
	Private       bool      `json:"private"`
	Archived      bool      `json:"archived"`
	UpdatedAt     time.Time `json:"updated_at"`
	Owner         struct {
		Login     string `json:"login"`
		AvatarURL string `json:"avatar_url"`
	} `json:"owner"`
}

func (s *ForgejoService) transformRepository(raw forgejoRepoJSON) *types.Repositories {
	visibility := "public"
	if raw.Private {
		visibility = "private"
	}
	avatar := raw.AvatarURL
	if avatar == "" {
		avatar = raw.Owner.AvatarURL
	}

	return &types.Repositories{
		ID:               strconv.FormatInt(raw.ID, 10),
		Name:             raw.Name,
		FullName:         raw.FullName,
		HTTPURL:          raw.CloneURL,
		AvatarURL:        avatar,
		OrganizationName: raw.Owner.Login,
		Visibility:       visibility,
		DefaultBranch:    raw.DefaultBranch,
		LastActivityAt:   raw.UpdatedAt.Format(time.RFC3339),
	}
}

func (s *ForgejoService) GetOrganizations(ctx context.Context, orgData types.OrganizationAndTeamData) ([]*types.Organization, error) {
	baseURL, token := s.extractCredentials(orgData)
	endpoint := "/user/orgs?limit=50"
	respBytes, statusCode, err := s.doRequest(ctx, baseURL, token, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	if statusCode < 200 || statusCode >= 300 {
		return nil, fmt.Errorf("forgejo list orgs returned status %d: %s", statusCode, string(respBytes))
	}

	var rawOrgs []struct {
		ID        int64  `json:"id"`
		Name      string `json:"name"`
		UserName  string `json:"username"`
		AvatarURL string `json:"avatar_url"`
	}
	if err := json.Unmarshal(respBytes, &rawOrgs); err != nil {
		return nil, fmt.Errorf("decode orgs: %w", err)
	}

	var orgs []*types.Organization
	for _, o := range rawOrgs {
		name := o.Name
		if name == "" {
			name = o.UserName
		}
		orgs = append(orgs, &types.Organization{
			ID:        strconv.FormatInt(o.ID, 10),
			Name:      name,
			AvatarURL: o.AvatarURL,
		})
	}
	return orgs, nil
}

func (s *ForgejoService) GetListMembers(ctx context.Context, orgData types.OrganizationAndTeamData) ([]types.PullRequestAuthor, error) {
	baseURL, token := s.extractCredentials(orgData)
	orgs, _ := s.GetOrganizations(ctx, orgData)

	var members []types.PullRequestAuthor
	seen := make(map[string]bool)

	for _, org := range orgs {
		endpoint := fmt.Sprintf("/orgs/%s/members?limit=50", org.Name)
		respBytes, statusCode, err := s.doRequest(ctx, baseURL, token, http.MethodGet, endpoint, nil)
		if err == nil && statusCode == http.StatusOK {
			var rawUsers []struct {
				ID       int64  `json:"id"`
				Login    string `json:"login"`
				FullName string `json:"full_name"`
			}
			if err := json.Unmarshal(respBytes, &rawUsers); err == nil {
				for _, u := range rawUsers {
					idStr := strconv.FormatInt(u.ID, 10)
					if !seen[idStr] {
						seen[idStr] = true
						name := u.FullName
						if name == "" {
							name = u.Login
						}
						members = append(members, types.PullRequestAuthor{
							ID:   idStr,
							Name: name,
						})
					}
				}
			}
		}
	}

	// Fallback to current user if no org members
	if len(members) == 0 {
		user, err := s.GetCurrentUser(ctx, orgData)
		if err == nil && user != nil {
			members = append(members, types.PullRequestAuthor{
				ID:   user.ID,
				Name: user.Name,
			})
		}
	}

	return members, nil
}

func (s *ForgejoService) VerifyConnection(ctx context.Context, orgData types.OrganizationAndTeamData) (*types.CodeManagementConnectionStatus, error) {
	user, err := s.GetCurrentUser(ctx, orgData)
	if err != nil || user == nil {
		return &types.CodeManagementConnectionStatus{
			HasConnection:   false,
			IsConnected:     false,
			IsSetupComplete: false,
			Message:         "Failed to authenticate with Forgejo",
			PlatformName:    string(models.ProviderForgejo),
		}, err
	}

	return &types.CodeManagementConnectionStatus{
		HasConnection:   true,
		IsConnected:     true,
		IsSetupComplete: true,
		Message:         fmt.Sprintf("Authenticated as %s (%s)", user.Name, user.Login),
		PlatformName:    string(models.ProviderForgejo),
	}, nil
}

// -------------------------------------------------------------------------------------
// Pull Request Files & Diffs
// -------------------------------------------------------------------------------------

func (s *ForgejoService) GetFilesByPullRequestId(
	ctx context.Context,
	orgData types.OrganizationAndTeamData,
	repo *types.RepositoryDescriptor,
	prNumber int,
) ([]*types.PullRequestFile, error) {
	baseURL, token := s.extractCredentials(orgData)
	owner, repoName := s.parseOwnerAndRepo(repo)
	if owner == "" || repoName == "" {
		return nil, errors.New("repository descriptor required")
	}

	filesEndpoint := fmt.Sprintf("/repos/%s/%s/pulls/%d/files?limit=100", owner, repoName, prNumber)
	respBytes, statusCode, err := s.doRequest(ctx, baseURL, token, http.MethodGet, filesEndpoint, nil)
	if err != nil {
		return nil, err
	}
	if statusCode < 200 || statusCode >= 300 {
		return nil, fmt.Errorf("forgejo get pr files returned status %d: %s", statusCode, string(respBytes))
	}

	var rawFiles []struct {
		Filename         string `json:"filename"`
		Status           string `json:"status"`
		Additions        int    `json:"additions"`
		Deletions        int    `json:"deletions"`
		Changes          int    `json:"changes"`
		PreviousFilename string `json:"previous_filename"`
	}
	if err := json.Unmarshal(respBytes, &rawFiles); err != nil {
		return nil, fmt.Errorf("decode pr files: %w", err)
	}

	// Fetch unified diff to associate patches per file
	diffEndpoint := fmt.Sprintf("/repos/%s/%s/pulls/%d.diff", owner, repoName, prNumber)
	diffBytes, diffStatus, _ := s.doRequest(ctx, baseURL, token, http.MethodGet, diffEndpoint, nil)
	patchMap := make(map[string]string)
	if diffStatus == http.StatusOK && len(diffBytes) > 0 {
		patchMap = s.parseUnifiedDiff(string(diffBytes))
	}

	var files []*types.PullRequestFile
	for _, f := range rawFiles {
		patch := patchMap[f.Filename]
		files = append(files, &types.PullRequestFile{
			Filename:  f.Filename,
			Status:    f.Status,
			Additions: f.Additions,
			Deletions: f.Deletions,
			Changes:   f.Changes,
			Patch:     patch,
		})
	}

	return files, nil
}

func (s *ForgejoService) parseUnifiedDiff(diffContent string) map[string]string {
	patchMap := make(map[string]string)
	if diffContent == "" {
		return patchMap
	}

	// Split by file diff headers
	sections := strings.Split(diffContent, "diff --git ")
	for _, section := range sections {
		if strings.TrimSpace(section) == "" {
			continue
		}
		lines := strings.Split(section, "\n")
		if len(lines) == 0 {
			continue
		}

		header := lines[0]
		// Format: a/path b/path
		parts := strings.Split(header, " ")
		if len(parts) < 2 {
			continue
		}
		bPath := strings.TrimPrefix(parts[1], "b/")

		idx := strings.Index(section, "@@")
		if idx == -1 {
			patchMap[bPath] = ""
			continue
		}
		patchMap[bPath] = strings.TrimSpace(section[idx:])
	}

	return patchMap
}

func (s *ForgejoService) GetChangedFilesSinceLastCommit(
	ctx context.Context,
	orgData types.OrganizationAndTeamData,
	repo *types.RepositoryDescriptor,
	prNumber int,
	baseSHA, headSHA string,
) ([]string, error) {
	files, err := s.GetFilesByPullRequestId(ctx, orgData, repo, prNumber)
	if err != nil {
		return nil, err
	}
	var filenames []string
	for _, f := range files {
		filenames = append(filenames, f.Filename)
	}
	return filenames, nil
}

func (s *ForgejoService) GetPullRequestsWithFiles(
	ctx context.Context,
	orgData types.OrganizationAndTeamData,
	repo *types.RepositoryDescriptor,
) ([]*types.PullRequestWithFiles, error) {
	prs, err := s.GetPullRequests(ctx, orgData, repo, "open", "", "")
	if err != nil {
		return nil, err
	}

	var result []*types.PullRequestWithFiles
	for _, pr := range prs {
		files, err := s.GetFilesByPullRequestId(ctx, orgData, repo, pr.Number)
		if err != nil {
			continue
		}

		result = append(result, &types.PullRequestWithFiles{
			PullRequest:      *pr,
			ID:               pr.Number,
			PullNumber:       pr.Number,
			State:            pr.State,
			Title:            pr.Title,
			Repository:       pr.Repository,
			PullRequestFiles: files,
			Files:            files,
		})
	}

	return result, nil
}

func (s *ForgejoService) GetPullRequestsForRTTM(
	ctx context.Context,
	orgData types.OrganizationAndTeamData,
	repo *types.RepositoryDescriptor,
) ([]*types.PullRequestCodeReviewTime, error) {
	prs, err := s.GetPullRequests(ctx, orgData, repo, "closed", "", "")
	if err != nil {
		return nil, err
	}

	var reviewTimes []*types.PullRequestCodeReviewTime
	for _, pr := range prs {
		created, _ := time.Parse(time.RFC3339, pr.CreatedAt)
		var closed *time.Time
		if pr.ClosedAt != "" {
			if t, err := time.Parse(time.RFC3339, pr.ClosedAt); err == nil {
				closed = &t
			}
		}
		reviewTimes = append(reviewTimes, &types.PullRequestCodeReviewTime{
			PRNumber:  pr.Number,
			CreatedAt: created,
			ClosedAt:  closed,
			Author:    pr.User.Login,
		})
	}
	return reviewTimes, nil
}
