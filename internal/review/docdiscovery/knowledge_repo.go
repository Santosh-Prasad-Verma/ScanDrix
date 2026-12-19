package docdiscovery

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/database"
)

const (
	MaxKnowledgeFilesPerRepo = 96
	MaxKnowledgeFileBytes    = 96 * 1024
	MaxKnowledgeChunkBytes   = 24 * 1024
)

// KnowledgeSourceFile represents a documentation file candidate from a connected repository.
type KnowledgeSourceFile struct {
	Path    string
	Content []byte
}

// KnowledgeChunkInput represents a validated chunk ready for persistence in `knowledge_repo_chunks`.
type KnowledgeChunkInput struct {
	FilePath        string
	ChunkIndex      int
	Content         string
	ByteSize        int
	IsPrivateSource bool
	SHA256          string
}

// KnowledgeIngestBatch summarizes validated chunks and skipped files from a knowledge repo ingest pass.
type KnowledgeIngestBatch struct {
	Chunks       []KnowledgeChunkInput
	FilesIndexed int
	TotalBytes   int
	SkippedFiles []string
}

// KnowledgeRepositoryRecord stores metadata for one connected knowledge repository.
type KnowledgeRepositoryRecord struct {
	ID           uuid.UUID
	WorkspaceID  uuid.UUID
	RepoSlug     string
	Provider     string
	Branch       string
	IsPrivate    bool
	Visibility   string
	Status       string
	FilesIndexed int
	TotalBytes   int
	LastSyncedAt *time.Time
}

// KnowledgeChunkQuery constrains retrieval against the SQL visibility firewall.
type KnowledgeChunkQuery struct {
	KnowledgeRepoIDs   []uuid.UUID
	TargetRepoIsPublic bool
	Term               string
	Limit              int
}

// KnowledgeChunkRecord is returned from `knowledge_repo_chunks`.
type KnowledgeChunkRecord struct {
	ID              uuid.UUID
	KnowledgeRepoID uuid.UUID
	FilePath        string
	ChunkIndex      int
	Content         string
	ByteSize        int
	IsPrivateSource bool
	SHA256          string
}

// IsAllowedKnowledgeDocPath returns true only for relative Markdown/MDX paths without traversal segments.
func IsAllowedKnowledgeDocPath(relPath string) bool {
	clean := filepath.ToSlash(strings.TrimSpace(relPath))
	if clean == "" || strings.HasPrefix(clean, "/") || strings.ContainsRune(clean, 0) {
		return false
	}
	for _, seg := range strings.Split(clean, "/") {
		if seg == ".." || seg == "." {
			return false
		}
	}
	ext := strings.ToLower(filepath.Ext(clean))
	return ext == ".md" || ext == ".mdx"
}

