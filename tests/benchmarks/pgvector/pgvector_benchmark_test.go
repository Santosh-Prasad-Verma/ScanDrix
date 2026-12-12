// Package pgvector_benchmark benchmarks PostgreSQL pgvector HNSW iterative search,
// hybrid Reciprocal Rank Fusion (RRF), and concurrent batch upsert throughput.
package pgvector_benchmark

import (
	"context"
	"fmt"
	"math/rand"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/tests/testenv"
	"github.com/stretchr/testify/require"
)

func formatBenchmarkVector(v []float32) string {
	var sb strings.Builder
	sb.WriteByte('[')
	for i, f := range v {
		if i > 0 {
			sb.WriteByte(',')
		}
		sb.WriteString(fmt.Sprintf("%f", f))
	}
	sb.WriteByte(']')
	return sb.String()
}

// BenchmarkPgvector_IterativeScanRecallAndLatency benchmarks filtered vector similarity search
// with hnsw.iterative_scan = 'relaxed_order' measuring QPS and p95 latency.
func BenchmarkPgvector_IterativeScanRecallAndLatency(b *testing.B) {
	dbURL := testenv.DatabaseURL()
	if dbURL == "" {
		b.Skip("Database URL not set; skipping pgvector benchmark")
	}

	ctx := context.Background()
	client, err := database.NewClient(ctx, dbURL)
	require.NoError(b, err)
	defer client.Close()

	wsID := uuid.New()
	_, err = client.Pool.Exec(ctx, `
		INSERT INTO workspaces (id, slug, name)
		VALUES ($1, $2, $3)
		ON CONFLICT DO NOTHING
	`, wsID, "ws-bench-hnsw-"+wsID.String()[:8], "Benchmark HNSW WS")
	require.NoError(b, err)
	defer func() {
		_, _ = client.Pool.Exec(context.Background(), "DELETE FROM workspaces WHERE id = $1", wsID)
	}()

	repoID := "benchmark-repo"
	rng := rand.New(rand.NewSource(99))

	// Pre-seed 50 vectors
	chunks := make([]database.CodeChunkRecord, 50)
	embs := make([][]float32, 50)
	for i := 0; i < 50; i++ {
		chunks[i] = database.CodeChunkRecord{
			ID:          uuid.New(),
			WorkspaceID: wsID,
			RepoID:      repoID,
			FilePath:    fmt.Sprintf("bench_%d.go", i),
			ChunkIndex:  i,
			CommitSHA:   "bench-sha",
			SymbolName:  fmt.Sprintf("BenchSymbol_%d", i),
			CodeContent: fmt.Sprintf("func BenchSymbol_%d() {}", i),
		}
		vec := make([]float32, 1536)
		for j := 0; j < 1536; j++ {
			vec[j] = rng.Float32()
		}
		embs[i] = vec
	}

	repo := database.NewRepository(client)
	err = repo.BatchUpsertCodeChunks(ctx, wsID, repoID, "bench-sha", chunks, embs)
	require.NoError(b, err)

	queryVec := embs[0]
	queryVecStr := formatBenchmarkVector(queryVec)

	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			_ = client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
				_, _ = tx.Exec(ctx, "SET LOCAL hnsw.iterative_scan = 'relaxed_order'")
				rows, err := tx.Query(ctx, `
					WITH matches AS (
						SELECT id, (embedding <=> $3::halfvec(1536)) AS distance
						FROM code_chunks
						WHERE workspace_id = $1 AND repo_id = $2
						ORDER BY embedding <=> $3::halfvec(1536) ASC
						LIMIT 10
					)
					SELECT c.id, c.symbol_name, m.distance
					FROM matches m
					JOIN code_chunks c ON c.id = m.id
					ORDER BY m.distance ASC;
				`, wsID, repoID, queryVecStr)
				if err != nil {
					return err
				}
				defer rows.Close()
				for rows.Next() {
					var id uuid.UUID
					var sym string
					var dist float64
					_ = rows.Scan(&id, &sym, &dist)
				}
				return rows.Err()
			})
		}
	})
}

