package github

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"github.com/scandrix/backend/internal/platform/domain/types"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strings"
	"time"
)

// -------------------------------------------------------------------------------------
// Diff & Files API
// -------------------------------------------------------------------------------------

func (s *GitHubService) GetFilesByPullRequestId(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int) ([]*types.PullRequestFile, error) {
	token, err := s.resolveToken(ctx, orgData)
	if err != nil {
		return nil, err
	}

	owner, repoName, err := s.resolveOwnerRepo(orgData, repo)
	if err != nil {
		return nil, err
	}

	var allFiles []*types.PullRequestFile
	page := 1

	for {
		apiPath := fmt.Sprintf("/repos/%s/%s/pulls/%d/files?per_page=100&page=%d", owner, repoName, prNumber, page)

		var rawFiles []struct {
			SHA         string `json:"sha"`
			Filename    string `json:"filename"`
			Status      string `json:"status"`
			Additions   int    `json:"additions"`
			Deletions   int    `json:"deletions"`
			Changes     int    `json:"changes"`
			BlobURL     string `json:"blob_url"`
			RawURL      string `json:"raw_url"`
			ContentsURL string `json:"contents_url"`
			Patch       string `json:"patch"`
		}

		if err := s.executeRequest(ctx, token, http.MethodGet, apiPath, nil, &rawFiles); err != nil {
			return nil, err
		}

		if len(rawFiles) == 0 {
			break
		}

		for _, f := range rawFiles {
			allFiles = append(allFiles, &types.PullRequestFile{
				SHA:         f.SHA,
				Filename:    f.Filename,
				Status:      f.Status,
				Additions:   f.Additions,
				Deletions:   f.Deletions,
				Changes:     f.Changes,
				BlobURL:     f.BlobURL,
				RawURL:      f.RawURL,
				ContentsURL: f.ContentsURL,
				Patch:       f.Patch,
			})
		}

		if len(rawFiles) < 100 {
			break
		}
		page++
	}

	return allFiles, nil
}

func (s *GitHubService) GetChangedFilesSinceLastCommit(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, baseSHA, headSHA string) ([]string, error) {
	token, err := s.resolveToken(ctx, orgData)
	if err != nil {
		return nil, err
	}

	owner, repoName, err := s.resolveOwnerRepo(orgData, repo)
	if err != nil {
		return nil, err
	}

	apiPath := fmt.Sprintf("/repos/%s/%s/compare/%s...%s", owner, repoName, baseSHA, headSHA)

	var comp struct {
		Files []struct {
			Filename string `json:"filename"`
		} `json:"files"`
	}

	if err := s.executeRequest(ctx, token, http.MethodGet, apiPath, nil, &comp); err != nil {
		return nil, err
	}

	files := make([]string, len(comp.Files))
	for i, f := range comp.Files {
		files[i] = f.Filename
	}

	return files, nil
}

func (s *GitHubService) GetRepositoryContentFile(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, path, ref string) (*types.RepositoryFile, error) {
	token, err := s.resolveToken(ctx, orgData)
	if err != nil {
		return nil, err
	}

	owner, repoName, err := s.resolveOwnerRepo(orgData, repo)
	if err != nil {
		return nil, err
	}

	apiPath := fmt.Sprintf("/repos/%s/%s/contents/%s", owner, repoName, strings.TrimPrefix(path, "/"))
	if ref != "" {
		apiPath += "?ref=" + url.QueryEscape(ref)
	}

	var data struct {
		Name     string `json:"name"`
		Path     string `json:"path"`
		SHA      string `json:"sha"`
		Size     int    `json:"size"`
		Type     string `json:"type"`
		Content  string `json:"content"`
		Encoding string `json:"encoding"`
	}

	if err := s.executeRequest(ctx, token, http.MethodGet, apiPath, nil, &data); err != nil {
		return nil, err
	}

	var contentBytes []byte
	if data.Encoding == "base64" {
		cleaned := strings.ReplaceAll(data.Content, "\n", "")
		decoded, err := base64.StdEncoding.DecodeString(cleaned)
		if err == nil {
			contentBytes = decoded
		}
	} else {
		contentBytes = []byte(data.Content)
	}

	return &types.RepositoryFile{
		Path:     data.Path,
		Content:  string(contentBytes),
		SHA:      data.SHA,
		Size:     int64(data.Size),
		IsBinary: bytes.IndexByte(contentBytes, 0) != -1,
	}, nil
}

