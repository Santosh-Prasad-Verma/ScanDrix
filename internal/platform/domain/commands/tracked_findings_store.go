package commands

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/database"
)

const skipPostMergeFingerprint = "__control:skip_post_merge_actions"

// TrackedFindingRecord represents one PR finding tracked/resolved via `@scandrix track` and `@scandrix fixed`.
type TrackedFindingRecord struct {
	ID                 uuid.UUID      `json:"id"`
	WorkspaceID        uuid.UUID      `json:"workspaceId"`
	RepoNamespace      string         `json:"repoNamespace"`
	PullNumber         int            `json:"pullNumber"`
	FindingFingerprint string         `json:"findingFingerprint"`
	FindingID          string         `json:"findingId,omitempty"`
	FilePath           string         `json:"filePath,omitempty"`
	LineNumber         int            `json:"lineNumber,omitempty"`
	Title              string         `json:"title,omitempty"`
	Status             string         `json:"status"` // "tracked" | "fixed" | "wont_fix"
	TrackedBy          string         `json:"trackedBy,omitempty"`
	ResolvedBy         string         `json:"resolvedBy,omitempty"`
	CommentID          int64          `json:"commentId,omitempty"`
	Metadata           map[string]any `json:"metadata,omitempty"`
	CreatedAt          time.Time      `json:"createdAt"`
	UpdatedAt          time.Time      `json:"updatedAt"`
	ResolvedAt         *time.Time     `json:"resolvedAt,omitempty"`
}

// TrackedFindingsStore manages persistent PR finding tracking and PR post-merge control state.
type TrackedFindingsStore interface {
	UpsertTracked(ctx context.Context, rec TrackedFindingRecord) (*TrackedFindingRecord, error)
	MarkFixed(ctx context.Context, wsID uuid.UUID, repoNS string, prNumber int, findingKey, actor string) (*TrackedFindingRecord, error)
	ListTracked(ctx context.Context, wsID uuid.UUID, repoNS string, prNumber int) ([]TrackedFindingRecord, error)
	SetSkipPostMerge(ctx context.Context, wsID uuid.UUID, repoNS string, prNumber int, actor string) error
	ShouldSkipPostMerge(ctx context.Context, wsID uuid.UUID, repoNS string, prNumber int) (bool, error)
}

// PostgresTrackedFindingsStore persists `tracked_findings` inside PostgreSQL `ExecWithTenant`.
type PostgresTrackedFindingsStore struct {
	client *database.Client
}

// NewPostgresTrackedFindingsStore builds a Postgres-backed TrackedFindingsStore.
func NewPostgresTrackedFindingsStore(client *database.Client) *PostgresTrackedFindingsStore {
	if client == nil || client.Pool == nil {
		return nil
	}
	return &PostgresTrackedFindingsStore{client: client}
}

