package explain

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/database"
)

// PostgresStore persists Explain snapshots, Change Stack layers, range-anchored Q&A threads,
// user preferences, viewed-file markers, and app-held draft reviews under tenant FORCE RLS.
type PostgresStore struct {
	db *database.Client
}

// NewPostgresStore constructs an Explain PostgresStore.
func NewPostgresStore(db *database.Client) *PostgresStore {
	if db == nil || db.Pool == nil {
		return nil
	}
	return &PostgresStore{db: db}
}

// SaveSnapshot persists an immutable Explain snapshot, its layers, and range summaries,
// enforcing the 25-snapshot-per-PR retention cap.
func (s *PostgresStore) SaveSnapshot(ctx context.Context, snap *ExplainSnapshot) (*ExplainSnapshot, error) {
	if s == nil || s.db == nil || snap == nil {
		return snap, nil
	}
	if snap.ID == uuid.Nil {
		snap.ID = uuid.New()
	}
	if snap.ReviewRunID == uuid.Nil {
		snap.ReviewRunID = uuid.New()
	}
	if snap.CreatedAt.IsZero() {
		snap.CreatedAt = time.Now().UTC()
	}
	if snap.SemanticDiffBlobKey == "" {
		snap.SemanticDiffBlobKey = fmt.Sprintf("inline://explain/%s/%s/semantic.json", snap.RepositoryID, snap.ID)
	}
	if snap.RawDiffBlobKey == "" {
		snap.RawDiffBlobKey = fmt.Sprintf("inline://explain/%s/%s/raw.diff", snap.RepositoryID, snap.ID)
	}

	driversJSON, _ := json.Marshal(nonNilStrings(snap.ReadinessDrivers))
	attentionJSON, _ := json.Marshal(nonNilAttention(snap.AttentionItems))
	semanticJSON, _ := json.Marshal(nonNilSemanticDiffs(snap.SemanticDiffs))

	err := s.db.ExecWithTenant(ctx, snap.WorkspaceID, func(tx pgx.Tx) error {
		var savedID uuid.UUID
		err := tx.QueryRow(ctx, `
			INSERT INTO public.explain_snapshots (
				id, workspace_id, repository_id, provider, pull_number, review_run_id,
				head_sha, base_sha, provenance, overview_summary_md, readiness_band,
				readiness_confidence, readiness_drivers_json, attention_items_json,
				semantic_diff_json, semantic_diff_blob_key, raw_diff_blob_key,
				in_scope_file_count, excluded_file_count, is_public_repo, created_at
			) VALUES (
				$1, $2, $3, $4, $5, $6,
				$7, $8, $9, $10, $11,
				$12, $13::jsonb, $14::jsonb,
				$15::jsonb, $16, $17,
				$18, $19, $20, $21
			)
			ON CONFLICT (workspace_id, repository_id, pull_number, review_run_id, head_sha)
			DO UPDATE SET
				provenance = EXCLUDED.provenance,
				overview_summary_md = EXCLUDED.overview_summary_md,
				readiness_band = EXCLUDED.readiness_band,
				readiness_confidence = EXCLUDED.readiness_confidence,
				readiness_drivers_json = EXCLUDED.readiness_drivers_json,
				attention_items_json = EXCLUDED.attention_items_json,
				semantic_diff_json = EXCLUDED.semantic_diff_json,
				in_scope_file_count = EXCLUDED.in_scope_file_count,
				excluded_file_count = EXCLUDED.excluded_file_count
			RETURNING id
		`,
			snap.ID, snap.WorkspaceID, snap.RepositoryID, snap.Provider, snap.PullNumber, snap.ReviewRunID,
			snap.HeadSHA, snap.BaseSHA, string(snap.Provenance), snap.OverviewSummaryMD, string(snap.ReadinessBand),
			snap.ReadinessConfidence, string(driversJSON), string(attentionJSON),
			string(semanticJSON), snap.SemanticDiffBlobKey, snap.RawDiffBlobKey,
			snap.InScopeFileCount, snap.ExcludedFileCount, snap.IsPublicRepo, snap.CreatedAt,
		).Scan(&savedID)
		if err != nil {
			return err
		}
		snap.ID = savedID

		// Replace layers & range summaries for this snapshot cleanly.
		if _, err := tx.Exec(ctx, `DELETE FROM public.explain_layers WHERE workspace_id = $1 AND snapshot_id = $2`, snap.WorkspaceID, snap.ID); err != nil {
			return err
		}
		layerIDMap := make(map[uuid.UUID]uuid.UUID, len(snap.Layers))
		for i := range snap.Layers {
			l := &snap.Layers[i]
			origID := l.ID
			if l.ID == uuid.Nil {
				l.ID = uuid.New()
			}
			l.WorkspaceID = snap.WorkspaceID
			l.SnapshotID = snap.ID
			layerIDMap[origID] = l.ID
			frJSON, _ := json.Marshal(nonNilFileRanges(l.FileRanges))
			if _, err := tx.Exec(ctx, `
				INSERT INTO public.explain_layers (
					id, workspace_id, snapshot_id, layer_index, cohort_name, title,
					summary_md, mermaid_diagram_md, file_ranges_json
				) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9::jsonb)
			`, l.ID, snap.WorkspaceID, snap.ID, l.LayerIndex, l.CohortName, l.Title, l.SummaryMD, l.MermaidDiagramMD, string(frJSON)); err != nil {
				return err
			}
		}

		for i := range snap.RangeSummaries {
			rs := &snap.RangeSummaries[i]
			if rs.ID == uuid.Nil {
				rs.ID = uuid.New()
			}
			rs.SnapshotID = snap.ID
			if mapped, ok := layerIDMap[rs.LayerID]; ok {
				rs.LayerID = mapped
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO public.explain_range_summaries (
					id, workspace_id, snapshot_id, layer_id, file_path,
					entity_name, line_start, line_end, complexity, summary_md
				) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
			`, rs.ID, snap.WorkspaceID, snap.ID, rs.LayerID, rs.FilePath, rs.EntityName, rs.LineStart, rs.LineEnd, string(rs.Complexity), rs.SummaryMD); err != nil {
				return err
			}
		}

		// Enforce max 25 resolved snapshots per PR.
		_, err = tx.Exec(ctx, `
			DELETE FROM public.explain_snapshots
			WHERE workspace_id = $1 AND repository_id = $2 AND pull_number = $3
			  AND id NOT IN (
				SELECT id FROM public.explain_snapshots
				WHERE workspace_id = $1 AND repository_id = $2 AND pull_number = $3
				ORDER BY created_at DESC
				LIMIT $4
			  )
		`, snap.WorkspaceID, snap.RepositoryID, snap.PullNumber, MaxSnapshotsPerPR)
		return err
	})
	if err != nil {
		return nil, err
	}
	return snap, nil
}

// UpdateSnapshotSummariesInPlace performs summary_only regeneration without changing snapshot_id,
// keeping shared URLs, pinned chat threads, and pending draft reviews anchored.
func (s *PostgresStore) UpdateSnapshotSummariesInPlace(ctx context.Context, snap *ExplainSnapshot) error {
	if s == nil || s.db == nil || snap == nil {
		return nil
	}
	driversJSON, _ := json.Marshal(nonNilStrings(snap.ReadinessDrivers))
	return s.db.ExecWithTenant(ctx, snap.WorkspaceID, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			UPDATE public.explain_snapshots
			SET overview_summary_md = $3,
			    readiness_band = $4,
			    readiness_confidence = $5,
			    readiness_drivers_json = $6::jsonb
			WHERE workspace_id = $1 AND id = $2
		`, snap.WorkspaceID, snap.ID, snap.OverviewSummaryMD, string(snap.ReadinessBand), snap.ReadinessConfidence, string(driversJSON)); err != nil {
			return err
		}
		for _, l := range snap.Layers {
			if _, err := tx.Exec(ctx, `
				UPDATE public.explain_layers
				SET summary_md = $3, mermaid_diagram_md = $4
				WHERE workspace_id = $1 AND id = $2
			`, snap.WorkspaceID, l.ID, l.SummaryMD, l.MermaidDiagramMD); err != nil {
				return err
			}
		}
		return nil
	})
}

// ListSnapshots returns up to 25 most recent snapshot headers for a PR.
func (s *PostgresStore) ListSnapshots(ctx context.Context, wsID, repoID uuid.UUID, pullNumber int) ([]ExplainSnapshot, error) {
	if s == nil || s.db == nil {
		return []ExplainSnapshot{}, nil
	}
	var out []ExplainSnapshot
	err := s.db.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id, workspace_id, repository_id, provider, pull_number, review_run_id,
			       head_sha, base_sha, provenance, overview_summary_md, readiness_band,
			       readiness_confidence, readiness_drivers_json, attention_items_json,
			       in_scope_file_count, excluded_file_count, is_public_repo, created_at
			FROM public.explain_snapshots
			WHERE workspace_id = $1 AND repository_id = $2 AND pull_number = $3
			ORDER BY created_at DESC
			LIMIT $4
		`, wsID, repoID, pullNumber, MaxSnapshotsPerPR)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var it ExplainSnapshot
			var prov, band string
			var drvRaw, attRaw []byte
			if err := rows.Scan(
				&it.ID, &it.WorkspaceID, &it.RepositoryID, &it.Provider, &it.PullNumber, &it.ReviewRunID,
				&it.HeadSHA, &it.BaseSHA, &prov, &it.OverviewSummaryMD, &band,
				&it.ReadinessConfidence, &drvRaw, &attRaw,
				&it.InScopeFileCount, &it.ExcludedFileCount, &it.IsPublicRepo, &it.CreatedAt,
			); err != nil {
				return err
			}
			it.Provenance = SnapshotProvenance(prov)
			it.ReadinessBand = ReadinessBand(band)
			_ = json.Unmarshal(drvRaw, &it.ReadinessDrivers)
			_ = json.Unmarshal(attRaw, &it.AttentionItems)
			out = append(out, it)
		}
		return rows.Err()
	})
	if out == nil {
		out = []ExplainSnapshot{}
	}
	return out, err
}

// GetSnapshot loads a full snapshot (layers, range summaries, semantic diffs) pinned by ID.
func (s *PostgresStore) GetSnapshot(ctx context.Context, wsID, snapshotID uuid.UUID) (*ExplainSnapshot, error) {
	if s == nil || s.db == nil {
		return nil, nil
	}
	var snap ExplainSnapshot
	var found bool
	err := s.db.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		var prov, band string
		var drvRaw, attRaw, semRaw []byte
		err := tx.QueryRow(ctx, `
			SELECT id, workspace_id, repository_id, provider, pull_number, review_run_id,
			       head_sha, base_sha, provenance, overview_summary_md, readiness_band,
			       readiness_confidence, readiness_drivers_json, attention_items_json,
			       semantic_diff_json, semantic_diff_blob_key, raw_diff_blob_key,
			       in_scope_file_count, excluded_file_count, is_public_repo, created_at
			FROM public.explain_snapshots
			WHERE workspace_id = $1 AND id = $2
		`, wsID, snapshotID).Scan(
			&snap.ID, &snap.WorkspaceID, &snap.RepositoryID, &snap.Provider, &snap.PullNumber, &snap.ReviewRunID,
			&snap.HeadSHA, &snap.BaseSHA, &prov, &snap.OverviewSummaryMD, &band,
			&snap.ReadinessConfidence, &drvRaw, &attRaw,
			&semRaw, &snap.SemanticDiffBlobKey, &snap.RawDiffBlobKey,
			&snap.InScopeFileCount, &snap.ExcludedFileCount, &snap.IsPublicRepo, &snap.CreatedAt,
		)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		found = true
		snap.Provenance = SnapshotProvenance(prov)
		snap.ReadinessBand = ReadinessBand(band)
		_ = json.Unmarshal(drvRaw, &snap.ReadinessDrivers)
		_ = json.Unmarshal(attRaw, &snap.AttentionItems)
		_ = json.Unmarshal(semRaw, &snap.SemanticDiffs)

		lRows, err := tx.Query(ctx, `
			SELECT id, workspace_id, snapshot_id, layer_index, cohort_name, title,
			       summary_md, mermaid_diagram_md, file_ranges_json
			FROM public.explain_layers
			WHERE workspace_id = $1 AND snapshot_id = $2
			ORDER BY layer_index ASC
		`, wsID, snap.ID)
		if err != nil {
			return err
		}
		defer lRows.Close()
		for lRows.Next() {
			var l ExplainLayer
			var frRaw []byte
			if err := lRows.Scan(
				&l.ID, &l.WorkspaceID, &l.SnapshotID, &l.LayerIndex, &l.CohortName, &l.Title,
				&l.SummaryMD, &l.MermaidDiagramMD, &frRaw,
			); err != nil {
				return err
			}
			_ = json.Unmarshal(frRaw, &l.FileRanges)
			snap.Layers = append(snap.Layers, l)
		}
		if err := lRows.Err(); err != nil {
			return err
		}

		rRows, err := tx.Query(ctx, `
			SELECT id, snapshot_id, layer_id, file_path, entity_name, line_start, line_end, complexity, summary_md
			FROM public.explain_range_summaries
			WHERE workspace_id = $1 AND snapshot_id = $2
			ORDER BY line_start ASC
		`, wsID, snap.ID)
		if err != nil {
			return err
		}
		defer rRows.Close()
		for rRows.Next() {
			var rs ExplainRangeSummary
			var comp string
			if err := rRows.Scan(&rs.ID, &rs.SnapshotID, &rs.LayerID, &rs.FilePath, &rs.EntityName, &rs.LineStart, &rs.LineEnd, &comp, &rs.SummaryMD); err != nil {
				return err
			}
			rs.Complexity = ComplexityLevel(comp)
			snap.RangeSummaries = append(snap.RangeSummaries, rs)
		}
		return rRows.Err()
	})
	if err != nil || !found {
		return nil, err
	}
	return &snap, nil
}

// RecoverStaleGeneratingMessages implements lazy 10-minute staleness cleanup:
// any generating message older than 10 minutes without a heartbeat transitions to `error`
// so dropped SSE connections or crashed workers never lock a thread permanently.
func (s *PostgresStore) RecoverStaleGeneratingMessages(ctx context.Context, wsID, threadID uuid.UUID, now time.Time) (int, error) {
	if s == nil || s.db == nil {
		return 0, nil
	}
	cutoff := now.UTC().Add(-StaleChatGenerationTTL)
	var recovered int
	err := s.db.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE public.explain_chat_messages
			SET status = 'error',
			    content_md = CASE
			        WHEN content_md = '' THEN 'Generation timed out after 10 minutes without heartbeat (recovered automatically).'
			        ELSE content_md || E'\n\n_Generation timed out after 10 minutes without heartbeat._'
			    END
			WHERE workspace_id = $1 AND thread_id = $2 AND status = 'generating' AND last_heartbeat_at < $3
		`, wsID, threadID, cutoff)
		if err != nil {
			return err
		}
		recovered = int(tag.RowsAffected())
		return nil
	})
	return recovered, err
}

