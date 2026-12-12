package commands

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/rules/drixy/domain/utils"
)

// ErrPreferencesTenantRequired indicates missing workspace context on a tenant-scoped preference query.
var ErrPreferencesTenantRequired = errors.New("workspace_id is required for pr review preferences")

// PRReviewPreferences captures persisted mute/pause filters and sticky summary state for one PR.
type PRReviewPreferences struct {
	ID                     uuid.UUID  `json:"id"`
	WorkspaceID            uuid.UUID  `json:"workspaceId"`
	RepositoryID           string     `json:"repositoryId"`
	PullNumber             int        `json:"pullNumber"`
	PausedAll              bool       `json:"pausedAll"`
	PausedPaths            []string   `json:"pausedPaths"`
	PausedUntil            *time.Time `json:"pausedUntil,omitempty"`
	StickySummaryCommentID string     `json:"stickySummaryCommentId,omitempty"`
	UpdatedBy              string     `json:"updatedBy,omitempty"`
	UpdatedAt              time.Time  `json:"updatedAt"`
}

// ConversationLearningRecord represents a durable rule/learning captured from PR conversation comments.
type ConversationLearningRecord struct {
	ID           uuid.UUID  `json:"id"`
	WorkspaceID  uuid.UUID  `json:"workspaceId"`
	RepositoryID string     `json:"repositoryId"`
	PullNumber   int        `json:"pullNumber"`
	CommentID    string     `json:"commentId"`
	LearningKind string     `json:"learningKind"` // "remember" | "dismissal" | "feedback"
	RuleText     string     `json:"ruleText"`
	Actor        string     `json:"actor"`
	RuleID       *uuid.UUID `json:"ruleId,omitempty"`
	PromotedAt   *time.Time `json:"promotedAt,omitempty"`
	CreatedAt    time.Time  `json:"createdAt"`
}

// PreferencesStore abstracts durable per-PR review pause preferences and conversation learnings.
type PreferencesStore interface {
	GetPreferences(ctx context.Context, wsID uuid.UUID, repoID string, prNum int) (*PRReviewPreferences, error)
	SetPaused(ctx context.Context, wsID uuid.UUID, repoID string, prNum int, paths []string, until *time.Time, actor string) (*PRReviewPreferences, error)
	Resume(ctx context.Context, wsID uuid.UUID, repoID string, prNum int, paths []string, actor string) (*PRReviewPreferences, error)
	RecordStickyComment(ctx context.Context, wsID uuid.UUID, repoID string, prNum int, commentID string) error
	RecordLearning(ctx context.Context, rec ConversationLearningRecord) (*ConversationLearningRecord, error)
	ListLearnings(ctx context.Context, wsID uuid.UUID, repoID string, limit int) ([]ConversationLearningRecord, error)
	DeleteLearning(ctx context.Context, wsID, learningID uuid.UUID) error
	ListWorkspacePreferences(ctx context.Context, wsID uuid.UUID, repoID string, limit int) ([]PRReviewPreferences, error)
}

// IsPathPaused reports whether reviews/findings should be muted for filePath under prefs at now.
// When filePath is empty, it reports whether whole-PR reviews are paused.
func IsPathPaused(prefs *PRReviewPreferences, filePath string, now time.Time) bool {
	if prefs == nil {
		return false
	}
	if prefs.PausedUntil != nil && !now.Before(*prefs.PausedUntil) {
		return false
	}
	if prefs.PausedAll {
		return true
	}
	if strings.TrimSpace(filePath) == "" {
		return false
	}
	cleanFile := strings.TrimPrefix(strings.TrimSpace(filePath), "./")
	cleanFile = strings.TrimPrefix(cleanFile, "/")
	for _, pat := range prefs.PausedPaths {
		p := strings.TrimSpace(pat)
		if p == "" {
			continue
		}
		if p == "*" || p == "**" {
			return true
		}
		if utils.MatchDoublestarGlob(p, cleanFile) {
			return true
		}
	}
	return false
}

// PgPreferencesStore stores PR preferences and conversation learnings under PostgreSQL RLS.
type PgPreferencesStore struct {
	client *database.Client
}

// NewPgPreferencesStore constructs a Postgres-backed PreferencesStore.
func NewPgPreferencesStore(client *database.Client) *PgPreferencesStore {
	if client == nil || client.Pool == nil {
		return nil
	}
	return &PgPreferencesStore{client: client}
}