// GetRepositoryContentBatch retrieves multiple repository files in parallel using GraphQL batches of 50.
func (s *GitHubService) GetRepositoryContentBatch(ctx context.Context, orgData types.OrganizationAndTeamData, repo types.RepositoryDescriptor, files []string, ref string) (map[string]*types.RepositoryFile, error) {
	result := make(map[string]*types.RepositoryFile)
	if len(files) == 0 {
		return result, nil
	}

	token, err := s.resolveToken(ctx, orgData)
	if err != nil {
		return nil, err
	}

	owner, repoName, err := s.resolveOwnerRepo(orgData, &repo)
	if err != nil {
		return nil, err
	}

	if ref == "" {
		ref, _ = s.GetDefaultBranch(ctx, orgData, &repo)
		if ref == "" {
			ref = "HEAD"
		}
	}

	// Chunk files into batches of 50
	batchSize := s.batchSize
	if batchSize <= 0 {
		batchSize = 50
	}

	for i := 0; i < len(files); i += batchSize {
		end := i + batchSize
		if end > len(files) {
			end = len(files)
		}
		chunk := files[i:end]

		// Construct GraphQL query
		var queryBuf bytes.Buffer
		queryBuf.WriteString("query($owner: String!, $repo: String!) {\n")
		queryBuf.WriteString("  repository(owner: $owner, name: $repo) {\n")

		for idx, f := range chunk {
			expression := fmt.Sprintf("%s:%s", ref, strings.TrimPrefix(f, "/"))
			queryBuf.WriteString(fmt.Sprintf("    f%d: object(expression: %q) {\n", idx, expression))
			queryBuf.WriteString("      ... on Blob {\n")
			queryBuf.WriteString("        text\n")
			queryBuf.WriteString("        isBinary\n")
			queryBuf.WriteString("        byteSize\n")
			queryBuf.WriteString("        oid\n")
			queryBuf.WriteString("      }\n")
			queryBuf.WriteString("    }\n")
		}
		queryBuf.WriteString("  }\n")
		queryBuf.WriteString("}\n")

		gqlPayload := map[string]any{
			"query": queryBuf.String(),
			"variables": map[string]any{
				"owner": owner,
				"repo":  repoName,
			},
		}

		var gqlResp struct {
			Data struct {
				Repository map[string]*struct {
					Text     string `json:"text"`
					IsBinary bool   `json:"isBinary"`
					ByteSize int    `json:"byteSize"`
					OID      string `json:"oid"`
				} `json:"repository"`
			} `json:"data"`
			Errors []struct {
				Message string `json:"message"`
			} `json:"errors"`
		}

		if err := s.executeRequest(ctx, token, http.MethodPost, s.graphqlURL, gqlPayload, &gqlResp); err != nil {
			// Fallback: fetch sequentially via REST
			for _, f := range chunk {
				rf, err := s.GetRepositoryContentFile(ctx, orgData, &repo, f, ref)
				if err == nil && rf != nil {
					result[f] = rf
				}
			}
			continue
		}

		for idx, f := range chunk {
			alias := fmt.Sprintf("f%d", idx)
			blob := gqlResp.Data.Repository[alias]
			if blob != nil {
				result[f] = &types.RepositoryFile{
					Path:     f,
					Content:  blob.Text,
					SHA:      blob.OID,
					Size:     int64(blob.ByteSize),
					IsBinary: blob.IsBinary,
				}
			} else {
				// Fallback to REST for this file
				rf, err := s.GetRepositoryContentFile(ctx, orgData, &repo, f, ref)
				if err == nil && rf != nil {
					result[f] = rf
				}
			}
		}
	}

	return result, nil
}

func (s *GitHubService) GetRepositoryTree(ctx context.Context, orgData types.OrganizationAndTeamData, repositoryID string) ([]*types.TreeItem, error) {
	return s.GetRepositoryTreeByDirectory(ctx, orgData, repositoryID, "")
}

func (s *GitHubService) GetRepositoryTreeByDirectory(ctx context.Context, orgData types.OrganizationAndTeamData, repositoryID, directoryPath string) ([]*types.TreeItem, error) {
	token, err := s.resolveToken(ctx, orgData)
	if err != nil {
		return nil, err
	}

	parts := strings.Split(repositoryID, "/")
	if len(parts) != 2 {
		return nil, fmt.Errorf("invalid repositoryID %q; expected 'owner/name'", repositoryID)
	}
	owner, repoName := parts[0], parts[1]

	defaultBranch, err := s.GetDefaultBranch(ctx, orgData, &types.RepositoryDescriptor{Owner: owner, Name: repoName})
	if err != nil || defaultBranch == "" {
		defaultBranch = "HEAD"
	}

	apiPath := fmt.Sprintf("/repos/%s/%s/git/trees/%s?recursive=1", owner, repoName, defaultBranch)

	var treeResp struct {
		SHA  string `json:"sha"`
		Tree []struct {
			Path string `json:"path"`
			Mode string `json:"mode"`
			Type string `json:"type"`
			SHA  string `json:"sha"`
			Size int    `json:"size"`
		} `json:"tree"`
		Truncated bool `json:"truncated"`
	}

	if err := s.executeRequest(ctx, token, http.MethodGet, apiPath, nil, &treeResp); err != nil {
		return nil, err
	}

	cleanDir := strings.Trim(directoryPath, "/")
	results := make([]*types.TreeItem, 0, len(treeResp.Tree))

	for _, item := range treeResp.Tree {
		if cleanDir != "" {
			if !strings.HasPrefix(item.Path, cleanDir+"/") && item.Path != cleanDir {
				continue
			}
		}

		results = append(results, &types.TreeItem{
			Path: item.Path,
			Mode: item.Mode,
			Type: item.Type,
			SHA:  item.SHA,
			Size: int64(item.Size),
		})
	}

	return results, nil
}

