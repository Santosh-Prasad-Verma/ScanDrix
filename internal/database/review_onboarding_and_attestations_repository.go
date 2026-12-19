package database

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/provenance/intoto"
	"github.com/scandrix/backend/pkg/models"
	"strings"
	"time"
)

// CreateWorkspaceWithUser atomically provisions a workspace, owner user account, and profile in a single transaction.
func (r *Repository) CreateWorkspaceWithUser(ctx context.Context, ws *models.Workspace, email, passwordHash, role, displayName string) (*UserRecord, error) {
	return r.CreateWorkspaceWithUserAndStatus(ctx, ws, email, passwordHash, role, displayName, "active")
}

// CreateWorkspaceWithUserAndStatus atomically provisions a workspace, owner user account
// with the requested initial status ("active" or "pending_email"), canonical_email uniqueness,
// profile, baseline Community license, and complimentary trial in one transaction.
func (r *Repository) CreateWorkspaceWithUserAndStatus(ctx context.Context, ws *models.Workspace, email, passwordHash, role, displayName, initialStatus string) (*UserRecord, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil, errors.New("database repository unavailable")
	}

	if ws.ID == uuid.Nil {
		ws.ID = uuid.New()
	}
	now := time.Now().UTC()
	ws.CreatedAt = now
	ws.UpdatedAt = now
	if ws.Status == "" {
		ws.Status = models.TenantStatusActive
	}
	if role == "" {
		role = "owner"
	}
	if strings.TrimSpace(displayName) == "" {
		displayName = email
	}
	if strings.TrimSpace(initialStatus) == "" {
		initialStatus = "active"
	}
	if initialStatus != "active" && initialStatus != "pending_email" {
		return nil, fmt.Errorf("invalid initial user status: %q", initialStatus)
	}
	canonicalEmail := canonicalEmailForDB(email)

	var userRecord UserRecord
	err := r.client.ExecWithTenant(ctx, ws.ID, func(tx pgx.Tx) error {
		// 1. Insert Workspace
		queryWS := `
			INSERT INTO workspaces (id, slug, name, status, created_at, updated_at)
			VALUES ($1, $2, $3, $4, $5, $6);
		`
		if _, err := tx.Exec(ctx, queryWS, ws.ID, ws.Slug, ws.Name, ws.Status, ws.CreatedAt, ws.UpdatedAt); err != nil {
			return fmt.Errorf("failed creating workspace: %w", err)
		}

		// 2. Insert User linked to Workspace with canonical_email uniqueness and explicit initial status
		newUserID := uuid.New()
		queryUser := `
			INSERT INTO users (uuid, email, canonical_email, password, role, status, organization_id, "createdAt", "updatedAt")
			VALUES ($1, $2, $3, $4, $5::users_role_enum, $6::users_status_enum, $7, now(), now())
			RETURNING uuid, email, password, role, status, organization_id, "createdAt", "updatedAt";
		`
		err := tx.QueryRow(ctx, queryUser, newUserID, email, canonicalEmail, passwordHash, role, initialStatus, ws.ID).Scan(
			&userRecord.UUID, &userRecord.Email, &userRecord.Password, &userRecord.Role,
			&userRecord.Status, &userRecord.OrganizationID, &userRecord.CreatedAt, &userRecord.UpdatedAt,
		)
		if err != nil {
			if isUniqueViolation(err) {
				return fmt.Errorf("%w: %v", ErrDuplicateEmail, err)
			}
			return fmt.Errorf("failed creating user account: %w", err)
		}

		// 3. Insert Initial Account Profile
		queryProfile := `
			INSERT INTO account_profiles (id, workspace_id, email, display_name, role, last_active_at, created_at, updated_at)
			VALUES (gen_random_uuid(), $1, $2, $3, UPPER($4), now(), now(), now())
			ON CONFLICT (workspace_id, email) DO UPDATE SET last_active_at = now(), updated_at = now();
		`
		if _, err := tx.Exec(ctx, queryProfile, ws.ID, email, displayName, role); err != nil {
			return fmt.Errorf("failed creating account profile: %w", err)
		}

		// 4. Provision default Community organization_licenses record
		defaultLicenseKey := fmt.Sprintf("COMMUNITY-%s", ws.ID.String())
		featuresJSON, _ := json.Marshal([]string{"pr_reviews", "basic_rules", "community_models"})
		expiresAt := time.Now().UTC().AddDate(10, 0, 0) // 10-year baseline for community tier
		queryLicense := `
			INSERT INTO organization_licenses (
				id, workspace_id, license_key, organization_name, plan_tier,
				total_seats, allocated_seats, expires_at, is_air_gapped, features_enabled,
				activated_at, updated_at
			) VALUES ($1, $2, $3, $4, 'COMMUNITY', 5, 1, $5, false, $6, now(), now())
			ON CONFLICT (license_key) DO NOTHING;
		`
		if _, err := tx.Exec(ctx, queryLicense, uuid.New(), ws.ID, defaultLicenseKey, ws.Name, expiresAt, string(featuresJSON)); err != nil {
			return fmt.Errorf("failed provisioning initial organization license: %w", err)
		}

		// 5. Provision 14-day complimentary Team-parity trial when workspace_trials exists.
		var hasTrialsTable bool
		if err := tx.QueryRow(ctx, `SELECT to_regclass('workspace_trials') IS NOT NULL`).Scan(&hasTrialsTable); err == nil && hasTrialsTable {
			queryTrial := `
				INSERT INTO workspace_trials (
					workspace_id, plan_tier, started_at, ends_at,
					trial_review_credits_total, trial_review_credits_used,
					trial_credit_tier, unlocks, byok, updated_at
				) VALUES ($1, 'TEAM', now(), now() + interval '14 days', 5, 0, 'base', '[]'::jsonb, false, now())
				ON CONFLICT (workspace_id) DO NOTHING;
			`
			if _, err := tx.Exec(ctx, queryTrial, ws.ID); err != nil {
				return fmt.Errorf("failed provisioning initial workspace trial: %w", err)
			}
			var hasLedger bool
			if lErr := tx.QueryRow(ctx, `SELECT to_regclass('public.trial_scm_identities') IS NOT NULL`).Scan(&hasLedger); lErr == nil && hasLedger {
				_, _ = tx.Exec(ctx, `
					INSERT INTO public.trial_scm_identities (
						provider, identity_type, identity_hash,
						first_workspace_id, first_claimed_at,
						last_seen_workspace_id, last_seen_at
					) VALUES ('scandrix', 'user_uuid', $1, $2, NOW(), $2, NOW())
					ON CONFLICT (provider, identity_type, identity_hash) DO NOTHING
				`, HashSCMIdentity("scandrix", "user_uuid", newUserID.String()), ws.ID)
			}
		}

		return nil
	})

	if err != nil {
		return nil, err
	}
	return &userRecord, nil
}

