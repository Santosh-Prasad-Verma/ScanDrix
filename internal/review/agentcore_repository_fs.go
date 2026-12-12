// Copyright (c) ScanDrix Authors. All rights reserved.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).

package review

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/scandrix/backend/internal/pathguard"
	"github.com/scandrix/backend/internal/platform"
	"github.com/scandrix/backend/internal/review/diff"
	revieworchestrator "github.com/scandrix/backend/internal/review/orchestrator"
	sandboxContracts "github.com/scandrix/backend/internal/sandbox/contracts"
)

// OrchestratorRepositoryFS implements agentcore.RepositoryFS for live PR webhook reviews,
// combining PR diff hunks, optional isolated sandbox execution commands, SCM API file reads,
// and ScanDrix's AST call-graph caller resolver.
type OrchestratorRepositoryFS struct {
	sandbox  sandboxContracts.SandboxInstance
	scm      platform.SCMAdapter
	repoNS   string
	headSHA  string
	patches  map[string]*diff.FilePatch
	allPaths []string
	cg       *revieworchestrator.CallGraphHelper

	mu    sync.RWMutex
	cache map[string]string
}

// NewOrchestratorRepositoryFS constructs a RepositoryFS backed by optional sandbox, SCM adapter, and PR patches.
func NewOrchestratorRepositoryFS(
	sandbox sandboxContracts.SandboxInstance,
	scm platform.SCMAdapter,
	repoNS, headSHA string,
	patches []*diff.FilePatch,
) *OrchestratorRepositoryFS {
	patchMap := make(map[string]*diff.FilePatch, len(patches))
	var paths []string
	seen := make(map[string]bool, len(patches))

	for _, p := range patches {
		if p == nil {
			continue
		}
		target := normalizeFSRelPath(p.NewPath)
		if target == "" {
			target = normalizeFSRelPath(p.OldPath)
		}
		if target != "" {
			patchMap[target] = p
			if !seen[target] {
				seen[target] = true
				paths = append(paths, target)
			}
		}
		if old := normalizeFSRelPath(p.OldPath); old != "" && old != "dev/null" {
			if _, exists := patchMap[old]; !exists {
				patchMap[old] = p
			}
		}
	}
	sort.Strings(paths)

	return &OrchestratorRepositoryFS{
		sandbox:  sandbox,
		scm:      scm,
		repoNS:   strings.TrimSpace(repoNS),
		headSHA:  strings.TrimSpace(headSHA),
		patches:  patchMap,
		allPaths: paths,
		cg:       revieworchestrator.NewCallGraphHelper(),
		cache:    make(map[string]string),
	}
}