// CreateChatThread persists a snapshot-pinned range-anchored Q&A thread.
func (s *PostgresStore) CreateChatThread(ctx context.Context, th ExplainChatThread) (*ExplainChatThread, error) {
	if th.ID == uuid.Nil {
		th.ID = uuid.New()
	}
	if th.CreatedAt.IsZero() {
		th.CreatedAt = time.Now().UTC()
	}
	if s == nil || s.db == nil {
		return &th, nil
	}
	err := s.db.ExecWithTenant(ctx, th.WorkspaceID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO public.explain_chat_threads (
				id, workspace_id, repository_id, pull_number, snapshot_id,
				anchor_kind, layer_id, file_path, line_start, line_end,
				created_by_user_id, created_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
		`, th.ID, th.WorkspaceID, th.RepositoryID, th.PullNumber, th.SnapshotID,
			th.AnchorKind, th.LayerID, th.FilePath, th.LineStart, th.LineEnd,
			th.CreatedByUserID, th.CreatedAt)
		return err
	})
	return &th, err
}

// ListChatThreads returns all Q&A threads for a PR.
func (s *PostgresStore) ListChatThreads(ctx context.Context, wsID, repoID uuid.UUID, pullNumber int) ([]ExplainChatThread, error) {
	if s == nil || s.db == nil {
		return []ExplainChatThread{}, nil
	}
	var out []ExplainChatThread
	err := s.db.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id, workspace_id, repository_id, pull_number, snapshot_id,
			       anchor_kind, layer_id, file_path, line_start, line_end,
			       created_by_user_id, created_at
			FROM public.explain_chat_threads
			WHERE workspace_id = $1 AND repository_id = $2 AND pull_number = $3
			ORDER BY created_at DESC
			LIMIT 100
		`, wsID, repoID, pullNumber)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var t ExplainChatThread
			if err := rows.Scan(
				&t.ID, &t.WorkspaceID, &t.RepositoryID, &t.PullNumber, &t.SnapshotID,
				&t.AnchorKind, &t.LayerID, &t.FilePath, &t.LineStart, &t.LineEnd,
				&t.CreatedByUserID, &t.CreatedAt,
			); err != nil {
				return err
			}
			out = append(out, t)
		}
		return rows.Err()
	})
	if out == nil {
		out = []ExplainChatThread{}
	}
	return out, err
}

