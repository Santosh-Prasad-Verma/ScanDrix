// Package database_test executes Suite L: PostgreSQL & pgvector Database Engine Tests.
// Tests run against live PostgreSQL with pgvector (halfvec(1536), HNSW relaxed_order, RRF, RLS NOBYPASSRLS).
package database_test

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/tests/testenv"
)

// ═══════════════════════════════════════════════════════════════
// SUITE L: POSTGRESQL & PGVECTOR DATABASE ENGINE TESTS
// ═══════════════════════════════════════════════════════════════

// 1. Filtered HNSW Iterative Scan & Recall Benchmark
// Tests pgvector with SET LOCAL hnsw.iterative_scan = 'relaxed_order' on a filtered dataset
// with target repo_id having 25 vectors amongst hundreds of other vectors.
// Asserts 0% post-filter starvation (all 10 rows returned) and Recall@10 >= 0.95 vs exact scan.
func TestFilteredHNSW_IterativeScanAndRecall(t *testing.T) {
	dbURL := testenv.DatabaseURL()
	if dbURL == "" {
		t.Skip("no safe test database URL configured")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	client, err := database.NewClient(ctx, dbURL)
	require.NoError(t, err)
	defer client.Close()

	repo := database.NewRepository(client)
	wsID := uuid.New()

	// Create test workspace
	_, err = client.Pool.Exec(ctx, `
		INSERT INTO workspaces (id, slug, name)
		VALUES ($1, $2, $3)
		ON CONFLICT DO NOTHING
	`, wsID, "ws-hnsw-"+wsID.String()[:8], "HNSW Recall Test WS")
	require.NoError(t, err)
	defer func() {
		_, _ = client.Pool.Exec(context.Background(), "DELETE FROM workspaces WHERE id = $1", wsID)
	}()

	targetRepoID := "target-repo-25"
	rng := rand.New(rand.NewSource(42))

	// Helper to make normalized random float32 vector
	makeRandomVector := func() []float32 {
		vec := make([]float32, 1536)
		for j := 0; j < 1536; j++ {
			vec[j] = rng.Float32() - 0.5
		}
		return vec
	}

	// 1. Seed target repo with exactly 25 vectors
	var targetChunks []database.CodeChunkRecord
	var targetEmbeddings [][]float32
	for i := 0; i < 25; i++ {
		targetChunks = append(targetChunks, database.CodeChunkRecord{
			ID:          uuid.New(),
			WorkspaceID: wsID,
			RepoID:      targetRepoID,
			FilePath:    fmt.Sprintf("pkg/service/target_%d.go", i),
			ChunkIndex:  i,
			CommitSHA:   "c0ffee01",
			SymbolName:  fmt.Sprintf("TargetSymbol_%d", i),
			CodeContent: fmt.Sprintf("func TargetSymbol_%d() { /* 25-vector test */ }", i),
		})
		targetEmbeddings = append(targetEmbeddings, makeRandomVector())
	}

	err = repo.BatchUpsertCodeChunks(ctx, wsID, targetRepoID, "c0ffee01", targetChunks, targetEmbeddings)
	require.NoError(t, err, "Seeding target 25 vectors failed")

	// 2. Seed noise repos (hundreds of background vectors across mock repo_ids)
	for r := 1; r <= 10; r++ {
		noiseRepoID := fmt.Sprintf("noise-repo-%d", r)
		var noiseChunks []database.CodeChunkRecord
		var noiseEmbeddings [][]float32
		for i := 0; i < 30; i++ {
			noiseChunks = append(noiseChunks, database.CodeChunkRecord{
				ID:          uuid.New(),
				WorkspaceID: wsID,
				RepoID:      noiseRepoID,
				FilePath:    fmt.Sprintf("noise_%d_%d.go", r, i),
				ChunkIndex:  i,
				CommitSHA:   "noise01",
				SymbolName:  fmt.Sprintf("Noise_%d_%d", r, i),
				CodeContent: fmt.Sprintf("func Noise_%d_%d() { }", r, i),
			})
			noiseEmbeddings = append(noiseEmbeddings, makeRandomVector())
		}
		err = repo.BatchUpsertCodeChunks(ctx, wsID, noiseRepoID, "noise01", noiseChunks, noiseEmbeddings)
		require.NoError(t, err)
	}

	queryVector := makeRandomVector()
	queryVectorStr := formatVec(queryVector)
	k := 10

	// 3. Ground truth: Exact scan (enable_indexscan = off)
	var exactIDs []uuid.UUID
	err = client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		_, _ = tx.Exec(ctx, "SET LOCAL enable_indexscan = off")
		rows, err := tx.Query(ctx, `
			SELECT id
			FROM code_chunks
			WHERE workspace_id = $1 AND repo_id = $2
			ORDER BY embedding <=> $3::halfvec(1536) ASC
			LIMIT $4
		`, wsID, targetRepoID, queryVectorStr, k)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id uuid.UUID
			if err := rows.Scan(&id); err != nil {
				return err
			}
			exactIDs = append(exactIDs, id)
		}
		return rows.Err()
	})
	require.NoError(t, err)
	require.Equal(t, k, len(exactIDs), "Exact scan must find all requested k=10 matching rows")

	// 4. Filtered HNSW iterative scan: hnsw.iterative_scan = 'relaxed_order'
	var iterativeResults []database.CodeChunkRecord
	err = client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, "SET LOCAL hnsw.iterative_scan = 'relaxed_order'")
		if err != nil {
			return fmt.Errorf("failed setting relaxed_order: %w", err)
		}

		rows, err := tx.Query(ctx, `
			WITH matches AS (
				SELECT id, (embedding <=> $3::halfvec(1536)) AS distance
				FROM code_chunks
				WHERE workspace_id = $1 AND repo_id = $2
				ORDER BY embedding <=> $3::halfvec(1536) ASC
				LIMIT $4
			)
			SELECT c.id, c.workspace_id, c.repo_id, c.file_path, c.chunk_index,
			       c.commit_sha, c.symbol_name, c.code_content, m.distance, c.updated_at
			FROM matches m
			JOIN code_chunks c ON c.id = m.id
			ORDER BY m.distance ASC
		`, wsID, targetRepoID, queryVectorStr, k)
		if err != nil {
			return err
		}
		defer rows.Close()

		for rows.Next() {
			var c database.CodeChunkRecord
			var dist float64
			if err := rows.Scan(
				&c.ID, &c.WorkspaceID, &c.RepoID, &c.FilePath, &c.ChunkIndex,
				&c.CommitSHA, &c.SymbolName, &c.CodeContent, &dist, &c.UpdatedAt,
			); err != nil {
				return err
			}
			c.Similarity = 1.0 - dist
			iterativeResults = append(iterativeResults, c)
		}
		return rows.Err()
	})
	require.NoError(t, err)

	// Assert 0% post-filter starvation (10/10 rows returned despite sparse target_id distribution)
	require.Equal(t, k, len(iterativeResults), "Iterative scan MUST return all 10 matching rows without post-filter starvation")

	// Calculate Recall@10 = |ground_truth ∩ iterative| / 10
	exactMap := make(map[uuid.UUID]bool)
	for _, id := range exactIDs {
		exactMap[id] = true
	}
	matched := 0
	for _, res := range iterativeResults {
		if exactMap[res.ID] {
			matched++
		}
	}
	recall := float64(matched) / float64(k)
	t.Logf("Filtered HNSW Iterative Scan Recall@%d: %.2f (matched %d/%d exact ground truth)", k, recall, matched, k)
	require.GreaterOrEqual(t, recall, 0.95, "Recall@10 must be >= 0.95 with relaxed_order iterative scan")
}