func (s *GitHubService) GetRepositoryAllFiles(ctx context.Context, orgData types.OrganizationAndTeamData, repo types.RepositoryDescriptor, branch string, filePatterns, excludePatterns []string, maxFiles int) ([]*types.RepositoryFile, error) {
	repoID := fmt.Sprintf("%s/%s", repo.Owner, repo.Name)
	tree, err := s.GetRepositoryTree(ctx, orgData, repoID)
	if err != nil {
		return nil, err
	}

	var candidatePaths []string
	for _, item := range tree {
		if item.Type != "blob" {
			continue
		}

		// Filter patterns
		matched := len(filePatterns) == 0
		for _, pat := range filePatterns {
			if ok, _ := path.Match(pat, path.Base(item.Path)); ok {
				matched = true
				break
			}
		}
		if !matched {
			continue
		}

		excluded := false
		for _, pat := range excludePatterns {
			if ok, _ := path.Match(pat, path.Base(item.Path)); ok {
				excluded = true
				break
			}
		}
		if excluded {
			continue
		}

		candidatePaths = append(candidatePaths, item.Path)
		if maxFiles > 0 && len(candidatePaths) >= maxFiles {
			break
		}
	}

	batchResult, err := s.GetRepositoryContentBatch(ctx, orgData, repo, candidatePaths, branch)
	if err != nil {
		return nil, err
	}

	results := make([]*types.RepositoryFile, 0, len(batchResult))
	for _, rf := range batchResult {
		results = append(results, rf)
	}

	sort.Slice(results, func(i, j int) bool {
		return results[i].Path < results[j].Path
	})

	return results, nil
}

func (s *GitHubService) GetDefaultBranch(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor) (string, error) {
	r, err := s.FindRepositoryByName(ctx, orgData, repo.Name)
	if err != nil {
		return "", err
	}
	if r.DefaultBranch != "" {
		return r.DefaultBranch, nil
	}
	return "main", nil
}

// -------------------------------------------------------------------------------------
// Commits
// -------------------------------------------------------------------------------------

func (s *GitHubService) GetCommits(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, branch, author string) ([]*types.Commit, error) {
	token, err := s.resolveToken(ctx, orgData)
	if err != nil {
		return nil, err
	}

	owner, repoName, err := s.resolveOwnerRepo(orgData, repo)
	if err != nil {
		return nil, err
	}

	query := url.Values{}
	query.Set("per_page", "100")
	if branch != "" {
		query.Set("sha", branch)
	}
	if author != "" {
		query.Set("author", author)
	}

	apiPath := fmt.Sprintf("/repos/%s/%s/commits?%s", owner, repoName, query.Encode())

	var rawCommits []struct {
		SHA    string `json:"sha"`
		Commit struct {
			Message string `json:"message"`
			Author  struct {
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

	results := make([]*types.Commit, len(rawCommits))
	for i, c := range rawCommits {
		authorLogin := ""
		if c.Author != nil {
			authorLogin = c.Author.Login
		}
		results[i] = &types.Commit{
			SHA:     c.SHA,
			Message: c.Commit.Message,
			Author: types.GitActor{
				Name:  c.Commit.Author.Name,
				Email: c.Commit.Author.Email,
			},
			AuthorName:  c.Commit.Author.Name,
			AuthorEmail: c.Commit.Author.Email,
			AuthorLogin: authorLogin,
			Date:        c.Commit.Author.Date,
		}
	}

	return results, nil
}

func (s *GitHubService) GetCommitsForPullRequestForCodeReview(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int) ([]*types.Commit, error) {
	token, err := s.resolveToken(ctx, orgData)
	if err != nil {
		return nil, err
	}

	owner, repoName, err := s.resolveOwnerRepo(orgData, repo)
	if err != nil {
		return nil, err
	}

	apiPath := fmt.Sprintf("/repos/%s/%s/pulls/%d/commits?per_page=100", owner, repoName, prNumber)

	var rawCommits []struct {
		SHA    string `json:"sha"`
		Commit struct {
			Message string `json:"message"`
			Author  struct {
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

	results := make([]*types.Commit, len(rawCommits))
	for i, c := range rawCommits {
		authorLogin := ""
		if c.Author != nil {
			authorLogin = c.Author.Login
		}
		results[i] = &types.Commit{
			SHA:     c.SHA,
			Message: c.Commit.Message,
			Author: types.GitActor{
				Name:  c.Commit.Author.Name,
				Email: c.Commit.Author.Email,
			},
			AuthorName:  c.Commit.Author.Name,
			AuthorEmail: c.Commit.Author.Email,
			AuthorLogin: authorLogin,
			Date:        c.Commit.Author.Date,
		}
	}

	return results, nil
}