func (s *PgPreferencesStore) GetPreferences(ctx context.Context, wsID uuid.UUID, repoID string, prNum int) (*PRReviewPreferences, error) {
	if s == nil || s.client == nil || s.client.Pool == nil {
		return nil, nil
	}
	if wsID == uuid.Nil {
		return nil, ErrPreferencesTenantRequired
	}
	cleanRepo := strings.TrimSpace(repoID)
	var out *PRReviewPreferences
	err := s.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		var (
			rec        PRReviewPreferences
			pathsBytes []byte
		)
		rowErr := tx.QueryRow(ctx, `
			SELECT id, workspace_id, repository_id, pull_number, paused_all, paused_paths,
			       paused_until, sticky_summary_comment_id, updated_by, updated_at
			FROM public.pr_review_preferences
			WHERE workspace_id = $1 AND repository_id = $2 AND pull_number = $3
		`, wsID, cleanRepo, prNum).Scan(
			&rec.ID, &rec.WorkspaceID, &rec.RepositoryID, &rec.PullNumber, &rec.PausedAll, &pathsBytes,
			&rec.PausedUntil, &rec.StickySummaryCommentID, &rec.UpdatedBy, &rec.UpdatedAt,
		)
		if rowErr != nil {
			if errors.Is(rowErr, pgx.ErrNoRows) {
				return nil
			}
			return rowErr
		}
		if len(pathsBytes) > 0 {
			_ = json.Unmarshal(pathsBytes, &rec.PausedPaths)
		}
		// Automatically treat expired pause windows as cleared.
		if rec.PausedUntil != nil && !time.Now().UTC().Before(*rec.PausedUntil) {
			rec.PausedAll = false
			rec.PausedPaths = nil
			rec.PausedUntil = nil
		}
		out = &rec
		return nil
	})
	return out, err
}

func (s *PgPreferencesStore) SetPaused(ctx context.Context, wsID uuid.UUID, repoID string, prNum int, paths []string, until *time.Time, actor string) (*PRReviewPreferences, error) {
	if s == nil || s.client == nil || s.client.Pool == nil {
		return nil, nil
	}
	if wsID == uuid.Nil {
		return nil, ErrPreferencesTenantRequired
	}
	cleanRepo := strings.TrimSpace(repoID)
	var out *PRReviewPreferences
	err := s.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		existing, err := readPrefsTx(ctx, tx, wsID, cleanRepo, prNum)
		if err != nil {
			return err
		}
		pausedAll, mergedPaths := mergePauseUpdate(existing, paths, until)
		pathsJSON, _ := json.Marshal(mergedPaths)
		var (
			rec        PRReviewPreferences
			resBytes   []byte
		)
		err = tx.QueryRow(ctx, `
			INSERT INTO public.pr_review_preferences (
				workspace_id, repository_id, pull_number, paused_all, paused_paths, paused_until, updated_by, updated_at
			) VALUES ($1, $2, $3, $4, $5::jsonb, $6, $7, now())
			ON CONFLICT (workspace_id, repository_id, pull_number) DO UPDATE SET
				paused_all   = EXCLUDED.paused_all,
				paused_paths = EXCLUDED.paused_paths,
				paused_until = EXCLUDED.paused_until,
				updated_by   = EXCLUDED.updated_by,
				updated_at   = now()
			RETURNING id, workspace_id, repository_id, pull_number, paused_all, paused_paths,
			          paused_until, sticky_summary_comment_id, updated_by, updated_at
		`, wsID, cleanRepo, prNum, pausedAll, string(pathsJSON), until, strings.TrimSpace(actor)).Scan(
			&rec.ID, &rec.WorkspaceID, &rec.RepositoryID, &rec.PullNumber, &rec.PausedAll, &resBytes,
			&rec.PausedUntil, &rec.StickySummaryCommentID, &rec.UpdatedBy, &rec.UpdatedAt,
		)
		if err != nil {
			return err
		}
		if len(resBytes) > 0 {
			_ = json.Unmarshal(resBytes, &rec.PausedPaths)
		}
		out = &rec
		return nil
	})
	return out, err
}

