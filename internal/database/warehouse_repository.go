package database

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/security/kms"
	"github.com/scandrix/backend/pkg/crypto"
	"github.com/scandrix/backend/pkg/models"
)

const warehouseCipherPrefix = "wh_v1:"

// ErrWarehouseDBUnavailable is returned when warehouse database operations run without a configured pool.
var ErrWarehouseDBUnavailable = errors.New("warehouse database unavailable")

func sealWarehouseSecret(ctx context.Context, wsID uuid.UUID, plaintext string) (string, error) {
	return sealWarehouseSecretWithRouter(ctx, nil, wsID, plaintext)
}

func sealWarehouseSecretWithRouter(ctx context.Context, router *kms.TenantKMSRouter, wsID uuid.UUID, plaintext string) (string, error) {
	if plaintext == "" {
		return "", nil
	}
	sealed, err := encryptStoredSecretWithRouter(ctx, router, wsID, kms.PurposeWarehouseSecret, plaintext)
	if err != nil {
		return "", fmt.Errorf("seal warehouse secret: %w", err)
	}
	return warehouseCipherPrefix + sealed, nil
}

func unsealWarehouseSecret(ctx context.Context, wsID uuid.UUID, stored string) (string, error) {
	return unsealWarehouseSecretWithRouter(ctx, nil, wsID, stored)
}

func unsealWarehouseSecretWithRouter(ctx context.Context, router *kms.TenantKMSRouter, wsID uuid.UUID, stored string) (string, error) {
	if stored == "" {
		return "", nil
	}
	payload := strings.TrimPrefix(stored, warehouseCipherPrefix)
	if kms.IsTenantKMSEnvelope(payload) {
		return decryptStoredSecretStrictWithRouter(ctx, router, wsID, kms.PurposeWarehouseSecret, payload)
	}
	tenantKey, err := deriveTenantIntegrationKeyStrict(wsID)
	if err != nil {
		return "", fmt.Errorf("unseal warehouse secret: %w", err)
	}
	if strings.HasPrefix(strings.TrimSpace(payload), "{") {
		if engine := currentKMSEnvelopeEngine(true); engine != nil {
			inner, err := engine.DecryptString(ctx, payload)
			if err != nil || inner == "" {
				return "", fmt.Errorf("decrypt warehouse secret envelope: %w", err)
			}
			payload = inner
		}
	}
	dec, err := crypto.DecryptStringAESGCM(tenantKey, payload)
	if err != nil {
		return "", fmt.Errorf("decrypt warehouse secret: %w", err)
	}
	return dec, nil
}

func maskWarehouseConfig(cfg *models.WarehouseConfig) *models.WarehouseConfig {
	if cfg == nil {
		return nil
	}
	clone := *cfg
	if clone.SnowflakePassword != "" {
		clone.SnowflakePassword = models.WarehouseSecretMask
	}
	if clone.BigQueryServiceAccountJSON != "" {
		clone.BigQueryServiceAccountJSON = models.WarehouseSecretMask
	}
	return &clone
}

// GetWarehouseConfig returns the masked warehouse configuration for a workspace,
// or (nil, nil) when none has been configured yet.
func (r *Repository) GetWarehouseConfig(ctx context.Context, wsID uuid.UUID) (*models.WarehouseConfig, error) {
	cfg, err := r.getWarehouseConfigRaw(ctx, wsID)
	if err != nil || cfg == nil {
		return nil, err
	}
	if cfg.SnowflakePassword != "" {
		cfg.SnowflakePassword = models.WarehouseSecretMask
	}
	if cfg.BigQueryServiceAccountJSON != "" {
		cfg.BigQueryServiceAccountJSON = models.WarehouseSecretMask
	}
	return cfg, nil
}

