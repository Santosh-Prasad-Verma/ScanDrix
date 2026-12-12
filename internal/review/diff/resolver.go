// Copyright (c) ScanDrix Authors. All rights reserved.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).

package diff

import (
	"fmt"
	"hash/fnv"
	"strings"
)

type anchoredLine struct {
	lineNum int
	norm    string
	hash    uint64
}

func hashNormalizedStr(s string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(s))
	return h.Sum64()
}

// ResolveCommentOnPatch anchors a code excerpt onto a FilePatch's new-side lines
// (with blank-line tolerance fallback) or old-side deletion lines.
func ResolveCommentOnPatch(patch *FilePatch, existingCode string) (startLine, endLine int, ok bool) {
	if patch == nil || len(patch.Hunks) == 0 {
		return 0, 0, false
	}
	targets := normalizeSnippetLines(existingCode)
	if len(targets) == 0 {
		return 0, 0, false
	}
	targetHashes := hashNormalizedLines(targets)

	for i := range patch.Hunks {
		seq := collectHunkSideLines(&patch.Hunks[i], true, true)
		if s, e, found := matchAnchoredWindow(seq, targets, targetHashes); found {
			return s, e, true
		}
	}
	for i := range patch.Hunks {
		seq := collectHunkSideLines(&patch.Hunks[i], true, false)
		if s, e, found := matchAnchoredWindow(seq, targets, targetHashes); found {
			return s, e, true
		}
	}
	for i := range patch.Hunks {
		seq := collectHunkSideLines(&patch.Hunks[i], false, true)
		if s, e, found := matchAnchoredWindow(seq, targets, targetHashes); found {
			return s, e, true
		}
	}
	return 0, 0, false
}

// ResolveAnchorAgainstFileContent resolves a multi-line code snippet within full file source text.
func ResolveAnchorAgainstFileContent(fileContent, existingCode string) (startLine, endLine int, ok bool) {
	if fileContent == "" {
		return 0, 0, false
	}
	targets := normalizeSnippetLines(existingCode)
	if len(targets) == 0 {
		return 0, 0, false
	}
	targetHashes := hashNormalizedLines(targets)

	rawLines := strings.Split(fileContent, "\n")
	anchored := make([]anchoredLine, 0, len(rawLines))
	for i, line := range rawLines {
		n := normalizeCodeLine(line)
		if n == "" {
			continue
		}
		anchored = append(anchored, anchoredLine{
			lineNum: i + 1,
			norm:    n,
			hash:    hashNormalizedStr(n),
		})
	}
	return matchAnchoredWindow(anchored, targets, targetHashes)
}

// RelocateAcrossPatches re-anchors a snippet onto another changed file in the PR when it appears
// uniquely in exactly one sibling patch (avoiding ambiguous boilerplate relocation).
func RelocateAcrossPatches(targetPath, existingCode string, patches []*FilePatch) (newPath string, startLine, endLine int, ok bool) {
	if existingCode == "" || len(patches) == 0 {
		return "", 0, 0, false
	}
	var uniquePath string
	var uniqueStart, uniqueEnd int
	matches := 0

	for _, p := range patches {
		if p == nil || p.NewPath == targetPath || p.OldPath == targetPath {
			continue
		}
		s, e, found := ResolveCommentOnPatch(p, existingCode)
		if !found {
			continue
		}
		candidatePath := p.NewPath
		if candidatePath == "" {
			candidatePath = p.OldPath
		}
		if candidatePath == "" {
			continue
		}
		matches++
		if matches > 1 {
			return "", 0, 0, false
		}
		uniquePath = candidatePath
		uniqueStart = s
		uniqueEnd = e
	}
	if matches != 1 {
		return "", 0, 0, false
	}
	return uniquePath, uniqueStart, uniqueEnd, true
}

// FormatPatchText reconstructs unified diff text for a single FilePatch.
func FormatPatchText(patch *FilePatch) string {
	if patch == nil || len(patch.Hunks) == 0 {
		return ""
	}
	var b strings.Builder
	for _, h := range patch.Hunks {
		if h.Header != "" {
			fmt.Fprintf(&b, "@@ -%d,%d +%d,%d @@ %s\n", h.OldStart, h.OldLines, h.NewStart, h.NewLines, h.Header)
		} else {
			fmt.Fprintf(&b, "@@ -%d,%d +%d,%d @@\n", h.OldStart, h.OldLines, h.NewStart, h.NewLines)
		}
		for _, l := range h.Lines {
			switch l.Type {
			case LineAddition:
				b.WriteByte('+')
			case LineDeletion:
				b.WriteByte('-')
			default:
				b.WriteByte(' ')
			}
			b.WriteString(l.Content)
			b.WriteByte('\n')
		}
	}
	return b.String()
}

func collectHunkSideLines(hunk *Hunk, useNewSide, keepBlanks bool) []anchoredLine {
	out := make([]anchoredLine, 0, len(hunk.Lines))
	for _, l := range hunk.Lines {
		var lineNo int
		switch l.Type {
		case LineContext:
			if useNewSide {
				lineNo = l.NewLineNo
			} else {
				lineNo = l.OldLineNo
			}
		case LineAddition:
			if !useNewSide {
				continue
			}
			lineNo = l.NewLineNo
		case LineDeletion:
			if useNewSide {
				continue
			}
			lineNo = l.OldLineNo
		default:
			continue
		}
		n := normalizeCodeLine(l.Content)
		if !keepBlanks && n == "" {
			continue
		}
		out = append(out, anchoredLine{
			lineNum: lineNo,
			norm:    n,
			hash:    hashNormalizedStr(n),
		})
	}
	return out
}

func matchAnchoredWindow(haystack []anchoredLine, needle []string, needleHashes []uint64) (startLine, endLine int, ok bool) {
	m := len(needle)
	if m == 0 || len(haystack) < m {
		return 0, 0, false
	}
	limit := len(haystack) - m
	for i := 0; i <= limit; i++ {
		if haystack[i].hash != needleHashes[0] {
			continue
		}
		matched := true
		for j := 1; j < m; j++ {
			if haystack[i+j].hash != needleHashes[j] {
				matched = false
				break
			}
		}
		if !matched {
			continue
		}
		for j := 0; j < m; j++ {
			if haystack[i+j].norm != needle[j] {
				matched = false
				break
			}
		}
		if matched {
			return haystack[i].lineNum, haystack[i+m-1].lineNum, true
		}
	}
	return 0, 0, false
}

func normalizeSnippetLines(code string) []string {
	raw := strings.Split(code, "\n")
	out := make([]string, 0, len(raw))
	for _, line := range raw {
		n := normalizeCodeLine(line)
		if n != "" {
			out = append(out, n)
		}
	}
	return out
}

func hashNormalizedLines(lines []string) []uint64 {
	hashes := make([]uint64, len(lines))
	for i, l := range lines {
		hashes[i] = hashNormalizedStr(l)
	}
	return hashes
}

func normalizeCodeLine(s string) string {
	s = strings.TrimRight(s, "\r")
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "+")
	s = strings.TrimPrefix(s, "-")
	return strings.TrimSpace(s)
}