func (s *PgPreferencesStore) Resume(ctx context.Context, wsID uuid.UUID, repoID string, prNum int, paths []string, actor string) (*PRReviewPreferences, error) {
	if s == nil || s.client == nil || s.client.Pool == nil {
		return nil, nil
	}
	if wsID == uuid.Nil {
		return nil, ErrPreferencesTenantRequired
	}
	cleanRepo := strings.TrimSpace(repoID)
	var out *PRReviewPreferences
	err := s.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		existing, err := readPrefsTx(ctx, tx, wsID, cleanRepo, prNum)
		if err != nil {
			return err
		}
		pausedAll, remainingPaths, remainingUntil := computeResumeUpdate(existing, paths)
		pathsJSON, _ := json.Marshal(remainingPaths)
		var (
			rec      PRReviewPreferences
			resBytes []byte
		)
		err = tx.QueryRow(ctx, `
			INSERT INTO public.pr_review_preferences (
				workspace_id, repository_id, pull_number, paused_all, paused_paths, paused_until, updated_by, updated_at
			) VALUES ($1, $2, $3, $4, $5::jsonb, $6, $7, now())
			ON CONFLICT (workspace_id, repository_id, pull_number) DO UPDATE SET
				paused_all   = EXCLUDED.paused_all,
				paused_paths = EXCLUDED.paused_paths,
				paused_until = EXCLUDED.paused_until,
				updated_by   = EXCLUDED.updated_by,
				updated_at   = now()
			RETURNING id, workspace_id, repository_id, pull_number, paused_all, paused_paths,
			          paused_until, sticky_summary_comment_id, updated_by, updated_at
		`, wsID, cleanRepo, prNum, pausedAll, string(pathsJSON), remainingUntil, strings.TrimSpace(actor)).Scan(
			&rec.ID, &rec.WorkspaceID, &rec.RepositoryID, &rec.PullNumber, &rec.PausedAll, &resBytes,
			&rec.PausedUntil, &rec.StickySummaryCommentID, &rec.UpdatedBy, &rec.UpdatedAt,
		)
		if err != nil {
			return err
		}
		if len(resBytes) > 0 {
			_ = json.Unmarshal(resBytes, &rec.PausedPaths)
		}
		out = &rec
		return nil
	})
	return out, err
}

func (s *PgPreferencesStore) RecordStickyComment(ctx context.Context, wsID uuid.UUID, repoID string, prNum int, commentID string) error {
	if s == nil || s.client == nil || s.client.Pool == nil {
		return nil
	}
	if wsID == uuid.Nil {
		return ErrPreferencesTenantRequired
	}
	return s.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO public.pr_review_preferences (
				workspace_id, repository_id, pull_number, sticky_summary_comment_id, updated_at
			) VALUES ($1, $2, $3, $4, now())
			ON CONFLICT (workspace_id, repository_id, pull_number) DO UPDATE SET
				sticky_summary_comment_id = EXCLUDED.sticky_summary_comment_id,
				updated_at                = now()
		`, wsID, strings.TrimSpace(repoID), prNum, strings.TrimSpace(commentID))
		return err
	})
}

func (s *PgPreferencesStore) RecordLearning(ctx context.Context, rec ConversationLearningRecord) (*ConversationLearningRecord, error) {
	if s == nil || s.client == nil || s.client.Pool == nil {
		return &rec, nil
	}
	if rec.WorkspaceID == uuid.Nil {
		return nil, ErrPreferencesTenantRequired
	}
	if rec.ID == uuid.Nil {
		rec.ID = uuid.New()
	}
	if strings.TrimSpace(rec.LearningKind) == "" {
		rec.LearningKind = "remember"
	}
	var saved ConversationLearningRecord
	err := s.client.ExecWithTenant(ctx, rec.WorkspaceID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			INSERT INTO public.conversation_learnings (
				id, workspace_id, repository_id, pull_number, comment_id, learning_kind,
				rule_text, actor, rule_id, promoted_at, created_at, updated_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, now(), now())
			RETURNING id, workspace_id, repository_id, pull_number, comment_id, learning_kind,
			          rule_text, actor, rule_id, promoted_at, created_at
		`, rec.ID, rec.WorkspaceID, strings.TrimSpace(rec.RepositoryID), rec.PullNumber,
			strings.TrimSpace(rec.CommentID), rec.LearningKind, strings.TrimSpace(rec.RuleText),
			strings.TrimSpace(rec.Actor), rec.RuleID, rec.PromotedAt).Scan(
			&saved.ID, &saved.WorkspaceID, &saved.RepositoryID, &saved.PullNumber, &saved.CommentID,
			&saved.LearningKind, &saved.RuleText, &saved.Actor, &saved.RuleID, &saved.PromotedAt, &saved.CreatedAt,
		)
	})
	if err != nil {
		return nil, fmt.Errorf("record conversation learning: %w", err)
	}
	return &saved, nil
}