// ChunkKnowledgeDocument validates a Markdown/MDX document against the 96 KB ceiling
// and splits it cleanly into <= 24 KB UTF-8 safe chunks.
func ChunkKnowledgeDocument(filePath string, raw []byte, isPrivateSource bool) ([]KnowledgeChunkInput, error) {
	if !IsAllowedKnowledgeDocPath(filePath) {
		return nil, fmt.Errorf("path %q rejected: only .md and .mdx documentation files are permitted", filePath)
	}
	if len(raw) == 0 {
		return nil, nil
	}
	if len(raw) > MaxKnowledgeFileBytes {
		return nil, fmt.Errorf("file %q exceeds %d byte cap (got %d)", filePath, MaxKnowledgeFileBytes, len(raw))
	}
	if !utf8.Valid(raw) {
		return nil, fmt.Errorf("file %q is not valid UTF-8", filePath)
	}

	paragraphs := strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n\n")
	var chunks []KnowledgeChunkInput
	var cur strings.Builder

	flushChunk := func() {
		if cur.Len() == 0 {
			return
		}
		text := strings.TrimSpace(cur.String())
		cur.Reset()
		if text == "" {
			return
		}
		sum := sha256.Sum256([]byte(text))
		chunks = append(chunks, KnowledgeChunkInput{
			FilePath:        filepath.ToSlash(filePath),
			ChunkIndex:      len(chunks),
			Content:         text,
			ByteSize:        len(text),
			IsPrivateSource: isPrivateSource,
			SHA256:          hex.EncodeToString(sum[:]),
		})
	}

	appendPiece := func(piece string) {
		for len(piece) > MaxKnowledgeChunkBytes {
			flushChunk()
			cut := MaxKnowledgeChunkBytes
			for cut > 0 && !utf8.RuneStart(piece[cut]) {
				cut--
			}
			if cut == 0 {
				cut = MaxKnowledgeChunkBytes
			}
			cur.WriteString(piece[:cut])
			flushChunk()
			piece = piece[cut:]
		}
		if cur.Len() > 0 && cur.Len()+2+len(piece) > MaxKnowledgeChunkBytes {
			flushChunk()
		}
		if cur.Len() > 0 {
			cur.WriteString("\n\n")
		}
		cur.WriteString(piece)
	}

	for _, p := range paragraphs {
		trimmed := strings.TrimSpace(p)
		if trimmed == "" {
			continue
		}
		appendPiece(trimmed)
	}
	flushChunk()
	return chunks, nil
}

// IngestKnowledgeFiles filters, caps (96 files / 96 KB file / 24 KB chunk), and prepares a batch for DB upsert.
func IngestKnowledgeFiles(files []KnowledgeSourceFile, isPrivateSource bool) KnowledgeIngestBatch {
	var batch KnowledgeIngestBatch
	for _, f := range files {
		if batch.FilesIndexed >= MaxKnowledgeFilesPerRepo {
			batch.SkippedFiles = append(batch.SkippedFiles, f.Path+":repo_file_cap")
			continue
		}
		if !IsAllowedKnowledgeDocPath(f.Path) {
			batch.SkippedFiles = append(batch.SkippedFiles, f.Path+":unsupported_extension")
			continue
		}
		if len(f.Content) > MaxKnowledgeFileBytes {
			batch.SkippedFiles = append(batch.SkippedFiles, f.Path+":exceeds_96kb")
			continue
		}
		docChunks, err := ChunkKnowledgeDocument(f.Path, f.Content, isPrivateSource)
		if err != nil {
			batch.SkippedFiles = append(batch.SkippedFiles, f.Path+":"+err.Error())
			continue
		}
		if len(docChunks) == 0 {
			continue
		}
		batch.FilesIndexed++
		batch.TotalBytes += len(f.Content)
		batch.Chunks = append(batch.Chunks, docChunks...)
	}
	return batch
}

// PostgresKnowledgeRepoStore persists and queries connected knowledge repositories under FORCE RLS + visibility firewall.
type PostgresKnowledgeRepoStore struct {
	db *database.Client
}

// NewPostgresKnowledgeRepoStore constructs a PostgreSQL-backed store for knowledge repos and chunks.
func NewPostgresKnowledgeRepoStore(db *database.Client) *PostgresKnowledgeRepoStore {
	return &PostgresKnowledgeRepoStore{db: db}
}

