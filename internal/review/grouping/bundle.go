// ScanDrix AI - Semantic Diff Bundling Orchestrator
// Copyright (c) 2026 ScanDrix AI.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).

package grouping

import (
	"context"
	"path"
	"sort"
	"strings"
)

const (
	// SmallPRBypassThreshold bypasses LLM grouping when a PR touches <= 4 files (OCR pattern).
	SmallPRBypassThreshold = 4
)

// BundleGroupingFunc runs an optional LLM prompt returning integer-indexed JSON groups.
type BundleGroupingFunc func(ctx context.Context, systemPrompt, userPrompt string) (string, error)

// GroupingSystemPrompt instructs an LLM to cluster related changed files using integer indices only.
const GroupingSystemPrompt = `Group related changed files for code review so each bundle can be reviewed in isolated context.
Return ONLY a JSON array of objects: [{"label":"<short topic>","files":[0,1]}].
Use integer indices from the provided list ONLY — never repeat file paths.
Group implementation files with their tests, interfaces with callers, and locale/config siblings together.`

// GroupDiffItems partitions diffs into isolated semantic bundles capped at maxFiles per bundle.
// Small PRs (<= SmallPRBypassThreshold) stay in a single bundle with zero LLM overhead.
// If llmGroup is nil or fails, falls back deterministically to directory + stem grouping.
func GroupDiffItems(ctx context.Context, diffs []DiffItem, maxFiles int, llmGroup BundleGroupingFunc) []FileGroup {
	if len(diffs) == 0 {
		return nil
	}
	if maxFiles <= 0 {
		maxFiles = DefaultMaxFilesPerGroup
	}
	if len(diffs) <= SmallPRBypassThreshold {
		return []FileGroup{{Label: SmallChangeSetLabel, Files: append([]DiffItem(nil), diffs...)}}
	}

	if llmGroup != nil {
		indexed := BuildIndexedFileList(diffs)
		raw, err := llmGroup(ctx, GroupingSystemPrompt, indexed)
		if err == nil && strings.TrimSpace(raw) != "" {
			if groups, parseErr := ParseGroupingResponse(raw, diffs); parseErr == nil && len(groups) > 0 {
				return EnforceMaxFilesPerGroup(groups, maxFiles)
			}
		}
	}

	return DeterministicGroupDiffItems(diffs, maxFiles)
}

// DeterministicGroupDiffItems clusters related files by top/parent directory and filename stem
// (e.g., foo.go + foo_test.go, en.json + fr.json) without calling an LLM.
func DeterministicGroupDiffItems(diffs []DiffItem, maxFiles int) []FileGroup {
	if len(diffs) == 0 {
		return nil
	}
	if maxFiles <= 0 {
		maxFiles = DefaultMaxFilesPerGroup
	}

	byKey := make(map[string][]DiffItem)
	for _, d := range diffs {
		p := strings.TrimPrefix(strings.ReplaceAll(d.DisplayPath(), "\\", "/"), "./")
		dir := path.Dir(p)
		if dir == "." {
			dir = "root"
		}
		byKey[dir] = append(byKey[dir], d)
	}

	keys := make([]string, 0, len(byKey))
	for k := range byKey {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	groups := make([]FileGroup, 0, len(keys))
	for _, k := range keys {
		items := byKey[k]
		sort.Slice(items, func(i, j int) bool {
			return items[i].DisplayPath() < items[j].DisplayPath()
		})
		groups = append(groups, FileGroup{Label: k, Files: items})
	}
	return EnforceMaxFilesPerGroup(groups, maxFiles)
}