// ListChatMessages loads messages for a thread after running lazy 10m stale recovery.
func (s *PostgresStore) ListChatMessages(ctx context.Context, wsID, threadID uuid.UUID) ([]ExplainChatMessage, int, error) {
	recovered, recErr := s.RecoverStaleGeneratingMessages(ctx, wsID, threadID, time.Now().UTC())
	if recErr != nil {
		return nil, 0, recErr
	}
	var out []ExplainChatMessage
	err := s.db.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id, workspace_id, thread_id, role, author_user_id, status,
			       content_md, trace_steps_json, coding_action_offer_json,
			       last_heartbeat_at, created_at
			FROM public.explain_chat_messages
			WHERE workspace_id = $1 AND thread_id = $2
			ORDER BY created_at ASC
		`, wsID, threadID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var m ExplainChatMessage
			var traceRaw, offerRaw []byte
			if err := rows.Scan(
				&m.ID, &m.WorkspaceID, &m.ThreadID, &m.Role, &m.AuthorUserID, &m.Status,
				&m.ContentMD, &traceRaw, &offerRaw, &m.LastHeartbeatAt, &m.CreatedAt,
			); err != nil {
				return err
			}
			_ = json.Unmarshal(traceRaw, &m.TraceSteps)
			if len(offerRaw) > 0 && string(offerRaw) != "null" {
				var offer CodingActionOffer
				if json.Unmarshal(offerRaw, &offer) == nil {
					m.CodingActionOffer = &offer
				}
			}
			out = append(out, m)
		}
		return rows.Err()
	})
	if out == nil {
		out = []ExplainChatMessage{}
	}
	return out, recovered, err
}

// HasActiveGeneration checks whether a thread currently has an in-flight assistant turn.
func (s *PostgresStore) HasActiveGeneration(ctx context.Context, wsID, threadID uuid.UUID) (bool, error) {
	if _, err := s.RecoverStaleGeneratingMessages(ctx, wsID, threadID, time.Now().UTC()); err != nil {
		return false, err
	}
	var active bool
	err := s.db.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM public.explain_chat_messages
				WHERE workspace_id = $1 AND thread_id = $2 AND status = 'generating'
			)
		`, wsID, threadID).Scan(&active)
	})
	return active, err
}