// GetDecryptedWarehouseConfig retrieves and decrypts stored warehouse credentials
// exclusively for internal driver execution (TestConnection / ExportBatch).
func (r *Repository) GetDecryptedWarehouseConfig(ctx context.Context, wsID uuid.UUID) (*models.WarehouseConfig, error) {
	cfg, err := r.getWarehouseConfigRaw(ctx, wsID)
	if err != nil || cfg == nil {
		return nil, err
	}
	if cfg.SnowflakePassword != "" {
		dec, decErr := unsealWarehouseSecretWithRouter(ctx, r.TenantKMSRouter(), wsID, cfg.SnowflakePassword)
		if decErr != nil {
			return nil, decErr
		}
		cfg.SnowflakePassword = dec
	}
	if cfg.BigQueryServiceAccountJSON != "" {
		dec, decErr := unsealWarehouseSecretWithRouter(ctx, r.TenantKMSRouter(), wsID, cfg.BigQueryServiceAccountJSON)
		if decErr != nil {
			return nil, decErr
		}
		cfg.BigQueryServiceAccountJSON = dec
	}
	return cfg, nil
}

func (r *Repository) getWarehouseConfigRaw(ctx context.Context, wsID uuid.UUID) (*models.WarehouseConfig, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil, ErrWarehouseDBUnavailable
	}
	if wsID == uuid.Nil {
		return nil, fmt.Errorf("workspace id is required")
	}

	var cfg *models.WarehouseConfig
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		var txErr error
		cfg, txErr = getWarehouseConfigRawTx(ctx, tx, wsID)
		return txErr
	})
	return cfg, err
}

func getWarehouseConfigRawTx(ctx context.Context, tx pgx.Tx, wsID uuid.UUID) (*models.WarehouseConfig, error) {
	const query = `
		SELECT workspace_id, warehouse_type, enabled, auto_sync, sync_interval_minutes,
		       snowflake_account, snowflake_warehouse, snowflake_database, snowflake_schema,
		       snowflake_username, encrypted_snowflake_password, snowflake_role,
		       bigquery_project_id, bigquery_dataset_id, encrypted_bigquery_sa_json,
		       bigquery_location, last_sync_at, last_watermark, created_at, updated_at
		FROM warehouse_configs
		WHERE workspace_id = $1
	`
	var cfg models.WarehouseConfig
	var whType string
	err := tx.QueryRow(ctx, query, wsID).Scan(
		&cfg.WorkspaceID, &whType, &cfg.Enabled, &cfg.AutoSync, &cfg.SyncIntervalMinutes,
		&cfg.SnowflakeAccount, &cfg.SnowflakeWarehouse, &cfg.SnowflakeDatabase, &cfg.SnowflakeSchema,
		&cfg.SnowflakeUsername, &cfg.SnowflakePassword, &cfg.SnowflakeRole,
		&cfg.BigQueryProjectID, &cfg.BigQueryDatasetID, &cfg.BigQueryServiceAccountJSON,
		&cfg.BigQueryLocation, &cfg.LastSyncAt, &cfg.LastWatermark, &cfg.CreatedAt, &cfg.UpdatedAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("load warehouse config: %w", err)
	}
	cfg.Type = models.WarehouseType(whType)
	return &cfg, nil
}

// UpsertWarehouseConfig persists warehouse configuration and encrypts credentials at rest.
func (r *Repository) UpsertWarehouseConfig(ctx context.Context, cfg *models.WarehouseConfig) (*models.WarehouseConfig, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil, ErrWarehouseDBUnavailable
	}
	if cfg == nil || cfg.WorkspaceID == uuid.Nil {
		return nil, fmt.Errorf("valid warehouse configuration with workspace_id is required")
	}

	whType := cfg.Type
	if whType == "" {
		whType = models.WarehouseTypeSnowflake
	}
	interval := cfg.SyncIntervalMinutes
	if interval <= 0 {
		interval = 60
	}

	var existing *models.WarehouseConfig
	if cfg.SnowflakePassword == "" || cfg.SnowflakePassword == models.WarehouseSecretMask ||
		cfg.BigQueryServiceAccountJSON == "" || cfg.BigQueryServiceAccountJSON == models.WarehouseSecretMask {
		var err error
		existing, err = r.getWarehouseConfigRaw(ctx, cfg.WorkspaceID)
		if err != nil {
			return nil, err
		}
	}

	router := r.TenantKMSRouter()
	encPass := ""
	if cfg.SnowflakePassword == "" || cfg.SnowflakePassword == models.WarehouseSecretMask {
		if existing != nil {
			encPass = existing.SnowflakePassword
		}
	} else {
		var err error
		encPass, err = sealWarehouseSecretWithRouter(ctx, router, cfg.WorkspaceID, cfg.SnowflakePassword)
		if err != nil {
			return nil, err
		}
	}

	encSA := ""
	if cfg.BigQueryServiceAccountJSON == "" || cfg.BigQueryServiceAccountJSON == models.WarehouseSecretMask {
		if existing != nil {
			encSA = existing.BigQueryServiceAccountJSON
		}
	} else {
		var err error
		encSA, err = sealWarehouseSecretWithRouter(ctx, router, cfg.WorkspaceID, cfg.BigQueryServiceAccountJSON)
		if err != nil {
			return nil, err
		}
	}

	clone := *cfg
	clone.Type = whType
	clone.SyncIntervalMinutes = interval
	clone.SnowflakePassword = encPass
	clone.BigQueryServiceAccountJSON = encSA

	var stored *models.WarehouseConfig
	err := r.client.ExecWithTenant(ctx, cfg.WorkspaceID, func(tx pgx.Tx) error {
		var txErr error
		stored, txErr = upsertWarehouseConfigTx(ctx, tx, &clone)
		return txErr
	})
	if err != nil {
		return nil, err
	}
	return maskWarehouseConfig(stored), nil
}