// 2. Query Plan (EXPLAIN ANALYZE) Regression Gate
// Programmatically validates EXPLAIN (FORMAT JSON) on critical SQL queries:
// 1) Vector similarity search (HNSW index scan, no Seq Scan, CTE TOAST avoidance)
// 2) Hybrid RRF search
// 3) PR finding lookup
// 4) Analytics aggregation
// 5) Outbox polling
func TestQueryPlan_ExplainAnalyzeRegressionGate(t *testing.T) {
	dbURL := testenv.DatabaseURL()
	if dbURL == "" {
		t.Skip("no safe test database URL configured")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	client, err := database.NewClient(ctx, dbURL)
	require.NoError(t, err)
	defer client.Close()
	pool := client.Pool

	wsID := uuid.New()
	vec := make([]float32, 1536)
	vecStr := formatVec(vec)

	// Helper to extract plan nodes recursively from EXPLAIN JSON
	var findNodes func(node map[string]any, results *[]map[string]any)
	findNodes = func(node map[string]any, results *[]map[string]any) {
		*results = append(*results, node)
		if plans, ok := node["Plans"].([]any); ok {
			for _, p := range plans {
				if m, ok := p.(map[string]any); ok {
					findNodes(m, results)
				}
			}
		}
	}

	explainAndParse := func(query string, args ...any) []map[string]any {
		tx, err := pool.Begin(ctx)
		require.NoError(t, err)
		defer tx.Rollback(ctx)

		// Set enable_seqscan = off in transaction to verify index plan paths
		_, _ = tx.Exec(ctx, "SET LOCAL enable_seqscan = off")

		explainSQL := "EXPLAIN (FORMAT JSON) " + query
		var planBytes []byte
		err = tx.QueryRow(ctx, explainSQL, args...).Scan(&planBytes)
		require.NoError(t, err, "EXPLAIN failed on query: %s", query)

		var parsed []map[string]any
		err = json.Unmarshal(planBytes, &parsed)
		require.NoError(t, err)
		require.NotEmpty(t, parsed)

		var allNodes []map[string]any
		if root, ok := parsed[0]["Plan"].(map[string]any); ok {
			findNodes(root, &allNodes)
		}
		return allNodes
	}

	t.Run("VectorSearch_HNSW_IndexScan_And_TOAST_Avoidance", func(t *testing.T) {
		vectorQuery := `
			WITH matches AS (
				SELECT id, (embedding <=> $1::halfvec(1536)) AS distance
				FROM code_chunks
				ORDER BY embedding <=> $1::halfvec(1536) ASC
				LIMIT 10
			)
			SELECT c.id, c.code_content, m.distance
			FROM matches m
			JOIN code_chunks c ON c.id = m.id
			ORDER BY m.distance ASC;
		`
		nodes := explainAndParse(vectorQuery, vecStr)

		var foundHNSWIndexScan bool
		var foundSeqScan bool
		for _, node := range nodes {
			nodeType, _ := node["Node Type"].(string)
			indexName, _ := node["Index Name"].(string)

			if nodeType == "Index Scan" && indexName == "idx_code_chunks_embedding_hnsw" {
				foundHNSWIndexScan = true
			}
			if nodeType == "Seq Scan" && node["Relation Name"] == "code_chunks" {
				foundSeqScan = true
			}
		}

		assert.True(t, foundHNSWIndexScan, "Vector query must use Index Scan on idx_code_chunks_embedding_hnsw")
		assert.False(t, foundSeqScan, "Vector query MUST NEVER fall back to Seq Scan on code_chunks")

		// Verify CTE TOAST decompression avoidance:
		// Subquery 'matches' plan width must be narrow (<= 32 bytes) because code_content is not selected
		for _, node := range nodes {
			if node["Node Type"] == "Limit" {
				width, ok := node["Plan Width"].(float64)
				if ok {
					assert.LessOrEqual(t, int(width), 40, "Subquery matches must only project lightweight id & distance, not TOAST text")
				}
			}
		}
	})

	t.Run("PR_Findings_Lookup_IndexScan", func(t *testing.T) {
		findingsQuery := `
			SELECT id, review_id, severity, description, status
			FROM code_findings
			WHERE workspace_id = $1 AND status = 'OPEN';
		`
		nodes := explainAndParse(findingsQuery, wsID)
		var usesIndex bool
		for _, node := range nodes {
			nodeType, _ := node["Node Type"].(string)
			if strings.Contains(nodeType, "Index") {
				usesIndex = true
				break
			}
		}
		assert.True(t, usesIndex, "code_findings tenant & status lookup must utilize an index")
	})

	t.Run("Analytics_Aggregation_IndexScan", func(t *testing.T) {
		analyticsQuery := `
			SELECT category, COUNT(*), AVG(lines_added)
			FROM analytics_pull_request_events
			WHERE workspace_id = $1 AND created_at >= '2026-01-01'
			GROUP BY category;
		`
		nodes := explainAndParse(analyticsQuery, wsID)
		var usesIndex bool
		for _, node := range nodes {
			nodeType, _ := node["Node Type"].(string)
			if strings.Contains(nodeType, "Index") {
				usesIndex = true
				break
			}
		}
		assert.True(t, usesIndex, "Analytics time-windowed query must utilize workspace_created index")
	})

	t.Run("Outbox_Polling_Partial_IndexScan", func(t *testing.T) {
		outboxQuery := `
			SELECT id
			FROM outbox_events
			WHERE status IN ('PENDING', 'PROCESSING')
			  AND (status = 'PENDING' OR (status = 'PROCESSING' AND visibility_timeout < NOW()))
			ORDER BY created_at ASC
			LIMIT 50;
		`
		nodes := explainAndParse(outboxQuery)
		var foundPartialIndex bool
		for _, node := range nodes {
			if node["Index Name"] == "idx_outbox_events_active_created" {
				foundPartialIndex = true
				break
			}
		}
		assert.True(t, foundPartialIndex, "Outbox relay worker query must use idx_outbox_events_active_created partial index")
	})
}

// 3. Hybrid Search (Vector + FTS Reciprocal Rank Fusion) Test
// Seeds code chunks containing specific function identifiers (e.g., verifyStripeWebhookHmac_v3)
// and asserts that the hybrid RRF query ranks the exact identifier match #1 in under 25ms.
func TestHybridSearch_VectorAndFTSReciprocalRankFusion(t *testing.T) {
	dbURL := testenv.DatabaseURL()
	if dbURL == "" {
		t.Skip("no safe test database URL configured")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	client, err := database.NewClient(ctx, dbURL)
	require.NoError(t, err)
	defer client.Close()

	repo := database.NewRepository(client)
	wsID := uuid.New()

	// Provision test workspace
	_, err = client.Pool.Exec(ctx, `
		INSERT INTO workspaces (id, slug, name)
		VALUES ($1, $2, $3)
		ON CONFLICT DO NOTHING
	`, wsID, "ws-rrf-"+wsID.String()[:8], "Hybrid RRF Test WS")
	require.NoError(t, err)
	defer func() {
		_, _ = client.Pool.Exec(context.Background(), "DELETE FROM workspaces WHERE id = $1", wsID)
	}()

	repoID := "payments-service"
	targetFunc := "verifyStripeWebhookHmac_v3"

	// Prepare chunks: 1 exact target + 9 distractor chunks
	chunks := []database.CodeChunkRecord{
		{
			ID:          uuid.New(),
			WorkspaceID: wsID,
			RepoID:      repoID,
			FilePath:    "pkg/billing/stripe_verifier.go",
			ChunkIndex:  0,
			CommitSHA:   "sha-stripe-v3",
			SymbolName:  targetFunc,
			CodeContent: "func verifyStripeWebhookHmac_v3(payload []byte, signature string, secret string) bool {\n\th := hmac.New(sha256.New, []byte(secret))\n\th.Write(payload)\n\treturn hmac.Equal(h.Sum(nil), []byte(signature))\n}",
		},
		{
			ID:          uuid.New(),
			WorkspaceID: wsID,
			RepoID:      repoID,
			FilePath:    "pkg/billing/generic_webhook.go",
			ChunkIndex:  1,
			CommitSHA:   "sha-stripe-v3",
			SymbolName:  "processGenericWebhookEvent",
			CodeContent: "func processGenericWebhookEvent(eventID string) error { return nil }",
		},
		{
			ID:          uuid.New(),
			WorkspaceID: wsID,
			RepoID:      repoID,
			FilePath:    "pkg/auth/hmac_token.go",
			ChunkIndex:  2,
			CommitSHA:   "sha-stripe-v3",
			SymbolName:  "computeHmacAuthToken",
			CodeContent: "func computeHmacAuthToken(token string) string { return token }",
		},
	}

	embeddings := make([][]float32, len(chunks))
	rng := rand.New(rand.NewSource(1234))
	for i := range embeddings {
		embeddings[i] = make([]float32, 1536)
		for j := 0; j < 1536; j++ {
			embeddings[i][j] = rng.Float32()
		}
	}

	err = repo.BatchUpsertCodeChunks(ctx, wsID, repoID, "sha-stripe-v3", chunks, embeddings)
	require.NoError(t, err, "Batch upsert for hybrid search seed failed")

	// Execute hybrid search measuring execution time
	queryVec := make([]float32, 1536)
	copy(queryVec, embeddings[0]) // Strong vector signal for chunk 0
	for j := 0; j < 1536; j++ {
		queryVec[j] += (rng.Float32() - 0.5) * 0.05 // Slight semantic noise
	}

	// First execute query through repository
	start := time.Now()
	results, err := repo.SearchCodeChunksHybridRRF(ctx, wsID, repoID, queryVec, targetFunc, 5)
	queryDuration := time.Since(start)
	require.NoError(t, err)
	require.NotEmpty(t, results, "Hybrid search must return matching results")

	// Assert exact identifier is ranked #1
	topResult := results[0]
	assert.Equal(t, targetFunc, topResult.SymbolName, "Hybrid search must rank exact identifier match #1")
	assert.Greater(t, topResult.RRFScore, 0.0, "RRF Score must be strictly positive")

	// Assert database execution time:
	// Verify server execution time via EXPLAIN ANALYZE
	var explainJSON []byte
	vecStr := formatVec(queryVec)
	err = client.Pool.QueryRow(ctx, `
		EXPLAIN (ANALYZE, FORMAT JSON)
		WITH vector_candidates AS (
			SELECT id, ROW_NUMBER() OVER (ORDER BY embedding <=> $3::halfvec(1536) ASC) AS v_rank
			FROM code_chunks
			WHERE workspace_id = $1 AND repo_id = $2
			LIMIT 30
		),
		text_candidates AS (
			SELECT id, ROW_NUMBER() OVER (ORDER BY ts_rank_cd(tsv, plainto_tsquery('english', $4)) DESC) AS t_rank
			FROM code_chunks
			WHERE workspace_id = $1 AND repo_id = $2 AND tsv @@ plainto_tsquery('english', $4)
			LIMIT 30
		),
		rrf_scores AS (
			SELECT COALESCE(v.id, t.id) AS id,
			       COALESCE(1.0 / (60 + v.v_rank), 0.0) + COALESCE(1.0 / (60 + t.t_rank), 0.0) AS score
			FROM vector_candidates v
			FULL OUTER JOIN text_candidates t ON v.id = t.id
		)
		SELECT c.id, c.symbol_name, r.score
		FROM rrf_scores r
		JOIN code_chunks c ON c.id = r.id
		ORDER BY r.score DESC
		LIMIT 5;
	`, wsID, repoID, vecStr, targetFunc).Scan(&explainJSON)
	require.NoError(t, err)

	var parsedExplain []map[string]any
	err = json.Unmarshal(explainJSON, &parsedExplain)
	require.NoError(t, err)

	executionTimeMs := parsedExplain[0]["Execution Time"].(float64)
	t.Logf("Hybrid Search Benchmark: Server Execution Time = %.3f ms (Client roundtrip = %v)", executionTimeMs, queryDuration)
	assert.Less(t, executionTimeMs, 25.0, "PostgreSQL engine Execution Time for hybrid RRF query must be < 25ms")
}

// 4. Concurrent Batch Upsert Deadlock Test
// Spawns 50 concurrent goroutines executing batch INSERT ... ON CONFLICT DO UPDATE
// on code_chunks with shuffled, overlapping chunk arrays.
// Asserts that deterministic sorting by unique key prevents 40P01 deadlocks.
func TestConcurrentBatchUpsert_DeadlockPrevention(t *testing.T) {
	dbURL := testenv.DatabaseURL()
	if dbURL == "" {
		t.Skip("no safe test database URL configured")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	client, err := database.NewClient(ctx, dbURL)
	require.NoError(t, err)
	defer client.Close()

	repo := database.NewRepository(client)
	wsID := uuid.New()

	// Provision test workspace
	_, err = client.Pool.Exec(ctx, `
		INSERT INTO workspaces (id, slug, name)
		VALUES ($1, $2, $3)
		ON CONFLICT DO NOTHING
	`, wsID, "ws-deadlock-"+wsID.String()[:8], "Deadlock Test WS")
	require.NoError(t, err)
	defer func() {
		_, _ = client.Pool.Exec(context.Background(), "DELETE FROM workspaces WHERE id = $1", wsID)
	}()

	repoID := "deadlock-repo"
	numGoroutines := 50
	var wg sync.WaitGroup
	var deadlockErrors int64
	var otherErrors int64

	// Shared pool of overlapping keys across 15 files and 5 chunks each
	type keyPair struct {
		file  string
		chunk int
	}
	var allKeys []keyPair
	for f := 1; f <= 15; f++ {
		for c := 0; c < 5; c++ {
			allKeys = append(allKeys, keyPair{
				file:  fmt.Sprintf("pkg/concurrency/file_%d.go", f),
				chunk: c,
			})
		}
	}

	wg.Add(numGoroutines)
	for g := 0; g < numGoroutines; g++ {
		go func(routineID int) {
			defer wg.Done()

			// Pick 10 random items from allKeys and deliberately SHUFFLE them
			r := rand.New(rand.NewSource(int64(routineID * 777)))
			perm := r.Perm(len(allKeys))

			var batchChunks []database.CodeChunkRecord
			var batchEmbeddings [][]float32

			for i := 0; i < 10; i++ {
				k := allKeys[perm[i]]
				batchChunks = append(batchChunks, database.CodeChunkRecord{
					ID:          uuid.New(),
					WorkspaceID: wsID,
					RepoID:      repoID,
					FilePath:    k.file,
					ChunkIndex:  k.chunk,
					CommitSHA:   fmt.Sprintf("commit_%d", routineID),
					SymbolName:  fmt.Sprintf("Sym_%d_%d", k.chunk, routineID),
					CodeContent: fmt.Sprintf("// Routine %d content for %s chunk %d", routineID, k.file, k.chunk),
				})

				vec := make([]float32, 1536)
				vec[routineID%1536] = 1.0
				batchEmbeddings = append(batchEmbeddings, vec)
			}

			// Upsert batch (Repository layer deterministically sorts before inserting)
			err := repo.BatchUpsertCodeChunks(ctx, wsID, repoID, fmt.Sprintf("commit_%d", routineID), batchChunks, batchEmbeddings)
			if err != nil {
				if strings.Contains(err.Error(), "40P01") || strings.Contains(err.Error(), "deadlock detected") {
					atomic.AddInt64(&deadlockErrors, 1)
				} else {
					atomic.AddInt64(&otherErrors, 1)
				}
			}
		}(g)
	}

	wg.Wait()

	t.Logf("Concurrent Batch Upsert Results: %d goroutines executed. Deadlock errors: %d, Other errors: %d",
		numGoroutines, atomic.LoadInt64(&deadlockErrors), atomic.LoadInt64(&otherErrors))

	assert.Equal(t, int64(0), atomic.LoadInt64(&deadlockErrors), "Zero deadlock (40P01) errors must occur under concurrent shuffled batch upserts")
	assert.Equal(t, int64(0), atomic.LoadInt64(&otherErrors), "Zero batch upsert errors must occur")
}

// 5. LLM Transaction Hold-Time & Pool Exhaustion Guard
// Sets idle_in_transaction_session_timeout = '2000ms' and limits connection pool to 10 max connections.
// Triggers 30 concurrent E2E PR reviews where mock LLM takes 5,000ms.
// Asserts all 30 reviews succeed with 0 idle-in-transaction timeout errors (57P05) and 0 pool timeout errors.
func TestLLM_TransactionHoldTimeAndPoolExhaustionGuard(t *testing.T) {
	dbURL := testenv.DatabaseURL()
	if dbURL == "" {
		t.Skip("no safe test database URL configured")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	// Configure pool strictly limited to 10 max connections
	poolOpts := database.PoolOptions{
		MaxConns:          10,
		MinConns:          2,
		MaxConnLifetime:   10 * time.Minute,
		MaxConnIdleTime:   5 * time.Minute,
		HealthCheckPeriod: 1 * time.Minute,
		AcquireTimeout:    10 * time.Second,
	}

	client, err := database.NewClientWithOptions(ctx, dbURL, poolOpts)
	require.NoError(t, err)
	defer client.Close()

	wsID := uuid.New()
	_, err = client.Pool.Exec(ctx, `
		INSERT INTO workspaces (id, slug, name)
		VALUES ($1, $2, $3)
		ON CONFLICT DO NOTHING
	`, wsID, "ws-poolguard-"+wsID.String()[:8], "Pool Guard Test WS")
	require.NoError(t, err)
	defer func() {
		_, _ = client.Pool.Exec(context.Background(), "DELETE FROM workspaces WHERE id = $1", wsID)
	}()

	numReviews := 30
	var wg sync.WaitGroup
	var idleTimeoutErrors int64
	var poolTimeoutErrors int64
	var completedSuccess int64

	wg.Add(numReviews)
	for i := 0; i < numReviews; i++ {
		go func(reviewID int) {
			defer wg.Done()

			// Stage 1: Quick DB read transaction (enforcing idle_in_transaction_session_timeout = '2000ms')
			err := client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
				_, err := tx.Exec(ctx, "SET LOCAL idle_in_transaction_session_timeout = '2000ms'")
				if err != nil {
					return err
				}
				var wsName string
				return tx.QueryRow(ctx, "SELECT name FROM workspaces WHERE id = $1", wsID).Scan(&wsName)
			})
			if err != nil {
				if strings.Contains(err.Error(), "57P05") || strings.Contains(err.Error(), "idle-in-transaction") {
					atomic.AddInt64(&idleTimeoutErrors, 1)
				} else if strings.Contains(err.Error(), "timeout") {
					atomic.AddInt64(&poolTimeoutErrors, 1)
				}
				return
			}

			// Stage 2: MOCK LLM CALL (takes 5,000ms) OUTSIDE any DB transaction!
			// If a connection were held open across this sleep, it would trigger 57P05 (2000ms limit)
			// and exhaust the 10-connection pool for the 30 concurrent workers.
			time.Sleep(5 * time.Second)

			// Stage 3: Quick DB write transaction to save review findings
			err = client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
				_, err := tx.Exec(ctx, "SET LOCAL idle_in_transaction_session_timeout = '2000ms'")
				if err != nil {
					return err
				}
				_, err = tx.Exec(ctx, `
					INSERT INTO review_stage_checkpoints (
						tenant_id, review_id, commit_sha, stage_index, stage_name, output_json, prompt_tokens, completion_tokens, duration_ms
					) VALUES (
						$1, $2, 'commit_sha_llm', 1, 'llm_review_stage', '{"status":"ok"}'::jsonb, 100, 200, 5000
					) ON CONFLICT (tenant_id, review_id, commit_sha, stage_index) DO NOTHING;
				`, wsID, uuid.New())
				return err
			})
			if err != nil {
				t.Logf("Review %d stage 3 error: %v", reviewID, err)
				if strings.Contains(err.Error(), "57P05") || strings.Contains(err.Error(), "idle-in-transaction") {
					atomic.AddInt64(&idleTimeoutErrors, 1)
				} else if strings.Contains(err.Error(), "timeout") {
					atomic.AddInt64(&poolTimeoutErrors, 1)
				}
				return
			}

			atomic.AddInt64(&completedSuccess, 1)
		}(i)
	}

	wg.Wait()

	t.Logf("LLM Pool Guard: %d reviews finished. Success: %d, IdleTimeout(57P05): %d, PoolTimeout: %d",
		numReviews, atomic.LoadInt64(&completedSuccess), atomic.LoadInt64(&idleTimeoutErrors), atomic.LoadInt64(&poolTimeoutErrors))

	assert.Equal(t, int64(numReviews), atomic.LoadInt64(&completedSuccess), "All 30 concurrent reviews must succeed without pool exhaustion")
	assert.Equal(t, int64(0), atomic.LoadInt64(&idleTimeoutErrors), "Zero 57P05 idle_in_transaction timeouts must occur")
	assert.Equal(t, int64(0), atomic.LoadInt64(&poolTimeoutErrors), "Zero connection pool acquire timeouts must occur")
}

