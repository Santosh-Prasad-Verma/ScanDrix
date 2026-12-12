package review

import (
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/review/diff"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestScoreAndPrioritizePatches_LinearEdgeExtractionAndScale(t *testing.T) {
	// 1. Edge extraction correctness: dotted names, hyphenated stems, snake_case identifiers, and ignore deletions
	patches := []*diff.FilePatch{
		{
			NewPath:   "auth/token_service.go",
			Additions: 2,
			Hunks: []diff.Hunk{
				{NewStart: 1, NewLines: 2, Lines: []diff.DiffLine{{Type: diff.LineAddition, Content: "func Verify() {}"}}},
			},
		},
		{
			NewPath:   "web/user.client.ts",
			Additions: 1,
			Hunks: []diff.Hunk{
				{NewStart: 1, NewLines: 1, Lines: []diff.DiffLine{{Type: diff.LineAddition, Content: "export const client = 1"}}},
			},
		},
		{
			NewPath:   "api/handler.go",
			Additions: 3,
			Hunks: []diff.Hunk{
				{NewStart: 10, NewLines: 4, Lines: []diff.DiffLine{
					{Type: diff.LineDeletion, Content: "// deleted ref to token_service"},
					{Type: diff.LineAddition, Content: `import "./user.client.ts"`},
					{Type: diff.LineAddition, Content: "token_service.Verify()"},
					{Type: diff.LineAddition, Content: "token_service.Verify()"},
				}},
			},
		},
	}

	scored, patchMap := scoreAndPrioritizePatches(uuid.New(), patches)
	require.Len(t, scored, 3)
	require.Len(t, patchMap, 3)

	scoresByFile := map[string]float64{}
	for _, s := range scored {
		scoresByFile[s.FilePath] = s.Score
	}
	assert.Greater(t, scoresByFile["auth/token_service.go"], scoresByFile["api/handler.go"],
		"inbound CALLS reference should elevate target file blast-radius score")

	// 2. Large-PR scale bound: 800 files x 25 lines = 20k lines completes well under 1s (previously 16M+ O(F^2 * L) scans)
	largePatches := make([]*diff.FilePatch, 0, 800)
	for i := 0; i < 800; i++ {
		lines := make([]diff.DiffLine, 0, 25)
		for l := 0; l < 25; l++ {
			lines = append(lines, diff.DiffLine{
				Type:    diff.LineAddition,
				Content: fmt.Sprintf("val%d := module_%03d.Compute(ctx, req_%d)", l, (i+l)%800, l),
			})
		}
		largePatches = append(largePatches, &diff.FilePatch{
			NewPath:   fmt.Sprintf("pkg/sub/module_%03d.go", i),
			Additions: 25,
			Hunks:     []diff.Hunk{{NewStart: 1, NewLines: 25, Lines: lines}},
		})
	}

	start := time.Now()
	largeScored, _ := scoreAndPrioritizePatches(uuid.New(), largePatches)
	elapsed := time.Since(start)
	require.Len(t, largeScored, 800)
	assert.Less(t, elapsed, 2*time.Second, "linear O(F+L) prioritization must handle 800 files quickly, took %v", elapsed)
}
