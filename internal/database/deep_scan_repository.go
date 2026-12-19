package database

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/scan"
)

// SecurityScanBudget captures budget constraints for a Deep Scan run or schedule.
type SecurityScanBudget struct {
	MaxUsd    *float64 `json:"maxUsd,omitempty"`
	MaxTokens *int64   `json:"maxTokens,omitempty"`
}

// SecurityScanSpend captures metered spend and token consumption for a Deep Scan.
type SecurityScanSpend struct {
	Usd          float64 `json:"usd"`
	InputTokens  int64   `json:"inputTokens"`
	OutputTokens int64   `json:"outputTokens"`
	Requests     int     `json:"requests"`
}

// SecurityScanRecord models the API response shape for Deep Scan runs.
type SecurityScanRecord struct {
	UUID            string              `json:"uuid"`
	OrganizationID  string              `json:"organizationId"`
	TeamID          string              `json:"teamId"`
	Repository      SecurityScanRepoRef `json:"repository"`
	Status          string              `json:"status"`
	Budget          SecurityScanBudget  `json:"budget"`
	Spend           SecurityScanSpend   `json:"spend"`
	CommitSha       *string             `json:"commitSha,omitempty"`
	ParentScanID    *string             `json:"parentScanId,omitempty"`
	Coverage        json.RawMessage     `json:"coverage,omitempty"`
	ThreatModel     json.RawMessage     `json:"threatModel,omitempty"`
	Outcome         json.RawMessage     `json:"outcome,omitempty"`
	CheckpointState json.RawMessage     `json:"checkpointState,omitempty"`
	EngineTelemetry json.RawMessage     `json:"engineTelemetry,omitempty"`
	ErrorMessage    *string             `json:"errorMessage,omitempty"`
	Mode            string              `json:"mode"`
	ModelID         *string             `json:"modelId,omitempty"`
	StartedAt       *string             `json:"startedAt,omitempty"`
	CompletedAt     *string             `json:"completedAt,omitempty"`
	CreatedAt       string              `json:"createdAt"`
	UpdatedAt       string              `json:"updatedAt"`
}

// SecurityScanRepoRef describes the repository scanned.
type SecurityScanRepoRef struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	FullName      string `json:"fullName"`
	Platform      string `json:"platform"`
	DefaultBranch string `json:"defaultBranch"`
}

// SecurityScanScheduleRecord models a persisted recurring Deep Scan schedule.
type SecurityScanScheduleRecord struct {
	UUID       string                   `json:"uuid"`
	TeamID     string                   `json:"teamId"`
	Repository SecurityScanScheduleRepo `json:"repository"`
	Cadence    string                   `json:"cadence"`
	Budget     SecurityScanBudget       `json:"budget"`
	Mode       string                   `json:"mode"`
	ModelID    *string                  `json:"modelId,omitempty"`
	Enabled    bool                     `json:"enabled"`
	NextRunAt  string                   `json:"nextRunAt"`
	LastRunAt  *string                  `json:"lastRunAt,omitempty"`
	LastScanID *string                  `json:"lastScanId,omitempty"`
	LastError  *string                  `json:"lastError,omitempty"`
}

// SecurityScanScheduleRepo describes the repository reference on a schedule.
type SecurityScanScheduleRepo struct {
	Platform string `json:"platform"`
	Host     string `json:"host"`
	ID       string `json:"id"`
	Name     string `json:"name,omitempty"`
}