// SaveChatMessage inserts or updates a Q&A message.
func (s *PostgresStore) SaveChatMessage(ctx context.Context, msg ExplainChatMessage) (*ExplainChatMessage, error) {
	if msg.ID == uuid.Nil {
		msg.ID = uuid.New()
	}
	now := time.Now().UTC()
	if msg.CreatedAt.IsZero() {
		msg.CreatedAt = now
	}
	if msg.LastHeartbeatAt.IsZero() {
		msg.LastHeartbeatAt = now
	}
	if msg.TraceSteps == nil {
		msg.TraceSteps = []TraceStep{}
	}
	traceJSON, _ := json.Marshal(msg.TraceSteps)
	var offerJSON *string
	if msg.CodingActionOffer != nil {
		raw, _ := json.Marshal(msg.CodingActionOffer)
		s := string(raw)
		offerJSON = &s
	}
	err := s.db.ExecWithTenant(ctx, msg.WorkspaceID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO public.explain_chat_messages (
				id, workspace_id, thread_id, role, author_user_id, status,
				content_md, trace_steps_json, coding_action_offer_json,
				last_heartbeat_at, created_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8::jsonb, $9::jsonb, $10, $11)
			ON CONFLICT (id) DO UPDATE SET
				status = EXCLUDED.status,
				content_md = EXCLUDED.content_md,
				trace_steps_json = EXCLUDED.trace_steps_json,
				coding_action_offer_json = EXCLUDED.coding_action_offer_json,
				last_heartbeat_at = EXCLUDED.last_heartbeat_at
		`, msg.ID, msg.WorkspaceID, msg.ThreadID, msg.Role, msg.AuthorUserID, msg.Status,
			msg.ContentMD, string(traceJSON), offerJSON, msg.LastHeartbeatAt, msg.CreatedAt)
		return err
	})
	return &msg, err
}

// StopGeneratingMessages transitions active generating turns in a thread to `stopped`.
func (s *PostgresStore) StopGeneratingMessages(ctx context.Context, wsID, threadID uuid.UUID) (int, error) {
	var count int
	err := s.db.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE public.explain_chat_messages
			SET status = 'stopped', last_heartbeat_at = now()
			WHERE workspace_id = $1 AND thread_id = $2 AND status = 'generating'
		`, wsID, threadID)
		if err != nil {
			return err
		}
		count = int(tag.RowsAffected())
		return nil
	})
	return count, err
}

