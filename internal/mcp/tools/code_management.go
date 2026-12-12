// ═══════════════════════════════════════════════════════════════
// ScanDrix AI - Enterprise MCP Code Management Tools
// File: code_management.go
// Copyright (c) 2026 ScanDrix AI.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).
// ═══════════════════════════════════════════════════════════════

package tools

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
)

// RepositoryRecord represents metadata for a source repository in ScanDrix.
type RepositoryRecord struct {
	ID               string         `json:"id"`
	Name             string         `json:"name"`
	HTTPURL          string         `json:"http_url"`
	AvatarURL        string         `json:"avatar_url"`
	OrganizationName string         `json:"organizationName"`
	Visibility       string         `json:"visibility"` // "public", "private"
	Selected         bool           `json:"selected"`
	DefaultBranch    string         `json:"default_branch,omitempty"`
	Project          map[string]any `json:"project,omitempty"`
	WorkspaceID      string         `json:"workspaceId,omitempty"`
}

// PullRequestRecord represents an open or closed pull request in ScanDrix.
type PullRequestRecord struct {
	ID             string         `json:"id"`
	Number         int            `json:"number"`
	Title          string         `json:"title"`
	Body           string         `json:"body"`
	Message        string         `json:"message,omitempty"`
	State          string         `json:"state"` // "open", "closed", "merged"
	OrganizationID string         `json:"organizationId"`
	RepositoryData map[string]any `json:"repositoryData"`
	PRURL          string         `json:"prURL"`
	CreatedAt      string         `json:"created_at"`
	UpdatedAt      string         `json:"updated_at"`
	ClosedAt       string         `json:"closed_at,omitempty"`
	MergedAt       string         `json:"merged_at,omitempty"`
	Head           map[string]any `json:"head"`
	Base           map[string]any `json:"base"`
	User           map[string]any `json:"user"`
	Additions      int            `json:"additions,omitempty"`
	Deletions      int            `json:"deletions,omitempty"`
	ChangedFiles   int            `json:"changedFiles,omitempty"`
}

// CommitRecord represents a git commit in ScanDrix.
type CommitRecord struct {
	SHA         string         `json:"sha"`
	Message     string         `json:"message"`
	Author      map[string]any `json:"author"`
	CommittedAt string         `json:"committedAt"`
	URL         string         `json:"url,omitempty"`
}

// Global thread-safe in-memory registry for local or dynamically tracked repositories & PRs
var (
	repoStoreMu sync.RWMutex
	repoStore   = make(map[string]RepositoryRecord)
	prStoreMu   sync.RWMutex
	prStore     = make(map[string]PullRequestRecord)
)

// RegisterLocalRepository registers a known repository into the MCP server catalog.
func RegisterLocalRepository(repo RepositoryRecord) {
	repoStoreMu.Lock()
	defer repoStoreMu.Unlock()
	repoStore[repo.ID] = repo
}

// RegisterLocalPullRequest registers a pull request into the MCP server catalog.
func RegisterLocalPullRequest(pr PullRequestRecord) {
	prStoreMu.Lock()
	defer prStoreMu.Unlock()
	prStore[pr.ID] = pr
}

// GetCodeManagementTools returns the full suite of code management MCP tools in ScanDrix.
func GetCodeManagementTools() []MCPTool {
	return GetCodeManagementToolsWithBackends(nil)
}