// ListSecurityScans returns recent Deep Scans for a workspace, newest first.
func (r *Repository) ListSecurityScans(ctx context.Context, wsID uuid.UUID, limit int) ([]SecurityScanRecord, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("database client unavailable")
	}
	if limit <= 0 || limit > 100 {
		limit = 20
	}

	out := make([]SecurityScanRecord, 0)
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT
				s.id, s.workspace_id, COALESCE(s.team_id::text, ''),
				tr.id::text, tr.namespace_path, tr.provider, tr.default_branch,
				s.status, s.mode, s.model_id, s.max_usd, s.max_tokens,
				s.spend_usd::float8, s.input_tokens, s.output_tokens, s.requests,
				s.commit_sha, s.parent_scan_id, s.coverage, s.threat_model, s.outcome, s.checkpoint_state, s.engine_telemetry, s.error_message,
				s.started_at, s.completed_at, s.created_at, s.updated_at
			FROM security_scans s
			JOIN tracked_repositories tr ON tr.id = s.repository_id
			WHERE s.workspace_id = $1
			ORDER BY s.created_at DESC
			LIMIT $2
		`, wsID, limit)
		if err != nil {
			return err
		}
		defer rows.Close()

		for rows.Next() {
			rec, err := scanSecurityScanRow(rows)
			if err != nil {
				return err
			}
			out = append(out, rec)
		}
		return rows.Err()
	})
	return out, err
}

// GetSecurityScan returns a single Deep Scan by ID.
func (r *Repository) GetSecurityScan(ctx context.Context, wsID, scanID uuid.UUID) (*SecurityScanRecord, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("database client unavailable")
	}

	var rec SecurityScanRecord
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `
			SELECT
				s.id, s.workspace_id, COALESCE(s.team_id::text, ''),
				tr.id::text, tr.namespace_path, tr.provider, tr.default_branch,
				s.status, s.mode, s.model_id, s.max_usd, s.max_tokens,
				s.spend_usd::float8, s.input_tokens, s.output_tokens, s.requests,
				s.commit_sha, s.parent_scan_id, s.coverage, s.threat_model, s.outcome, s.checkpoint_state, s.engine_telemetry, s.error_message,
				s.started_at, s.completed_at, s.created_at, s.updated_at
			FROM security_scans s
			JOIN tracked_repositories tr ON tr.id = s.repository_id
			WHERE s.workspace_id = $1 AND s.id = $2
		`, wsID, scanID)
		var scanErr error
		rec, scanErr = scanSecurityScanRow(row)
		return scanErr
	})
	if err != nil {
		return nil, err
	}
	return &rec, nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanSecurityScanRow(row rowScanner) (SecurityScanRecord, error) {
	var (
		id, wsID, repoID                    uuid.UUID
		teamID, nsPath, provider, defBranch string
		status, mode                        string
		modelID, commitSha, errMsg          *string
		parentScanID                        *uuid.UUID
		maxUsd                              *float64
		maxTokens                           *int64
		spendUsd                            float64
		inputTok, outputTok                 int64
		reqs                                int
		coverage, threatModel, outcome      []byte
		checkpointState, engineTelemetry    []byte
		startedAt, completedAt              *time.Time
		createdAt, updatedAt                time.Time
	)
	if err := row.Scan(
		&id, &wsID, &teamID,
		&repoID, &nsPath, &provider, &defBranch,
		&status, &mode, &modelID, &maxUsd, &maxTokens,
		&spendUsd, &inputTok, &outputTok, &reqs,
		&commitSha, &parentScanID, &coverage, &threatModel, &outcome, &checkpointState, &engineTelemetry, &errMsg,
		&startedAt, &completedAt, &createdAt, &updatedAt,
	); err != nil {
		return SecurityScanRecord{}, err
	}

	name := nsPath
	if idx := lastSlashIndex(nsPath); idx >= 0 && idx+1 < len(nsPath) {
		name = nsPath[idx+1:]
	}

	rec := SecurityScanRecord{
		UUID:           id.String(),
		OrganizationID: wsID.String(),
		TeamID:         teamID,
		Repository: SecurityScanRepoRef{
			ID:            repoID.String(),
			Name:          name,
			FullName:      nsPath,
			Platform:      provider,
			DefaultBranch: defBranch,
		},
		Status: status,
		Budget: SecurityScanBudget{MaxUsd: maxUsd, MaxTokens: maxTokens},
		Spend: SecurityScanSpend{
			Usd:          spendUsd,
			InputTokens:  inputTok,
			OutputTokens: outputTok,
			Requests:     reqs,
		},
		CommitSha:    commitSha,
		ErrorMessage: errMsg,
		Mode:         mode,
		ModelID:      modelID,
		CreatedAt:    createdAt.UTC().Format(time.RFC3339),
		UpdatedAt:    updatedAt.UTC().Format(time.RFC3339),
	}
	if parentScanID != nil {
		ps := parentScanID.String()
		rec.ParentScanID = &ps
	}
	if len(coverage) > 0 && string(coverage) != "{}" {
		rec.Coverage = coverage
	}
	if len(threatModel) > 0 && string(threatModel) != "{}" {
		rec.ThreatModel = threatModel
	}
	if len(outcome) > 0 && string(outcome) != "{}" {
		rec.Outcome = outcome
	}
	if len(checkpointState) > 0 && string(checkpointState) != "{}" {
		rec.CheckpointState = checkpointState
	}
	if len(engineTelemetry) > 0 && string(engineTelemetry) != "{}" {
		rec.EngineTelemetry = engineTelemetry
	}
	if startedAt != nil {
		s := startedAt.UTC().Format(time.RFC3339)
		rec.StartedAt = &s
	}
	if completedAt != nil {
		s := completedAt.UTC().Format(time.RFC3339)
		rec.CompletedAt = &s
	}
	return rec, nil
}

func lastSlashIndex(s string) int {
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] == '/' {
			return i
		}
	}
	return -1
}

// CreateSecurityScan inserts a queued Deep Scan row.
func (r *Repository) CreateSecurityScan(
	ctx context.Context,
	wsID uuid.UUID,
	teamID *uuid.UUID,
	repoID uuid.UUID,
	mode string,
	modelID *string,
	maxUsd *float64,
	maxTokens *int64,
) (*SecurityScanRecord, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("database client unavailable")
	}
	if mode != "full" {
		mode = "incremental"
	}

	scanID := uuid.New()
	now := time.Now().UTC()
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO security_scans (
				id, workspace_id, team_id, repository_id, status, mode, model_id,
				max_usd, max_tokens, started_at, created_at, updated_at
			) VALUES ($1, $2, $3, $4, 'running', $5, $6, $7, $8, $9, $9, $9)
		`, scanID, wsID, teamID, repoID, mode, modelID, maxUsd, maxTokens, now)
		return err
	})
	if err != nil {
		return nil, err
	}
	return r.GetSecurityScan(ctx, wsID, scanID)
}