func upsertWarehouseConfigTx(ctx context.Context, tx pgx.Tx, cfg *models.WarehouseConfig) (*models.WarehouseConfig, error) {
	const query = `
		INSERT INTO warehouse_configs (
			workspace_id, warehouse_type, enabled, auto_sync, sync_interval_minutes,
			snowflake_account, snowflake_warehouse, snowflake_database, snowflake_schema,
			snowflake_username, encrypted_snowflake_password, snowflake_role,
			bigquery_project_id, bigquery_dataset_id, encrypted_bigquery_sa_json,
			bigquery_location, updated_at
		) VALUES (
			$1, $2, $3, $4, $5,
			$6, $7, $8, $9,
			$10, $11, $12,
			$13, $14, $15,
			$16, NOW()
		)
		ON CONFLICT (workspace_id) DO UPDATE SET
			warehouse_type = EXCLUDED.warehouse_type,
			enabled = EXCLUDED.enabled,
			auto_sync = EXCLUDED.auto_sync,
			sync_interval_minutes = EXCLUDED.sync_interval_minutes,
			snowflake_account = EXCLUDED.snowflake_account,
			snowflake_warehouse = EXCLUDED.snowflake_warehouse,
			snowflake_database = EXCLUDED.snowflake_database,
			snowflake_schema = EXCLUDED.snowflake_schema,
			snowflake_username = EXCLUDED.snowflake_username,
			encrypted_snowflake_password = EXCLUDED.encrypted_snowflake_password,
			snowflake_role = EXCLUDED.snowflake_role,
			bigquery_project_id = EXCLUDED.bigquery_project_id,
			bigquery_dataset_id = EXCLUDED.bigquery_dataset_id,
			encrypted_bigquery_sa_json = EXCLUDED.encrypted_bigquery_sa_json,
			bigquery_location = EXCLUDED.bigquery_location,
			updated_at = NOW()
		RETURNING workspace_id, warehouse_type, enabled, auto_sync, sync_interval_minutes,
		          snowflake_account, snowflake_warehouse, snowflake_database, snowflake_schema,
		          snowflake_username, encrypted_snowflake_password, snowflake_role,
		          bigquery_project_id, bigquery_dataset_id, encrypted_bigquery_sa_json,
		          bigquery_location, last_sync_at, last_watermark, created_at, updated_at
	`
	var out models.WarehouseConfig
	var whType string
	err := tx.QueryRow(ctx, query,
		cfg.WorkspaceID, string(cfg.Type), cfg.Enabled, cfg.AutoSync, cfg.SyncIntervalMinutes,
		cfg.SnowflakeAccount, cfg.SnowflakeWarehouse, cfg.SnowflakeDatabase, cfg.SnowflakeSchema,
		cfg.SnowflakeUsername, cfg.SnowflakePassword, cfg.SnowflakeRole,
		cfg.BigQueryProjectID, cfg.BigQueryDatasetID, cfg.BigQueryServiceAccountJSON,
		cfg.BigQueryLocation,
	).Scan(
		&out.WorkspaceID, &whType, &out.Enabled, &out.AutoSync, &out.SyncIntervalMinutes,
		&out.SnowflakeAccount, &out.SnowflakeWarehouse, &out.SnowflakeDatabase, &out.SnowflakeSchema,
		&out.SnowflakeUsername, &out.SnowflakePassword, &out.SnowflakeRole,
		&out.BigQueryProjectID, &out.BigQueryDatasetID, &out.BigQueryServiceAccountJSON,
		&out.BigQueryLocation, &out.LastSyncAt, &out.LastWatermark, &out.CreatedAt, &out.UpdatedAt,
	)
	if err != nil {
		return nil, fmt.Errorf("upsert warehouse config: %w", err)
	}
	out.Type = models.WarehouseType(whType)
	return &out, nil
}