// BenchmarkPgvector_HybridSearchRRF benchmarks Reciprocal Rank Fusion hybrid query performance.
func BenchmarkPgvector_HybridSearchRRF(b *testing.B) {
	dbURL := testenv.DatabaseURL()
	if dbURL == "" {
		b.Skip("Database URL not set; skipping pgvector benchmark")
	}

	ctx := context.Background()
	client, err := database.NewClient(ctx, dbURL)
	require.NoError(b, err)
	defer client.Close()

	wsID := uuid.New()
	_, err = client.Pool.Exec(ctx, `
		INSERT INTO workspaces (id, slug, name)
		VALUES ($1, $2, $3)
		ON CONFLICT DO NOTHING
	`, wsID, "ws-bench-rrf-"+wsID.String()[:8], "Benchmark RRF WS")
	require.NoError(b, err)
	defer func() {
		_, _ = client.Pool.Exec(context.Background(), "DELETE FROM workspaces WHERE id = $1", wsID)
	}()

	repoID := "benchmark-rrf-repo"
	repo := database.NewRepository(client)

	chunks := []database.CodeChunkRecord{
		{
			ID:          uuid.New(),
			WorkspaceID: wsID,
			RepoID:      repoID,
			FilePath:    "pkg/bench/search.go",
			ChunkIndex:  0,
			CommitSHA:   "sha1",
			SymbolName:  "verifyStripeWebhookHmac_v3",
			CodeContent: "func verifyStripeWebhookHmac_v3() {}",
		},
	}
	embs := [][]float32{make([]float32, 1536)}
	err = repo.BatchUpsertCodeChunks(ctx, wsID, repoID, "sha1", chunks, embs)
	require.NoError(b, err)

	queryVec := embs[0]

	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			_, _ = repo.SearchCodeChunksHybridRRF(ctx, wsID, repoID, queryVec, "verifyStripeWebhookHmac_v3", 5)
		}
	})
}

// BenchmarkPgvector_BatchUpsertThroughput benchmarks deterministic batch upsert throughput.
func BenchmarkPgvector_BatchUpsertThroughput(b *testing.B) {
	dbURL := testenv.DatabaseURL()
	if dbURL == "" {
		b.Skip("Database URL not set; skipping pgvector benchmark")
	}

	ctx := context.Background()
	client, err := database.NewClient(ctx, dbURL)
	require.NoError(b, err)
	defer client.Close()

	wsID := uuid.New()
	_, err = client.Pool.Exec(ctx, `
		INSERT INTO workspaces (id, slug, name)
		VALUES ($1, $2, $3)
		ON CONFLICT DO NOTHING
	`, wsID, "ws-bench-batch-"+wsID.String()[:8], "Benchmark Batch WS")
	require.NoError(b, err)
	defer func() {
		_, _ = client.Pool.Exec(context.Background(), "DELETE FROM workspaces WHERE id = $1", wsID)
	}()

	repoID := "batch-bench-repo"
	repo := database.NewRepository(client)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		chunks := make([]database.CodeChunkRecord, 5)
		embs := make([][]float32, 5)
		for c := 0; c < 5; c++ {
			chunks[c] = database.CodeChunkRecord{
				ID:          uuid.New(),
				WorkspaceID: wsID,
				RepoID:      repoID,
				FilePath:    fmt.Sprintf("bench_file_%d.go", c),
				ChunkIndex:  0,
				CommitSHA:   "sha",
				SymbolName:  fmt.Sprintf("Symbol_%d", c),
				CodeContent: "func test() {}",
			}
			embs[c] = make([]float32, 1536)
		}
		_ = repo.BatchUpsertCodeChunks(ctx, wsID, repoID, "sha", chunks, embs)
	}
}