// UpdateSecurityScanResult updates scan status, coverage, outcome, and spend metrics.
func (r *Repository) UpdateSecurityScanResult(
	ctx context.Context,
	wsID, scanID uuid.UUID,
	status string,
	commitSha *string,
	coverageJSON, outcomeJSON []byte,
	spendUsd float64,
	inputTokens, outputTokens int64,
	requests int,
	errMessage *string,
) error {
	return r.UpdateSecurityScanResultWithThreatModel(
		ctx, wsID, scanID, status, commitSha, coverageJSON, nil, outcomeJSON,
		spendUsd, inputTokens, outputTokens, requests, errMessage,
	)
}

// UpdateSecurityScanResultWithThreatModel persists scan telemetry plus the point-in-time threat model snapshot.
func (r *Repository) UpdateSecurityScanResultWithThreatModel(
	ctx context.Context,
	wsID, scanID uuid.UUID,
	status string,
	commitSha *string,
	coverageJSON, threatModelJSON, outcomeJSON []byte,
	spendUsd float64,
	inputTokens, outputTokens int64,
	requests int,
	errMessage *string,
) error {
	if r == nil || r.client == nil {
		return fmt.Errorf("database client unavailable")
	}
	if len(coverageJSON) == 0 {
		coverageJSON = []byte("{}")
	}
	if len(threatModelJSON) == 0 {
		threatModelJSON = []byte("{}")
	}
	if len(outcomeJSON) == 0 {
		outcomeJSON = []byte("{}")
	}
	now := time.Now().UTC()
	var completedAt *time.Time
	if status == "completed" || status == "stopped_by_budget" || status == "failed" || status == "cancelled" {
		completedAt = &now
	}
	return r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			UPDATE security_scans
			SET status = $3,
			    commit_sha = COALESCE($4, commit_sha),
			    coverage = $5::jsonb,
			    threat_model = CASE WHEN $6::text = '{}' THEN threat_model ELSE $6::jsonb END,
			    outcome = $7::jsonb,
			    spend_usd = $8,
			    input_tokens = $9,
			    output_tokens = $10,
			    requests = $11,
			    error_message = $12,
			    completed_at = COALESCE($13, completed_at),
			    updated_at = $14
			WHERE workspace_id = $1 AND id = $2
		`, wsID, scanID, status, commitSha, string(coverageJSON), string(threatModelJSON), string(outcomeJSON), spendUsd, inputTokens, outputTokens, requests, errMessage, completedAt, now)
		return err
	})
}

// RepositorySecurityLedgerRecord stores persistent longitudinal threat model and coverage ledger state for a repo.
type RepositorySecurityLedgerRecord struct {
	ID             uuid.UUID       `json:"id"`
	WorkspaceID    uuid.UUID       `json:"workspaceId"`
	RepositoryID   uuid.UUID       `json:"repositoryId"`
	TargetKey      string          `json:"targetKey"`
	LastScanID     *uuid.UUID      `json:"lastScanId,omitempty"`
	ThreatModel    json.RawMessage `json:"threatModel,omitempty"`
	CoverageLedger json.RawMessage `json:"coverageLedger,omitempty"`
	UpdatedAt      time.Time       `json:"updatedAt"`
}

// GetRepositorySecurityLedger returns the prior threat model & coverage ledger for a repository, if present.
func (r *Repository) GetRepositorySecurityLedger(ctx context.Context, wsID, repoID uuid.UUID) (*RepositorySecurityLedgerRecord, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("database client unavailable")
	}
	var rec RepositorySecurityLedgerRecord
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT id, workspace_id, repository_id, target_key, last_scan_id, threat_model, coverage_ledger, updated_at
			FROM repository_security_ledgers
			WHERE workspace_id = $1 AND repository_id = $2
		`, wsID, repoID).Scan(
			&rec.ID, &rec.WorkspaceID, &rec.RepositoryID, &rec.TargetKey,
			&rec.LastScanID, &rec.ThreatModel, &rec.CoverageLedger, &rec.UpdatedAt,
		)
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return &rec, nil
}

