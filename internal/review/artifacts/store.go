package artifacts

import (
	"context"
	"errors"
	"strings"
	"sync"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/database"
)

// ArtifactStore abstracts durable storage of PR review artifacts under tenant RLS.
type ArtifactStore interface {
	SaveArtifact(ctx context.Context, a ReviewArtifact) (*ReviewArtifact, error)
	ListArtifacts(ctx context.Context, wsID uuid.UUID, repoID string, pullNumber int) ([]ReviewArtifact, error)
}

// PgArtifactStore persists review_artifacts under PostgreSQL RLS.
type PgArtifactStore struct {
	client *database.Client
}

func NewPgArtifactStore(client *database.Client) *PgArtifactStore {
	if client == nil || client.Pool == nil {
		return nil
	}
	return &PgArtifactStore{client: client}
}

func (s *PgArtifactStore) SaveArtifact(ctx context.Context, a ReviewArtifact) (*ReviewArtifact, error) {
	if s == nil || s.client == nil || s.client.Pool == nil {
		return &a, nil
	}
	if a.WorkspaceID == uuid.Nil {
		return nil, errors.New("workspace_id is required to save review artifact")
	}
	if a.ID == uuid.Nil {
		a.ID = uuid.New()
	}
	var saved ReviewArtifact
	err := s.client.ExecWithTenant(ctx, a.WorkspaceID, func(tx pgx.Tx) error {
		var kindStr string
		scanErr := tx.QueryRow(ctx, `
			INSERT INTO public.review_artifacts (
				id, workspace_id, repository_id, pull_number, head_sha,
				artifact_kind, target_path, content, sandbox_verified, created_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, now())
			RETURNING id, workspace_id, repository_id, pull_number, head_sha,
			          artifact_kind, target_path, content, sandbox_verified, created_at
		`, a.ID, a.WorkspaceID, strings.TrimSpace(a.RepositoryID), a.PullNumber, strings.TrimSpace(a.HeadSHA),
			string(a.Kind), strings.TrimSpace(a.TargetPath), a.Content, a.SandboxVerified).Scan(
			&saved.ID, &saved.WorkspaceID, &saved.RepositoryID, &saved.PullNumber, &saved.HeadSHA,
			&kindStr, &saved.TargetPath, &saved.Content, &saved.SandboxVerified, &saved.CreatedAt,
		)
		if scanErr != nil {
			return scanErr
		}
		saved.Kind = ArtifactKind(kindStr)
		return nil
	})
	return &saved, err
}

func (s *PgArtifactStore) ListArtifacts(ctx context.Context, wsID uuid.UUID, repoID string, pullNumber int) ([]ReviewArtifact, error) {
	if s == nil || s.client == nil || s.client.Pool == nil {
		return nil, nil
	}
	if wsID == uuid.Nil {
		return nil, errors.New("workspace_id is required to list review artifacts")
	}
	var out []ReviewArtifact
	err := s.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id, workspace_id, repository_id, pull_number, head_sha,
			       artifact_kind, target_path, content, sandbox_verified, created_at
			FROM public.review_artifacts
			WHERE workspace_id = $1 AND repository_id = $2 AND pull_number = $3
			ORDER BY created_at DESC
			LIMIT 50
		`, wsID, strings.TrimSpace(repoID), pullNumber)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var (
				r       ReviewArtifact
				kindStr string
			)
			if scanErr := rows.Scan(&r.ID, &r.WorkspaceID, &r.RepositoryID, &r.PullNumber, &r.HeadSHA,
				&kindStr, &r.TargetPath, &r.Content, &r.SandboxVerified, &r.CreatedAt); scanErr != nil {
				return scanErr
			}
			r.Kind = ArtifactKind(kindStr)
			out = append(out, r)
		}
		return rows.Err()
	})
	return out, err
}

// MemArtifactStore provides thread-safe in-memory storage for unit tests.
type MemArtifactStore struct {
	mu    sync.RWMutex
	items []ReviewArtifact
}

func NewMemArtifactStore() *MemArtifactStore {
	return &MemArtifactStore{}
}

func (m *MemArtifactStore) SaveArtifact(_ context.Context, a ReviewArtifact) (*ReviewArtifact, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if a.ID == uuid.Nil {
		a.ID = uuid.New()
	}
	m.items = append(m.items, a)
	cp := a
	return &cp, nil
}

func (m *MemArtifactStore) ListArtifacts(_ context.Context, wsID uuid.UUID, repoID string, pullNumber int) ([]ReviewArtifact, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []ReviewArtifact
	for i := len(m.items) - 1; i >= 0; i-- {
		a := m.items[i]
		if a.WorkspaceID == wsID && a.RepositoryID == strings.TrimSpace(repoID) && a.PullNumber == pullNumber {
			out = append(out, a)
		}
	}
	return out, nil
}