func normalizeFSRelPath(p string) string {
	clean := strings.ReplaceAll(strings.TrimSpace(p), `\`, "/")
	clean = strings.TrimPrefix(clean, "./")
	clean = strings.TrimPrefix(clean, "/")
	return clean
}

func validateSafeRelPath(raw string) (string, error) {
	clean := normalizeFSRelPath(raw)
	if clean == "" {
		return "", fmt.Errorf("file path is required")
	}
	if _, err := pathguard.Resolve("/workspace/repo", clean); err != nil {
		return "", fmt.Errorf("unsafe repository path %q: %w", raw, err)
	}
	return clean, nil
}

// ReadFile reads a repository file from sandbox (if attached), SCM adapter at headSHA, or cached reads.
func (r *OrchestratorRepositoryFS) ReadFile(ctx context.Context, path string, startLine, endLine int) (string, error) {
	rel, err := validateSafeRelPath(path)
	if err != nil {
		return "", err
	}

	content, err := r.loadWholeFile(ctx, rel)
	if err != nil {
		return "", err
	}
	if startLine <= 0 && endLine <= 0 {
		return content, nil
	}

	lines := strings.Split(content, "\n")
	if startLine <= 0 {
		startLine = 1
	}
	if endLine <= 0 || endLine > len(lines) {
		endLine = len(lines)
	}
	if startLine > len(lines) || startLine > endLine {
		return "", fmt.Errorf("line range %d..%d out of bounds for %s (%d lines)", startLine, endLine, rel, len(lines))
	}
	var sb strings.Builder
	for i := startLine; i <= endLine; i++ {
		fmt.Fprintf(&sb, "%d: %s\n", i, lines[i-1])
	}
	return sb.String(), nil
}

func (r *OrchestratorRepositoryFS) loadWholeFile(ctx context.Context, rel string) (string, error) {
	r.mu.RLock()
	cached, ok := r.cache[rel]
	r.mu.RUnlock()
	if ok {
		return cached, nil
	}

	var body string
	if r.sandbox != nil {
		if rc := r.sandbox.RemoteCommands(); rc != nil {
			if out, err := rc.Read(ctx, rel, 0, 0); err == nil {
				body = out
			}
		}
		if body == "" {
			if raw, err := r.sandbox.ReadFile(rel); err == nil {
				body = string(raw)
			}
		}
	}

	if body == "" && r.scm != nil && r.repoNS != "" && r.headSHA != "" {
		raw, err := r.scm.GetFileContent(ctx, r.repoNS, r.headSHA, rel)
		if err != nil {
			return "", fmt.Errorf("failed fetching %s via SCM adapter: %w", rel, err)
		}
		body = string(raw)
	}

	if body == "" {
		if p, hasPatch := r.patches[rel]; hasPatch {
			body = renderPatchAddedContext(p)
		}
	}
	if body == "" {
		return "", fmt.Errorf("file %s not readable (no sandbox or SCM file content available)", rel)
	}

	r.mu.Lock()
	r.cache[rel] = body
	r.mu.Unlock()
	return body, nil
}

// ListDir lists entries in a directory via sandbox or returns changed PR paths under that prefix.
func (r *OrchestratorRepositoryFS) ListDir(ctx context.Context, path string) ([]string, error) {
	clean := normalizeFSRelPath(path)
	if clean != "" && clean != "." {
		if _, err := pathguard.Resolve("/workspace/repo", clean); err != nil {
			return nil, fmt.Errorf("unsafe directory path %q: %w", path, err)
		}
	}

	if r.sandbox != nil {
		if rc := r.sandbox.RemoteCommands(); rc != nil {
			target := clean
			if target == "" {
				target = "."
			}
			if out, err := rc.ListDir(ctx, target, 2); err == nil && strings.TrimSpace(out) != "" {
				return strings.Split(strings.TrimSpace(out), "\n"), nil
			}
		}
	}

	var matches []string
	prefix := clean
	if prefix != "" && prefix != "." {
		prefix = strings.TrimRight(prefix, "/") + "/"
	} else {
		prefix = ""
	}
	for _, p := range r.allPaths {
		if prefix == "" || strings.HasPrefix(p, prefix) {
			matches = append(matches, p)
		}
	}
	if len(matches) == 0 {
		return nil, fmt.Errorf("no entries found under %q", path)
	}
	return matches, nil
}

// Grep searches cached repository files and PR diff hunks (or delegates to the sandbox grep).
func (r *OrchestratorRepositoryFS) Grep(ctx context.Context, query, path string) (string, error) {
	if strings.TrimSpace(query) == "" {
		return "", fmt.Errorf("grep query is required")
	}
	cleanScope := normalizeFSRelPath(path)
	if cleanScope != "" && cleanScope != "." {
		if _, err := pathguard.Resolve("/workspace/repo", cleanScope); err != nil {
			return "", fmt.Errorf("unsafe grep scope %q: %w", path, err)
		}
	}

	if r.sandbox != nil {
		if rc := r.sandbox.RemoteCommands(); rc != nil {
			scope := cleanScope
			if scope == "" {
				scope = "."
			}
			if out, err := rc.Grep(ctx, query, scope, ""); err == nil {
				return out, nil
			}
		}
	}

	var results []string
	qLower := strings.ToLower(query)

	r.mu.RLock()
	for filePath, body := range r.cache {
		if cleanScope != "" && cleanScope != "." && !strings.HasPrefix(filePath, cleanScope) {
			continue
		}
		for idx, line := range strings.Split(body, "\n") {
			if strings.Contains(strings.ToLower(line), qLower) {
				results = append(results, fmt.Sprintf("%s:%d: %s", filePath, idx+1, strings.TrimSpace(line)))
				if len(results) >= 50 {
					break
				}
			}
		}
	}
	r.mu.RUnlock()

	if len(results) == 0 {
		for _, filePath := range r.allPaths {
			if cleanScope != "" && cleanScope != "." && !strings.HasPrefix(filePath, cleanScope) {
				continue
			}
			p := r.patches[filePath]
			if p == nil {
				continue
			}
			for _, h := range p.Hunks {
				for _, l := range h.Lines {
					if l.Type != diff.LineDeletion && strings.Contains(strings.ToLower(l.Content), qLower) {
						results = append(results, fmt.Sprintf("%s:%d: %s", filePath, l.NewLineNo, strings.TrimSpace(l.Content)))
						if len(results) >= 50 {
							break
						}
					}
				}
			}
		}
	}

	if len(results) == 0 {
		return "No matches found.", nil
	}
	return strings.Join(results, "\n"), nil
}

// GetCallers resolves cross-file references to symbol using the sandbox grep or ScanDrix CallGraphHelper.
func (r *OrchestratorRepositoryFS) GetCallers(ctx context.Context, symbol, file string) (string, error) {
	sym := strings.TrimSpace(symbol)
	if sym == "" {
		return "", fmt.Errorf("symbol is required")
	}

	filesMap := make(map[string]string)
	r.mu.RLock()
	for k, v := range r.cache {
		filesMap[k] = v
	}
	r.mu.RUnlock()

	for _, p := range r.allPaths {
		if _, ok := filesMap[p]; !ok {
			if body, err := r.loadWholeFile(ctx, p); err == nil {
				filesMap[p] = body
			}
		}
	}

	shortSym := sym
	if idx := strings.LastIndex(sym, "."); idx >= 0 && idx+1 < len(sym) {
		shortSym = sym[idx+1:]
	}
	targets := map[string]revieworchestrator.FunctionDefinition{
		shortSym: {ShortName: shortSym, File: normalizeFSRelPath(file)},
	}
	var sites []revieworchestrator.CallSite
	for p, content := range filesMap {
		sites = append(sites, r.cg.ExtractCallSites(p, content, targets)...)
	}
	if len(sites) > 0 {
		var sb strings.Builder
		limit := len(sites)
		if limit > 25 {
			limit = 25
		}
		for i := 0; i < limit; i++ {
			s := sites[i]
			fmt.Fprintf(&sb, "%s:%d (%s): %s\n", s.File, s.Line, s.CallerName, s.Snippet)
		}
		return strings.TrimSpace(sb.String()), nil
	}
	return r.Grep(ctx, shortSym+"(", file)
}

// GitDiff returns the PR's unified diff for path, or an error if the path is not in this PR.
func (r *OrchestratorRepositoryFS) GitDiff(_ context.Context, path string) (string, error) {
	rel, err := validateSafeRelPath(path)
	if err != nil {
		return "", err
	}
	p, ok := r.patches[rel]
	if !ok || p == nil {
		return "", fmt.Errorf("path %s is not part of this PR diff", rel)
	}
	return diff.FormatPatchText(p), nil
}

func renderPatchAddedContext(p *diff.FilePatch) string {
	if p == nil {
		return ""
	}
	var sb strings.Builder
	for _, h := range p.Hunks {
		for _, l := range h.Lines {
			if l.Type != diff.LineDeletion {
				sb.WriteString(l.Content)
				sb.WriteByte('\n')
			}
		}
	}
	return sb.String()
}