// UpsertRepositorySecurityLedger persists the updated threat model & coverage ledger baseline for subsequent scans.
func (r *Repository) UpsertRepositorySecurityLedger(
	ctx context.Context,
	wsID, repoID, scanID uuid.UUID,
	targetKey string,
	threatModelJSON, coverageLedgerJSON []byte,
) error {
	if r == nil || r.client == nil {
		return fmt.Errorf("database client unavailable")
	}
	if len(threatModelJSON) == 0 {
		threatModelJSON = []byte("{}")
	}
	if len(coverageLedgerJSON) == 0 {
		coverageLedgerJSON = []byte("{}")
	}
	now := time.Now().UTC()
	return r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO repository_security_ledgers (
				id, workspace_id, repository_id, target_key, last_scan_id,
				threat_model, coverage_ledger, created_at, updated_at
			) VALUES ($1, $2, $3, $4, $5, $6::jsonb, $7::jsonb, $8, $8)
			ON CONFLICT (workspace_id, repository_id)
			DO UPDATE SET
				target_key = CASE WHEN EXCLUDED.target_key <> '' THEN EXCLUDED.target_key ELSE repository_security_ledgers.target_key END,
				last_scan_id = EXCLUDED.last_scan_id,
				threat_model = EXCLUDED.threat_model,
				coverage_ledger = EXCLUDED.coverage_ledger,
				updated_at = EXCLUDED.updated_at
		`, uuid.New(), wsID, repoID, targetKey, scanID, string(threatModelJSON), string(coverageLedgerJSON), now)
		return err
	})
}

// CancelSecurityScan cancels an active scan and returns the updated record.
func (r *Repository) CancelSecurityScan(ctx context.Context, wsID, scanID uuid.UUID) (*SecurityScanRecord, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("database client unavailable")
	}
	now := time.Now().UTC()
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE security_scans
			SET status = 'cancelled', completed_at = $3, updated_at = $3
			WHERE workspace_id = $1 AND id = $2 AND status IN ('queued', 'running')
		`, wsID, scanID, now)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return pgx.ErrNoRows
		}
		return nil
	})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	return r.GetSecurityScan(ctx, wsID, scanID)
}

// UpsertSecurityScanIssue persists a security scan finding into tracked_issues with source='security_scan'.
func (r *Repository) UpsertSecurityScanIssue(
	ctx context.Context,
	wsID, repoID, scanID uuid.UUID,
	title, description, filePath string,
	startLine, endLine int,
	severity, category, remediation, fingerprint string,
	metadataJSON []byte,
) error {
	if r == nil || r.client == nil {
		return fmt.Errorf("database client unavailable")
	}
	if len(metadataJSON) == 0 {
		metadataJSON = []byte("{}")
	}
	now := time.Now().UTC()
	return r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		var existingID uuid.UUID
		err := tx.QueryRow(ctx, `
			SELECT id FROM tracked_issues
			WHERE workspace_id = $1 AND repository_id = $2 AND fingerprint = $3 AND status = 'OPEN'
			LIMIT 1
		`, wsID, repoID, fingerprint).Scan(&existingID)
		if err == nil {
			_, updErr := tx.Exec(ctx, `
				UPDATE tracked_issues
				SET security_scan_id = $2, start_line = $3, end_line = $4, metadata = COALESCE(metadata, '{}'::jsonb) || $5::jsonb, updated_at = $6
				WHERE id = $1
			`, existingID, scanID, startLine, endLine, string(metadataJSON), now)
			return updErr
		}
		_, insErr := tx.Exec(ctx, `
			INSERT INTO tracked_issues (
				id, workspace_id, repository_id, title, description, file_path,
				start_line, end_line, severity, category, status, remediation,
				fingerprint, source, security_scan_id, metadata, created_at, updated_at
			) VALUES (
				$1, $2, $3, $4, $5, $6,
				$7, $8, $9, $10, 'OPEN', $11,
				$12, 'security_scan', $13, $14::jsonb, $15, $15
			)
		`, uuid.New(), wsID, repoID, title, description, filePath, startLine, endLine, severity, category, remediation, fingerprint, scanID, string(metadataJSON), now)
		return insErr
	})
}