// UpsertRepositoryAndChunks replaces indexed chunks for one connected knowledge repo atomically.
func (s *PostgresKnowledgeRepoStore) UpsertRepositoryAndChunks(
	ctx context.Context,
	repo KnowledgeRepositoryRecord,
	batch KnowledgeIngestBatch,
) (uuid.UUID, error) {
	if s == nil || s.db == nil {
		return uuid.Nil, errors.New("knowledge repository database store unavailable")
	}
	if repo.WorkspaceID == uuid.Nil {
		return uuid.Nil, errors.New("workspace_id is required")
	}
	if repo.ID == uuid.Nil {
		repo.ID = uuid.New()
	}
	if repo.Provider == "" {
		repo.Provider = "github"
	}
	if repo.Branch == "" {
		repo.Branch = "main"
	}
	vis := repo.Visibility
	if vis == "" {
		if repo.IsPrivate {
			vis = "private"
		} else {
			vis = "public"
		}
	}

	var storedID uuid.UUID
	err := s.db.ExecWithTenant(ctx, repo.WorkspaceID, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `
			INSERT INTO public.knowledge_repositories (
				id, workspace_id, repo_slug, provider, branch, is_private, visibility, status, files_indexed, total_bytes, last_synced_at, updated_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, 'indexed', $8, $9, now(), now())
			ON CONFLICT (workspace_id, provider, repo_slug) DO UPDATE
			SET branch = EXCLUDED.branch,
			    is_private = EXCLUDED.is_private,
			    visibility = EXCLUDED.visibility,
			    status = 'indexed',
			    files_indexed = EXCLUDED.files_indexed,
			    total_bytes = EXCLUDED.total_bytes,
			    last_synced_at = now(),
			    updated_at = now()
			RETURNING id
		`, repo.ID, repo.WorkspaceID, repo.RepoSlug, repo.Provider, repo.Branch, repo.IsPrivate, vis, batch.FilesIndexed, batch.TotalBytes).Scan(&storedID); err != nil {
			return err
		}

		if _, err := tx.Exec(ctx, `DELETE FROM public.knowledge_repo_chunks WHERE knowledge_repo_id = $1`, storedID); err != nil {
			return err
		}
		for _, ch := range batch.Chunks {
			if _, err := tx.Exec(ctx, `
				INSERT INTO public.knowledge_repo_chunks (
					knowledge_repo_id, workspace_id, file_path, chunk_index, content, byte_size, is_private_source, sha256
				) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
			`, storedID, repo.WorkspaceID, ch.FilePath, ch.ChunkIndex, ch.Content, ch.ByteSize, repo.IsPrivate, ch.SHA256); err != nil {
				return err
			}
		}
		return nil
	})
	return storedID, err
}

// QueryKnowledgeChunks retrieves chunks while enforcing both tenant RLS and the SQL public/private visibility firewall.
func (s *PostgresKnowledgeRepoStore) QueryKnowledgeChunks(
	ctx context.Context,
	workspaceID uuid.UUID,
	query KnowledgeChunkQuery,
) ([]KnowledgeChunkRecord, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("knowledge repository database store unavailable")
	}
	if query.Limit <= 0 || query.Limit > 50 {
		query.Limit = 20
	}
	isPublicStr := "false"
	if query.TargetRepoIsPublic {
		isPublicStr = "true"
	}

	var results []KnowledgeChunkRecord
	err := s.db.ExecWithTenant(ctx, workspaceID, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT set_config('app.target_repo_is_public', $1, true)`, isPublicStr); err != nil {
			return err
		}
		termPattern := "%"
		if trimmed := strings.TrimSpace(query.Term); trimmed != "" {
			termPattern = "%" + trimmed + "%"
		}
		rows, err := tx.Query(ctx, `
			SELECT c.id, c.knowledge_repo_id, c.file_path, c.chunk_index, c.content, c.byte_size, c.is_private_source, c.sha256
			FROM public.knowledge_repo_chunks c
			WHERE c.workspace_id = $1
			  AND ($2 = false OR c.is_private_source = false)
			  AND ($3 = '%' OR c.content ILIKE $3 OR c.file_path ILIKE $3)
			ORDER BY c.created_at DESC, c.chunk_index ASC
			LIMIT $4
		`, workspaceID, query.TargetRepoIsPublic, termPattern, query.Limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var rec KnowledgeChunkRecord
			if scanErr := rows.Scan(&rec.ID, &rec.KnowledgeRepoID, &rec.FilePath, &rec.ChunkIndex, &rec.Content, &rec.ByteSize, &rec.IsPrivateSource, &rec.SHA256); scanErr != nil {
				return scanErr
			}
			results = append(results, rec)
		}
		return rows.Err()
	})
	return results, err
}