// ListWorkspaces retrieves all active workspaces across the platform.
func (r *Repository) ListWorkspaces(ctx context.Context) ([]models.Workspace, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return []models.Workspace{}, nil
	}

	query := `
		SELECT id, slug, name, status, created_at, updated_at
		FROM workspaces
		WHERE status = 'ACTIVE'
		ORDER BY created_at ASC;
	`
	// SECURITY: this returns every active workspace with no per-user filter.
	// Only cross-tenant worker/cron jobs may call ListWorkspaces (API callers
	// must use ListWorkspacesForUser).
	// Rows are consumed inside the transaction: returning pgx.Rows from the
	// closure and iterating after commit fails with "conn busy".
	var list []models.Workspace
	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, query)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var w models.Workspace
			if err := rows.Scan(&w.ID, &w.Slug, &w.Name, &w.Status, &w.CreatedAt, &w.UpdatedAt); err != nil {
				return err
			}
			list = append(list, w)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("failed listing workspaces: %w", err)
	}
	return list, nil
}

// PendingApprovalRecord represents a review eligible for automated PR approval.
type PendingApprovalRecord struct {
	ReviewID      uuid.UUID `json:"review_id"`
	WorkspaceID   uuid.UUID `json:"workspace_id"`
	RepositoryID  uuid.UUID `json:"repository_id"`
	PullNumber    int       `json:"pull_number"`
	Title         string    `json:"title"`
	HeadSHA       string    `json:"head_sha"`
	BaseSHA       string    `json:"base_sha"`
	FindingsCount int       `json:"findings_count"`
	CriticalCount int       `json:"critical_count"`
	HighCount     int       `json:"high_count"`
}