// ListSecurityScanSchedules returns all recurring Deep Scan schedules for the workspace.
func (r *Repository) ListSecurityScanSchedules(ctx context.Context, wsID uuid.UUID) ([]SecurityScanScheduleRecord, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("database client unavailable")
	}
	out := make([]SecurityScanScheduleRecord, 0)
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT
				sc.id, COALESCE(sc.team_id::text, ''), tr.provider, tr.id::text, tr.namespace_path,
				sc.cadence, sc.mode, sc.model_id, sc.max_usd, sc.max_tokens,
				sc.enabled, sc.next_run_at, sc.last_run_at, sc.last_scan_id::text, sc.last_error
			FROM security_scan_schedules sc
			JOIN tracked_repositories tr ON tr.id = sc.repository_id
			WHERE sc.workspace_id = $1
			ORDER BY sc.created_at DESC
		`, wsID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var (
				id, teamID, provider, repoID, nsPath, cadence, mode string
				modelID, lastScanID, lastError                      *string
				maxUsd                                              *float64
				maxTokens                                           *int64
				enabled                                             bool
				nextRunAt                                           time.Time
				lastRunAt                                           *time.Time
			)
			if err := rows.Scan(
				&id, &teamID, &provider, &repoID, &nsPath,
				&cadence, &mode, &modelID, &maxUsd, &maxTokens,
				&enabled, &nextRunAt, &lastRunAt, &lastScanID, &lastError,
			); err != nil {
				return err
			}
			rec := SecurityScanScheduleRecord{
				UUID:   id,
				TeamID: teamID,
				Repository: SecurityScanScheduleRepo{
					Platform: provider,
					Host:     providerHost(provider),
					ID:       repoID,
					Name:     nsPath,
				},
				Cadence:    cadence,
				Budget:     SecurityScanBudget{MaxUsd: maxUsd, MaxTokens: maxTokens},
				Mode:       mode,
				ModelID:    modelID,
				Enabled:    enabled,
				NextRunAt:  nextRunAt.UTC().Format(time.RFC3339),
				LastScanID: lastScanID,
				LastError:  lastError,
			}
			if lastRunAt != nil {
				s := lastRunAt.UTC().Format(time.RFC3339)
				rec.LastRunAt = &s
			}
			out = append(out, rec)
		}
		return rows.Err()
	})
	return out, err
}

func providerHost(provider string) string {
	switch provider {
	case "github":
		return "github.com"
	case "gitlab":
		return "gitlab.com"
	case "bitbucket":
		return "bitbucket.org"
	case "azure", "azure_devops":
		return "dev.azure.com"
	default:
		return provider
	}
}

// UpsertSecurityScanSchedule creates or updates a Deep Scan schedule for a repository.
func (r *Repository) UpsertSecurityScanSchedule(
	ctx context.Context,
	wsID uuid.UUID,
	teamID *uuid.UUID,
	repoID uuid.UUID,
	cadence, mode string,
	modelID *string,
	maxUsd *float64,
	maxTokens *int64,
	enabled bool,
) (*SecurityScanScheduleRecord, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("database client unavailable")
	}
	if cadence != "daily" {
		cadence = "weekly"
	}
	if mode != "full" {
		mode = "incremental"
	}
	now := time.Now().UTC()
	nextRun := now.Add(7 * 24 * time.Hour)
	if cadence == "daily" {
		nextRun = now.Add(24 * time.Hour)
	}

	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO security_scan_schedules (
				id, workspace_id, team_id, repository_id, cadence, mode, model_id,
				max_usd, max_tokens, enabled, next_run_at, created_at, updated_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $12)
			ON CONFLICT (workspace_id, repository_id)
			DO UPDATE SET
				team_id = EXCLUDED.team_id,
				cadence = EXCLUDED.cadence,
				mode = EXCLUDED.mode,
				model_id = EXCLUDED.model_id,
				max_usd = EXCLUDED.max_usd,
				max_tokens = EXCLUDED.max_tokens,
				enabled = EXCLUDED.enabled,
				next_run_at = EXCLUDED.next_run_at,
				updated_at = EXCLUDED.updated_at
		`, uuid.New(), wsID, teamID, repoID, cadence, mode, modelID, maxUsd, maxTokens, enabled, nextRun, now)
		return err
	})
	if err != nil {
		return nil, err
	}
	schedules, err := r.ListSecurityScanSchedules(ctx, wsID)
	if err != nil {
		return nil, err
	}
	for _, s := range schedules {
		if s.Repository.ID == repoID.String() {
			return &s, nil
		}
	}
	return nil, pgx.ErrNoRows
}

