// Copyright (c) ScanDrix Authors. All rights reserved.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).

package diff

import (
	"context"
	"fmt"
	"strings"
)

const maxRelocationPromptDiffBytes = 24000

// RelocatePromptFunc executes a compact LLM re-anchoring query and returns the raw model response.
type RelocatePromptFunc func(ctx context.Context, systemPrompt, userPrompt string) (string, error)

// BuildRelocationPrompts prepares a bounded diff-anchoring prompt for an unaligned finding snippet.
func BuildRelocationPrompts(filePath, diffText, existingCode, claim string) (systemPrompt, userPrompt string) {
	systemPrompt = "Return ONLY the exact verbatim line(s) from the unified diff below (omitting leading + or - diff markers) inside a single fenced code block (```...```) matching the stated review finding. Respond with an empty fenced block if no matching lines exist."

	boundedDiff := truncateOnLineBoundary(diffText, maxRelocationPromptDiffBytes)
	var b strings.Builder
	fmt.Fprintf(&b, "File: %s\n", filePath)
	if trimmedClaim := strings.TrimSpace(claim); trimmedClaim != "" {
		fmt.Fprintf(&b, "Finding: %s\n", trimmedClaim)
	}
	if trimmedCode := strings.TrimSpace(existingCode); trimmedCode != "" {
		fmt.Fprintf(&b, "Unanchored snippet:\n```\n%s\n```\n", trimmedCode)
	}
	fmt.Fprintf(&b, "Patch:\n```diff\n%s\n```", boundedDiff)
	return systemPrompt, b.String()
}

// RelocateCommentWithModel asks an LLM to recover exact patch lines and snaps the matched range onto hunk boundaries.
func RelocateCommentWithModel(
	ctx context.Context,
	filePath string,
	patch *FilePatch,
	existingCode string,
	claim string,
	ask RelocatePromptFunc,
) (resolvedSnippet string, startLine, endLine int, ok bool) {
	if patch == nil || len(patch.Hunks) == 0 || ask == nil {
		return "", 0, 0, false
	}
	diffText := FormatPatchText(patch)
	if diffText == "" {
		return "", 0, 0, false
	}

	sys, usr := BuildRelocationPrompts(filePath, diffText, existingCode, claim)
	resp, err := ask(ctx, sys, usr)
	if err != nil {
		return "", 0, 0, false
	}

	snippet := ExtractCodeBlock(resp)
	if snippet == "" {
		return "", 0, 0, false
	}

	rawStart, rawEnd, matched := ResolveCommentOnPatch(patch, snippet)
	if !matched || rawStart <= 0 {
		return "", 0, 0, false
	}
	hunkBounds := ExtractHunkLineBoundaries(patch)
	snappedStart, snappedEnd, snapped := SnapFindingCoordinates(rawStart, rawEnd, hunkBounds)
	if !snapped || snappedEnd <= 0 {
		return "", 0, 0, false
	}
	return snippet, snappedStart, snappedEnd, true
}

// ExtractCodeBlock returns the inner text of the first fenced Markdown block.
func ExtractCodeBlock(text string) string {
	trimmed := strings.TrimSpace(text)
	openIdx := strings.Index(trimmed, "```")
	if openIdx < 0 {
		return ""
	}
	bodyOffset := openIdx + 3
	nlOffset := strings.IndexByte(trimmed[bodyOffset:], '\n')
	if nlOffset < 0 {
		return ""
	}
	bodyStart := bodyOffset + nlOffset + 1
	closeOffset := strings.Index(trimmed[bodyStart:], "```")
	if closeOffset < 0 {
		return ""
	}
	return strings.TrimSpace(trimmed[bodyStart : bodyStart+closeOffset])
}

func truncateOnLineBoundary(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := strings.LastIndexByte(s[:maxBytes], '\n')
	if cut <= 0 {
		cut = maxBytes
	}
	return s[:cut] + "\n... (diff truncated)"
}