// GetPendingApprovalReviews queries reviews in COMPLETED state with zero critical/high blockers.
func (r *Repository) GetPendingApprovalReviews(ctx context.Context, limit int) ([]PendingApprovalRecord, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return []PendingApprovalRecord{}, nil
	}
	if limit <= 0 || limit > 100 {
		limit = 20
	}

	query := `
		SELECT 
			r.id, r.workspace_id, r.repository_id, r.pull_number, r.title, r.head_sha, r.base_sha, r.findings_count,
			COALESCE(SUM(CASE WHEN UPPER(f.severity) = 'CRITICAL' THEN 1 ELSE 0 END), 0) AS critical_count,
			COALESCE(SUM(CASE WHEN UPPER(f.severity) = 'HIGH' THEN 1 ELSE 0 END), 0) AS high_count
		FROM pull_request_reviews r
		LEFT JOIN code_findings f ON f.review_id = r.id AND f.workspace_id = r.workspace_id
		WHERE r.state = 'COMPLETED'
		  AND r.created_at >= NOW() - INTERVAL '7 days'
		GROUP BY r.id, r.workspace_id, r.repository_id, r.pull_number, r.title, r.head_sha, r.base_sha, r.findings_count
		HAVING COALESCE(SUM(CASE WHEN UPPER(f.severity) IN ('CRITICAL', 'HIGH') THEN 1 ELSE 0 END), 0) = 0
		ORDER BY r.created_at DESC
		LIMIT $1;
	`

	// Cross-tenant by design: a global approval queue drained by a worker.
	// Rows are consumed inside the transaction: returning pgx.Rows from the
	// closure and iterating after commit fails with "conn busy".
	var results []PendingApprovalRecord
	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, query, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var p PendingApprovalRecord
			if err := rows.Scan(
				&p.ReviewID, &p.WorkspaceID, &p.RepositoryID, &p.PullNumber,
				&p.Title, &p.HeadSHA, &p.BaseSHA, &p.FindingsCount,
				&p.CriticalCount, &p.HighCount,
			); err != nil {
				return err
			}
			results = append(results, p)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("failed querying pending approval reviews: %w", err)
	}
	return results, nil
}

// RecordReviewApproval logs an automated review approval event in the outbox and audit log.
func (r *Repository) RecordReviewApproval(ctx context.Context, wsID, reviewID uuid.UUID, pullNumber int, reason string) error {
	if r == nil || r.client == nil {
		return nil
	}

	payload, _ := json.Marshal(map[string]any{
		"review_id":    reviewID.String(),
		"workspace_id": wsID.String(),
		"pull_number":  pullNumber,
		"reason":       reason,
		"approved_at":  time.Now().UTC().Format(time.RFC3339),
	})

	outbox := &models.OutboxRecord{
		ID:          uuid.New(),
		WorkspaceID: wsID,
		EventType:   "pull_request.approved",
		Payload:     payload,
		Status:      models.OutboxPending,
		CreatedAt:   time.Now().UTC(),
	}

	return r.InsertOutboxEvent(ctx, outbox)
}

