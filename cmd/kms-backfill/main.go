package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/joho/godotenv"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/llm/byok"
	mcpcrypto "github.com/scandrix/backend/internal/mcp/manager/crypto"
	orgparamusecases "github.com/scandrix/backend/internal/organization/application/usecases/organizationparameters"
	"github.com/scandrix/backend/internal/security/kms"
)

func main() {
	_ = godotenv.Load(".env")
	_ = godotenv.Load("../.env")

	apply := flag.Bool("apply", false, "Apply re-encryption changes to the database (default: dry-run)")
	wsFlag := flag.String("workspace", "", "Optional workspace UUID to backfill selectively")
	flag.Parse()

	dbURL := strings.TrimSpace(os.Getenv("DATABASE_URL"))
	if dbURL == "" {
		log.Fatal("DATABASE_URL environment variable is required")
	}

	var filterWS uuid.UUID
	if trimmed := strings.TrimSpace(*wsFlag); trimmed != "" {
		parsed, err := uuid.Parse(trimmed)
		if err != nil {
			log.Fatalf("invalid --workspace UUID: %v", err)
		}
		filterWS = parsed
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	client, err := database.NewClient(ctx, dbURL)
	if err != nil {
		log.Fatalf("database connection failed: %v", err)
	}
	defer client.Close()

	repo := database.NewRepository(client)
	kmsStore := database.NewPgKMSBindingStore(client)
	kmsFallback, err := kms.NewFallbackMasterKeyFromEnv(os.Getenv("APP_ENV"))
	if err != nil {
		log.Fatalf("platform KMS fallback unavailable: %v", err)
	}
	kmsRouter := kms.NewTenantKMSRouter(kmsStore, kmsFallback, kms.NewCloudProviderFromEnv)
	defer kmsRouter.Stop()
	repo.SetTenantKMSRouter(kmsRouter)
	byok.SetTenantKMSRouter(kmsRouter)

	dryRun := !*apply
	fmt.Printf("Tenant KMS backfill starting (dryRun=%v, workspace=%q)\n", dryRun, filterWS)

	coreRep, err := repo.BackfillCoreSecrets(ctx, filterWS, dryRun)
	if err != nil {
		log.Fatalf("core secret backfill failed: %v", err)
	}
	fmt.Printf("Core DB secrets: scanned=%d migrated=%d skipped_current=%d failed=%d\n",
		coreRep.ScannedRows, coreRep.MigratedFields, coreRep.SkippedCurrent, coreRep.FailedFields)

	byokRep, err := backfillBYOKParameters(ctx, client, kmsRouter, filterWS, dryRun)
	if err != nil {
		log.Fatalf("BYOK parameter backfill failed: %v", err)
	}
	fmt.Printf("BYOK configs:    scanned=%d migrated=%d skipped_current=%d failed=%d\n",
		byokRep.ScannedRows, byokRep.MigratedFields, byokRep.SkippedCurrent, byokRep.FailedFields)

	mcpSecret := firstNonEmptyEnv("API_MCP_MANAGER_ENCRYPTION_SECRET", "MCP_MANAGER_SECRET", "KMS_MASTER_KEY")
	if mcpSecret != "" {
		mcpEnc, err := mcpcrypto.NewEncryptor(mcpSecret)
		if err != nil {
			log.Fatalf("init MCP encryptor: %v", err)
		}
		mcpEnc.WithTenantKMSRouter(kmsRouter)
		mcpRep, err := backfillMCPManagerSecrets(ctx, client, mcpEnc, filterWS, dryRun)
		if err != nil {
			log.Fatalf("MCP manager backfill failed: %v", err)
		}
		fmt.Printf("MCP secrets:     scanned=%d migrated=%d skipped_current=%d failed=%d\n",
			mcpRep.ScannedRows, mcpRep.MigratedFields, mcpRep.SkippedCurrent, mcpRep.FailedFields)
	} else {
		fmt.Println("MCP secrets:     skipped (MCP_MANAGER_SECRET / KMS_MASTER_KEY unset)")
	}
}

func firstNonEmptyEnv(keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
	}
	return ""
}

