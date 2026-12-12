package releasenotes_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/review/releasenotes"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReleaseNotesGenerator_GroupsCommitsAndDeduplicatesPRs(t *testing.T) {
	store := releasenotes.NewMemReleaseNotesStore()
	gen := releasenotes.NewGenerator(store, nil)
	wsID := uuid.New()

	rec, err := gen.Generate(context.Background(), releasenotes.GenerateInput{
		WorkspaceID:   wsID,
		RepositoryID:  "repo-1",
		RepoNamespace: "acme/api",
		TagFrom:       "v1.4.0",
		TagTo:         "v1.5.0",
		GeneratedBy:   "alice",
		Commits: []releasenotes.CommitEntry{
			{SHA: "aaa1111", Subject: "feat(auth)!: enforce WebAuthn hardware keys (#101)", Author: "alice"},
			{SHA: "bbb2222", Subject: "feat(gates): add pre-merge policy engine", Author: "bob", PRNum: 102},
			{SHA: "ccc3333", Subject: "fix(webhooks): deduplicate delivery replay bursts (#103)", Author: "alice"},
			{SHA: "ddd4444", Subject: "perf(cache): bound matcher LRU shards (#104)", Author: "carol"},
		},
	})
	require.NoError(t, err)
	assert.Equal(t, "Release v1.5.0 (v1.4.0 -> v1.5.0)", rec.Title)
	assert.Equal(t, 4, rec.CommitCount)
	assert.Equal(t, []int{101, 102, 103, 104}, rec.PRNumbers)
	assert.Contains(t, rec.MarkdownBody, "### Breaking & Security Changes")
	assert.Contains(t, rec.MarkdownBody, "### Features")
	assert.Contains(t, rec.MarkdownBody, "### Bug Fixes")
	assert.Contains(t, rec.MarkdownBody, "### Performance & Refactoring")
	assert.Contains(t, rec.MarkdownBody, "@alice")
	assert.Contains(t, rec.MarkdownBody, "@bob")
}
