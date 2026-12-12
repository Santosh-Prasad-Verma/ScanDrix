package database

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// ErrInstructionSourceNotFound is returned when an instruction source does not exist within the tenant.
var ErrInstructionSourceNotFound = errors.New("instruction file source not found")

// InstructionFileSourceRecord stores discovered instruction file provenance and extracted rule state.
type InstructionFileSourceRecord struct {
	ID                   uuid.UUID       `json:"id"`
	WorkspaceID          uuid.UUID       `json:"workspaceId"`
	RepositoryID         string          `json:"repositoryId"`
	SourcePath           string          `json:"sourcePath"`
	SourceKind           string          `json:"sourceKind"`
	Subdir               string          `json:"subdir"`
	ContentHash          string          `json:"contentHash"`
	ExtractionConfidence float64         `json:"extractionConfidence"`
	ApprovalStatus       string          `json:"approvalStatus"`
	ApprovedBy           *uuid.UUID      `json:"approvedBy,omitempty"`
	ApprovedAt           *time.Time      `json:"approvedAt,omitempty"`
	ScopedPathGlobs      []string        `json:"scopedPathGlobs"`
	ExtractedRules       json.RawMessage `json:"extractedRules"`
	CreatedAt            time.Time       `json:"createdAt"`
	UpdatedAt            time.Time       `json:"updatedAt"`
}

// UpsertInstructionSource persists or refreshes a discovered instruction file source inside a tenant RLS transaction.
// Content-hash changes reset prior APPROVAL back to PENDING unless native AUTO.
func (r *Repository) UpsertInstructionSource(ctx context.Context, rec *InstructionFileSourceRecord) error {
	if r == nil || r.client == nil || r.client.Pool == nil || rec == nil {
		return nil
	}
	if rec.ID == uuid.Nil {
		rec.ID = uuid.New()
	}
	globsJSON, err := json.Marshal(rec.ScopedPathGlobs)
	if err != nil {
		return fmt.Errorf("marshal scoped path globs: %w", err)
	}
	rulesJSON := rec.ExtractedRules
	if len(rulesJSON) == 0 {
		rulesJSON = json.RawMessage(`[]`)
	}

	return WithTenantTxVoid(ctx, r.client.Pool, rec.WorkspaceID, func(tx pgx.Tx) error {
		_, execErr := tx.Exec(ctx, `
			INSERT INTO public.instruction_file_sources (
				id, workspace_id, repository_id, source_path, source_kind, subdir,
				content_hash, extraction_confidence, approval_status, scoped_path_globs, extracted_rules
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10::jsonb, $11::jsonb)
			ON CONFLICT (workspace_id, repository_id, source_path) DO UPDATE SET
				source_kind = EXCLUDED.source_kind,
				subdir = EXCLUDED.subdir,
				extraction_confidence = EXCLUDED.extraction_confidence,
				scoped_path_globs = EXCLUDED.scoped_path_globs,
				extracted_rules = EXCLUDED.extracted_rules,
				approval_status = CASE
					WHEN instruction_file_sources.content_hash = EXCLUDED.content_hash THEN instruction_file_sources.approval_status
					ELSE EXCLUDED.approval_status
				END,
				approved_by = CASE
					WHEN instruction_file_sources.content_hash = EXCLUDED.content_hash THEN instruction_file_sources.approved_by
					ELSE NULL
				END,
				approved_at = CASE
					WHEN instruction_file_sources.content_hash = EXCLUDED.content_hash THEN instruction_file_sources.approved_at
					ELSE NULL
				END,
				content_hash = EXCLUDED.content_hash,
				updated_at = now()
		`, rec.ID, rec.WorkspaceID, rec.RepositoryID, rec.SourcePath, rec.SourceKind, rec.Subdir,
			rec.ContentHash, rec.ExtractionConfidence, rec.ApprovalStatus, string(globsJSON), string(rulesJSON))
		return execErr
	})
}

// ListInstructionSources lists discovered instruction files for a workspace (and optional repository / status).
func (r *Repository) ListInstructionSources(ctx context.Context, wsID uuid.UUID, repoID, status string, limit int) ([]InstructionFileSourceRecord, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return []InstructionFileSourceRecord{}, nil
	}
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	return WithTenantTx(ctx, r.client.Pool, wsID, func(tx pgx.Tx) ([]InstructionFileSourceRecord, error) {
		rows, err := tx.Query(ctx, `
			SELECT id, workspace_id, repository_id, source_path, source_kind, subdir,
			       content_hash, extraction_confidence::float8, approval_status,
			       approved_by, approved_at, scoped_path_globs, extracted_rules,
			       created_at, updated_at
			FROM public.instruction_file_sources
			WHERE workspace_id = $1
			  AND ($2 = '' OR repository_id = $2)
			  AND ($3 = '' OR approval_status = $3)
			ORDER BY updated_at DESC, source_path ASC
			LIMIT $4
		`, wsID, repoID, status, limit)
		if err != nil {
			return nil, err
		}
		defer rows.Close()

		var out []InstructionFileSourceRecord
		for rows.Next() {
			var rec InstructionFileSourceRecord
			var globsRaw []byte
			if scanErr := rows.Scan(
				&rec.ID, &rec.WorkspaceID, &rec.RepositoryID, &rec.SourcePath, &rec.SourceKind, &rec.Subdir,
				&rec.ContentHash, &rec.ExtractionConfidence, &rec.ApprovalStatus,
				&rec.ApprovedBy, &rec.ApprovedAt, &globsRaw, &rec.ExtractedRules,
				&rec.CreatedAt, &rec.UpdatedAt,
			); scanErr != nil {
				return nil, scanErr
			}
			_ = json.Unmarshal(globsRaw, &rec.ScopedPathGlobs)
			out = append(out, rec)
		}
		return out, rows.Err()
	})
}

// SetInstructionSourceApproval approves or rejects a discovered instruction source cleanly under RLS.
func (r *Repository) SetInstructionSourceApproval(ctx context.Context, wsID, sourceID, actorID uuid.UUID, status string) (*InstructionFileSourceRecord, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil, ErrInstructionSourceNotFound
	}
	if status != "APPROVED" && status != "REJECTED" {
		return nil, fmt.Errorf("invalid instruction source approval status %q", status)
	}
	return WithTenantTx(ctx, r.client.Pool, wsID, func(tx pgx.Tx) (*InstructionFileSourceRecord, error) {
		var rec InstructionFileSourceRecord
		var globsRaw []byte
		err := tx.QueryRow(ctx, `
			UPDATE public.instruction_file_sources
			SET approval_status = $3,
			    approved_by = $4,
			    approved_at = now(),
			    updated_at = now()
			WHERE workspace_id = $1 AND id = $2
			RETURNING id, workspace_id, repository_id, source_path, source_kind, subdir,
			          content_hash, extraction_confidence::float8, approval_status,
			          approved_by, approved_at, scoped_path_globs, extracted_rules,
			          created_at, updated_at
		`, wsID, sourceID, status, actorID).Scan(
			&rec.ID, &rec.WorkspaceID, &rec.RepositoryID, &rec.SourcePath, &rec.SourceKind, &rec.Subdir,
			&rec.ContentHash, &rec.ExtractionConfidence, &rec.ApprovalStatus,
			&rec.ApprovedBy, &rec.ApprovedAt, &globsRaw, &rec.ExtractedRules,
			&rec.CreatedAt, &rec.UpdatedAt,
		)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrInstructionSourceNotFound
		}
		if err != nil {
			return nil, err
		}
		_ = json.Unmarshal(globsRaw, &rec.ScopedPathGlobs)
		return &rec, nil
	})
}