var byokSettingSecretKeys = []string{
	"awsAccessKeyId",
	"awsSecretAccessKey",
	"awsSessionToken",
	"awsBearerToken",
	"serviceAccountJson",
}

func backfillBYOKParameters(ctx context.Context, client *database.Client, router *kms.TenantKMSRouter, filterWS uuid.UUID, dryRun bool) (database.BackfillReport, error) {
	var rep database.BackfillReport
	type paramRow struct {
		wsID uuid.UUID
		raw  []byte
	}
	var rowsList []paramRow
	if err := client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		q := `SELECT workspace_id, config_value FROM organization_parameters WHERE config_key = 'byok_config'`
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
			var r paramRow
			if err := rows.Scan(&r.wsID, &r.raw); err != nil {
				return err
			}
			rowsList = append(rowsList, r)
		}
		return rows.Err()
	}); err != nil {
		return rep, err
	}

	upgradeField := func(wsID uuid.UUID, val string) (string, bool, error) {
		trimmed := strings.TrimSpace(val)
		if trimmed == "" || kms.IsTenantKMSEnvelope(trimmed) {
			return val, false, nil
		}
		plain, err := orgparamusecases.DecryptSecretForWorkspace(ctx, router, wsID, trimmed)
		if err != nil {
			return val, false, err
		}
		if plain == "" {
			return val, false, nil
		}
		sealed, err := byok.EncryptKeyForWorkspace(ctx, router, wsID, plain)
		if err != nil {
			return val, false, err
		}
		return sealed, true, nil
	}

	for _, row := range rowsList {
		rep.ScannedRows++
		cfg, err := byok.MigrateLegacyToV2(row.raw)
		if err != nil || cfg == nil {
			rep.FailedFields++
			continue
		}
		changed := false
		for i := range cfg.Credentials {
			c := &cfg.Credentials[i]
			if c.IsManaged {
				continue
			}
			if c.APIKey != "" {
				if kms.IsTenantKMSEnvelope(c.APIKey) {
					rep.SkippedCurrent++
				} else if next, ch, uErr := upgradeField(row.wsID, c.APIKey); uErr != nil {
					rep.FailedFields++
				} else if ch {
					c.APIKey = next
					changed = true
					rep.MigratedFields++
				}
			}
			for _, sk := range byokSettingSecretKeys {
				if v, ok := c.Settings[sk].(string); ok && strings.TrimSpace(v) != "" {
					if kms.IsTenantKMSEnvelope(v) {
						rep.SkippedCurrent++
					} else if next, ch, uErr := upgradeField(row.wsID, v); uErr != nil {
						rep.FailedFields++
					} else if ch {
						c.Settings[sk] = next
						changed = true
						rep.MigratedFields++
					}
				}
			}
		}
		if !dryRun && changed {
			encoded, err := json.Marshal(cfg)
			if err != nil {
				rep.FailedFields++
				continue
			}
			_ = client.ExecWithTenant(ctx, row.wsID, func(tx pgx.Tx) error {
				_, err := tx.Exec(ctx, `UPDATE organization_parameters SET config_value = $1::jsonb, updated_at = now() WHERE workspace_id = $2 AND config_key = 'byok_config'`, string(encoded), row.wsID)
				return err
			})
		}
	}
	return rep, nil
}