// GetChatThread loads a thread by ID.
func (s *PostgresStore) GetChatThread(ctx context.Context, wsID, threadID uuid.UUID) (*ExplainChatThread, error) {
	var t ExplainChatThread
	var found bool
	err := s.db.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `
			SELECT id, workspace_id, repository_id, pull_number, snapshot_id,
			       anchor_kind, layer_id, file_path, line_start, line_end,
			       created_by_user_id, created_at
			FROM public.explain_chat_threads
			WHERE workspace_id = $1 AND id = $2
		`, wsID, threadID).Scan(
			&t.ID, &t.WorkspaceID, &t.RepositoryID, &t.PullNumber, &t.SnapshotID,
			&t.AnchorKind, &t.LayerID, &t.FilePath, &t.LineStart, &t.LineEnd,
			&t.CreatedByUserID, &t.CreatedAt,
		)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		found = true
		return nil
	})
	if err != nil || !found {
		return nil, err
	}
	return &t, nil
}

// UpsertDraftReview saves or updates pending draft comments (with 24h TTL for GitLab/Bitbucket).
func (s *PostgresStore) UpsertDraftReview(ctx context.Context, dr ExplainDraftReview) (*ExplainDraftReview, error) {
	if dr.ID == uuid.Nil {
		dr.ID = uuid.New()
	}
	now := time.Now().UTC()
	if dr.ExpiresAt.IsZero() {
		dr.ExpiresAt = now.Add(DraftReviewTTL)
	}
	dr.UpdatedAt = now
	if dr.Comments == nil {
		dr.Comments = []DraftCommentItem{}
	}
	cJSON, _ := json.Marshal(dr.Comments)
	err := s.db.ExecWithTenant(ctx, dr.WorkspaceID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			INSERT INTO public.explain_draft_reviews (
				id, workspace_id, repository_id, pull_number, snapshot_id,
				user_id, provider, external_review_id, comments_json, expires_at, updated_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9::jsonb, $10, $11)
			ON CONFLICT (workspace_id, repository_id, pull_number, user_id)
			DO UPDATE SET
				snapshot_id = EXCLUDED.snapshot_id,
				provider = EXCLUDED.provider,
				external_review_id = CASE WHEN EXCLUDED.external_review_id <> '' THEN EXCLUDED.external_review_id ELSE explain_draft_reviews.external_review_id END,
				comments_json = EXCLUDED.comments_json,
				expires_at = EXCLUDED.expires_at,
				updated_at = EXCLUDED.updated_at
			RETURNING id
		`, dr.ID, dr.WorkspaceID, dr.RepositoryID, dr.PullNumber, dr.SnapshotID,
			dr.UserID, dr.Provider, dr.ExternalReviewID, string(cJSON), dr.ExpiresAt, dr.UpdatedAt).Scan(&dr.ID)
	})
	return &dr, err
}

// GetDraftReview loads an unexpired draft review for (workspace, repo, pr, user).
func (s *PostgresStore) GetDraftReview(ctx context.Context, wsID, repoID uuid.UUID, pullNumber int, userID uuid.UUID) (*ExplainDraftReview, error) {
	var dr ExplainDraftReview
	var found bool
	err := s.db.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		// Purge expired 24h drafts lazily
		_, _ = tx.Exec(ctx, `DELETE FROM public.explain_draft_reviews WHERE workspace_id = $1 AND expires_at < now()`, wsID)
		var cRaw []byte
		err := tx.QueryRow(ctx, `
			SELECT id, workspace_id, repository_id, pull_number, snapshot_id,
			       user_id, provider, external_review_id, comments_json, expires_at, updated_at
			FROM public.explain_draft_reviews
			WHERE workspace_id = $1 AND repository_id = $2 AND pull_number = $3 AND user_id = $4
		`, wsID, repoID, pullNumber, userID).Scan(
			&dr.ID, &dr.WorkspaceID, &dr.RepositoryID, &dr.PullNumber, &dr.SnapshotID,
			&dr.UserID, &dr.Provider, &dr.ExternalReviewID, &cRaw, &dr.ExpiresAt, &dr.UpdatedAt,
		)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		found = true
		_ = json.Unmarshal(cRaw, &dr.Comments)
		return nil
	})
	if err != nil || !found {
		return nil, err
	}
	return &dr, nil
}

// DeleteDraftReview removes a submitted or discarded draft review.
func (s *PostgresStore) DeleteDraftReview(ctx context.Context, wsID, repoID uuid.UUID, pullNumber int, userID uuid.UUID) error {
	return s.db.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			DELETE FROM public.explain_draft_reviews
			WHERE workspace_id = $1 AND repository_id = $2 AND pull_number = $3 AND user_id = $4
		`, wsID, repoID, pullNumber, userID)
		return err
	})
}

