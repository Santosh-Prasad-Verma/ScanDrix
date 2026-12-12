package database

import (
	"context"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/security/kms"
)

// BackfillReport summarizes idempotent secret re-encryption progress onto tenant_kms_v1 envelopes.
type BackfillReport struct {
	ScannedRows    int `json:"scannedRows"`
	MigratedFields int `json:"migratedFields"`
	SkippedCurrent int `json:"skippedCurrent"`
	FailedFields   int `json:"failedFields"`
}

func (r *Repository) reencryptValue(ctx context.Context, wsID uuid.UUID, purpose, stored string) (newVal string, changed bool, err error) {
	trimmed := strings.TrimSpace(stored)
	if trimmed == "" || kms.IsTenantKMSEnvelope(trimmed) {
		return stored, false, nil
	}
	plain, err := r.decryptStoredSecretStrict(ctx, wsID, purpose, trimmed)
	if err != nil {
		return stored, false, err
	}
	if plain == "" {
		return stored, false, nil
	}
	sealed, err := r.encryptStoredSecret(ctx, wsID, purpose, plain)
	if err != nil {
		return stored, false, err
	}
	return sealed, true, nil
}

// BackfillCoreSecrets migrates legacy ciphertexts in integration_connections, tracked_repositories,
// warehouse_configs, and sso_configs onto workspace-bound tenant_kms_v1 envelopes.
// It is idempotent (already-migrated rows are skipped cleanly) and supports dryRun=true.
func (r *Repository) BackfillCoreSecrets(ctx context.Context, filterWS uuid.UUID, dryRun bool) (BackfillReport, error) {
	var rep BackfillReport
	if r == nil || r.client == nil || r.client.Pool == nil {
		return rep, fmt.Errorf("database unavailable")
	}

	// 1. integration_connections
	type icRow struct {
		id     uuid.UUID
		wsID   uuid.UUID
		tok    string
		secret string
	}
	var icRows []icRow
	if err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		q := `SELECT id, workspace_id, COALESCE(access_token_enc, ''), COALESCE(webhook_secret_enc, '') FROM integration_connections WHERE access_token_enc <> '' OR webhook_secret_enc <> ''`
		var args []any
		if filterWS != uuid.Nil {
			q += ` AND workspace_id = $1`
			args = append(args, filterWS)
		}
		rows, err := tx.Query(ctx, q, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var row icRow
			if err := rows.Scan(&row.id, &row.wsID, &row.tok, &row.secret); err != nil {
				return err
			}
			icRows = append(icRows, row)
		}
		return rows.Err()
	}); err != nil {
		return rep, fmt.Errorf("scan integration_connections: %w", err)
	}

	for _, row := range icRows {
		rep.ScannedRows++
		tokNew, tokChanged, tokErr := r.reencryptValue(ctx, row.wsID, kms.PurposeIntegrationToken, row.tok)
		if tokErr != nil {
			rep.FailedFields++
		} else if tokChanged {
			rep.MigratedFields++
		} else if kms.IsTenantKMSEnvelope(row.tok) {
			rep.SkippedCurrent++
		}

		secNew, secChanged, secErr := r.reencryptValue(ctx, row.wsID, kms.PurposeWebhookSecret, row.secret)
		if secErr != nil {
			rep.FailedFields++
		} else if secChanged {
			rep.MigratedFields++
		} else if kms.IsTenantKMSEnvelope(row.secret) {
			rep.SkippedCurrent++
		}

		if !dryRun && (tokChanged || secChanged) {
			_ = r.client.ExecWithTenant(ctx, row.wsID, func(tx pgx.Tx) error {
				_, err := tx.Exec(ctx, `
					UPDATE integration_connections
					SET access_token_enc = $1, webhook_secret_enc = $2, updated_at = now()
					WHERE workspace_id = $3 AND id = $4
				`, tokNew, secNew, row.wsID, row.id)
				return err
			})
		}
	}

	// 2. tracked_repositories.webhook_secret_enc
	type repoRow struct {
		id     uuid.UUID
		wsID   uuid.UUID
		secret string
	}
	var repoRows []repoRow
	if err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		q := `SELECT id, workspace_id, webhook_secret_enc FROM tracked_repositories WHERE COALESCE(webhook_secret_enc, '') <> ''`
		var args []any
		if filterWS != uuid.Nil {
			q += ` AND workspace_id = $1`
			args = append(args, filterWS)
		}
		rows, err := tx.Query(ctx, q, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var row repoRow
			if err := rows.Scan(&row.id, &row.wsID, &row.secret); err != nil {
				return err
			}
			repoRows = append(repoRows, row)
		}
		return rows.Err()
	}); err != nil {
		return rep, fmt.Errorf("scan tracked_repositories: %w", err)
	}

	for _, row := range repoRows {
		rep.ScannedRows++
		secNew, secChanged, secErr := r.reencryptValue(ctx, row.wsID, kms.PurposeWebhookSecret, row.secret)
		if secErr != nil {
			rep.FailedFields++
			continue
		}
		if !secChanged {
			if kms.IsTenantKMSEnvelope(row.secret) {
				rep.SkippedCurrent++
			}
			continue
		}
		rep.MigratedFields++
		if !dryRun {
			_ = r.client.ExecWithTenant(ctx, row.wsID, func(tx pgx.Tx) error {
				_, err := tx.Exec(ctx, `UPDATE tracked_repositories SET webhook_secret_enc = $1, updated_at = now() WHERE workspace_id = $2 AND id = $3`, secNew, row.wsID, row.id)
				return err
			})
		}
	}

	// 3. warehouse_configs
	type whRow struct {
		id   uuid.UUID
		wsID uuid.UUID
		pw   string
		sa   string
	}
	var whRows []whRow
	if err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		q := `SELECT id, workspace_id, COALESCE(snowflake_password, ''), COALESCE(bigquery_service_account_json, '') FROM warehouse_configs WHERE COALESCE(snowflake_password, '') <> '' OR COALESCE(bigquery_service_account_json, '') <> ''`
		var args []any
		if filterWS != uuid.Nil {
			q += ` AND workspace_id = $1`
			args = append(args, filterWS)
		}
		rows, err := tx.Query(ctx, q, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var row whRow
			if err := rows.Scan(&row.id, &row.wsID, &row.pw, &row.sa); err != nil {
				return err
			}
			whRows = append(whRows, row)
		}
		return rows.Err()
	}); err != nil {
		return rep, fmt.Errorf("scan warehouse_configs: %w", err)
	}

	router := r.TenantKMSRouter()
	for _, row := range whRows {
		rep.ScannedRows++
		pwNew, saNew := row.pw, row.sa
		changed := false

		if row.pw != "" {
			payload := strings.TrimPrefix(row.pw, warehouseCipherPrefix)
			if kms.IsTenantKMSEnvelope(payload) {
				rep.SkippedCurrent++
			} else if plain, decErr := unsealWarehouseSecretWithRouter(ctx, router, row.wsID, row.pw); decErr != nil {
				rep.FailedFields++
			} else if sealed, encErr := sealWarehouseSecretWithRouter(ctx, router, row.wsID, plain); encErr != nil {
				rep.FailedFields++
			} else {
				pwNew = sealed
				changed = true
				rep.MigratedFields++
			}
		}

		if row.sa != "" {
			payload := strings.TrimPrefix(row.sa, warehouseCipherPrefix)
			if kms.IsTenantKMSEnvelope(payload) {
				rep.SkippedCurrent++
			} else if plain, decErr := unsealWarehouseSecretWithRouter(ctx, router, row.wsID, row.sa); decErr != nil {
				rep.FailedFields++
			} else if sealed, encErr := sealWarehouseSecretWithRouter(ctx, router, row.wsID, plain); encErr != nil {
				rep.FailedFields++
			} else {
				saNew = sealed
				changed = true
				rep.MigratedFields++
			}
		}

		if !dryRun && changed {
			_ = r.client.ExecWithTenant(ctx, row.wsID, func(tx pgx.Tx) error {
				_, err := tx.Exec(ctx, `UPDATE warehouse_configs SET snowflake_password = $1, bigquery_service_account_json = $2, updated_at = now() WHERE workspace_id = $3 AND id = $4`, pwNew, saNew, row.wsID, row.id)
				return err
			})
		}
	}

	// 4. sso_configs
	type ssoRow struct {
		wsID uuid.UUID
		raw  []byte
	}
	var ssoRows []ssoRow
	if err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		q := `SELECT workspace_id, provider_config FROM sso_configs WHERE provider_config IS NOT NULL`
		var args []any
		if filterWS != uuid.Nil {
			q += ` AND workspace_id = $1`
			args = append(args, filterWS)
		}
		rows, err := tx.Query(ctx, q, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var row ssoRow
			if err := rows.Scan(&row.wsID, &row.raw); err != nil {
				return err
			}
			ssoRows = append(ssoRows, row)
		}
		return rows.Err()
	}); err != nil {
		return rep, fmt.Errorf("scan sso_configs: %w", err)
	}

	for _, row := range ssoRows {
		rep.ScannedRows++
		if kms.IsTenantKMSEnvelope(string(row.raw)) || strings.Contains(string(row.raw), `"format":"tenant_kms_v1"`) || strings.Contains(string(row.raw), `"format\":\"tenant_kms_v1\"`) {
			rep.SkippedCurrent++
			continue
		}
		prov, decErr := decryptSSOProviderConfigWithRouter(ctx, router, row.wsID, row.raw)
		if decErr != nil {
			rep.FailedFields++
			continue
		}
		sealed, encErr := sealSSOProviderConfigWithRouter(ctx, router, row.wsID, prov)
		if encErr != nil {
			rep.FailedFields++
			continue
		}
		rep.MigratedFields++
		if !dryRun {
			_ = r.client.ExecWithTenant(ctx, row.wsID, func(tx pgx.Tx) error {
				_, err := tx.Exec(ctx, `UPDATE sso_configs SET provider_config = $1::jsonb, updated_at = now() WHERE workspace_id = $2`, string(sealed), row.wsID)
				return err
			})
		}
	}

	return rep, nil
}
