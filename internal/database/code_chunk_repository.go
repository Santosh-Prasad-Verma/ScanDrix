// Package database provides PostgreSQL pgvector and code chunk search repositories.
package database

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// CodeChunkRecord models an indexed source code hunk or AST definition in pgvector storage.
type CodeChunkRecord struct {
	ID          uuid.UUID `json:"id"`
	WorkspaceID uuid.UUID `json:"workspace_id"`
	RepoID      string    `json:"repo_id"`
	FilePath    string    `json:"file_path"`
	ChunkIndex  int       `json:"chunk_index"`
	CommitSHA   string    `json:"commit_sha"`
	SymbolName  string    `json:"symbol_name"`
	CodeContent string    `json:"code_content"`
	Similarity  float64   `json:"similarity,omitempty"`
	RRFScore    float64   `json:"rrf_score,omitempty"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// BatchUpsertCodeChunks deterministically sorts incoming chunks by unique constraint key
// (FilePath, ChunkIndex) before issuing the batch upsert to eliminate PostgreSQL deadlock errors (40P01).
func (r *Repository) BatchUpsertCodeChunks(ctx context.Context, wsID uuid.UUID, repoID, commitSHA string, chunks []CodeChunkRecord, embeddings [][]float32) error {
	if len(chunks) == 0 {
		return nil
	}
	if len(chunks) != len(embeddings) {
		return fmt.Errorf("chunks count (%d) does not match embeddings count (%d)", len(chunks), len(embeddings))
	}

	type chunkWithEmbedding struct {
		chunk CodeChunkRecord
		emb   []float32
	}

	items := make([]chunkWithEmbedding, len(chunks))
	for i := range chunks {
		items[i] = chunkWithEmbedding{
			chunk: chunks[i],
			emb:   embeddings[i],
		}
	}

	// Deterministic sorting by unique key: (FilePath, ChunkIndex)
	sort.Slice(items, func(i, j int) bool {
		if items[i].chunk.FilePath != items[j].chunk.FilePath {
			return items[i].chunk.FilePath < items[j].chunk.FilePath
		}
		return items[i].chunk.ChunkIndex < items[j].chunk.ChunkIndex
	})

	return r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		b := &pgx.Batch{}

		query := `
			INSERT INTO code_chunks (
				id, workspace_id, repo_id, file_path, chunk_index,
				commit_sha, symbol_name, code_content, embedding, updated_at
			) VALUES (
				$1, $2, $3, $4, $5, $6, $7, $8, $9::halfvec(1536), NOW()
			)
			ON CONFLICT (workspace_id, repo_id, file_path, chunk_index)
			DO UPDATE SET
				commit_sha = EXCLUDED.commit_sha,
				symbol_name = EXCLUDED.symbol_name,
				code_content = EXCLUDED.code_content,
				embedding = EXCLUDED.embedding,
				updated_at = NOW();
		`

		for _, item := range items {
			c := item.chunk
			if c.ID == uuid.Nil {
				c.ID = uuid.New()
			}
			vecStr := formatVector(item.emb)
			b.Queue(query, c.ID, wsID, repoID, c.FilePath, c.ChunkIndex, commitSHA, c.SymbolName, c.CodeContent, vecStr)
		}

		br := tx.SendBatch(ctx, b)
		defer br.Close()

		for i := 0; i < len(items); i++ {
			if _, err := br.Exec(); err != nil {
				return fmt.Errorf("failed executing batch upsert at item %d: %w", i, err)
			}
		}
		return nil
	})
}

// SearchCodeChunksFilteredCTE executes filtered vector similarity search using a two-stage CTE.
// It searches index-only columns in stage 1, and joins back to fetch heavy TOAST code_content ONLY
// for the final LIMIT K rows, eliminating TOAST decompression bloat.
func (r *Repository) SearchCodeChunksFilteredCTE(ctx context.Context, wsID uuid.UUID, repoID string, queryEmbedding []float32, limit int) ([]CodeChunkRecord, error) {
	if limit <= 0 {
		limit = 10
	}
	vecStr := formatVector(queryEmbedding)

	query := `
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
		ORDER BY m.distance ASC;
	`

	var results []CodeChunkRecord
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		// Ensure relaxed iterative scan is active when pgvector >= 0.8 is installed without risking 25P02
		EnableHNSWIterativeScanTx(ctx, r.client.Pool, tx)

		rows, err := tx.Query(ctx, query, wsID, repoID, vecStr, limit)
		if err != nil {
			return err
		}
		defer rows.Close()

		for rows.Next() {
			var c CodeChunkRecord
			var dist float64
			if err := rows.Scan(
				&c.ID, &c.WorkspaceID, &c.RepoID, &c.FilePath, &c.ChunkIndex,
				&c.CommitSHA, &c.SymbolName, &c.CodeContent, &dist, &c.UpdatedAt,
			); err != nil {
				return err
			}
			c.Similarity = 1.0 - dist
			results = append(results, c)
		}
		return rows.Err()
	})

	if err != nil {
		return nil, fmt.Errorf("SearchCodeChunksFilteredCTE failed: %w", err)
	}
	return results, nil
}

// SearchCodeChunksHybridRRF executes hybrid search combining pgvector cosine distance (<=>)
// and PostgreSQL full-text search (tsvector) using Reciprocal Rank Fusion (RRF).
func (r *Repository) SearchCodeChunksHybridRRF(ctx context.Context, wsID uuid.UUID, repoID string, queryEmbedding []float32, textQuery string, limit int) ([]CodeChunkRecord, error) {
	if limit <= 0 {
		limit = 10
	}
	vecStr := formatVector(queryEmbedding)
	sanitizedQuery := strings.ReplaceAll(textQuery, "'", "")

	query := `
		WITH top_vec AS (
			SELECT id
			FROM code_chunks
			WHERE workspace_id = $1 AND repo_id = $2 AND embedding IS NOT NULL
			ORDER BY embedding <=> $3::halfvec(1536) ASC
			LIMIT 30
		),
		vector_candidates AS (
			SELECT id, ROW_NUMBER() OVER () AS v_rank
			FROM top_vec
		),
		top_text AS (
			SELECT id, ts_rank_cd(tsv, plainto_tsquery('english', $4)) AS t_score
			FROM code_chunks
			WHERE workspace_id = $1 AND repo_id = $2 AND tsv @@ plainto_tsquery('english', $4)
			ORDER BY t_score DESC
			LIMIT 30
		),
		text_candidates AS (
			SELECT id, ROW_NUMBER() OVER () AS t_rank
			FROM top_text
		),
		rrf_scores AS (
			SELECT COALESCE(v.id, t.id) AS id,
			       COALESCE(1.0 / (60 + v.v_rank), 0.0) + COALESCE(1.0 / (60 + t.t_rank), 0.0) AS score
			FROM vector_candidates v
			FULL OUTER JOIN text_candidates t ON v.id = t.id
		)
		SELECT c.id, c.workspace_id, c.repo_id, c.file_path, c.chunk_index,
		       c.commit_sha, c.symbol_name, c.code_content, r.score, c.updated_at
		FROM rrf_scores r
		JOIN code_chunks c ON c.id = r.id
		ORDER BY r.score DESC
		LIMIT $5;
	`

	var results []CodeChunkRecord
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		EnableHNSWIterativeScanTx(ctx, r.client.Pool, tx)

		rows, err := tx.Query(ctx, query, wsID, repoID, vecStr, sanitizedQuery, limit)
		if err != nil {
			return err
		}
		defer rows.Close()

		for rows.Next() {
			var c CodeChunkRecord
			var rrfScore float64
			if err := rows.Scan(
				&c.ID, &c.WorkspaceID, &c.RepoID, &c.FilePath, &c.ChunkIndex,
				&c.CommitSHA, &c.SymbolName, &c.CodeContent, &rrfScore, &c.UpdatedAt,
			); err != nil {
				return err
			}
			c.RRFScore = rrfScore
			results = append(results, c)
		}
		return rows.Err()
	})

	if err != nil {
		return nil, fmt.Errorf("SearchCodeChunksHybridRRF failed: %w", err)
	}
	return results, nil
}
