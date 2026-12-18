package controllers

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/sandbox/previewdast"
	"github.com/scandrix/backend/internal/scan"
	"github.com/scandrix/backend/internal/security/archreview"
	"github.com/scandrix/backend/internal/security/sbom"
	"github.com/scandrix/backend/internal/security/surface"
)

func TestScanDrixSecureV2Stores_LiveNeonRoundtrip(t *testing.T) {
	dsn := os.Getenv("SCANDRIX_E2E_RUNTIME_DSN")
	if dsn == "" {
		t.Skip("set SCANDRIX_E2E_RUNTIME_DSN to a live PostgreSQL DSN to exercise Wave 3 stores")
	}

	ctx := context.Background()
	client, err := database.NewClient(ctx, dsn)
	if err != nil {
		t.Fatalf("connect neon: %v", err)
	}
	defer client.Close()
	repo := database.NewRepository(client)

	wsID := uuid.New()
	repoID := uuid.New()
	defer func() {
		_ = client.ExecAsSystem(context.Background(), func(tx pgx.Tx) error {
			_, _ = tx.Exec(context.Background(), `DELETE FROM public.workspaces WHERE id = $1`, wsID)
			return nil
		})
	}()

	if err := client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.workspaces (id, name, slug) VALUES ($1, 'SecureV2 Live', $2)
		`, wsID, "sv2-live-"+wsID.String()[:8]); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO public.tracked_repositories (id, workspace_id, provider, namespace_path, external_id)
			VALUES ($1, $2, 'github', $3, $4)
		`, repoID, wsID, "acme/live-secure-"+repoID.String()[:8], repoID.String()[:12])
		return err
	}); err != nil {
		t.Fatalf("seed workspace/repo: %v", err)
	}

	// 1. archreview.Store roundtrip
	archStore := archreview.NewStore(client)
	savedArch, err := archStore.SaveArchReview(ctx, archreview.ArchReviewReport{
		WorkspaceID:         wsID,
		RepositoryID:        &repoID,
		RepoNamespace:       "acme/live-secure",
		PullNumber:          101,
		HeadSHA:             "sha101",
		SnapshotHash:        "snap101",
		Stage1Triggered:     true,
		MaxSecurityRisk:     archreview.RiskHigh,
		WalkthroughMarkdown: "### Security Arch",
		Status:              "completed",
	})
	if err != nil || savedArch.MaxSecurityRisk != archreview.RiskHigh {
		t.Fatalf("SaveArchReview failed: err=%v rec=%+v", err, savedArch)
	}
	if _, err := archStore.SaveBlastRadius(ctx, archreview.BlastRadiusGraph{
		WorkspaceID:          wsID,
		RepositoryID:         &repoID,
		RepoNamespace:        "acme/live-secure",
		PullNumber:           101,
		HeadSHA:              "sha101",
		SnapshotHash:         "snap101",
		DirectImpactCount:    1,
		Tier1DownstreamCount: 2,
		Nodes:                []archreview.BlastRadiusNode{{ID: "a.go", Path: "a.go", Tier: "direct", Role: "modified"}},
		Edges:                []archreview.BlastRadiusEdge{},
	}); err != nil {
		t.Fatalf("SaveBlastRadius failed: %v", err)
	}

	// 2. Checkpoint scan create + SaveScanCheckpoint + CreateResumedSecurityScan + Focus Mode finding query
	scanRec, err := repo.CreateSecurityScan(ctx, wsID, nil, repoID, "incremental", nil, nil, nil)
	if err != nil {
		t.Fatalf("CreateSecurityScan failed: %v", err)
	}
	scanUUID, _ := uuid.Parse(scanRec.UUID)
	if err := repo.SaveScanCheckpoint(ctx, wsID, scanUUID, []byte(`{"remainingPaths":["b.go","c.go"],"canContinue":true}`), []byte(`[{"engine":"taint_agent","status":"completed"}]`)); err != nil {
		t.Fatalf("SaveScanCheckpoint failed: %v", err)
	}
	resumed, err := repo.CreateResumedSecurityScan(ctx, wsID, scanUUID)
	if err != nil || resumed.ParentScanID == nil || *resumed.ParentScanID != scanRec.UUID {
		t.Fatalf("CreateResumedSecurityScan failed: err=%v resumed=%+v", err, resumed)
	}
	if err := repo.UpsertSecurityScanIssue(ctx, wsID, repoID, scanUUID, "Tainted SQL", "desc", "db.go", 10, 10, "CRITICAL", "security", "fix", "fp-live-1", []byte(`{"vulnerabilityClass":"taint.sql_injection"}`)); err != nil {
		t.Fatalf("UpsertSecurityScanIssue failed: %v", err)
	}
	findings, err := repo.ListSecurityFindings(ctx, wsID, &repoID, "OPEN", true, 50)
	if err != nil || len(findings) != 1 || findings[0].VulnerabilityClass != "taint.sql_injection" {
		t.Fatalf("ListSecurityFindings Focus Mode failed: err=%v findings=%+v", err, findings)
	}

	// 3. surface.Store (5-Lane Attack Surface Map + Security Learnings + Push Drift Reopening)
	surfStore := surface.NewStore(client)
	origHash := scan.NormalizedASTHash("api.go", "package api\nfunc Admin() { return }\n")
	newHash := scan.NormalizedASTHash("api.go", "package api\nfunc Admin() { panic(1) }\n")
	if err := surfStore.UpsertGraph(ctx, wsID, repoID, &scanUUID, []scan.AttackSurfaceNode{
		{NodeKey: "ingress:POST:/admin", Lane: scan.LaneInternetIngress, Label: "POST /admin", FilePath: "api.go", LineNumber: 2, ASTHash: origHash, FreshnessStatus: "verified"},
	}, nil); err != nil {
		t.Fatalf("UpsertGraph failed: %v", err)
	}
	if _, err := surfStore.SaveLearning(ctx, wsID, repoID, scan.SecurityLearning{
		FindingFingerprint: "fp-live-1", RuleID: "taint.sqli", FilePath: "api.go", ASTHash: origHash, Verdict: "false_positive", Status: "active", Actor: "alice",
	}); err != nil {
		t.Fatalf("SaveLearning failed: %v", err)
	}
	triggers, reopenedCnt, err := surfStore.ReconcilePushDrift(ctx, wsID, repoID, map[string]string{"api.go": newHash})
	if err != nil || len(triggers) != 1 || reopenedCnt != 1 {
		t.Fatalf("ReconcilePushDrift failed: err=%v triggers=%d reopened=%d", err, len(triggers), reopenedCnt)
	}

	// 4. sbom.Store + VEX mutation
	sbomStore := sbom.NewStore(client)
	snap, err := sbom.GenerateSnapshot(ctx, sbom.GenerateInput{
		WorkspaceID: wsID, RepositoryID: repoID, RepoNamespace: "acme/live-secure", CommitSHA: "sha1", Format: sbom.FormatCycloneDX17,
		HeadFiles: map[string]string{"go.mod": "module acme/live\nrequire github.com/pkg/errors v0.9.1\n"},
	})
	if err != nil {
		t.Fatalf("GenerateSnapshot failed: %v", err)
	}
	savedSnap, err := sbomStore.SaveSnapshot(ctx, *snap)
	if err != nil || savedSnap.DSSEEnvelope == nil {
		t.Fatalf("SaveSnapshot failed: err=%v snap=%+v", err, savedSnap)
	}
	if err := sbomStore.UpsertAdvisories(ctx, []sbom.DependencyAdvisory{{
		WorkspaceID: wsID, RepositoryID: repoID, SBOMSnapshotID: &savedSnap.ID,
		PackagePURL: "pkg:golang/github.com/pkg/errors@v0.9.1", PackageName: "github.com/pkg/errors",
		InstalledVersion: "v0.9.1", AdvisoryID: "GHSA-live-1", SourceFeed: "osv", Severity: "high",
		VEXStatus: "under_investigation", CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}}); err != nil {
		t.Fatalf("UpsertAdvisories failed: %v", err)
	}
	advList, err := sbomStore.ListAdvisories(ctx, wsID, repoID)
	if err != nil || len(advList) != 1 {
		t.Fatalf("ListAdvisories failed: err=%v len=%d", err, len(advList))
	}
	updAdv, err := sbomStore.UpdateVEX(ctx, wsID, advList[0].ID, "not_affected", "Not reachable in runtime path")
	if err != nil || updAdv.VEXStatus != "not_affected" {
		t.Fatalf("UpdateVEX failed: err=%v upd=%+v", err, updAdv)
	}

	// 5. EffectOracleStore
	oracleStore := previewdast.NewEffectOracleStore(client)
	if _, err := oracleStore.SaveVerification(ctx, previewdast.OracleVerificationResult{
		WorkspaceID: wsID, RepositoryID: repoID, ScanID: &scanUUID, FindingFingerprint: "fp-live-1",
		TargetVMID: "vm-t", ExploitVMID: "vm-e", OracleKind: previewdast.OracleHTTPOOB, Status: "confirmed",
		Reason: "OOB hit verified", EffectEvidence: map[string]any{"hit": true}, DurationMs: 42,
	}); err != nil {
		t.Fatalf("SaveVerification failed: %v", err)
	}
	oracles, err := oracleStore.ListVerifications(ctx, wsID, repoID, 10)
	if err != nil || len(oracles) != 1 || oracles[0].Status != "confirmed" {
		t.Fatalf("ListVerifications failed: err=%v oracles=%+v", err, oracles)
	}

	// 6. Snapshot-pinned ArchReview lookup by headSha/snapshotHash
	pinnedArch, err := archStore.GetArchReview(ctx, wsID, "acme/live-secure", 101, "sha101", "snap101")
	if err != nil || pinnedArch == nil || pinnedArch.SnapshotHash != "snap101" {
		t.Fatalf("expected snapshot-pinned GetArchReview match, got err=%v rec=%+v", err, pinnedArch)
	}
	missedArch, err := archStore.GetArchReview(ctx, wsID, "acme/live-secure", 101, "sha-missing", "")
	if err != nil || missedArch != nil {
		t.Fatalf("expected nil when pinned headSha does not exist, got err=%v rec=%+v", err, missedArch)
	}

	// 7. Line-shift upsert stability + Focus Mode SQL severity rank ordering above >200 LOW issues
	if err := repo.UpsertSecurityScanIssue(ctx, wsID, repoID, scanUUID, "Tainted SQL", "desc shifted", "db.go", 25, 25, "CRITICAL", "security", "fix", "fp-live-1", []byte(`{"vulnerabilityClass":"taint.sql_injection"}`)); err != nil {
		t.Fatalf("shifted line UpsertSecurityScanIssue failed: %v", err)
	}
	if err := client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO public.tracked_issues (
				id, workspace_id, repository_id, title, description, file_path,
				start_line, end_line, severity, category, status, remediation,
				fingerprint, source, security_scan_id, metadata, created_at, updated_at
			)
			SELECT
				gen_random_uuid(), $1, $2, 'Minor nit', 'low desc', 'style.go',
				g, g, 'LOW', 'style', 'OPEN', 'ignore',
				'fp-low-' || g::text || '-' || $4, 'security_scan', $3, '{}'::jsonb,
				now() + (g || ' seconds')::interval, now() + (g || ' seconds')::interval
			FROM generate_series(1, 205) AS g
		`, wsID, repoID, scanUUID, uuid.NewString()[:8])
		return err
	}); err != nil {
		t.Fatalf("seed 205 LOW findings failed: %v", err)
	}
	focusTop, err := repo.ListSecurityFindings(ctx, wsID, &repoID, "OPEN", true, 200)
	if err != nil {
		t.Fatalf("Focus Mode SQL query failed: %v", err)
	}
	if len(focusTop) != 1 || focusTop[0].StartLine != 25 || focusTop[0].Severity != "CRITICAL" {
		t.Fatalf("expected single shifted CRITICAL issue retained cleanly above 205 LOW issues, got %+v", focusTop)
	}
}