func (s *PostgresTrackedFindingsStore) UpsertTracked(ctx context.Context, rec TrackedFindingRecord) (*TrackedFindingRecord, error) {
	if s == nil || s.client == nil || s.client.Pool == nil {
		return &rec, nil
	}
	if rec.WorkspaceID == uuid.Nil {
		return nil, ErrPreferencesTenantRequired
	}
	if rec.Status == "" {
		rec.Status = "tracked"
	}
	if rec.Metadata == nil {
		rec.Metadata = map[string]any{}
	}
	metaRaw, _ := json.Marshal(rec.Metadata)
	var out TrackedFindingRecord
	err := s.client.ExecWithTenant(ctx, rec.WorkspaceID, func(tx pgx.Tx) error {
		var rawMeta []byte
		return tx.QueryRow(ctx, `
			INSERT INTO public.tracked_findings (
				workspace_id, repo_namespace, pull_number, finding_fingerprint, finding_id,
				file_path, line_number, title, status, tracked_by, resolved_by, comment_id, metadata_json, updated_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13::jsonb, now())
			ON CONFLICT (workspace_id, repo_namespace, pull_number, finding_fingerprint) DO UPDATE SET
				finding_id = CASE WHEN EXCLUDED.finding_id <> '' THEN EXCLUDED.finding_id ELSE public.tracked_findings.finding_id END,
				file_path = CASE WHEN EXCLUDED.file_path <> '' THEN EXCLUDED.file_path ELSE public.tracked_findings.file_path END,
				line_number = CASE WHEN EXCLUDED.line_number > 0 THEN EXCLUDED.line_number ELSE public.tracked_findings.line_number END,
				title = CASE WHEN EXCLUDED.title <> '' THEN EXCLUDED.title ELSE public.tracked_findings.title END,
				status = EXCLUDED.status,
				tracked_by = CASE WHEN EXCLUDED.tracked_by <> '' THEN EXCLUDED.tracked_by ELSE public.tracked_findings.tracked_by END,
				metadata_json = EXCLUDED.metadata_json,
				updated_at = now()
			RETURNING id, workspace_id, repo_namespace, pull_number, finding_fingerprint, finding_id,
			          file_path, line_number, title, status, tracked_by, resolved_by, comment_id, metadata_json,
			          created_at, updated_at, resolved_at
		`, rec.WorkspaceID, strings.TrimSpace(rec.RepoNamespace), rec.PullNumber, strings.TrimSpace(rec.FindingFingerprint),
			strings.TrimSpace(rec.FindingID), strings.TrimSpace(rec.FilePath), rec.LineNumber,
			strings.TrimSpace(rec.Title), rec.Status, strings.TrimSpace(rec.TrackedBy), strings.TrimSpace(rec.ResolvedBy),
			rec.CommentID, string(metaRaw),
		).Scan(
			&out.ID, &out.WorkspaceID, &out.RepoNamespace, &out.PullNumber, &out.FindingFingerprint,
			&out.FindingID, &out.FilePath, &out.LineNumber, &out.Title, &out.Status,
			&out.TrackedBy, &out.ResolvedBy, &out.CommentID, &rawMeta,
			&out.CreatedAt, &out.UpdatedAt, &out.ResolvedAt,
		)
	})
	if err != nil {
		return nil, err
	}
	out.Metadata = rec.Metadata
	return &out, nil
}