// SetViewedFile records or removes a viewed-file marker for a user and PR.
func (s *PostgresStore) SetViewedFile(ctx context.Context, wsID, userID, repoID uuid.UUID, pullNumber int, filePath, blobSHA string, viewed bool) error {
	return s.db.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		if !viewed {
			_, err := tx.Exec(ctx, `
				DELETE FROM public.explain_viewed_files
				WHERE workspace_id = $1 AND user_id = $2 AND repository_id = $3 AND pull_number = $4 AND file_path = $5
			`, wsID, userID, repoID, pullNumber, filePath)
			return err
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO public.explain_viewed_files (workspace_id, user_id, repository_id, pull_number, file_path, blob_sha, viewed_at)
			VALUES ($1, $2, $3, $4, $5, $6, now())
			ON CONFLICT (workspace_id, user_id, repository_id, pull_number, file_path)
			DO UPDATE SET blob_sha = EXCLUDED.blob_sha, viewed_at = now()
		`, wsID, userID, repoID, pullNumber, filePath, blobSHA)
		return err
	})
}

// ListViewedFiles lists viewed file paths for a user and PR.
func (s *PostgresStore) ListViewedFiles(ctx context.Context, wsID, userID, repoID uuid.UUID, pullNumber int) ([]string, error) {
	var out []string
	err := s.db.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT file_path FROM public.explain_viewed_files
			WHERE workspace_id = $1 AND user_id = $2 AND repository_id = $3 AND pull_number = $4
		`, wsID, userID, repoID, pullNumber)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var fp string
			if err := rows.Scan(&fp); err != nil {
				return err
			}
			out = append(out, fp)
		}
		return rows.Err()
	})
	if out == nil {
		out = []string{}
	}
	return out, err
}