// SetSecurityScanScheduleEnabled pauses or resumes a repository Deep Scan schedule.
func (r *Repository) SetSecurityScanScheduleEnabled(ctx context.Context, wsID, repoID uuid.UUID, enabled bool) (*SecurityScanScheduleRecord, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("database client unavailable")
	}
	now := time.Now().UTC()
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE security_scan_schedules
			SET enabled = $3, updated_at = $4
			WHERE workspace_id = $1 AND repository_id = $2
		`, wsID, repoID, enabled, now)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return pgx.ErrNoRows
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	schedules, err := r.ListSecurityScanSchedules(ctx, wsID)
	if err != nil {
		return nil, err
	}
	for _, s := range schedules {
		if s.Repository.ID == repoID.String() {
			return &s, nil
		}
	}
	return nil, pgx.ErrNoRows
}

// DeleteSecurityScanSchedule deletes a repository Deep Scan schedule.
func (r *Repository) DeleteSecurityScanSchedule(ctx context.Context, wsID, repoID uuid.UUID) error {
	if r == nil || r.client == nil {
		return fmt.Errorf("database client unavailable")
	}
	return r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			DELETE FROM security_scan_schedules
			WHERE workspace_id = $1 AND repository_id = $2
		`, wsID, repoID)
		return err
	})
}

// DueSecurityScanSchedule identifies a recurring Deep Scan schedule whose next_run_at is due.
type DueSecurityScanSchedule struct {
	ScheduleID   uuid.UUID
	WorkspaceID  uuid.UUID
	TeamID       *uuid.UUID
	RepositoryID uuid.UUID
	Cadence      string
	Mode         string
	ModelID      *string
	MaxUsd       *float64
	MaxTokens    *int64
}

// ListDueSecurityScanSchedules returns enabled schedules due for execution with no in-flight scan.
func (r *Repository) ListDueSecurityScanSchedules(ctx context.Context, limit int) ([]DueSecurityScanSchedule, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("database client unavailable")
	}
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	out := make([]DueSecurityScanSchedule, 0)
	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT
				sc.id, sc.workspace_id, sc.team_id, sc.repository_id,
				sc.cadence, sc.mode, sc.model_id, sc.max_usd, sc.max_tokens
			FROM security_scan_schedules sc
			JOIN tracked_repositories tr ON tr.id = sc.repository_id AND tr.is_active = TRUE
			WHERE sc.enabled = TRUE
			  AND sc.next_run_at <= NOW()
			  AND NOT EXISTS (
				SELECT 1 FROM security_scans ss
				WHERE ss.workspace_id = sc.workspace_id
				  AND ss.repository_id = sc.repository_id
				  AND ss.status IN ('queued', 'running')
			  )
			ORDER BY sc.next_run_at ASC
			LIMIT $1
		`, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var d DueSecurityScanSchedule
			if err := rows.Scan(
				&d.ScheduleID, &d.WorkspaceID, &d.TeamID, &d.RepositoryID,
				&d.Cadence, &d.Mode, &d.ModelID, &d.MaxUsd, &d.MaxTokens,
			); err != nil {
				return err
			}
			out = append(out, d)
		}
		return rows.Err()
	})
	return out, err
}

// MarkSecurityScanScheduleTriggered advances next_run_at and stamps execution metadata.
func (r *Repository) MarkSecurityScanScheduleTriggered(
	ctx context.Context,
	scheduleID, wsID uuid.UUID,
	cadence string,
	scanID *uuid.UUID,
	lastErr *string,
) error {
	if r == nil || r.client == nil {
		return fmt.Errorf("database client unavailable")
	}
	now := time.Now().UTC()
	nextRun := now.Add(7 * 24 * time.Hour)
	if cadence == "daily" {
		nextRun = now.Add(24 * time.Hour)
	}
	return r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			UPDATE security_scan_schedules
			SET last_run_at = $3,
			    next_run_at = $4,
			    last_scan_id = COALESCE($5, last_scan_id),
			    last_error = $6,
			    updated_at = $3
			WHERE workspace_id = $1 AND id = $2
		`, wsID, scheduleID, now, nextRun, scanID, lastErr)
		return err
	})
}