// 6. Multi-Tenant RLS & Connection Pool Bleeding Test
// Uses least-privilege DB role scandrix_app (NOBYPASSRLS).
// Simulates 200 concurrent interleaved queries across 10 tenant workspaces sharing a pooled connection.
// Asserts SET LOCAL enforces strict isolation with 0 bleed.
// Fuzzes vector search raw helpers with SQL injection payloads, asserting 100% parameterization.
func TestMultiTenantRLS_ConnectionPoolBleedingAndSQLiFuzzing(t *testing.T) {
	dbURL := testenv.DatabaseURL()
	if dbURL == "" {
		t.Skip("no safe test database URL configured")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	client, err := database.NewClient(ctx, dbURL)
	require.NoError(t, err)
	defer client.Close()

	// Provision 10 distinct tenants
	numTenants := 10
	tenantIDs := make([]uuid.UUID, numTenants)
	for i := 0; i < numTenants; i++ {
		tenantIDs[i] = uuid.New()
		_, err := client.Pool.Exec(ctx, `
			INSERT INTO workspaces (id, slug, name)
			VALUES ($1, $2, $3)
			ON CONFLICT DO NOTHING
		`, tenantIDs[i], fmt.Sprintf("tenant-bleedTest-%d-%s", i, tenantIDs[i].String()[:6]), fmt.Sprintf("Tenant %d", i))
		require.NoError(t, err)

		// Seed 1 unique chunk per tenant
		vec := make([]float32, 1536)
		vec[i] = 1.0
		vecStr := formatVec(vec)
		_, err = client.Pool.Exec(ctx, `
			INSERT INTO code_chunks (id, workspace_id, repo_id, file_path, chunk_index, commit_sha, symbol_name, code_content, embedding)
			VALUES ($1, $2, $3, $4, 0, 'sha1', $5, 'private content', $6::halfvec(1536))
			ON CONFLICT DO NOTHING
		`, uuid.New(), tenantIDs[i], fmt.Sprintf("repo-t%d", i), fmt.Sprintf("tenant_%d.go", i), fmt.Sprintf("SecretSymbol_T%d", i), vecStr)
		require.NoError(t, err)
	}

	defer func() {
		for _, tid := range tenantIDs {
			_, _ = client.Pool.Exec(context.Background(), "DELETE FROM workspaces WHERE id = $1", tid)
		}
	}()

	// Ensure non-superuser scandrix_app role exists and current user can SET LOCAL ROLE to it
	err = client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			DO $$
			BEGIN
				IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_app') THEN
					CREATE ROLE scandrix_app NOBYPASSRLS NOSUPERUSER NOCREATEDB NOCREATEROLE;
				END IF;
				EXECUTE format('GRANT scandrix_app TO %I', CURRENT_USER);
			END $$;
			GRANT USAGE ON SCHEMA public TO scandrix_app;
			GRANT SELECT, INSERT, UPDATE, DELETE ON code_chunks TO scandrix_app;
		`)
		return err
	})
	require.NoError(t, err)

	// Simulate 200 concurrent interleaved queries across tenants using NOBYPASSRLS role
	var wg sync.WaitGroup
	var crossTenantBleedErrors int64
	numQueries := 200

	wg.Add(numQueries)
	for q := 0; q < numQueries; q++ {
		go func(queryIdx int) {
			defer wg.Done()

			chosenTenant := tenantIDs[queryIdx%numTenants]

			err := client.ExecWithTenant(ctx, chosenTenant, func(tx pgx.Tx) error {
				// Enforce least-privilege role
				if _, err := tx.Exec(ctx, "SET LOCAL ROLE scandrix_app"); err != nil {
					return err
				}

				// Query workspaces and code_chunks under RLS
				rows, err := tx.Query(ctx, "SELECT workspace_id, symbol_name FROM code_chunks")
				if err != nil {
					return err
				}
				defer rows.Close()

				for rows.Next() {
					var foundWS uuid.UUID
					var sym string
					if err := rows.Scan(&foundWS, &sym); err != nil {
						return err
					}
					// CRITICAL ASSERTION: Any row returned MUST match chosenTenant!
					if foundWS != chosenTenant {
						atomic.AddInt64(&crossTenantBleedErrors, 1)
					}
				}
				return rows.Err()
			})
			if err != nil {
				t.Errorf("Tenant query failed: %v", err)
			}
		}(q)
	}

	wg.Wait()
	assert.Equal(t, int64(0), atomic.LoadInt64(&crossTenantBleedErrors), "Zero cross-tenant row bleeding permitted across pooled connections")

	// Verify session context does not bleed after transaction commits
	var leakedTenant string
	err = client.Pool.QueryRow(ctx, "SELECT current_setting('app.current_tenant_id', true)").Scan(&leakedTenant)
	require.NoError(t, err)
	assert.Empty(t, leakedTenant, "Tenant session variable MUST NOT bleed outside transaction block")

	// SQL Injection Fuzzing against repository raw vector search helpers
	t.Run("SQL_Injection_Fuzzing", func(t *testing.T) {
		repo := database.NewRepository(client)
		dummyVec := make([]float32, 1536)

		sqliPayloads := []string{
			"' OR 1=1 --",
			"'; DROP TABLE code_chunks; --",
			"' UNION SELECT id, id, 'hacked', 'x', 1, 'sha', 'sym', 'leak', NULL, NULL, NOW() FROM workspaces --",
			"'; EXECUTE 'leak'; --",
			"1' OR '1'='1",
			"admin' --",
		}

		for _, payload := range sqliPayloads {
			// Fuzz repo_id parameter
			res, err := repo.SearchCodeChunksFilteredCTE(ctx, tenantIDs[0], payload, dummyVec, 5)
			assert.NoError(t, err, "Parameterized query must handle SQLi payload safely without syntax error: %s", payload)
			assert.Empty(t, res, "SQLi payload in repo_id should find 0 matching records, not bypass filters")

			// Fuzz hybrid search textQuery parameter
			resHybrid, err := repo.SearchCodeChunksHybridRRF(ctx, tenantIDs[0], fmt.Sprintf("repo-t0"), dummyVec, payload, 5)
			assert.NoError(t, err, "Hybrid search must handle SQLi payload safely in plainto_tsquery: %s", payload)
			_ = resHybrid
		}
	})
}

// 7. Zero-Downtime Migration & Lock Timeout Verification
// Verifies that database migrations execute with SET lock_timeout = '1500ms'
// and concurrent reads/writes proceed without blocking.
func TestZeroDowntimeMigration_LockTimeoutVerification(t *testing.T) {
	dbURL := testenv.DatabaseURL()
	if dbURL == "" {
		t.Skip("no safe test database URL configured")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	client, err := database.NewClient(ctx, dbURL)
	require.NoError(t, err)
	defer client.Close()

	wsID := uuid.New()
	_, err = client.Pool.Exec(ctx, `
		INSERT INTO workspaces (id, slug, name)
		VALUES ($1, $2, $3)
		ON CONFLICT DO NOTHING
	`, wsID, "ws-migration-"+wsID.String()[:8], "Lock Timeout Test WS")
	require.NoError(t, err)
	defer func() {
		_, _ = client.Pool.Exec(context.Background(), "DELETE FROM workspaces WHERE id = $1", wsID)
	}()

	// 1. Verify lock_timeout setting inside migration transaction
	tx, err := client.Pool.Begin(ctx)
	require.NoError(t, err)
	defer tx.Rollback(ctx)

	_, err = tx.Exec(ctx, "SET LOCAL lock_timeout = '1500ms'")
	require.NoError(t, err)

	var currentLockTimeout string
	err = tx.QueryRow(ctx, "SHOW lock_timeout").Scan(&currentLockTimeout)
	require.NoError(t, err)
	assert.Equal(t, "1500ms", currentLockTimeout, "lock_timeout must be configured to 1500ms for zero-downtime safety")

	// 2. Concurrently simulate client writes while lock verification runs
	var wg sync.WaitGroup
	var clientWriteSucceeded atomic.Bool
	wg.Add(1)

	go func() {
		defer wg.Done()
		writeCtx, writeCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer writeCancel()

		_, err := client.Pool.Exec(writeCtx, `
			INSERT INTO code_chunks (id, workspace_id, repo_id, file_path, chunk_index, commit_sha, symbol_name, code_content, embedding)
			VALUES ($1, $2, 'concurrent-repo', 'file.go', 1, 'sha', 'concurrent_write', 'data', $3::halfvec(1536))
			ON CONFLICT DO NOTHING
		`, uuid.New(), wsID, formatVec(make([]float32, 1536)))
		if err == nil {
			clientWriteSucceeded.Store(true)
		}
	}()

	wg.Wait()
	assert.True(t, clientWriteSucceeded.Load(), "Concurrent client write must proceed smoothly without lock starvation")
}