// GetUserPreferences returns saved Explain workspace preferences or canonical defaults.
func (s *PostgresStore) GetUserPreferences(ctx context.Context, wsID, userID uuid.UUID) (*ExplainUserPreferences, error) {
	prefs := &ExplainUserPreferences{
		WorkspaceID:        wsID,
		UserID:             userID,
		DiffMode:           "semantic",
		DiffLayout:         "split",
		CollapseComplexity: "low",
		IgnoreWhitespace:   false,
		PreferencesJSON:    map[string]any{},
		UpdatedAt:          time.Now().UTC(),
	}
	if s == nil || s.db == nil {
		return prefs, nil
	}
	err := s.db.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		var raw []byte
		err := tx.QueryRow(ctx, `
			SELECT diff_mode, diff_layout, collapse_complexity, ignore_whitespace, preferences_json, updated_at
			FROM public.explain_user_preferences
			WHERE workspace_id = $1 AND user_id = $2
		`, wsID, userID).Scan(&prefs.DiffMode, &prefs.DiffLayout, &prefs.CollapseComplexity, &prefs.IgnoreWhitespace, &raw, &prefs.UpdatedAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		_ = json.Unmarshal(raw, &prefs.PreferencesJSON)
		return nil
	})
	return prefs, err
}

// SaveUserPreferences upserts Explain workspace preferences for a user.
func (s *PostgresStore) SaveUserPreferences(ctx context.Context, p ExplainUserPreferences) (*ExplainUserPreferences, error) {
	if p.PreferencesJSON == nil {
		p.PreferencesJSON = map[string]any{}
	}
	p.UpdatedAt = time.Now().UTC()
	raw, _ := json.Marshal(p.PreferencesJSON)
	err := s.db.ExecWithTenant(ctx, p.WorkspaceID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO public.explain_user_preferences (
				workspace_id, user_id, diff_mode, diff_layout, collapse_complexity,
				ignore_whitespace, preferences_json, updated_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7::jsonb, $8)
			ON CONFLICT (workspace_id, user_id) DO UPDATE SET
				diff_mode = EXCLUDED.diff_mode,
				diff_layout = EXCLUDED.diff_layout,
				collapse_complexity = EXCLUDED.collapse_complexity,
				ignore_whitespace = EXCLUDED.ignore_whitespace,
				preferences_json = EXCLUDED.preferences_json,
				updated_at = EXCLUDED.updated_at
		`, p.WorkspaceID, p.UserID, p.DiffMode, p.DiffLayout, p.CollapseComplexity, p.IgnoreWhitespace, string(raw), p.UpdatedAt)
		return err
	})
	return &p, err
}

// UpsertUserSCMOAuthToken stores the acting user's encrypted personal SCM OAuth token.
func (s *PostgresStore) UpsertUserSCMOAuthToken(ctx context.Context, wsID, userID uuid.UUID, provider, login, extUserID, tokenEnc, scopes string, expiresAt *time.Time) error {
	if s == nil || s.db == nil || wsID == uuid.Nil || userID == uuid.Nil || strings.TrimSpace(tokenEnc) == "" {
		return nil
	}
	return s.db.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO public.user_scm_oauth_tokens (
				workspace_id, user_id, provider, account_login, external_user_id,
				access_token_enc, scopes, expires_at, created_at, updated_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, now(), now())
			ON CONFLICT (workspace_id, user_id, provider) DO UPDATE SET
				account_login = CASE WHEN EXCLUDED.account_login <> '' THEN EXCLUDED.account_login ELSE user_scm_oauth_tokens.account_login END,
				external_user_id = CASE WHEN EXCLUDED.external_user_id <> '' THEN EXCLUDED.external_user_id ELSE user_scm_oauth_tokens.external_user_id END,
				access_token_enc = EXCLUDED.access_token_enc,
				scopes = EXCLUDED.scopes,
				expires_at = EXCLUDED.expires_at,
				updated_at = now()
		`, wsID, userID, strings.ToLower(strings.TrimSpace(provider)), login, extUserID, tokenEnc, scopes, expiresAt)
		return err
	})
}

