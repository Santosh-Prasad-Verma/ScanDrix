// Copyright (c) 2026 ScanDrix AI.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).

package tools

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/pathguard"
)

const maxMCPRepoFileBytes = 512 * 1024

type mcpContextKey string

const contextKeyLocalStdio mcpContextKey = "scandrix.mcp.local_stdio"

// WithLocalStdioContext marks a context as originating from the local developer stdio CLI
// so workspace-scoped MCP helpers can accept an explicit organizationId locally without
// allowing unauthenticated network callers to spoof tenant identity.
func WithLocalStdioContext(ctx context.Context) context.Context {
	return context.WithValue(ctx, contextKeyLocalStdio, true)
}

// IsLocalStdioContext reports whether ctx originated from a local CLI stdio transport.
func IsLocalStdioContext(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	isStdio, _ := ctx.Value(contextKeyLocalStdio).(bool)
	return isStdio
}

// ResolveAuthorizedOrganizationID derives the caller's tenant organization ID from the
// authenticated context, strictly blocking wildcards ("*") and cross-tenant spoofing.
func ResolveAuthorizedOrganizationID(ctx context.Context, args map[string]any, required bool) (string, error) {
	argOrgID, _ := args["organizationId"].(string)
	argOrgID = strings.TrimSpace(argOrgID)
	if argOrgID == "*" {
		return "", fmt.Errorf("wildcard organizationId is prohibited")
	}

	if wsID, err := auth.WorkspaceFromContext(ctx); err == nil && wsID != uuid.Nil {
		resolved := wsID.String()
		if argOrgID != "" && !strings.EqualFold(argOrgID, resolved) {
			return "", fmt.Errorf("forbidden: organizationId does not match authenticated workspace")
		}
		return resolved, nil
	}

	if isStdio, _ := ctx.Value(contextKeyLocalStdio).(bool); isStdio {
		if required && argOrgID == "" {
			return "", fmt.Errorf("organizationId is required")
		}
		return argOrgID, nil
	}

	return "", fmt.Errorf("unauthorized: authenticated workspace context required")
}

func isSensitiveRepoRelativePath(rel string) bool {
	slashed := filepath.ToSlash(strings.TrimSpace(rel))
	if slashed == "" || slashed == "." {
		return false
	}
	parts := strings.Split(slashed, "/")
	for _, seg := range parts {
		lower := strings.ToLower(seg)
		if lower == ".git" || lower == ".ssh" || lower == ".aws" || lower == ".gnupg" ||
			lower == ".env" || strings.HasPrefix(lower, ".env.") ||
			strings.HasPrefix(lower, "id_rsa") || strings.HasPrefix(lower, "id_ed25519") ||
			strings.HasSuffix(lower, ".pem") || strings.HasSuffix(lower, ".key") ||
			strings.HasSuffix(lower, ".p12") || strings.HasSuffix(lower, ".pfx") {
			return true
		}
	}
	return false
}

// IsSensitiveRepoRelativePath reports whether a repo-relative path names a sensitive secret or VCS artifact.
func IsSensitiveRepoRelativePath(rel string) bool {
	return isSensitiveRepoRelativePath(rel)
}

// NormalizeRepoRelativePath validates and normalizes a repository-relative path without accessing host disk.
func NormalizeRepoRelativePath(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("filePath is required")
	}
	if filepath.IsAbs(trimmed) || strings.HasPrefix(trimmed, "/") || strings.HasPrefix(trimmed, "\\") {
		return "", fmt.Errorf("invalid file path: absolute paths are prohibited")
	}
	resolved, err := pathguard.ResolvePath("/workspace/repo", trimmed)
	if err != nil {
		return "", fmt.Errorf("invalid file path: directory traversal prohibited")
	}
	rel, err := filepath.Rel("/workspace/repo", resolved)
	if err != nil || strings.HasPrefix(rel, "..") {
		return "", fmt.Errorf("invalid file path: outside repository root")
	}
	cleanRel := filepath.ToSlash(rel)
	if isSensitiveRepoRelativePath(cleanRel) {
		return "", fmt.Errorf("access to sensitive file prohibited")
	}
	return cleanRel, nil
}