// SaveScanCheckpoint persists checkpoint_state and deterministic engine_telemetry on a scan row.
func (r *Repository) SaveScanCheckpoint(
	ctx context.Context,
	wsID, scanID uuid.UUID,
	checkpointJSON, telemetryJSON []byte,
) error {
	if r == nil || r.client == nil {
		return fmt.Errorf("database client unavailable")
	}
	if len(checkpointJSON) == 0 {
		checkpointJSON = []byte("{}")
	}
	if len(telemetryJSON) == 0 {
		telemetryJSON = []byte("{}")
	}
	return r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			UPDATE public.security_scans
			SET checkpoint_state = $3::jsonb,
			    engine_telemetry = CASE WHEN $4::text = '{}' THEN engine_telemetry ELSE $4::jsonb END,
			    updated_at = now()
			WHERE workspace_id = $1 AND id = $2
		`, wsID, scanID, string(checkpointJSON), string(telemetryJSON))
		return err
	})
}

// CreateResumedSecurityScan creates a new scan linked via parent_scan_id with seeded checkpoint state.
func (r *Repository) CreateResumedSecurityScan(
	ctx context.Context,
	wsID, parentScanID uuid.UUID,
) (*SecurityScanRecord, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("database client unavailable")
	}
	parent, err := r.GetSecurityScan(ctx, wsID, parentScanID)
	if err != nil || parent == nil {
		return nil, fmt.Errorf("parent security scan not found: %w", err)
	}
	repoID, err := uuid.Parse(parent.Repository.ID)
	if err != nil {
		return nil, fmt.Errorf("invalid repository id on parent scan: %w", err)
	}
	var teamID *uuid.UUID
	if parent.TeamID != "" {
		if tid, tErr := uuid.Parse(parent.TeamID); tErr == nil {
			teamID = &tid
		}
	}
	cpRaw := parent.CheckpointState
	if len(cpRaw) == 0 {
		cpRaw = []byte("{}")
	}
	newID := uuid.New()
	now := time.Now().UTC()
	err = r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		_, insErr := tx.Exec(ctx, `
			INSERT INTO public.security_scans (
				id, workspace_id, team_id, repository_id, parent_scan_id, status, mode, model_id,
				max_usd, max_tokens, checkpoint_state, started_at, created_at, updated_at
			) VALUES ($1, $2, $3, $4, $5, 'running', $6, $7, $8, $9, $10::jsonb, $11, $11, $11)
		`, newID, wsID, teamID, repoID, parentScanID, parent.Mode, parent.ModelID, parent.Budget.MaxUsd, parent.Budget.MaxTokens, string(cpRaw), now)
		return insErr
	})
	if err != nil {
		return nil, err
	}
	return r.GetSecurityScan(ctx, wsID, newID)
}

// ListSecurityFindings queries tracked_issues from Deep Scans and optionally applies Focus Mode filtering.
func (r *Repository) ListSecurityFindings(
	ctx context.Context,
	wsID uuid.UUID,
	repoID *uuid.UUID,
	statusFilter string,
	focusMode bool,
	limit int,
) ([]scan.FocusModeFinding, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("database client unavailable")
	}
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	queryLimit := limit
	if focusMode && queryLimit < 1000 {
		queryLimit = 1000
	}
	var items []scan.FocusModeFinding
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		rows, qErr := tx.Query(ctx, `
			SELECT id::text, repository_id::text, COALESCE(security_scan_id::text, ''),
			       title, COALESCE(description, ''), COALESCE(file_path, ''),
			       COALESCE(start_line, 0), COALESCE(end_line, 0),
			       COALESCE(severity, 'MEDIUM'), COALESCE(category, 'security'),
			       COALESCE(status, 'OPEN'), COALESCE(remediation, ''),
			       COALESCE(fingerprint, ''), COALESCE(metadata, '{}'::jsonb),
			       created_at, updated_at
			FROM public.tracked_issues
			WHERE workspace_id = $1
			  AND source = 'security_scan'
			  AND ($2::uuid IS NULL OR repository_id = $2)
			  AND ($3::text = '' OR UPPER(status) = UPPER($3))
			  AND (NOT $4::boolean OR UPPER(severity) IN ('CRITICAL', 'HIGH', 'MEDIUM'))
			ORDER BY CASE UPPER(severity)
				WHEN 'CRITICAL' THEN 5
				WHEN 'HIGH' THEN 4
				WHEN 'MEDIUM' THEN 3
				WHEN 'LOW' THEN 2
				ELSE 1
			END DESC, updated_at DESC
			LIMIT $5
		`, wsID, repoID, statusFilter, focusMode, queryLimit)
		if qErr != nil {
			return qErr
		}
		defer rows.Close()
		for rows.Next() {
			var it scan.FocusModeFinding
			var metaRaw []byte
			var createdAt, updatedAt time.Time
			if err := rows.Scan(
				&it.ID, &it.RepositoryID, &it.SecurityScanID,
				&it.Title, &it.Description, &it.FilePath,
				&it.StartLine, &it.EndLine,
				&it.Severity, &it.Category,
				&it.Status, &it.Remediation,
				&it.Fingerprint, &metaRaw,
				&createdAt, &updatedAt,
			); err != nil {
				return err
			}
			var meta map[string]string
			_ = json.Unmarshal(metaRaw, &meta)
			it.VulnerabilityClass = meta["vulnerabilityClass"]
			it.CWE = meta["cwe"]
			it.VEXStatus = meta["vexStatus"]
			it.CreatedAt = createdAt.UTC().Format(time.RFC3339)
			it.UpdatedAt = updatedAt.UTC().Format(time.RFC3339)
			items = append(items, it)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return scan.SelectFocusModeFindings(items, focusMode), nil
}

// UpdateSecurityFindingStatus updates status / VEX metadata of a Deep Scan finding in tracked_issues.
func (r *Repository) UpdateSecurityFindingStatus(
	ctx context.Context,
	wsID, findingID uuid.UUID,
	status string,
	vexStatus string,
	note string,
) (*scan.FocusModeFinding, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("database client unavailable")
	}
	normStatus := "OPEN"
	switch strings.ToUpper(strings.TrimSpace(status)) {
	case "OPEN", "RESOLVED", "FIXED", "DISMISSED", "IGNORED", "ACCEPTED_RISK", "FALSE_POSITIVE":
		normStatus = strings.ToUpper(strings.TrimSpace(status))
	}
	var updated *scan.FocusModeFinding
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		var it scan.FocusModeFinding
		var metaRaw []byte
		var createdAt, updatedAt time.Time
		patch := map[string]any{}
		if vexStatus != "" {
			patch["vexStatus"] = vexStatus
		}
		if note != "" {
			patch["triageNote"] = note
		}
		patchRaw, _ := json.Marshal(patch)
		qErr := tx.QueryRow(ctx, `
			UPDATE public.tracked_issues
			SET status = $3,
			    metadata = COALESCE(metadata, '{}'::jsonb) || $4::jsonb,
			    resolved_at = CASE WHEN $3 IN ('RESOLVED', 'FIXED', 'DISMISSED', 'IGNORED') THEN now() ELSE NULL END,
			    updated_at = now()
			WHERE workspace_id = $1 AND id = $2
			RETURNING id::text, repository_id::text, COALESCE(security_scan_id::text, ''),
			          title, COALESCE(description, ''), COALESCE(file_path, ''),
			          COALESCE(start_line, 0), COALESCE(end_line, 0),
			          COALESCE(severity, 'MEDIUM'), COALESCE(category, 'security'),
			          COALESCE(status, 'OPEN'), COALESCE(remediation, ''),
			          COALESCE(fingerprint, ''), COALESCE(metadata, '{}'::jsonb),
			          created_at, updated_at
		`, wsID, findingID, normStatus, string(patchRaw)).Scan(
			&it.ID, &it.RepositoryID, &it.SecurityScanID,
			&it.Title, &it.Description, &it.FilePath,
			&it.StartLine, &it.EndLine,
			&it.Severity, &it.Category,
			&it.Status, &it.Remediation,
			&it.Fingerprint, &metaRaw,
			&createdAt, &updatedAt,
		)
		if qErr != nil {
			return qErr
		}
		var meta map[string]string
		_ = json.Unmarshal(metaRaw, &meta)
		it.VulnerabilityClass = meta["vulnerabilityClass"]
		it.CWE = meta["cwe"]
		it.VEXStatus = meta["vexStatus"]
		it.CreatedAt = createdAt.UTC().Format(time.RFC3339)
		it.UpdatedAt = updatedAt.UTC().Format(time.RFC3339)
		updated = &it
		return nil
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}