// GetUserSCMOAuthToken fetches the acting user's encrypted personal SCM OAuth token (never org-wide tokens).
func (s *PostgresStore) GetUserSCMOAuthToken(ctx context.Context, wsID, userID uuid.UUID, provider string) (tokenEnc string, accountLogin string, err error) {
	if s == nil || s.db == nil || wsID == uuid.Nil || userID == uuid.Nil {
		return "", "", nil
	}
	err = s.db.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		qErr := tx.QueryRow(ctx, `
			SELECT access_token_enc, account_login
			FROM public.user_scm_oauth_tokens
			WHERE workspace_id = $1 AND user_id = $2 AND provider = $3
			  AND (expires_at IS NULL OR expires_at > now())
		`, wsID, userID, strings.ToLower(strings.TrimSpace(provider))).Scan(&tokenEnc, &accountLogin)
		if errors.Is(qErr, pgx.ErrNoRows) {
			return nil
		}
		return qErr
	})
	return tokenEnc, accountLogin, err
}

func nonNilStrings(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}

func nonNilAttention(v []AttentionItem) []AttentionItem {
	if v == nil {
		return []AttentionItem{}
	}
	return v
}

func nonNilSemanticDiffs(v []FileSemanticDiff) []FileSemanticDiff {
	if v == nil {
		return []FileSemanticDiff{}
	}
	return v
}

func nonNilFileRanges(v []LayerFileRange) []LayerFileRange {
	if v == nil {
		return []LayerFileRange{}
	}
	return v
}
