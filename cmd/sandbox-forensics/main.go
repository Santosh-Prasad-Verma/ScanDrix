package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/sandbox/e2b"
	"github.com/scandrix/backend/internal/sandbox/instabox"
	"github.com/scandrix/backend/internal/sandbox/sandscale"
	"github.com/scandrix/backend/internal/sandbox/vercel"
)

func main() {
	providerFlag := flag.String("provider", "e2b", "Target sandbox provider: e2b, e2b-fallback, vercel, instabox, sandscale, or all")
	endpoint := flag.String("endpoint", firstNonEmpty(os.Getenv("E2B_ENDPOINT"), "https://api.e2b.dev"), "E2B management API endpoint")
	targetEnv := flag.String("env", firstNonEmpty(os.Getenv("ENVIRONMENT"), os.Getenv("APP_ENV"), os.Getenv("SCANDRIX_ENV")), "Required metadata.env filter unless -all-envs=true")
	allEnvs := flag.Bool("all-envs", false, "Export sandboxes across every metadata.env (use only for full incident response)")
	sandboxIDsCSV := flag.String("sandbox-ids", "", "Optional comma-separated sandbox IDs to narrow export")
	outDir := flag.String("out-dir", "", "Output directory for immutable forensic bundle (defaults to ./forensics-<timestamp>)")
	lookback := flag.Duration("lookback", 72*time.Hour, "DB sandbox_leases lookback window")
	includeDB := flag.Bool("include-leases", false, "Also query PostgreSQL sandbox_leases (uses DATABASE_URL)")
	exposureReport := flag.Bool("exposure-report", false, "Print read-only P0-00 exposure review JSON (earliest lease, workspace/repo counts, auto-approve DB flags, and optional live /v2/sandboxes counts) without deleting")
	confirmDelete := flag.Bool("confirm-delete", false, "After exporting forensic artifacts, execute DELETE /sandboxes/{id} on matched sandboxes")
	flag.Parse()

	if *exposureReport {
		dsn := strings.TrimSpace(os.Getenv("DATABASE_URL"))
		if dsn == "" {
			fmt.Fprintln(os.Stderr, "sandbox-forensics: -exposure-report requires DATABASE_URL")
			os.Exit(1)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		dbMetrics, err := queryExposureMetricsReadOnly(ctx, dsn)
		if err != nil {
			fmt.Fprintf(os.Stderr, "sandbox-forensics -exposure-report DB query failed: %v\n", err)
			os.Exit(1)
		}
		rep := &e2b.ExposureReport{
			GeneratedAt: time.Now().UTC(),
			TargetEnv:   strings.TrimSpace(*targetEnv),
			Database:    *dbMetrics,
		}
		if apiKey := strings.TrimSpace(os.Getenv("E2B_API_KEY")); apiKey != "" {
			if err := e2b.CollectLiveV2Counts(ctx, rep, apiKey, *endpoint, *targetEnv, nil); err != nil {
				fmt.Fprintf(os.Stderr, "sandbox-forensics warning: E2B /v2/sandboxes check failed: %v\n", err)
			}
		}
		outBytes, _ := json.MarshalIndent(rep, "", "  ")
		fmt.Println(string(outBytes))
		return
	}

	targetProvider := strings.ToLower(strings.TrimSpace(*providerFlag))
	if targetProvider == "" {
		targetProvider = "e2b"
	}
	switch targetProvider {
	case "e2b", "e2b-fallback", "vercel", "instabox", "sandscale", "all":
	default:
		fmt.Fprintf(os.Stderr, "sandbox-forensics: unsupported -provider %q (want e2b, e2b-fallback, vercel, instabox, sandscale, or all)\n", targetProvider)
		os.Exit(1)
	}

	resolvedOutDir := strings.TrimSpace(*outDir)
	if resolvedOutDir == "" {
		resolvedOutDir = fmt.Sprintf("forensics-%s", time.Now().UTC().Format("20060102T150405Z"))
	}

	var idFilter map[string]struct{}
	if raw := strings.TrimSpace(*sandboxIDsCSV); raw != "" {
		idFilter = make(map[string]struct{})
		for _, part := range strings.Split(raw, ",") {
			if clean := strings.TrimSpace(part); clean != "" {
				idFilter[clean] = struct{}{}
			}
		}
	}

	var leaseFetcher func(ctx context.Context, since time.Time) ([]e2b.ForensicLeaseRecord, error)
	if *includeDB {
		dsn := strings.TrimSpace(os.Getenv("DATABASE_URL"))
		if dsn == "" {
			fmt.Fprintln(os.Stderr, "sandbox-forensics: -include-leases requires DATABASE_URL")
			os.Exit(1)
		}
		leaseFetcher = func(ctx context.Context, since time.Time) ([]e2b.ForensicLeaseRecord, error) {
			return querySandboxLeasesReadOnly(ctx, dsn, since)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	// Non-E2B provider-only export path (vercel, instabox, or sandscale).
	if targetProvider == "vercel" || targetProvider == "instabox" || targetProvider == "sandscale" {
		prov, err := buildFallbackProviderForForensics(targetProvider)
		if err != nil {
			fmt.Fprintf(os.Stderr, "sandbox-forensics: %v\n", err)
			os.Exit(1)
		}
		fbReport, err := runFallbackForensicExport(ctx, prov, fallbackForensicConfig{
			TargetEnv:     *targetEnv,
			AllEnvs:       *allEnvs,
			SandboxIDs:    idFilter,
			OutDir:        resolvedOutDir,
			ConfirmDelete: *confirmDelete,
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "sandbox-forensics (%s) failed: %v\n", targetProvider, err)
			os.Exit(1)
		}
		outBytes, _ := json.MarshalIndent(fbReport, "", "  ")
		fmt.Println(string(outBytes))
		if fbReport.DeleteErrors > 0 {
			os.Exit(2)
		}
		return
	}

	if targetProvider == "e2b-fallback" {
		fbKey := strings.TrimSpace(os.Getenv("E2B_FALLBACK_API_KEY"))
		if fbKey == "" {
			fmt.Fprintln(os.Stderr, "sandbox-forensics: E2B_FALLBACK_API_KEY env var is required for -provider=e2b-fallback")
			os.Exit(1)
		}
		fbRep, fErr := e2b.RunForensicExport(ctx, e2b.ForensicConfig{
			APIKey:        fbKey,
			Endpoint:      firstNonEmpty(os.Getenv("E2B_FALLBACK_ENDPOINT"), *endpoint),
			TargetEnv:     *targetEnv,
			AllEnvs:       *allEnvs,
			SandboxIDs:    idFilter,
			OutDir:        resolvedOutDir,
			Lookback:      *lookback,
			ConfirmDelete: *confirmDelete,
			LeaseFetcher:  leaseFetcher,
		})
		if fErr != nil {
			fmt.Fprintf(os.Stderr, "sandbox-forensics (e2b-fallback) failed: %v\n", fErr)
			os.Exit(1)
		}
		outBytes, _ := json.MarshalIndent(map[string]any{
			"provider":          "e2b-fallback",
			"exported_at":       fbRep.ExportedAt,
			"out_dir":           resolvedOutDir,
			"target_env":        fbRep.TargetEnv,
			"all_envs":          fbRep.AllEnvs,
			"total_v2_listed":   fbRep.TotalV2Listed,
			"matched_sandboxes": fbRep.MatchedSandboxes,
			"running_count":     fbRep.RunningCount,
			"paused_count":      fbRep.PausedCount,
			"exported_leases":   fbRep.ExportedLeases,
			"deleted_count":     fbRep.DeletedCount,
			"delete_errors":     fbRep.DeleteErrors,
			"artifact_files":    fbRep.ArtifactFiles,
		}, "", "  ")
		fmt.Println(string(outBytes))
		if fbRep.DeleteErrors > 0 {
			os.Exit(2)
		}
		return
	}

	apiKey := strings.TrimSpace(os.Getenv("E2B_API_KEY"))
	if apiKey == "" {
		fmt.Fprintln(os.Stderr, "sandbox-forensics: E2B_API_KEY env var is required")
		os.Exit(1)
	}

	report, err := e2b.RunForensicExport(ctx, e2b.ForensicConfig{
		APIKey:        apiKey,
		Endpoint:      *endpoint,
		TargetEnv:     *targetEnv,
		AllEnvs:       *allEnvs,
		SandboxIDs:    idFilter,
		OutDir:        resolvedOutDir,
		Lookback:      *lookback,
		ConfirmDelete: *confirmDelete,
		LeaseFetcher:  leaseFetcher,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "sandbox-forensics failed: %v\n", err)
		os.Exit(1)
	}

	summary := map[string]any{
		"exported_at":       report.ExportedAt,
		"out_dir":           resolvedOutDir,
		"target_env":        report.TargetEnv,
		"all_envs":          report.AllEnvs,
		"total_v2_listed":   report.TotalV2Listed,
		"matched_sandboxes": report.MatchedSandboxes,
		"running_count":     report.RunningCount,
		"paused_count":      report.PausedCount,
		"exported_leases":   report.ExportedLeases,
		"deleted_count":     report.DeletedCount,
		"delete_errors":     report.DeleteErrors,
		"artifact_files":    report.ArtifactFiles,
	}
	deleteErrors := report.DeleteErrors

	if targetProvider == "all" {
		fallbackReports := make([]*fallbackForensicReport, 0, 3)
		var fallbackErrs []string
		if fbKey := strings.TrimSpace(os.Getenv("E2B_FALLBACK_API_KEY")); fbKey != "" && fbKey != apiKey {
			fbDir := resolvedOutDir + "/e2b-fallback"
			fbRep, fErr := e2b.RunForensicExport(ctx, e2b.ForensicConfig{
				APIKey:        fbKey,
				Endpoint:      firstNonEmpty(os.Getenv("E2B_FALLBACK_ENDPOINT"), *endpoint),
				TargetEnv:     *targetEnv,
				AllEnvs:       *allEnvs,
				SandboxIDs:    idFilter,
				OutDir:        fbDir,
				Lookback:      *lookback,
				ConfirmDelete: *confirmDelete,
			})
			if fErr != nil {
				fallbackErrs = append(fallbackErrs, fmt.Sprintf("e2b-fallback: %v", fErr))
				deleteErrors++
			} else {
				summary["e2b_fallback_export"] = map[string]any{
					"out_dir":           fbDir,
					"matched_sandboxes": fbRep.MatchedSandboxes,
					"running_count":     fbRep.RunningCount,
					"paused_count":      fbRep.PausedCount,
					"deleted_count":     fbRep.DeletedCount,
					"delete_errors":     fbRep.DeleteErrors,
				}
				deleteErrors += fbRep.DeleteErrors
			}
		}
		for _, name := range []string{"vercel", "instabox", "sandscale"} {
			prov, bErr := buildFallbackProviderForForensics(name)
			if bErr != nil {
				continue
			}
			fbRep, fErr := runFallbackForensicExport(ctx, prov, fallbackForensicConfig{
				TargetEnv:     *targetEnv,
				AllEnvs:       *allEnvs,
				SandboxIDs:    idFilter,
				OutDir:        resolvedOutDir,
				ConfirmDelete: *confirmDelete,
			})
			if fErr != nil {
				fallbackErrs = append(fallbackErrs, fmt.Sprintf("%s: %v", name, fErr))
				deleteErrors++
				continue
			}
			deleteErrors += fbRep.DeleteErrors
			fallbackReports = append(fallbackReports, fbRep)
		}
		summary["fallback_exports"] = fallbackReports
		if len(fallbackErrs) > 0 {
			summary["fallback_errors"] = fallbackErrs
		}
	}

	// Never echo API keys or database URLs in stdout JSON.
	outBytes, _ := json.MarshalIndent(summary, "", "  ")
	fmt.Println(string(outBytes))
	if deleteErrors > 0 {
		os.Exit(2)
	}
}

func buildFallbackProviderForForensics(name string) (fallbackForensicProvider, error) {
	switch name {
	case "vercel":
		tok := strings.TrimSpace(os.Getenv("VERCEL_TOKEN"))
		enabled := strings.EqualFold(strings.TrimSpace(os.Getenv("VERCEL_SANDBOX_ENABLED")), "true") || strings.TrimSpace(os.Getenv("VERCEL_SANDBOX_ENABLED")) == "1"
		if tok == "" || !enabled {
			return nil, fmt.Errorf("VERCEL_TOKEN and VERCEL_SANDBOX_ENABLED=true are required for -provider=vercel")
		}
		return vercel.NewProvider(vercel.Config{
			Token:       tok,
			Enabled:     true,
			AccountSlug: strings.TrimSpace(os.Getenv("VERCEL_ACCOUNT_SLUG")),
			ProjectID:   strings.TrimSpace(os.Getenv("VERCEL_PROJECT_ID")),
			TeamID:      strings.TrimSpace(os.Getenv("VERCEL_TEAM_ID")),
			Environment: firstNonEmpty(os.Getenv("ENVIRONMENT"), os.Getenv("APP_ENV"), os.Getenv("SCANDRIX_ENV")),
		}), nil
	case "instabox":
		key := strings.TrimSpace(os.Getenv("INSTABOX_API_KEY"))
		if key == "" {
			return nil, fmt.Errorf("INSTABOX_API_KEY env var is required for -provider=instabox")
		}
		return instabox.NewProvider(instabox.Config{
			BaseURL:     strings.TrimSpace(os.Getenv("INSTABOX_API_URL")),
			APIKey:      key,
			Environment: firstNonEmpty(os.Getenv("ENVIRONMENT"), os.Getenv("APP_ENV"), os.Getenv("SCANDRIX_ENV")),
		}), nil
	case "sandscale":
		key := strings.TrimSpace(os.Getenv("SANDSCALE_API_KEY"))
		if key == "" {
			return nil, fmt.Errorf("SANDSCALE_API_KEY env var is required for -provider=sandscale")
		}
		return sandscale.NewProvider(sandscale.Config{
			BaseURL:     strings.TrimSpace(os.Getenv("SANDSCALE_API_URL")),
			APIKey:      key,
			Environment: firstNonEmpty(os.Getenv("ENVIRONMENT"), os.Getenv("APP_ENV"), os.Getenv("SCANDRIX_ENV")),
		}), nil
	default:
		return nil, fmt.Errorf("unsupported fallback provider %q", name)
	}
}

func querySandboxLeasesReadOnly(ctx context.Context, dsn string, since time.Time) ([]e2b.ForensicLeaseRecord, error) {
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return nil, err
	}
	defer conn.Close(ctx)

	tx, err := conn.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	if _, err := tx.Exec(ctx, "SELECT set_config('app.is_system_worker', 'true', true)"); err != nil {
		return nil, err
	}

	rows, err := tx.Query(ctx, `
		SELECT
			pr_key,
			COALESCE(sandbox_id, ''),
			COALESCE(external_sandbox_id, ''),
			COALESCE(provider_name, ''),
			COALESCE(organization_id::text, ''),
			COALESCE(repository_id, ''),
			COALESCE(pr_number, ''),
			COALESCE(consumer, ''),
			state,
			lease_count,
			created_at,
			expires_at,
			kill_at,
			COALESCE(cleanup_status, ''),
			cleanup_attempts,
			COALESCE(cleanup_error, '')
		FROM sandbox_leases
		WHERE created_at >= $1 OR expires_at >= $1
		ORDER BY created_at DESC
		LIMIT 5000
	`, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []e2b.ForensicLeaseRecord
	for rows.Next() {
		var rec e2b.ForensicLeaseRecord
		if scanErr := rows.Scan(
			&rec.PrKey,
			&rec.SandboxID,
			&rec.ExternalSandboxID,
			&rec.ProviderName,
			&rec.OrganizationID,
			&rec.RepositoryID,
			&rec.PRNumber,
			&rec.Consumer,
			&rec.State,
			&rec.LeaseCount,
			&rec.CreatedAt,
			&rec.ExpiresAt,
			&rec.KillAt,
			&rec.CleanupStatus,
			&rec.CleanupAttempts,
			&rec.CleanupError,
		); scanErr != nil {
			return nil, scanErr
		}
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return out, nil
}

func queryExposureMetricsReadOnly(ctx context.Context, dsn string) (*e2b.ExposureDBMetrics, error) {
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return nil, err
	}
	defer conn.Close(ctx)

	tx, err := conn.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	if _, err := tx.Exec(ctx, "SELECT set_config('app.is_system_worker', 'true', true)"); err != nil {
		return nil, err
	}

	out := &e2b.ExposureDBMetrics{}
	if err := tx.QueryRow(ctx, `
		SELECT
			MIN(created_at),
			MAX(created_at),
			COUNT(*)::int,
			COUNT(*) FILTER (WHERE state IN ('CREATING', 'READY'))::int,
			COUNT(*) FILTER (WHERE state = 'PAUSED')::int,
			COUNT(*) FILTER (WHERE COALESCE(cleanup_status, '') <> 'completed')::int,
			COUNT(DISTINCT organization_id)::int,
			COUNT(DISTINCT repository_id)::int
		FROM public.sandbox_leases
	`).Scan(
		&out.EarliestLeaseAt,
		&out.LatestLeaseAt,
		&out.TotalLeases,
		&out.ActiveLeases,
		&out.PausedLeases,
		&out.UncleanedLeases,
		&out.DistinctWorkspaces,
		&out.DistinctRepositories,
	); err != nil {
		return nil, fmt.Errorf("query sandbox_leases summary: %w", err)
	}

	_ = tx.QueryRow(ctx, `
		SELECT COUNT(*)::int
		FROM public.organization_parameters
		WHERE config_key = 'review_parameters'
		  AND is_active = true
		  AND (
			LOWER(COALESCE(config_value->>'autoApproveCleanPRs', '')) = 'true'
			OR LOWER(COALESCE(config_value->>'autoApproveCleanPrs', '')) = 'true'
			OR LOWER(COALESCE(config_value->>'autoApprove', '')) = 'true'
		  )
	`).Scan(&out.AutoApproveOrgParamsCount)

	_ = tx.QueryRow(ctx, `
		SELECT COUNT(*)::int
		FROM public.tracked_repositories
		WHERE LOWER(COALESCE(review_settings->>'autoApproveCleanPRs', '')) = 'true'
		   OR LOWER(COALESCE(review_settings->>'autoApproveCleanPrs', '')) = 'true'
		   OR LOWER(COALESCE(review_settings->>'autoApprove', '')) = 'true'
		   OR LOWER(COALESCE(review_settings->'codeReviewConfig'->>'autoApproveCleanPRs', '')) = 'true'
	`).Scan(&out.AutoApproveRepoSettingsCount)

	_ = tx.QueryRow(ctx, `
		SELECT
			COUNT(*) FILTER (WHERE COALESCE(gl_bb_sandbox_enabled, false))::int,
			COUNT(*) FILTER (WHERE COALESCE(sandbox_paused, false))::int
		FROM public.workspaces
	`).Scan(&out.GLBBEnabledWorkspacesCount, &out.SandboxPausedWorkspacesCount)

	_ = tx.QueryRow(ctx, `
		SELECT COUNT(*)::int
		FROM public.tracked_repositories
		WHERE lower(provider) IN ('gitlab', 'bitbucket')
		  AND COALESCE(ro_clone_token_enc, '') <> ''
	`).Scan(&out.GLBBConfiguredRepoTokens)

	rows, err := tx.Query(ctx, `
		SELECT
			COALESCE(organization_id::text, 'unknown'),
			COUNT(*)::int,
			MIN(created_at),
			MAX(created_at),
			COUNT(*) FILTER (WHERE COALESCE(cleanup_status, '') <> 'completed')::int
		FROM public.sandbox_leases
		GROUP BY organization_id
		ORDER BY COUNT(*) DESC
		LIMIT 200
	`)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var rec e2b.ExposureWorkspaceCount
			if sErr := rows.Scan(&rec.WorkspaceID, &rec.LeaseCount, &rec.FirstCreatedAt, &rec.LastCreatedAt, &rec.UncleanedCount); sErr != nil {
				return nil, sErr
			}
			out.WorkspaceBreakdown = append(out.WorkspaceBreakdown, rec)
		}
		if rErr := rows.Err(); rErr != nil {
			return nil, rErr
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return out, nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}
