package grouping

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGroupDiffItems_BypassSmallPRAndEnforceCap(t *testing.T) {
	small := []DiffItem{
		{NewPath: "a.go", Additions: 2},
		{NewPath: "a_test.go", Additions: 3},
	}
	llmCalled := false
	groups := GroupDiffItems(context.Background(), small, 10, func(_ context.Context, _, _ string) (string, error) {
		llmCalled = true
		return "", nil
	})
	assert.False(t, llmCalled, "small PRs <= 4 files must bypass LLM grouping")
	require.Len(t, groups, 1)
	assert.Len(t, groups[0].Files, 2)

	// 15 files in same dir must split into bundles <= 10.
	large := make([]DiffItem, 0, 15)
	for i := 0; i < 15; i++ {
		large = append(large, DiffItem{NewPath: fmt.Sprintf("pkg/f%d.go", i), Additions: 1})
	}
	detGroups := GroupDiffItems(context.Background(), large, 10, nil)
	require.Len(t, detGroups, 2)
	assert.LessOrEqual(t, len(detGroups[0].Files), 10)
	assert.LessOrEqual(t, len(detGroups[1].Files), 10)
	assert.Equal(t, 15, len(detGroups[0].Files)+len(detGroups[1].Files))

	// Valid integer-indexed LLM grouping respected.
	llmGroups := GroupDiffItems(context.Background(), large[:6], 10, func(_ context.Context, _, user string) (string, error) {
		assert.Contains(t, user, "[0] pkg/f0.go")
		return `[{"label":"pair-a","files":[0,1]},{"label":"pair-b","files":[2,3,4,5]}]`, nil
	})
	require.Len(t, llmGroups, 2)
	assert.Equal(t, "pair-a", llmGroups[0].Label)
	assert.Len(t, llmGroups[0].Files, 2)
	assert.Equal(t, "pair-b", llmGroups[1].Label)
	assert.Len(t, llmGroups[1].Files, 4)
}