func (s *PostgresTrackedFindingsStore) MarkFixed(ctx context.Context, wsID uuid.UUID, repoNS string, prNumber int, findingKey, actor string) (*TrackedFindingRecord, error) {
	if s == nil || s.client == nil || s.client.Pool == nil {
		return nil, nil
	}
	if wsID == uuid.Nil {
		return nil, ErrPreferencesTenantRequired
	}
	key := strings.TrimSpace(findingKey)
	if key == "" {
		return nil, errors.New("finding key or id is required")
	}
	var out TrackedFindingRecord
	err := s.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		var rawMeta []byte
		err := tx.QueryRow(ctx, `
			INSERT INTO public.tracked_findings (
				workspace_id, repo_namespace, pull_number, finding_fingerprint, finding_id,
				status, resolved_by, resolved_at, updated_at
			) VALUES ($1, $2, $3, $4, $4, 'fixed', $5, now(), now())
			ON CONFLICT (workspace_id, repo_namespace, pull_number, finding_fingerprint) DO UPDATE SET
				status = 'fixed',
				resolved_by = EXCLUDED.resolved_by,
				resolved_at = now(),
				updated_at = now()
			RETURNING id, workspace_id, repo_namespace, pull_number, finding_fingerprint, finding_id,
			          file_path, line_number, title, status, tracked_by, resolved_by, comment_id, metadata_json,
			          created_at, updated_at, resolved_at
		`, wsID, strings.TrimSpace(repoNS), prNumber, key, strings.TrimSpace(actor)).Scan(
			&out.ID, &out.WorkspaceID, &out.RepoNamespace, &out.PullNumber, &out.FindingFingerprint,
			&out.FindingID, &out.FilePath, &out.LineNumber, &out.Title, &out.Status,
			&out.TrackedBy, &out.ResolvedBy, &out.CommentID, &rawMeta,
			&out.CreatedAt, &out.UpdatedAt, &out.ResolvedAt,
		)
		if err != nil {
			return err
		}
		out.Metadata = map[string]any{}
		_ = json.Unmarshal(rawMeta, &out.Metadata)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

func (s *PostgresTrackedFindingsStore) ListTracked(ctx context.Context, wsID uuid.UUID, repoNS string, prNumber int) ([]TrackedFindingRecord, error) {
	if s == nil || s.client == nil || s.client.Pool == nil {
		return nil, nil
	}
	if wsID == uuid.Nil {
		return nil, ErrPreferencesTenantRequired
	}
	var out []TrackedFindingRecord
	err := s.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		rows, qErr := tx.Query(ctx, `
			SELECT id, workspace_id, repo_namespace, pull_number, finding_fingerprint, finding_id,
			       file_path, line_number, title, status, tracked_by, resolved_by, comment_id, metadata_json,
			       created_at, updated_at, resolved_at
			FROM public.tracked_findings
			WHERE workspace_id = $1 AND repo_namespace = $2 AND pull_number = $3
			  AND finding_fingerprint <> $4
			ORDER BY updated_at DESC
			LIMIT 200
		`, wsID, strings.TrimSpace(repoNS), prNumber, skipPostMergeFingerprint)
		if qErr != nil {
			return qErr
		}
		defer rows.Close()
		for rows.Next() {
			var r TrackedFindingRecord
			var rawMeta []byte
			if scanErr := rows.Scan(
				&r.ID, &r.WorkspaceID, &r.RepoNamespace, &r.PullNumber, &r.FindingFingerprint,
				&r.FindingID, &r.FilePath, &r.LineNumber, &r.Title, &r.Status,
				&r.TrackedBy, &r.ResolvedBy, &r.CommentID, &rawMeta,
				&r.CreatedAt, &r.UpdatedAt, &r.ResolvedAt,
			); scanErr != nil {
				return scanErr
			}
			r.Metadata = map[string]any{}
			_ = json.Unmarshal(rawMeta, &r.Metadata)
			out = append(out, r)
		}
		return rows.Err()
	})
	return out, err
}

func (s *PostgresTrackedFindingsStore) SetSkipPostMerge(ctx context.Context, wsID uuid.UUID, repoNS string, prNumber int, actor string) error {
	_, err := s.UpsertTracked(ctx, TrackedFindingRecord{
		WorkspaceID:        wsID,
		RepoNamespace:      repoNS,
		PullNumber:         prNumber,
		FindingFingerprint: skipPostMergeFingerprint,
		Title:              "Skip post-merge actions",
		Status:             "tracked",
		TrackedBy:          actor,
		Metadata:           map[string]any{"skip_post_merge_actions": true},
	})
	return err
}

func (s *PostgresTrackedFindingsStore) ShouldSkipPostMerge(ctx context.Context, wsID uuid.UUID, repoNS string, prNumber int) (bool, error) {
	if s == nil || s.client == nil || s.client.Pool == nil || wsID == uuid.Nil {
		return false, nil
	}
	var skip bool
	err := s.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		var status string
		err := tx.QueryRow(ctx, `
			SELECT status FROM public.tracked_findings
			WHERE workspace_id = $1 AND repo_namespace = $2 AND pull_number = $3 AND finding_fingerprint = $4
		`, wsID, strings.TrimSpace(repoNS), prNumber, skipPostMergeFingerprint).Scan(&status)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		skip = status == "tracked"
		return nil
	})
	return skip, err
}

// MemTrackedFindingsStore provides an in-memory TrackedFindingsStore for isolated tests.
type MemTrackedFindingsStore struct {
	mu    sync.RWMutex
	items map[string]TrackedFindingRecord
}