// SafeListRepoFiles returns repository-confined relative paths beneath CWD strictly in local stdio mode.
func SafeListRepoFiles(ctx context.Context, pathFilter, extFilter string) ([]string, error) {
	if !IsLocalStdioContext(ctx) {
		return nil, fmt.Errorf("local filesystem inspection is disabled outside stdio mode")
	}
	cwd, err := os.Getwd()
	if err != nil {
		return nil, fmt.Errorf("failed resolving repository root: %w", err)
	}
	root := cwd
	if trimmed := strings.TrimSpace(pathFilter); trimmed != "" && trimmed != "." {
		if filepath.IsAbs(trimmed) {
			return nil, fmt.Errorf("invalid path: absolute paths are prohibited")
		}
		resolved, rErr := pathguard.ResolvePath(cwd, trimmed)
		if rErr != nil {
			return nil, fmt.Errorf("invalid path: directory traversal prohibited")
		}
		if isSensitiveRepoRelativePath(trimmed) {
			return nil, fmt.Errorf("access to sensitive path prohibited")
		}
		root = resolved
	}

	stat, err := os.Stat(root)
	if err != nil || !stat.IsDir() {
		return []string{}, nil
	}

	var files []string
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		rel, rErr := filepath.Rel(cwd, p)
		if rErr != nil {
			return filepath.SkipDir
		}
		if isSensitiveRepoRelativePath(rel) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			if _, sErr := pathguard.ResolveExisting(cwd, rel); sErr != nil {
				return nil
			}
		}
		if extFilter != "" && !strings.HasSuffix(p, extFilter) {
			return nil
		}
		files = append(files, filepath.ToSlash(rel))
		return nil
	})
	if files == nil {
		files = []string{}
	}
	return files, nil
}

// SafeReadRepoFile reads a size-bounded repository-relative file confined via pathguard strictly in local stdio mode.
func SafeReadRepoFile(ctx context.Context, filePath string) (cleanRel string, content []byte, err error) {
	if !IsLocalStdioContext(ctx) {
		return "", nil, fmt.Errorf("local filesystem read is disabled outside stdio mode")
	}
	trimmed := strings.TrimSpace(filePath)
	if trimmed == "" {
		return "", nil, fmt.Errorf("filePath is required")
	}
	if filepath.IsAbs(trimmed) {
		return "", nil, fmt.Errorf("invalid file path: absolute paths are prohibited")
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "", nil, fmt.Errorf("failed resolving repository root: %w", err)
	}
	resolved, err := pathguard.ResolveExisting(cwd, trimmed)
	if err != nil {
		return "", nil, fmt.Errorf("invalid file path: directory traversal or missing file")
	}
	rel, err := filepath.Rel(cwd, resolved)
	if err != nil || strings.HasPrefix(rel, "..") {
		return "", nil, fmt.Errorf("invalid file path: outside repository root")
	}
	cleanRel = filepath.ToSlash(rel)
	if isSensitiveRepoRelativePath(cleanRel) {
		return "", nil, fmt.Errorf("access to sensitive file prohibited")
	}
	info, err := os.Stat(resolved)
	if err != nil || info.IsDir() {
		return "", nil, fmt.Errorf("target path is not a regular file")
	}
	if info.Size() > maxMCPRepoFileBytes {
		return "", nil, fmt.Errorf("file exceeds maximum allowed read size (%d bytes)", maxMCPRepoFileBytes)
	}
	f, err := os.Open(resolved)
	if err != nil {
		return "", nil, fmt.Errorf("failed opening file %s: %w", cleanRel, err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxMCPRepoFileBytes+1))
	if err != nil {
		return "", nil, fmt.Errorf("failed reading file %s: %w", cleanRel, err)
	}
	if len(data) > maxMCPRepoFileBytes {
		return "", nil, fmt.Errorf("file exceeds maximum allowed read size (%d bytes)", maxMCPRepoFileBytes)
	}
	return cleanRel, data, nil
}

// ArgString returns the first trimmed non-empty string parameter matching any key in keys.
func ArgString(args map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := args[k].(string); ok {
			if tr := strings.TrimSpace(v); tr != "" {
				return tr
			}
		}
		if m, ok := args["repository"].(map[string]any); ok {
			if v, ok := m[k].(string); ok {
				if tr := strings.TrimSpace(v); tr != "" {
					return tr
				}
			}
		}
	}
	return ""
}

// ArgInt returns the first positive integer parameter matching any key in keys.
func ArgInt(args map[string]any, keys ...string) int {
	for _, k := range keys {
		switch v := args[k].(type) {
		case float64:
			if int(v) > 0 {
				return int(v)
			}
		case int:
			if v > 0 {
				return v
			}
		case int64:
			if v > 0 {
				return int(v)
			}
		}
	}
	return 0
}

// ParseWorkspaceUUID parses an authorized organization ID string into a non-nil UUID.
func ParseWorkspaceUUID(orgID string) (uuid.UUID, error) {
	wsID, err := uuid.Parse(strings.TrimSpace(orgID))
	if err != nil || wsID == uuid.Nil {
		return uuid.Nil, fmt.Errorf("valid organizationId UUID required")
	}
	return wsID, nil
}

// ToolHandlerFunc executes an MCP tool given input arguments.
type ToolHandlerFunc func(ctx context.Context, args map[string]any) (any, error)

// MCPTool defines a registered tool exposed over the Model Context Protocol.
type MCPTool struct {
	Name         string          `json:"name"`
	Description  string          `json:"description"`
	InputSchema  map[string]any  `json:"inputSchema"`
	Handler      ToolHandlerFunc `json:"-"`
	LocalFSOrSCM bool            `json:"-"`
}
