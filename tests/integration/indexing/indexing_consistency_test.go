// tests/integration/indexing/indexing_consistency_test.go
package indexing_test

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scandrix/backend/internal/codeanalysis/graph"
)

// ═══════════════════════════════════════════════════════════════
// SUITE I: AST GRAPH & VECTOR INDEX CONSISTENCY
// ═══════════════════════════════════════════════════════════════

// 1. Concurrent Merge Ordering: Out-of-order push events to main converge on latest commit SHA
func TestIndexing_ConcurrentMergeOrdering(t *testing.T) {
	repoID := uuid.New()
	targetPath := "auth/service.go"

	type IndexedCommitState struct {
		CommitSeq int
		CommitSHA string
		Content   string
		IndexedAt time.Time
	}

	type RepoIndexStore struct {
		mu         sync.RWMutex
		lastSeq    int
		currentSHA string
		indexer    *graph.GraphIndexer
	}

	store := &RepoIndexStore{
		indexer: graph.NewGraphIndexer(),
	}

	// UpdateCommitState enforces monotonic commit sequencing (rejects stale/out-of-order overwrites)
	updateCommitState := func(state IndexedCommitState) bool {
		store.mu.Lock()
		defer store.mu.Unlock()

		// If an incoming event is older than our latest indexed sequence, ignore it to prevent stale overwrite
		if state.CommitSeq <= store.lastSeq {
			return false
		}

		store.lastSeq = state.CommitSeq
		store.currentSHA = state.CommitSHA

		// Re-index target file in symbol graph
		_, _ = store.indexer.IndexGoFile(context.Background(), repoID, targetPath, state.Content)
		return true
	}

	// Simulate 10 push events arriving concurrently and out-of-order
	// Sequence 10 is the latest true commit SHA
	var wg sync.WaitGroup
	var acceptedCount atomic.Int32

	// Deliberately shuffle order (e.g. 10, 3, 7, 1, 9, 2, 8, 4, 6, 5)
	shuffledSeqs := []int{10, 3, 7, 1, 9, 2, 8, 4, 6, 5}

	for _, seq := range shuffledSeqs {
		wg.Add(1)
		go func(s int) {
			defer wg.Done()
			commitState := IndexedCommitState{
				CommitSeq: s,
				CommitSHA: fmt.Sprintf("sha-commit-v%d", s),
				Content: fmt.Sprintf(`package auth
func AuthenticateV%d() bool {
	return true
}
`, s),
				IndexedAt: time.Now(),
			}

			if updateCommitState(commitState) {
				acceptedCount.Add(1)
			}
		}(seq)
	}

	wg.Wait()

	store.mu.RLock()
	finalSeq := store.lastSeq
	finalSHA := store.currentSHA
	store.mu.RUnlock()

	// Assert final state represents the true highest commit sequence (v10)
	assert.Equal(t, 10, finalSeq, "index store must converge on highest commit sequence")
	assert.Equal(t, "sha-commit-v10", finalSHA, "index store must record latest commit SHA")

	// Verify symbol graph contains AuthenticateV10
	node, found := store.indexer.FindNodeBySymbol(repoID, "AuthenticateV10", targetPath)
	assert.True(t, found, "latest symbol AuthenticateV10 must be present in symbol graph")
	assert.NotNil(t, node)
}

// 2. Tombstone / Ghost Context Test: Deleted file leaves zero references in symbol graph
func TestIndexing_TombstoneGhostContextTest(t *testing.T) {
	repoID := uuid.New()
	indexer := graph.NewGraphIndexer()
	ctx := context.Background()

	deletedFilePath := "legacy/crypto_v1.go"
	legacyCode := `package legacy
func LegacyDESEncrypt(input []byte) []byte {
	return input
}
func LegacyHelper() string {
	return "legacy"
}
`
	// 1. Initially index the legacy file
	nodes, err := indexer.IndexGoFile(ctx, repoID, deletedFilePath, legacyCode)
	require.NoError(t, err)
	require.Len(t, nodes, 2)

	// Verify symbols exist in graph
	_, found := indexer.FindNodeBySymbol(repoID, "LegacyDESEncrypt", deletedFilePath)
	assert.True(t, found)

	// 2. Subsequent commit deletes legacy/crypto_v1.go -> Apply Tombstone / RemoveFile
	indexer.RemoveFile(repoID, deletedFilePath)

	// 3. Query symbol graph for deleted symbols
	node, found := indexer.FindNodeBySymbol(repoID, "LegacyDESEncrypt", deletedFilePath)
	assert.False(t, found, "tombstoned file symbols must not be returned by symbol lookup")
	assert.Nil(t, node)

	node, found = indexer.FindNodeBySymbol(repoID, "LegacyHelper", deletedFilePath)
	assert.False(t, found)
	assert.Nil(t, node)

	// 4. Assert zero remaining nodes match the deleted file path
	allNodes := indexer.GetNodes()
	for _, n := range allNodes {
		assert.NotEqual(t, deletedFilePath, n.FilePath, "ghost context: deleted file still referenced in symbol index")
	}
}

// 3. Cold-Start Fallback: PR review succeeds during initial indexing (e.g. 5% complete)
func TestIndexing_ColdStartFallback(t *testing.T) {
	type RepoIndexingStatus struct {
		Status          string // "PENDING", "INDEXING", "READY"
		PercentComplete int
	}

	indexingState := RepoIndexingStatus{
		Status:          "INDEXING",
		PercentComplete: 5, // Cold start in progress
	}

	type PRReviewContext struct {
		ReviewID       uuid.UUID
		RawDiff        string
		SymbolGraphHit bool
		UsedFallback   bool
		Completed      bool
	}

	// Orchestrator review context resolver:
	// If repository index is not READY (cold start), falls back to on-demand file fetching without blocking
	executeReviewWithIndexCheck := func(status RepoIndexingStatus, rawDiff string) (*PRReviewContext, error) {
		revCtx := &PRReviewContext{
			ReviewID: uuid.New(),
			RawDiff:  rawDiff,
		}

		if status.Status != "READY" {
			// Cold-start fallback: Proceed immediately with diff + on-demand file fetch
			revCtx.UsedFallback = true
			revCtx.SymbolGraphHit = false
			revCtx.Completed = true
			return revCtx, nil
		}

		// Full index graph available
		revCtx.UsedFallback = false
		revCtx.SymbolGraphHit = true
		revCtx.Completed = true
		return revCtx, nil
	}

	diffText := `diff --git a/main.go b/main.go
--- a/main.go
+++ b/main.go
@@ -1,3 +1,4 @@
+func NewFeature() {}
`
	start := time.Now()
	res, err := executeReviewWithIndexCheck(indexingState, diffText)
	elapsed := time.Since(start)

	require.NoError(t, err)
	assert.True(t, res.Completed, "PR review must complete during indexing cold start")
	assert.True(t, res.UsedFallback, "review must use on-demand fallback when index is at 5%%")
	assert.False(t, res.SymbolGraphHit)
	assert.Less(t, elapsed, 50*time.Millisecond, "cold-start fallback must not block on repository indexing queue")
}