// SyncFindingFeedbackSentiment aggregates feedback sentiment to tune rule confidence weights.
func (r *Repository) SyncFindingFeedbackSentiment(ctx context.Context, wsID uuid.UUID) (int64, error) {
	if r == nil || r.client == nil {
		return 0, nil
	}

	query := `
		INSERT INTO warehouse_domain_events (
			id, workspace_id, aggregate_id, aggregate_type, event_type, version, payload, metadata, occurred_at, created_at
		)
		SELECT 
			gen_random_uuid(), f.workspace_id, f.finding_id, 'finding_feedback', 'feedback.sentiment.synced', 1,
			json_build_object(
				'sentiment', f.sentiment,
				'comment', f.comment,
				'synced_at', NOW()
			),
			'{}'::jsonb,
			NOW(),
			NOW()
		FROM finding_feedback f
		WHERE f.workspace_id = $1 AND f.created_at >= NOW() - INTERVAL '24 hours'
		ON CONFLICT DO NOTHING;
	`
	var affected int64
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, query, wsID)
		if err == nil {
			affected = tag.RowsAffected()
		}
		return err
	})
	return affected, err
}

// InsertReviewAttestation stores a cryptographically signed DSSE attestation envelope.
func (r *Repository) InsertReviewAttestation(ctx context.Context, rec intoto.AttestationRecord) error {
	if r == nil || r.client == nil {
		return nil
	}

	envBytes, err := json.Marshal(rec.Envelope)
	if err != nil {
		return fmt.Errorf("failed serializing attestation envelope: %w", err)
	}

	if rec.ID == uuid.Nil {
		rec.ID = uuid.New()
	}
	if rec.CreatedAt.IsZero() {
		rec.CreatedAt = time.Now().UTC()
	}

	query := `
		INSERT INTO review_attestations (
			id, workspace_id, review_id, predicate_type, decision, key_id, envelope_json, created_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7::jsonb, $8)
		ON CONFLICT (workspace_id, review_id, predicate_type)
		DO UPDATE SET
			decision = EXCLUDED.decision,
			key_id = EXCLUDED.key_id,
			envelope_json = EXCLUDED.envelope_json,
			created_at = EXCLUDED.created_at;
	`

	return r.client.ExecWithTenant(ctx, rec.WorkspaceID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, query,
			rec.ID, rec.WorkspaceID, rec.ReviewID, rec.PredicateType, rec.Decision, rec.KeyID, string(envBytes), rec.CreatedAt,
		)
		return err
	})
}

// GetReviewAttestations retrieves all cryptographic attestations for a given review.
func (r *Repository) GetReviewAttestations(ctx context.Context, wsID, reviewID uuid.UUID) ([]intoto.AttestationRecord, error) {
	if r == nil || r.client == nil {
		return []intoto.AttestationRecord{}, nil
	}

	query := `
		SELECT id, workspace_id, review_id, predicate_type, decision, key_id, envelope_json, created_at
		FROM review_attestations
		WHERE workspace_id = $1 AND review_id = $2
		ORDER BY created_at DESC;
	`

	var records []intoto.AttestationRecord
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, query, wsID, reviewID)
		if err != nil {
			return err
		}
		defer rows.Close()

		for rows.Next() {
			var rec intoto.AttestationRecord
			var envBytes []byte
			if err := rows.Scan(
				&rec.ID, &rec.WorkspaceID, &rec.ReviewID, &rec.PredicateType,
				&rec.Decision, &rec.KeyID, &envBytes, &rec.CreatedAt,
			); err != nil {
				return err
			}
			if len(envBytes) > 0 {
				_ = json.Unmarshal(envBytes, &rec.Envelope)
			}
			records = append(records, rec)
		}
		return rows.Err()
	})

	return records, err
}

// GetLatestReviewAttestation returns the most recent in-toto / SLSA attestation for a review.
func (r *Repository) GetLatestReviewAttestation(ctx context.Context, wsID, reviewID uuid.UUID) (*intoto.AttestationRecord, error) {
	records, err := r.GetReviewAttestations(ctx, wsID, reviewID)
	if err != nil {
		return nil, err
	}
	if len(records) == 0 {
		return nil, nil
	}
	return &records[0], nil
}