func (s *PgPreferencesStore) ListLearnings(ctx context.Context, wsID uuid.UUID, repoID string, limit int) ([]ConversationLearningRecord, error) {
	if s == nil || s.client == nil || s.client.Pool == nil {
		return nil, nil
	}
	if wsID == uuid.Nil {
		return nil, ErrPreferencesTenantRequired
	}
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	var results []ConversationLearningRecord
	err := s.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id, workspace_id, repository_id, pull_number, comment_id, learning_kind,
			       rule_text, actor, rule_id, promoted_at, created_at
			FROM public.conversation_learnings
			WHERE workspace_id = $1 AND ($2 = '' OR repository_id = $2)
			ORDER BY created_at DESC
			LIMIT $3
		`, wsID, strings.TrimSpace(repoID), limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var r ConversationLearningRecord
			if scanErr := rows.Scan(&r.ID, &r.WorkspaceID, &r.RepositoryID, &r.PullNumber, &r.CommentID,
				&r.LearningKind, &r.RuleText, &r.Actor, &r.RuleID, &r.PromotedAt, &r.CreatedAt); scanErr != nil {
				return scanErr
			}
			results = append(results, r)
		}
		return rows.Err()
	})
	return results, err
}

func (s *PgPreferencesStore) DeleteLearning(ctx context.Context, wsID, learningID uuid.UUID) error {
	if s == nil || s.client == nil || s.client.Pool == nil {
		return nil
	}
	if wsID == uuid.Nil {
		return ErrPreferencesTenantRequired
	}
	return s.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `DELETE FROM public.conversation_learnings WHERE workspace_id = $1 AND id = $2`, wsID, learningID)
		return err
	})
}

func (s *PgPreferencesStore) ListWorkspacePreferences(ctx context.Context, wsID uuid.UUID, repoID string, limit int) ([]PRReviewPreferences, error) {
	if s == nil || s.client == nil || s.client.Pool == nil {
		return nil, nil
	}
	if wsID == uuid.Nil {
		return nil, ErrPreferencesTenantRequired
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var results []PRReviewPreferences
	err := s.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id, workspace_id, repository_id, pull_number, paused_all, paused_paths,
			       paused_until, sticky_summary_comment_id, updated_by, updated_at
			FROM public.pr_review_preferences
			WHERE workspace_id = $1 AND ($2 = '' OR repository_id = $2)
			ORDER BY updated_at DESC
			LIMIT $3
		`, wsID, strings.TrimSpace(repoID), limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var (
				rec      PRReviewPreferences
				resBytes []byte
			)
			if scanErr := rows.Scan(&rec.ID, &rec.WorkspaceID, &rec.RepositoryID, &rec.PullNumber,
				&rec.PausedAll, &resBytes, &rec.PausedUntil, &rec.StickySummaryCommentID, &rec.UpdatedBy, &rec.UpdatedAt); scanErr != nil {
				return scanErr
			}
			if len(resBytes) > 0 {
				_ = json.Unmarshal(resBytes, &rec.PausedPaths)
			}
			results = append(results, rec)
		}
		return rows.Err()
	})
	return results, err
}