// UpdateWarehouseSyncWatermarks updates last_sync_at and last_watermark inside the tenant transaction.
func (r *Repository) UpdateWarehouseSyncWatermarks(ctx context.Context, wsID uuid.UUID, syncedAt time.Time) error {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return ErrWarehouseDBUnavailable
	}
	return r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			UPDATE warehouse_configs
			SET last_sync_at = $2, last_watermark = $2, updated_at = NOW()
			WHERE workspace_id = $1
		`, wsID, syncedAt.UTC())
		return err
	})
}

// RecordWarehouseIngestionRun appends an audit entry for a warehouse sync cycle.
func (r *Repository) RecordWarehouseIngestionRun(ctx context.Context, run models.IngestionRun) error {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return ErrWarehouseDBUnavailable
	}
	if run.WorkspaceID == uuid.Nil {
		return fmt.Errorf("workspace id is required")
	}
	return r.client.ExecWithTenant(ctx, run.WorkspaceID, func(tx pgx.Tx) error {
		return recordWarehouseIngestionRunTx(ctx, tx, run)
	})
}

func recordWarehouseIngestionRunTx(ctx context.Context, tx pgx.Tx, run models.IngestionRun) error {
	if run.ID == uuid.Nil {
		run.ID = uuid.New()
	}
	if run.StartedAt.IsZero() {
		run.StartedAt = time.Now().UTC()
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO warehouse_ingestion_runs (
			id, workspace_id, warehouse_type, status,
			pr_count, findings_count, metrics_count, usage_count,
			total_records, payload_bytes, error_message, dry_run,
			started_at, completed_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)
	`,
		run.ID, run.WorkspaceID, string(run.WarehouseType), run.Status,
		run.PRCount, run.FindingsCount, run.MetricsCount, run.UsageCount,
		run.TotalRecords, run.PayloadBytes, run.ErrorMessage, run.DryRun,
		run.StartedAt, run.CompletedAt,
	)
	if err != nil {
		return fmt.Errorf("record warehouse ingestion run: %w", err)
	}
	return nil
}

// ListWarehouseIngestionRuns returns recent warehouse sync runs strictly scoped to wsID.
func (r *Repository) ListWarehouseIngestionRuns(ctx context.Context, wsID uuid.UUID, limit int) ([]models.IngestionRun, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil, ErrWarehouseDBUnavailable
	}
	if limit <= 0 {
		limit = 25
	}
	if limit > 100 {
		limit = 100
	}

	var runs []models.IngestionRun
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		var txErr error
		runs, txErr = listWarehouseIngestionRunsTx(ctx, tx, wsID, limit)
		return txErr
	})
	return runs, err
}

func listWarehouseIngestionRunsTx(ctx context.Context, tx pgx.Tx, wsID uuid.UUID, limit int) ([]models.IngestionRun, error) {
	rows, err := tx.Query(ctx, `
		SELECT id, workspace_id, warehouse_type, status,
		       pr_count, findings_count, metrics_count, usage_count,
		       total_records, payload_bytes, error_message, dry_run,
		       started_at, completed_at
		FROM warehouse_ingestion_runs
		WHERE workspace_id = $1
		ORDER BY started_at DESC
		LIMIT $2
	`, wsID, limit)
	if err != nil {
		return nil, fmt.Errorf("query warehouse ingestion runs: %w", err)
	}
	defer rows.Close()

	runs := make([]models.IngestionRun, 0)
	for rows.Next() {
		var run models.IngestionRun
		var whType string
		if scanErr := rows.Scan(
			&run.ID, &run.WorkspaceID, &whType, &run.Status,
			&run.PRCount, &run.FindingsCount, &run.MetricsCount, &run.UsageCount,
			&run.TotalRecords, &run.PayloadBytes, &run.ErrorMessage, &run.DryRun,
			&run.StartedAt, &run.CompletedAt,
		); scanErr != nil {
			return nil, fmt.Errorf("scan warehouse ingestion run: %w", scanErr)
		}
		run.WarehouseType = models.WarehouseType(whType)
		runs = append(runs, run)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate warehouse ingestion runs: %w", err)
	}
	return runs, nil
}