// GetCodeManagementToolsWithBackends returns code management MCP tools wired to durable
// multi-tenant HTTP backends (never falling back to CWD or process-local maps over HTTP).
func GetCodeManagementToolsWithBackends(backends *LiveBackends) []MCPTool {
	var toolList []MCPTool

	// 1. SCANDRIX_LIST_REPOSITORIES
	listReposHandler := func(ctx context.Context, args map[string]any) (any, error) {
		orgID, err := ResolveAuthorizedOrganizationID(ctx, args, true)
		if err != nil {
			return nil, err
		}

		if !IsLocalStdioContext(ctx) {
			cb := backends.GetCode()
			if cb == nil {
				return nil, fmt.Errorf("code management backend is unavailable")
			}
			wsID, parseErr := ParseWorkspaceUUID(orgID)
			if parseErr != nil {
				return nil, parseErr
			}
			repos, listErr := cb.ListRepositories(ctx, wsID)
			if listErr != nil {
				return nil, listErr
			}
			return map[string]any{
				"success": true,
				"count":   len(repos),
				"data":    repos,
			}, nil
		}

		if cb := backends.GetCode(); cb != nil {
			if wsID, parseErr := ParseWorkspaceUUID(orgID); parseErr == nil {
				repos, listErr := cb.ListRepositories(ctx, wsID)
				if listErr != nil {
					return nil, listErr
				}
				return map[string]any{"success": true, "count": len(repos), "data": repos}, nil
			}
		}

		repoStoreMu.RLock()
		defer repoStoreMu.RUnlock()

		var matched []RepositoryRecord
		for _, r := range repoStore {
			if r.WorkspaceID == orgID {
				matched = append(matched, r)
			}
		}

		if matched == nil {
			matched = []RepositoryRecord{}
		}

		return map[string]any{
			"success": true,
			"count":   len(matched),
			"data":    matched,
		}, nil
	}

	toolList = append(toolList,
		MCPTool{
			Name:        "SCANDRIX_LIST_REPOSITORIES",
			Description: "List all repositories accessible to the team. Use this to discover available repositories, check repository metadata (private/public, archived status, languages), or when you need to see what repositories exist before performing other operations.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"organizationId": map[string]string{"type": "string", "description": "Organization UUID"},
					"teamId":         map[string]string{"type": "string", "description": "Optional team UUID filter"},
					"filters": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"language": map[string]string{"type": "string"},
							"archived": map[string]string{"type": "boolean"},
							"private":  map[string]string{"type": "boolean"},
						},
					},
				},
				"required": []string{"organizationId"},
			},
			Handler: listReposHandler,
		},
		MCPTool{
			Name:        "list_repositories",
			Description: "List all repositories accessible to the team.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"organizationId": map[string]string{"type": "string"},
					"teamId":         map[string]string{"type": "string"},
				},
				"required": []string{"organizationId"},
			},
			Handler: listReposHandler,
		},
	)

	// 2. SCANDRIX_LIST_PULL_REQUESTS
	listPRsHandler := func(ctx context.Context, args map[string]any) (any, error) {
		orgID, err := ResolveAuthorizedOrganizationID(ctx, args, true)
		if err != nil {
			return nil, err
		}

		repoID := ArgString(args, "repositoryId", "repoId", "id")
		if !IsLocalStdioContext(ctx) {
			cb := backends.GetCode()
			if cb == nil {
				return nil, fmt.Errorf("code management backend is unavailable")
			}
			wsID, parseErr := ParseWorkspaceUUID(orgID)
			if parseErr != nil {
				return nil, parseErr
			}
			prs, prErr := cb.ListPullRequests(ctx, wsID, repoID)
			if prErr != nil {
				return nil, prErr
			}
			return map[string]any{"success": true, "count": len(prs), "data": prs}, nil
		}

		prStoreMu.RLock()
		defer prStoreMu.RUnlock()

		var matched []PullRequestRecord
		for _, pr := range prStore {
			if pr.OrganizationID == orgID {
				matched = append(matched, pr)
			}
		}

		if matched == nil {
			matched = []PullRequestRecord{}
		}

		return map[string]any{
			"success": true,
			"count":   len(matched),
			"data":    matched,
		}, nil
	}

	toolList = append(toolList,
		MCPTool{
			Name:        "SCANDRIX_LIST_PULL_REQUESTS",
			Description: "List pull requests for a repository with advanced filters.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"organizationId": map[string]string{"type": "string"},
					"teamId":         map[string]string{"type": "string"},
					"filters": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"state": map[string]string{"type": "string", "description": "open, closed, or merged"},
						},
					},
				},
				"required": []string{"organizationId"},
			},
			Handler: listPRsHandler,
		},
		MCPTool{
			Name:        "list_pull_requests",
			Description: "List pull requests for a repository with advanced filters.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"organizationId": map[string]string{"type": "string"},
					"teamId":         map[string]string{"type": "string"},
				},
				"required": []string{"organizationId"},
			},
			Handler: listPRsHandler,
		},
	)

	// 3. SCANDRIX_LIST_COMMITS
	listCommitsHandler := func(ctx context.Context, args map[string]any) (any, error) {
		orgID, err := ResolveAuthorizedOrganizationID(ctx, args, true)
		if err != nil {
			return nil, err
		}

		if !IsLocalStdioContext(ctx) {
			cb := backends.GetCode()
			if cb == nil {
				return nil, fmt.Errorf("code management backend is unavailable")
			}
			wsID, parseErr := ParseWorkspaceUUID(orgID)
			if parseErr != nil {
				return nil, parseErr
			}
			repoID := ArgString(args, "repositoryId", "repoId", "id")
			if repoID == "" {
				return nil, fmt.Errorf("repositoryId is required")
			}
			branch := ArgString(args, "branch")
			commits, cErr := cb.ListCommits(ctx, wsID, repoID, branch)
			if cErr != nil {
				return nil, cErr
			}
			return map[string]any{"success": true, "count": len(commits), "data": commits}, nil
		}

		commits := []CommitRecord{}
		return map[string]any{
			"success": true,
			"count":   len(commits),
			"data":    commits,
		}, nil
	}

	toolList = append(toolList,
		MCPTool{
			Name:        "SCANDRIX_LIST_COMMITS",
			Description: "List commits for a repository branch or time range.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"organizationId": map[string]string{"type": "string"},
					"teamId":         map[string]string{"type": "string"},
					"repository":     map[string]any{"type": "object"},
				},
				"required": []string{"organizationId"},
			},
			Handler: listCommitsHandler,
		},
		MCPTool{
			Name:        "list_commits",
			Description: "List commits for a repository branch or time range.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"organizationId": map[string]string{"type": "string"},
				},
				"required": []string{"organizationId"},
			},
			Handler: listCommitsHandler,
		},
	)

	// 4. SCANDRIX_GET_PULL_REQUEST
	getPRHandler := func(ctx context.Context, args map[string]any) (any, error) {
		orgID, err := ResolveAuthorizedOrganizationID(ctx, args, true)
		if err != nil {
			return nil, err
		}

		prID := ArgString(args, "pullRequestId")
		prNum := ArgInt(args, "pullRequestNumber", "pullNumber")
		repoID := ArgString(args, "repositoryId", "repoId")

		if !IsLocalStdioContext(ctx) {
			cb := backends.GetCode()
			if cb == nil {
				return nil, fmt.Errorf("code management backend is unavailable")
			}
			wsID, parseErr := ParseWorkspaceUUID(orgID)
			if parseErr != nil {
				return nil, parseErr
			}
			pr, prErr := cb.GetPullRequest(ctx, wsID, repoID, prID, prNum)
			if prErr != nil {
				return nil, prErr
			}
			if pr != nil {
				return map[string]any{"success": true, "data": pr}, nil
			}
			return map[string]any{"success": false, "data": nil, "message": "Pull request not found"}, nil
		}

		prStoreMu.RLock()
		defer prStoreMu.RUnlock()

		for _, pr := range prStore {
			if pr.OrganizationID != orgID {
				continue
			}
			if (prID != "" && pr.ID == prID) || (prNum > 0 && pr.Number == prNum) {
				return map[string]any{
					"success": true,
					"data":    pr,
				}, nil
			}
		}

		return map[string]any{
			"success": false,
			"data":    nil,
			"message": "Pull request not found",
		}, nil
	}

	toolList = append(toolList,
		MCPTool{
			Name:        "SCANDRIX_GET_PULL_REQUEST",
			Description: "Get complete details, metadata, and state for a specific pull request.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"organizationId":    map[string]string{"type": "string"},
					"teamId":            map[string]string{"type": "string"},
					"pullRequestId":     map[string]string{"type": "string"},
					"pullRequestNumber": map[string]string{"type": "integer"},
				},
				"required": []string{"organizationId"},
			},
			Handler: getPRHandler,
		},
		MCPTool{
			Name:        "get_pull_request_details",
			Description: "Get complete details, metadata, and state for a specific pull request.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"organizationId": map[string]string{"type": "string"},
					"pullRequestId":  map[string]string{"type": "string"},
				},
				"required": []string{"organizationId"},
			},
			Handler: getPRHandler,
		},
	)

	// 5. SCANDRIX_GET_REPOSITORY_FILES
	getRepoFilesHandler := func(ctx context.Context, args map[string]any) (any, error) {
		orgID, err := ResolveAuthorizedOrganizationID(ctx, args, true)
		if err != nil {
			return nil, err
		}

		pathFilter, _ := args["path"].(string)
		extFilter, _ := args["extension"].(string)

		if !IsLocalStdioContext(ctx) {
			cb := backends.GetCode()
			if cb == nil {
				return nil, fmt.Errorf("repository file backend unavailable over HTTP transport")
			}
			wsID, parseErr := ParseWorkspaceUUID(orgID)
			if parseErr != nil {
				return nil, parseErr
			}
			repoID := ArgString(args, "repositoryId", "repoId")
			if repoID == "" {
				return nil, fmt.Errorf("repositoryId is required")
			}
			if strings.TrimSpace(pathFilter) != "" && strings.TrimSpace(pathFilter) != "." {
				cleanPrefix, normErr := NormalizeRepoRelativePath(pathFilter)
				if normErr != nil {
					return nil, normErr
				}
				pathFilter = cleanPrefix
			}
			files, fErr := cb.ListRepositoryFiles(ctx, wsID, repoID, ArgString(args, "branch", "ref"), pathFilter, extFilter)
			if fErr != nil {
				return nil, fErr
			}
			return map[string]any{"success": true, "count": len(files), "data": files}, nil
		}

		files, err := SafeListRepoFiles(ctx, pathFilter, extFilter)
		if err != nil {
			return nil, err
		}

		return map[string]any{
			"success": true,
			"count":   len(files),
			"data":    files,
		}, nil
	}

	toolList = append(toolList,
		MCPTool{
			Name:         "SCANDRIX_GET_REPOSITORY_FILES",
			Description:  "List files in a repository directory or filter by file extension.",
			LocalFSOrSCM: true,
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"organizationId": map[string]string{"type": "string"},
					"teamId":         map[string]string{"type": "string"},
					"repositoryId":   map[string]string{"type": "string"},
					"branch":         map[string]string{"type": "string"},
					"path":           map[string]string{"type": "string"},
					"extension":      map[string]string{"type": "string"},
				},
				"required": []string{"organizationId"},
			},
			Handler: getRepoFilesHandler,
		},
		MCPTool{
			Name:         "get_repository_files",
			Description:  "List files in a repository directory or filter by file extension.",
			LocalFSOrSCM: true,
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"organizationId": map[string]string{"type": "string"},
					"repositoryId":   map[string]string{"type": "string"},
					"path":           map[string]string{"type": "string"},
				},
				"required": []string{"organizationId"},
			},
			Handler: getRepoFilesHandler,
		},
	)

	// 6. SCANDRIX_GET_REPOSITORY_CONTENT
	getRepoContentHandler := func(ctx context.Context, args map[string]any) (any, error) {
		orgID, err := ResolveAuthorizedOrganizationID(ctx, args, true)
		if err != nil {
			return nil, err
		}
		filePath, _ := args["filePath"].(string)
		if strings.TrimSpace(filePath) == "" {
			return nil, fmt.Errorf("organizationId and filePath are required")
		}

		if !IsLocalStdioContext(ctx) {
			cleanRel, normErr := NormalizeRepoRelativePath(filePath)
			if normErr != nil {
				return nil, normErr
			}
			cb := backends.GetCode()
			if cb == nil {
				return nil, fmt.Errorf("repository content backend unavailable over HTTP transport")
			}
			wsID, parseErr := ParseWorkspaceUUID(orgID)
			if parseErr != nil {
				return nil, parseErr
			}
			repoID := ArgString(args, "repositoryId", "repoId")
			if repoID == "" {
				return nil, fmt.Errorf("repositoryId is required")
			}
			content, readErr := cb.GetRepositoryFileContent(ctx, wsID, repoID, cleanRel, ArgString(args, "ref", "branch"))
			if readErr != nil {
				return nil, readErr
			}
			return map[string]any{
				"success":  true,
				"filePath": cleanRel,
				"content":  content,
				"size":     len(content),
			}, nil
		}

		cleanRel, content, err := SafeReadRepoFile(ctx, filePath)
		if err != nil {
			return nil, err
		}

		return map[string]any{
			"success":  true,
			"filePath": cleanRel,
			"content":  string(content),
			"size":     len(content),
		}, nil
	}

	toolList = append(toolList,
		MCPTool{
			Name:         "SCANDRIX_GET_REPOSITORY_CONTENT",
			Description:  "Read file contents from a repository file path safely.",
			LocalFSOrSCM: true,
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"organizationId": map[string]string{"type": "string"},
					"teamId":         map[string]string{"type": "string"},
					"repositoryId":   map[string]string{"type": "string"},
					"filePath":       map[string]string{"type": "string"},
					"ref":            map[string]string{"type": "string"},
				},
				"required": []string{"organizationId", "filePath"},
			},
			Handler: getRepoContentHandler,
		},
		MCPTool{
			Name:         "get_repository_content",
			Description:  "Read file contents from a repository file path safely.",
			LocalFSOrSCM: true,
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"organizationId": map[string]string{"type": "string"},
					"repositoryId":   map[string]string{"type": "string"},
					"filePath":       map[string]string{"type": "string"},
				},
				"required": []string{"organizationId", "filePath"},
			},
			Handler: getRepoContentHandler,
		},
	)

	// 7. SCANDRIX_GET_REPOSITORY_LANGUAGES
	getRepoLangsHandler := func(ctx context.Context, args map[string]any) (any, error) {
		orgID, err := ResolveAuthorizedOrganizationID(ctx, args, true)
		if err != nil {
			return nil, err
		}

		if !IsLocalStdioContext(ctx) {
			cb := backends.GetCode()
			if cb == nil {
				return nil, fmt.Errorf("code management backend is unavailable")
			}
			wsID, parseErr := ParseWorkspaceUUID(orgID)
			if parseErr != nil {
				return nil, parseErr
			}
			repoID := ArgString(args, "repositoryId", "repoId")
			if repoID == "" {
				return nil, fmt.Errorf("repositoryId is required")
			}
			langs, langErr := cb.GetRepositoryLanguages(ctx, wsID, repoID)
			if langErr != nil {
				return nil, langErr
			}
			resp := map[string]any{"success": true, "data": langs}
			if len(langs) == 0 {
				resp["unavailable"] = []string{"no_data_source"}
			}
			return resp, nil
		}

		repoStoreMu.RLock()
		counts := make(map[string]int)
		total := 0
		for _, r := range repoStore {
			if r.WorkspaceID == orgID && r.Project != nil {
				if lang, ok := r.Project["language"].(string); ok && strings.TrimSpace(lang) != "" {
					counts[strings.TrimSpace(lang)]++
					total++
				}
			}
		}
		repoStoreMu.RUnlock()

		languages := make(map[string]int, len(counts))
		if total > 0 {
			keys := make([]string, 0, len(counts))
			for k := range counts {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, lang := range keys {
				languages[lang] = (counts[lang] * 100) / total
			}
		}

		resp := map[string]any{
			"success": true,
			"data":    languages,
		}
		if total == 0 {
			resp["unavailable"] = []string{"no_data_source"}
		}
		return resp, nil
	}

	toolList = append(toolList,
		MCPTool{
			Name:        "SCANDRIX_GET_REPOSITORY_LANGUAGES",
			Description: "Get the primary programming languages and breakdown for a repository.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"organizationId": map[string]string{"type": "string"},
					"teamId":         map[string]string{"type": "string"},
				},
				"required": []string{"organizationId"},
			},
			Handler: getRepoLangsHandler,
		},
		MCPTool{
			Name:        "get_repository_languages",
			Description: "Get the primary programming languages and breakdown for a repository.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"organizationId": map[string]string{"type": "string"},
					"teamId":         map[string]string{"type": "string"},
				},
				"required": []string{"organizationId"},
			},
			Handler: getRepoLangsHandler,
		},
	)

	// 8. SCANDRIX_GET_PULL_REQUEST_FILE_CONTENT
	getPRFileContentHandler := func(ctx context.Context, args map[string]any) (any, error) {
		return getRepoContentHandler(ctx, args)
	}

	toolList = append(toolList,
		MCPTool{
			Name:         "SCANDRIX_GET_PULL_REQUEST_FILE_CONTENT",
			Description:  "Get the content of a specific file in a pull request.",
			LocalFSOrSCM: true,
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"organizationId": map[string]string{"type": "string"},
					"repositoryId":   map[string]string{"type": "string"},
					"filePath":       map[string]string{"type": "string"},
					"ref":            map[string]string{"type": "string"},
				},
				"required": []string{"organizationId", "filePath"},
			},
			Handler: getPRFileContentHandler,
		},
		MCPTool{
			Name:         "get_pull_request_file_content",
			Description:  "Get the content of a specific file in a pull request.",
			LocalFSOrSCM: true,
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"organizationId": map[string]string{"type": "string"},
					"repositoryId":   map[string]string{"type": "string"},
					"filePath":       map[string]string{"type": "string"},
				},
				"required": []string{"organizationId", "filePath"},
			},
			Handler: getPRFileContentHandler,
		},
	)

	// 9. SCANDRIX_GET_DIFF_FOR_FILE
	getDiffForFileHandler := func(ctx context.Context, args map[string]any) (any, error) {
		orgID, err := ResolveAuthorizedOrganizationID(ctx, args, true)
		if err != nil {
			return nil, err
		}
		filePath, _ := args["filePath"].(string)
		if strings.TrimSpace(filePath) == "" {
			return nil, fmt.Errorf("organizationId and filePath are required")
		}
		cleanRel, normErr := NormalizeRepoRelativePath(filePath)
		if normErr != nil {
			return nil, normErr
		}

		if !IsLocalStdioContext(ctx) {
			cb := backends.GetCode()
			if cb == nil {
				return nil, fmt.Errorf("pull request diff backend unavailable over HTTP transport")
			}
			wsID, parseErr := ParseWorkspaceUUID(orgID)
			if parseErr != nil {
				return nil, parseErr
			}
			repoID := ArgString(args, "repositoryId", "repoId")
			prNum := ArgInt(args, "pullRequestNumber", "pullNumber")
			if repoID == "" || prNum <= 0 {
				return nil, fmt.Errorf("repositoryId and pullRequestNumber are required")
			}
			diffText, dErr := cb.GetPullRequestDiff(ctx, wsID, repoID, prNum, cleanRel)
			if dErr != nil {
				return nil, dErr
			}
			return map[string]any{
				"success":  true,
				"filePath": cleanRel,
				"diff":     diffText,
			}, nil
		}

		return map[string]any{
			"success":  true,
			"filePath": cleanRel,
			"diff":     "",
		}, nil
	}

	toolList = append(toolList,
		MCPTool{
			Name:         "SCANDRIX_GET_DIFF_FOR_FILE",
			Description:  "Get the unified diff for a single file in a pull request.",
			LocalFSOrSCM: true,
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"organizationId":    map[string]string{"type": "string"},
					"repositoryId":      map[string]string{"type": "string"},
					"pullRequestNumber": map[string]string{"type": "integer"},
					"filePath":          map[string]string{"type": "string"},
				},
				"required": []string{"organizationId", "filePath"},
			},
			Handler: getDiffForFileHandler,
		},
		MCPTool{
			Name:         "get_diff_for_file",
			Description:  "Get the unified diff for a single file in a pull request.",
			LocalFSOrSCM: true,
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"organizationId":    map[string]string{"type": "string"},
					"repositoryId":      map[string]string{"type": "string"},
					"pullRequestNumber": map[string]string{"type": "integer"},
					"filePath":          map[string]string{"type": "string"},
				},
				"required": []string{"organizationId", "filePath"},
			},
			Handler: getDiffForFileHandler,
		},
	)

	// 10. SCANDRIX_GET_PULL_REQUEST_DIFF
	getPRDiffHandler := func(ctx context.Context, args map[string]any) (any, error) {
		orgID, err := ResolveAuthorizedOrganizationID(ctx, args, true)
		if err != nil {
			return nil, err
		}

		if !IsLocalStdioContext(ctx) {
			cb := backends.GetCode()
			if cb == nil {
				return nil, fmt.Errorf("pull request diff backend unavailable over HTTP transport")
			}
			wsID, parseErr := ParseWorkspaceUUID(orgID)
			if parseErr != nil {
				return nil, parseErr
			}
			repoID := ArgString(args, "repositoryId", "repoId")
			prNum := ArgInt(args, "pullRequestNumber", "pullNumber")
			if repoID == "" || prNum <= 0 {
				return nil, fmt.Errorf("repositoryId and pullRequestNumber are required")
			}
			diffText, dErr := cb.GetPullRequestDiff(ctx, wsID, repoID, prNum, "")
			if dErr != nil {
				return nil, dErr
			}
			return map[string]any{
				"success": true,
				"diff":    diffText,
			}, nil
		}

		return map[string]any{
			"success": true,
			"diff":    "",
		}, nil
	}

	toolList = append(toolList,
		MCPTool{
			Name:         "SCANDRIX_GET_PULL_REQUEST_DIFF",
			Description:  "Get the full unified diff for a pull request.",
			LocalFSOrSCM: true,
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"organizationId":    map[string]string{"type": "string"},
					"repositoryId":      map[string]string{"type": "string"},
					"pullRequestNumber": map[string]string{"type": "integer"},
				},
				"required": []string{"organizationId"},
			},
			Handler: getPRDiffHandler,
		},
		MCPTool{
			Name:         "get_pull_request_diff",
			Description:  "Get the full unified diff for a pull request.",
			LocalFSOrSCM: true,
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"organizationId":    map[string]string{"type": "string"},
					"repositoryId":      map[string]string{"type": "string"},
					"pullRequestNumber": map[string]string{"type": "integer"},
				},
				"required": []string{"organizationId"},
			},
			Handler: getPRDiffHandler,
		},
	)

	return toolList
}