func readPrefsTx(ctx context.Context, tx pgx.Tx, wsID uuid.UUID, repoID string, prNum int) (*PRReviewPreferences, error) {
	var (
		rec      PRReviewPreferences
		resBytes []byte
	)
	err := tx.QueryRow(ctx, `
		SELECT id, workspace_id, repository_id, pull_number, paused_all, paused_paths,
		       paused_until, sticky_summary_comment_id, updated_by, updated_at
		FROM public.pr_review_preferences
		WHERE workspace_id = $1 AND repository_id = $2 AND pull_number = $3
	`, wsID, repoID, prNum).Scan(
		&rec.ID, &rec.WorkspaceID, &rec.RepositoryID, &rec.PullNumber, &rec.PausedAll, &resBytes,
		&rec.PausedUntil, &rec.StickySummaryCommentID, &rec.UpdatedBy, &rec.UpdatedAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	if len(resBytes) > 0 {
		_ = json.Unmarshal(resBytes, &rec.PausedPaths)
	}
	if rec.PausedUntil != nil && !time.Now().UTC().Before(*rec.PausedUntil) {
		rec.PausedAll = false
		rec.PausedPaths = nil
		rec.PausedUntil = nil
	}
	return &rec, nil
}

func mergePauseUpdate(existing *PRReviewPreferences, paths []string, until *time.Time) (bool, []string) {
	pausedAll := existing != nil && existing.PausedAll
	pathSet := make(map[string]struct{})
	if existing != nil {
		for _, p := range existing.PausedPaths {
			if clean := strings.TrimSpace(p); clean != "" {
				pathSet[clean] = struct{}{}
			}
		}
	}
	if len(paths) == 0 {
		pausedAll = true
	} else {
		for _, p := range paths {
			clean := strings.TrimSpace(p)
			if clean == "" {
				continue
			}
			if clean == "*" || clean == "**" {
				pausedAll = true
			} else {
				pathSet[clean] = struct{}{}
			}
		}
	}
	out := make([]string, 0, len(pathSet))
	for p := range pathSet {
		out = append(out, p)
	}
	sort.Strings(out)
	return pausedAll, out
}

func computeResumeUpdate(existing *PRReviewPreferences, paths []string) (bool, []string, *time.Time) {
	if existing == nil {
		return false, nil, nil
	}
	if len(paths) == 0 {
		return false, nil, nil
	}
	removeAll := false
	removeSet := make(map[string]struct{}, len(paths))
	for _, p := range paths {
		clean := strings.TrimSpace(p)
		if clean == "*" || clean == "**" {
			removeAll = true
		} else if clean != "" {
			removeSet[clean] = struct{}{}
		}
	}
	if removeAll {
		return false, nil, nil
	}
	var kept []string
	for _, p := range existing.PausedPaths {
		if _, rm := removeSet[strings.TrimSpace(p)]; !rm {
			kept = append(kept, p)
		}
	}
	sort.Strings(kept)
	if !existing.PausedAll && len(kept) == 0 {
		return false, nil, nil
	}
	return existing.PausedAll, kept, existing.PausedUntil
}

// MemPreferencesStore provides a thread-safe in-memory PreferencesStore for tests and dev.
type MemPreferencesStore struct {
	mu        sync.RWMutex
	prefs     map[string]*PRReviewPreferences
	learnings []ConversationLearningRecord
}

// NewMemPreferencesStore creates an empty thread-safe preference store.
func NewMemPreferencesStore() *MemPreferencesStore {
	return &MemPreferencesStore{
		prefs: make(map[string]*PRReviewPreferences),
	}
}

func prefMemKey(wsID uuid.UUID, repoID string, prNum int) string {
	return fmt.Sprintf("%s:%s:%d", wsID.String(), strings.TrimSpace(repoID), prNum)
}

func (m *MemPreferencesStore) GetPreferences(_ context.Context, wsID uuid.UUID, repoID string, prNum int) (*PRReviewPreferences, error) {
	if wsID == uuid.Nil {
		return nil, ErrPreferencesTenantRequired
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	p, ok := m.prefs[prefMemKey(wsID, repoID, prNum)]
	if !ok {
		return nil, nil
	}
	cp := *p
	cp.PausedPaths = append([]string(nil), p.PausedPaths...)
	if cp.PausedUntil != nil && !time.Now().UTC().Before(*cp.PausedUntil) {
		cp.PausedAll = false
		cp.PausedPaths = nil
		cp.PausedUntil = nil
	}
	return &cp, nil
}

func (m *MemPreferencesStore) SetPaused(_ context.Context, wsID uuid.UUID, repoID string, prNum int, paths []string, until *time.Time, actor string) (*PRReviewPreferences, error) {
	if wsID == uuid.Nil {
		return nil, ErrPreferencesTenantRequired
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	k := prefMemKey(wsID, repoID, prNum)
	existing := m.prefs[k]
	if existing != nil && existing.PausedUntil != nil && !time.Now().UTC().Before(*existing.PausedUntil) {
		existing.PausedAll = false
		existing.PausedPaths = nil
		existing.PausedUntil = nil
	}
	pausedAll, merged := mergePauseUpdate(existing, paths, until)
	id := uuid.New()
	sticky := ""
	if existing != nil {
		id = existing.ID
		sticky = existing.StickySummaryCommentID
	}
	rec := &PRReviewPreferences{
		ID:                     id,
		WorkspaceID:            wsID,
		RepositoryID:           strings.TrimSpace(repoID),
		PullNumber:             prNum,
		PausedAll:              pausedAll,
		PausedPaths:            merged,
		PausedUntil:            until,
		StickySummaryCommentID: sticky,
		UpdatedBy:              strings.TrimSpace(actor),
		UpdatedAt:              time.Now().UTC(),
	}
	m.prefs[k] = rec
	cp := *rec
	cp.PausedPaths = append([]string(nil), rec.PausedPaths...)
	return &cp, nil
}

func (m *MemPreferencesStore) Resume(_ context.Context, wsID uuid.UUID, repoID string, prNum int, paths []string, actor string) (*PRReviewPreferences, error) {
	if wsID == uuid.Nil {
		return nil, ErrPreferencesTenantRequired
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	k := prefMemKey(wsID, repoID, prNum)
	existing := m.prefs[k]
	pausedAll, kept, until := computeResumeUpdate(existing, paths)
	id := uuid.New()
	sticky := ""
	if existing != nil {
		id = existing.ID
		sticky = existing.StickySummaryCommentID
	}
	rec := &PRReviewPreferences{
		ID:                     id,
		WorkspaceID:            wsID,
		RepositoryID:           strings.TrimSpace(repoID),
		PullNumber:             prNum,
		PausedAll:              pausedAll,
		PausedPaths:            kept,
		PausedUntil:            until,
		StickySummaryCommentID: sticky,
		UpdatedBy:              strings.TrimSpace(actor),
		UpdatedAt:              time.Now().UTC(),
	}
	m.prefs[k] = rec
	cp := *rec
	cp.PausedPaths = append([]string(nil), rec.PausedPaths...)
	return &cp, nil
}

func (m *MemPreferencesStore) RecordStickyComment(_ context.Context, wsID uuid.UUID, repoID string, prNum int, commentID string) error {
	if wsID == uuid.Nil {
		return ErrPreferencesTenantRequired
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	k := prefMemKey(wsID, repoID, prNum)
	existing := m.prefs[k]
	if existing == nil {
		existing = &PRReviewPreferences{
			ID:           uuid.New(),
			WorkspaceID:  wsID,
			RepositoryID: strings.TrimSpace(repoID),
			PullNumber:   prNum,
		}
		m.prefs[k] = existing
	}
	existing.StickySummaryCommentID = strings.TrimSpace(commentID)
	existing.UpdatedAt = time.Now().UTC()
	return nil
}

func (m *MemPreferencesStore) RecordLearning(_ context.Context, rec ConversationLearningRecord) (*ConversationLearningRecord, error) {
	if rec.WorkspaceID == uuid.Nil {
		return nil, ErrPreferencesTenantRequired
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if rec.ID == uuid.Nil {
		rec.ID = uuid.New()
	}
	if strings.TrimSpace(rec.LearningKind) == "" {
		rec.LearningKind = "remember"
	}
	if rec.CreatedAt.IsZero() {
		rec.CreatedAt = time.Now().UTC()
	}
	m.learnings = append(m.learnings, rec)
	cp := rec
	return &cp, nil
}

func (m *MemPreferencesStore) ListLearnings(_ context.Context, wsID uuid.UUID, repoID string, limit int) ([]ConversationLearningRecord, error) {
	if wsID == uuid.Nil {
		return nil, ErrPreferencesTenantRequired
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if limit <= 0 {
		limit = 50
	}
	cleanRepo := strings.TrimSpace(repoID)
	var out []ConversationLearningRecord
	for i := len(m.learnings) - 1; i >= 0 && len(out) < limit; i-- {
		rec := m.learnings[i]
		if rec.WorkspaceID != wsID {
			continue
		}
		if cleanRepo != "" && rec.RepositoryID != cleanRepo {
			continue
		}
		out = append(out, rec)
	}
	return out, nil
}

func (m *MemPreferencesStore) DeleteLearning(_ context.Context, wsID, learningID uuid.UUID) error {
	if wsID == uuid.Nil {
		return ErrPreferencesTenantRequired
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	kept := m.learnings[:0]
	for _, rec := range m.learnings {
		if rec.WorkspaceID == wsID && rec.ID == learningID {
			continue
		}
		kept = append(kept, rec)
	}
	m.learnings = kept
	return nil
}

func (m *MemPreferencesStore) ListWorkspacePreferences(_ context.Context, wsID uuid.UUID, repoID string, limit int) ([]PRReviewPreferences, error) {
	if wsID == uuid.Nil {
		return nil, ErrPreferencesTenantRequired
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if limit <= 0 {
		limit = 50
	}
	cleanRepo := strings.TrimSpace(repoID)
	var out []PRReviewPreferences
	for _, p := range m.prefs {
		if p == nil || p.WorkspaceID != wsID {
			continue
		}
		if cleanRepo != "" && p.RepositoryID != cleanRepo {
			continue
		}
		cp := *p
		cp.PausedPaths = append([]string(nil), p.PausedPaths...)
		out = append(out, cp)
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}