// ExtractWarehouseBatch extracts real, RLS-scoped review, finding, DORA, and token usage
// records for the workspace without inventing fallback data.
func (r *Repository) ExtractWarehouseBatch(ctx context.Context, wsID uuid.UUID) (*models.WarehouseBatch, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil, ErrWarehouseDBUnavailable
	}
	if wsID == uuid.Nil {
		return nil, fmt.Errorf("workspace id is required")
	}

	var batch *models.WarehouseBatch
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		var txErr error
		batch, txErr = extractWarehouseBatchTx(ctx, tx, wsID)
		return txErr
	})
	return batch, err
}

const (
	warehousePRBatchLimit      = 500
	warehouseFindingBatchLimit = 1000
	warehouseDORABatchLimit    = 90
	warehouseUsageBatchLimit   = 1000
	// warehouseWatermarkLookback guards against missing late-committing rows around the prior sync start time.
	warehouseWatermarkLookback = 5 * time.Minute
)

func loadWarehouseWatermarkTx(ctx context.Context, tx pgx.Tx, wsID uuid.UUID) (*time.Time, error) {
	rows, err := tx.Query(ctx, `
		SELECT last_watermark
		FROM warehouse_configs
		WHERE workspace_id = $1
		LIMIT 1
	`, wsID)
	if err != nil {
		return nil, fmt.Errorf("query warehouse watermark: %w", err)
	}
	defer rows.Close()

	if !rows.Next() {
		if rErr := rows.Err(); rErr != nil {
			return nil, fmt.Errorf("read warehouse watermark: %w", rErr)
		}
		return nil, nil
	}
	var wm *time.Time
	if scanErr := rows.Scan(&wm); scanErr != nil {
		return nil, fmt.Errorf("scan warehouse watermark: %w", scanErr)
	}
	if rErr := rows.Err(); rErr != nil {
		return nil, fmt.Errorf("iterate warehouse watermark: %w", rErr)
	}
	if wm == nil || wm.IsZero() {
		return nil, nil
	}
	adjusted := wm.UTC().Add(-warehouseWatermarkLookback)
	return &adjusted, nil
}