func backfillMCPManagerSecrets(ctx context.Context, client *database.Client, enc *mcpcrypto.Encryptor, filterWS uuid.UUID, dryRun bool) (database.BackfillReport, error) {
	var rep database.BackfillReport
	var hasTables bool
	_ = client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT to_regclass('"mcp-manager"."mcp_integrations"') IS NOT NULL`).Scan(&hasTables)
	})
	if !hasTables {
		return rep, nil
	}

	type intRow struct {
		id      uuid.UUID
		orgID   string
		auth    string
		headers string
	}
	var intRows []intRow
	if err := client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		q := `SELECT "id", "organizationId", COALESCE("auth", ''), COALESCE("headers", '') FROM "mcp-manager"."mcp_integrations" WHERE COALESCE("auth", '') <> '' OR COALESCE("headers", '') <> ''`
		var args []any
		if filterWS != uuid.Nil {
			q += ` AND "organizationId" = $1`
			args = append(args, filterWS.String())
		}
		rows, err := tx.Query(ctx, q, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var r intRow
			if err := rows.Scan(&r.id, &r.orgID, &r.auth, &r.headers); err != nil {
				return err
			}
			intRows = append(intRows, r)
		}
		return rows.Err()
	}); err != nil {
		return rep, err
	}

	for _, row := range intRows {
		rep.ScannedRows++
		authNew, hdrNew := row.auth, row.headers
		changed := false
		for _, field := range []struct {
			raw     string
			purpose string
			target  *string
		}{
			{row.auth, kms.PurposeMCPIntegrationAuth, &authNew},
			{row.headers, kms.PurposeMCPIntegrationHeaders, &hdrNew},
		} {
			if field.raw == "" {
				continue
			}
			if kms.IsTenantKMSEnvelope(field.raw) {
				rep.SkippedCurrent++
				continue
			}
			plain, err := enc.DecryptForWorkspace(ctx, row.orgID, field.purpose, field.raw)
			if err != nil {
				rep.FailedFields++
				continue
			}
			sealed, err := enc.EncryptForWorkspace(ctx, row.orgID, field.purpose, plain)
			if err != nil {
				rep.FailedFields++
				continue
			}
			*field.target = sealed
			changed = true
			rep.MigratedFields++
		}
		if !dryRun && changed {
			wsID, _ := uuid.Parse(row.orgID)
			if wsID != uuid.Nil {
				_ = client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
					_, err := tx.Exec(ctx, `UPDATE "mcp-manager"."mcp_integrations" SET "auth" = $1, "headers" = $2, "updatedAt" = now() WHERE "id" = $3 AND "organizationId" = $4`, authNew, hdrNew, row.id, row.orgID)
					return err
				})
			}
		}
	}

	type oauthRow struct {
		id    uuid.UUID
		orgID string
		auth  string
	}
	var oauthRows []oauthRow
	if err := client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		q := `SELECT "id", "organizationId", COALESCE("auth", '') FROM "mcp-manager"."mcp_integration_oauth" WHERE COALESCE("auth", '') <> ''`
		var args []any
		if filterWS != uuid.Nil {
			q += ` AND "organizationId" = $1`
			args = append(args, filterWS.String())
		}
		rows, err := tx.Query(ctx, q, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var r oauthRow
			if err := rows.Scan(&r.id, &r.orgID, &r.auth); err != nil {
				return err
			}
			oauthRows = append(oauthRows, r)
		}
		return rows.Err()
	}); err != nil {
		return rep, err
	}

	for _, row := range oauthRows {
		rep.ScannedRows++
		if kms.IsTenantKMSEnvelope(row.auth) {
			rep.SkippedCurrent++
			continue
		}
		plain, err := enc.DecryptForWorkspace(ctx, row.orgID, kms.PurposeMCPOAuthState, row.auth)
		if err != nil {
			rep.FailedFields++
			continue
		}
		sealed, err := enc.EncryptForWorkspace(ctx, row.orgID, kms.PurposeMCPOAuthState, plain)
		if err != nil {
			rep.FailedFields++
			continue
		}
		rep.MigratedFields++
		if !dryRun {
			wsID, _ := uuid.Parse(row.orgID)
			if wsID != uuid.Nil {
				_ = client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
					_, err := tx.Exec(ctx, `UPDATE "mcp-manager"."mcp_integration_oauth" SET "auth" = $1, "updatedAt" = now() WHERE "id" = $2 AND "organizationId" = $3`, sealed, row.id, row.orgID)
					return err
				})
			}
		}
	}

	return rep, nil
}
