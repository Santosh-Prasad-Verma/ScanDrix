package diff

// LineInterval represents an inclusive start and end line range.
type LineInterval struct {
	StartLine int
	EndLine   int
}

// ExtractHunkLineBoundaries returns all right-side (new file) line ranges present in the diff hunks.
// SCM providers (GitHub, GitLab) reject review comments with 422 if positioned outside these ranges.
func ExtractHunkLineBoundaries(patch *FilePatch) []LineInterval {
	if patch == nil || len(patch.Hunks) == 0 {
		return nil
	}

	var intervals []LineInterval
	for _, hunk := range patch.Hunks {
		hunkEnd := hunk.NewStart + hunk.NewLines - 1
		if hunk.NewLines <= 0 {
			hunkEnd = hunk.NewStart
		}
		intervals = append(intervals, LineInterval{
			StartLine: hunk.NewStart,
			EndLine:   hunkEnd,
		})
	}
	return intervals
}

// ExtractChangedLineIntervals returns contiguous right-side line intervals covering
// only newly added lines (diff.LineAddition), excluding unchanged hunk context lines.
// Use this for pre-existing-code / scope checks; keep ExtractHunkLineBoundaries for SCM 422 snapping.
func ExtractChangedLineIntervals(patch *FilePatch) []LineInterval {
	if patch == nil || len(patch.Hunks) == 0 {
		return nil
	}
	var intervals []LineInterval
	for _, hunk := range patch.Hunks {
		runStart, runEnd := 0, 0
		for _, ln := range hunk.Lines {
			if ln.Type != LineAddition || ln.NewLineNo <= 0 {
				if runStart > 0 {
					intervals = append(intervals, LineInterval{StartLine: runStart, EndLine: runEnd})
					runStart, runEnd = 0, 0
				}
				continue
			}
			if runStart == 0 {
				runStart, runEnd = ln.NewLineNo, ln.NewLineNo
			} else if ln.NewLineNo == runEnd+1 {
				runEnd = ln.NewLineNo
			} else {
				intervals = append(intervals, LineInterval{StartLine: runStart, EndLine: runEnd})
				runStart, runEnd = ln.NewLineNo, ln.NewLineNo
			}
		}
		if runStart > 0 {
			intervals = append(intervals, LineInterval{StartLine: runStart, EndLine: runEnd})
		}
	}
	return intervals
}

// SnapFindingCoordinates aligns an AI-reported line span onto the nearest overlapping modified hunk.
// If intervals is empty (binary or empty-hunk file) or the proposed finding does not overlap any modified
// hunk in the diff, it returns 0, 0, false to signal that inline comments must be skipped to prevent SCM 422 errors.
func SnapFindingCoordinates(startLine, endLine int, intervals []LineInterval) (snappedStart int, snappedEnd int, ok bool) {
	if len(intervals) == 0 {
		return 0, 0, false
	}

	if startLine <= 0 && endLine <= 0 {
		return intervals[0].StartLine, intervals[0].EndLine, true
	}
	if startLine <= 0 {
		startLine = endLine
	}
	if endLine < startLine {
		endLine = startLine
	}

	var bestInterval *LineInterval
	maxOverlap := 0

	for _, inv := range intervals {
		// Check overlap: startLine <= inv.EndLine && endLine >= inv.StartLine
		if startLine <= inv.EndLine && endLine >= inv.StartLine {
			overlapStart := max(startLine, inv.StartLine)
			overlapEnd := min(endLine, inv.EndLine)
			overlap := overlapEnd - overlapStart + 1
			if overlap > maxOverlap {
				maxOverlap = overlap
				bestInterval = &LineInterval{
					StartLine: overlapStart,
					EndLine:   overlapEnd,
				}
			}
		}
	}

	if bestInterval != nil {
		return bestInterval.StartLine, bestInterval.EndLine, true
	}

	// No overlap with any changed line in the PR diff
	return 0, 0, false
}

func max(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