func extractWarehouseBatchTx(ctx context.Context, tx pgx.Tx, wsID uuid.UUID) (*models.WarehouseBatch, error) {
	now := time.Now().UTC()
	batch := &models.WarehouseBatch{
		WorkspaceID: wsID,
		PRs:         make([]models.PRRecord, 0),
		Findings:    make([]models.FindingRecord, 0),
		DORAMetrics: make([]models.DORARecord, 0),
		TokenUsage:  make([]models.WarehouseTokenUsageRecord, 0),
		GeneratedAt: now,
	}

	watermark, err := loadWarehouseWatermarkTx(ctx, tx, wsID)
	if err != nil {
		return nil, err
	}

	// 1. Pull request reviews (incremental from watermark with 5m safety lookback; ascending keyset order).
	var (
		prRows pgx.Rows
		fRows  pgx.Rows
	)
	if watermark != nil {
		prRows, err = tx.Query(ctx, `
			SELECT id::text, workspace_id::text, repository_id::text, pull_number, title, author_username, state, created_at, completed_at
			FROM pull_request_reviews
			WHERE workspace_id = $1 AND created_at >= $2
			ORDER BY created_at ASC, id ASC
			LIMIT $3
		`, wsID, *watermark, warehousePRBatchLimit)
	} else {
		prRows, err = tx.Query(ctx, `
			SELECT id::text, workspace_id::text, repository_id::text, pull_number, title, author_username, state, created_at, completed_at
			FROM pull_request_reviews
			WHERE workspace_id = $1
			ORDER BY created_at ASC, id ASC
			LIMIT $2
		`, wsID, warehousePRBatchLimit)
	}
	if err != nil {
		return nil, fmt.Errorf("query warehouse pull_request_reviews: %w", err)
	}
	for prRows.Next() {
		var rec models.PRRecord
		if scanErr := prRows.Scan(
			&rec.ID, &rec.WorkspaceID, &rec.RepoID, &rec.PRNumber,
			&rec.Title, &rec.Author, &rec.State, &rec.CreatedAt, &rec.CompletedAt,
		); scanErr != nil {
			prRows.Close()
			return nil, fmt.Errorf("scan warehouse pull_request_reviews: %w", scanErr)
		}
		if rec.CompletedAt != nil {
			latency := rec.CompletedAt.Sub(rec.CreatedAt).Seconds()
			if latency > 0 {
				rec.CycleTimeSeconds = latency
				rec.ReviewLatencySeconds = latency
			}
		}
		batch.PRs = append(batch.PRs, rec)
	}
	if rowsErr := prRows.Err(); rowsErr != nil {
		prRows.Close()
		return nil, fmt.Errorf("iterate warehouse pull_request_reviews: %w", rowsErr)
	}
	prRows.Close()

	// 2. Code findings (incremental from watermark with ascending keyset order).
	if watermark != nil {
		fRows, err = tx.Query(ctx, `
			SELECT id::text, review_id::text, workspace_id::text,
			       COALESCE(NULLIF(fingerprint, ''), title),
			       category, severity, file_path, start_line, status, created_at
			FROM code_findings
			WHERE workspace_id = $1 AND created_at >= $2
			ORDER BY created_at ASC, id ASC
			LIMIT $3
		`, wsID, *watermark, warehouseFindingBatchLimit)
	} else {
		fRows, err = tx.Query(ctx, `
			SELECT id::text, review_id::text, workspace_id::text,
			       COALESCE(NULLIF(fingerprint, ''), title),
			       category, severity, file_path, start_line, status, created_at
			FROM code_findings
			WHERE workspace_id = $1
			ORDER BY created_at ASC, id ASC
			LIMIT $2
		`, wsID, warehouseFindingBatchLimit)
	}
	if err != nil {
		return nil, fmt.Errorf("query warehouse code_findings: %w", err)
	}
	for fRows.Next() {
		var rec models.FindingRecord
		if scanErr := fRows.Scan(
			&rec.ID, &rec.ReviewID, &rec.WorkspaceID,
			&rec.RuleID, &rec.Category, &rec.Severity, &rec.FilePath,
			&rec.LineNumber, &rec.Status, &rec.DetectedAt,
		); scanErr != nil {
			fRows.Close()
			return nil, fmt.Errorf("scan warehouse code_findings: %w", scanErr)
		}
		batch.Findings = append(batch.Findings, rec)
	}
	if rowsErr := fRows.Err(); rowsErr != nil {
		fRows.Close()
		return nil, fmt.Errorf("iterate warehouse code_findings: %w", rowsErr)
	}
	fRows.Close()

	// 3. DORA daily rollups (preserve SQL NULL instead of coercing absent metrics to 0).
	var doraRows pgx.Rows
	if watermark != nil {
		doraRows, err = tx.Query(ctx, `
			SELECT rollup_date::text,
			       deployment_frequency,
			       lead_time_seconds,
			       change_failure_rate,
			       mttr_seconds,
			       calculated_at
			FROM materialized_dora_daily_rollups
			WHERE workspace_id = $1 AND calculated_at >= $2
			ORDER BY calculated_at ASC, rollup_date ASC
			LIMIT $3
		`, wsID, *watermark, warehouseDORABatchLimit)
	} else {
		doraRows, err = tx.Query(ctx, `
			SELECT rollup_date::text,
			       deployment_frequency,
			       lead_time_seconds,
			       change_failure_rate,
			       mttr_seconds,
			       calculated_at
			FROM materialized_dora_daily_rollups
			WHERE workspace_id = $1
			ORDER BY rollup_date ASC
			LIMIT $2
		`, wsID, warehouseDORABatchLimit)
	}
	if err != nil {
		return nil, fmt.Errorf("query warehouse dora rollups: %w", err)
	}
	for doraRows.Next() {
		var period string
		var deployFreq, leadSec, cfr, mttrSec *float64
		var computedAt time.Time
		if scanErr := doraRows.Scan(&period, &deployFreq, &leadSec, &cfr, &mttrSec, &computedAt); scanErr != nil {
			doraRows.Close()
			return nil, fmt.Errorf("scan warehouse dora rollup: %w", scanErr)
		}
		rec := models.DORARecord{
			WorkspaceID: wsID.String(),
			Period:      period,
			ComputedAt:  computedAt,
		}
		if deployFreq != nil {
			formatted := fmt.Sprintf("%.2f / day", *deployFreq)
			rec.DeploymentFrequency = &formatted
		} else {
			rec.Unavailable = append(rec.Unavailable, models.AnalyticsUnavailable{
				Metric: "deployment_frequency",
				Reason: models.ReasonInsufficientData,
			})
		}
		if leadSec != nil {
			val := *leadSec / 60.0
			rec.LeadTimeMinutes = &val
		} else {
			rec.Unavailable = append(rec.Unavailable, models.AnalyticsUnavailable{
				Metric: "lead_time_minutes",
				Reason: models.ReasonInsufficientData,
			})
		}
		if cfr != nil {
			val := *cfr
			rec.ChangeFailureRate = &val
		} else {
			rec.Unavailable = append(rec.Unavailable, models.AnalyticsUnavailable{
				Metric: "change_failure_rate",
				Reason: models.ReasonInsufficientData,
			})
		}
		if mttrSec != nil {
			val := *mttrSec / 60.0
			rec.TimeToRestoreMinutes = &val
		} else {
			rec.Unavailable = append(rec.Unavailable, models.AnalyticsUnavailable{
				Metric: "time_to_restore_minutes",
				Reason: models.ReasonInsufficientData,
			})
		}
		batch.DORAMetrics = append(batch.DORAMetrics, rec)
	}
	if rowsErr := doraRows.Err(); rowsErr != nil {
		doraRows.Close()
		return nil, fmt.Errorf("iterate warehouse dora rollups: %w", rowsErr)
	}
	doraRows.Close()

	// 4. Token usage records (incremental from watermark with real area lineage).
	var usageRows pgx.Rows
	if watermark != nil {
		usageRows, err = tx.Query(ctx, `
			SELECT workspace_id::text, COALESCE(NULLIF(area, ''), 'unspecified'), prompt_tokens, completion_tokens, cost_usd::float8, created_at
			FROM token_usage_records
			WHERE workspace_id = $1 AND created_at >= $2
			ORDER BY created_at ASC, id ASC
			LIMIT $3
		`, wsID, *watermark, warehouseUsageBatchLimit)
	} else {
		usageRows, err = tx.Query(ctx, `
			SELECT workspace_id::text, COALESCE(NULLIF(area, ''), 'unspecified'), prompt_tokens, completion_tokens, cost_usd::float8, created_at
			FROM token_usage_records
			WHERE workspace_id = $1
			ORDER BY created_at ASC, id ASC
			LIMIT $2
		`, wsID, warehouseUsageBatchLimit)
	}
	if err != nil {
		return nil, fmt.Errorf("query warehouse token_usage_records: %w", err)
	}
	for usageRows.Next() {
		var rec models.WarehouseTokenUsageRecord
		if scanErr := usageRows.Scan(
			&rec.WorkspaceID, &rec.Task, &rec.PromptTokens, &rec.CompletionTokens,
			&rec.EstimatedCostUSD, &rec.Timestamp,
		); scanErr != nil {
			usageRows.Close()
			return nil, fmt.Errorf("scan warehouse token_usage_records: %w", scanErr)
		}
		rec.TotalTokens = rec.PromptTokens + rec.CompletionTokens
		batch.TokenUsage = append(batch.TokenUsage, rec)
	}
	if rowsErr := usageRows.Err(); rowsErr != nil {
		usageRows.Close()
		return nil, fmt.Errorf("iterate warehouse token_usage_records: %w", rowsErr)
	}
	usageRows.Close()

	return batch, nil
}