// NewMemTrackedFindingsStore builds an empty in-memory TrackedFindingsStore.
func NewMemTrackedFindingsStore() *MemTrackedFindingsStore {
	return &MemTrackedFindingsStore{items: make(map[string]TrackedFindingRecord)}
}

func (m *MemTrackedFindingsStore) UpsertTracked(_ context.Context, rec TrackedFindingRecord) (*TrackedFindingRecord, error) {
	if rec.WorkspaceID == uuid.Nil {
		return nil, ErrPreferencesTenantRequired
	}
	now := time.Now().UTC()
	m.mu.Lock()
	defer m.mu.Unlock()
	k := rec.WorkspaceID.String() + "|" + strings.TrimSpace(rec.RepoNamespace) + "|" + strconv.Itoa(rec.PullNumber) + "|" + strings.TrimSpace(rec.FindingFingerprint)
	existing, ok := m.items[k]
	if ok {
		rec.ID = existing.ID
		rec.CreatedAt = existing.CreatedAt
	} else {
		rec.ID = uuid.New()
		rec.CreatedAt = now
	}
	if rec.Status == "" {
		rec.Status = "tracked"
	}
	rec.UpdatedAt = now
	m.items[k] = rec
	cp := rec
	return &cp, nil
}

func (m *MemTrackedFindingsStore) MarkFixed(_ context.Context, wsID uuid.UUID, repoNS string, prNumber int, findingKey, actor string) (*TrackedFindingRecord, error) {
	if wsID == uuid.Nil {
		return nil, ErrPreferencesTenantRequired
	}
	now := time.Now().UTC()
	m.mu.Lock()
	defer m.mu.Unlock()
	k := wsID.String() + "|" + strings.TrimSpace(repoNS) + "|" + strconv.Itoa(prNumber) + "|" + strings.TrimSpace(findingKey)
	rec, ok := m.items[k]
	if !ok {
		rec = TrackedFindingRecord{
			ID:                 uuid.New(),
			WorkspaceID:        wsID,
			RepoNamespace:      strings.TrimSpace(repoNS),
			PullNumber:         prNumber,
			FindingFingerprint: strings.TrimSpace(findingKey),
			FindingID:          strings.TrimSpace(findingKey),
			CreatedAt:          now,
		}
	}
	rec.Status = "fixed"
	rec.ResolvedBy = strings.TrimSpace(actor)
	rec.ResolvedAt = &now
	rec.UpdatedAt = now
	m.items[k] = rec
	cp := rec
	return &cp, nil
}

func (m *MemTrackedFindingsStore) ListTracked(_ context.Context, wsID uuid.UUID, repoNS string, prNumber int) ([]TrackedFindingRecord, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	prefix := wsID.String() + "|" + strings.TrimSpace(repoNS) + "|" + strconv.Itoa(prNumber) + "|"
	var out []TrackedFindingRecord
	for k, v := range m.items {
		if strings.HasPrefix(k, prefix) && v.FindingFingerprint != skipPostMergeFingerprint {
			out = append(out, v)
		}
	}
	return out, nil
}

func (m *MemTrackedFindingsStore) SetSkipPostMerge(ctx context.Context, wsID uuid.UUID, repoNS string, prNumber int, actor string) error {
	_, err := m.UpsertTracked(ctx, TrackedFindingRecord{
		WorkspaceID:        wsID,
		RepoNamespace:      repoNS,
		PullNumber:         prNumber,
		FindingFingerprint: skipPostMergeFingerprint,
		Title:              "Skip post-merge actions",
		Status:             "tracked",
		TrackedBy:          actor,
		Metadata:           map[string]any{"skip_post_merge_actions": true},
	})
	return err
}

func (m *MemTrackedFindingsStore) ShouldSkipPostMerge(_ context.Context, wsID uuid.UUID, repoNS string, prNumber int) (bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	k := wsID.String() + "|" + strings.TrimSpace(repoNS) + "|" + strconv.Itoa(prNumber) + "|" + skipPostMergeFingerprint
	v, ok := m.items[k]
	return ok && v.Status == "tracked", nil
}
