package suite

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/database"
)

func TestAnalyticsSuiteLiveNeon(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("SCANDRIX_E2E_RUNTIME_DSN"))
	if dsn == "" {
		dsn = strings.TrimSpace(os.Getenv("DATABASE_URL"))
	}
	if dsn == "" {
		t.Skip("SCANDRIX_E2E_RUNTIME_DSN / DATABASE_URL not configured")
	}

	ctx := context.Background()
	db, err := database.NewClient(ctx, dsn)
	if err != nil {
		t.Fatalf("connect db: %v", err)
	}
	defer db.Close()

	svc := NewService(db)
	wsID := uuid.New()
	repoID := uuid.New()
	reviewID := uuid.New()
	finding1 := uuid.New()
	finding2 := uuid.New()
	now := time.Now().UTC()

	// Seed isolated tenant workspace & clean up afterwards.
	err = db.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO workspaces (id, slug, name, status) VALUES ($1, $2, 'Analytics Suite Test WS', 'ACTIVE')`,
			wsID, "analytics-test-"+wsID.String()[:8]); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO tracked_repositories (id, workspace_id, provider, external_id, namespace_path, default_branch, is_active)
			VALUES ($1, $2, 'github', $3, 'org/payments-api', 'main', true)
		`, repoID, wsID, "ext-"+repoID.String()[:8]); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed workspace/repo: %v", err)
	}
	t.Cleanup(func() {
		_ = db.ExecAsSystem(context.Background(), func(tx pgx.Tx) error {
			_, _ = tx.Exec(context.Background(), `DELETE FROM workspaces WHERE id = $1`, wsID)
			return nil
		})
	})

	win := QueryFilter{Start: now.AddDate(0, 0, -7), End: now.Add(time.Hour)}

	// 1. Empty workspace must report 0 counts and nil + unavailable reasons (AGENTS.md §2.7).
	emptySummary, err := svc.GetPRReviewsSummary(ctx, wsID, win)
	if err != nil {
		t.Fatalf("empty GetPRReviewsSummary: %v", err)
	}
	if emptySummary.ActiveRepositories != 0 || emptySummary.MergedPullRequests != 0 || emptySummary.ScanDrixCommentsPosted != 0 {
		t.Fatalf("expected 0 counts on empty workspace, got %+v", emptySummary)
	}
	if emptySummary.AcceptanceRate != nil || emptySummary.ReviewerTimeSavedMinutes != nil || emptySummary.AvgCommentsPerPRByScanDrix != nil {
		t.Fatalf("expected nil derived rates on empty workspace, got %+v", emptySummary)
	}
	if len(emptySummary.Unavailable) < 4 {
		t.Fatalf("expected unavailable reasons on empty workspace, got %+v", emptySummary.Unavailable)
	}

	// 2. Seed real review, findings, feedback, merged PR, gate evaluation, and learning.
	err = db.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO pull_request_reviews (id, workspace_id, repository_id, pull_number, title, head_sha, base_sha, author_username, state, findings_count, created_at, completed_at)
			VALUES ($1, $2, $3, 42, 'Harden webhook verifier', 'sha-head', 'sha-base', 'alice', 'COMPLETED', 2, $4, $5)
		`, reviewID, wsID, repoID, now.Add(-10*time.Minute), now.Add(-8*time.Minute)); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO code_findings (id, review_id, workspace_id, file_path, start_line, end_line, severity, category, title, description, remediation, fingerprint, status, created_at)
			VALUES
			($1, $2, $3, 'auth.go', 10, 14, 'HIGH', 'security', 'Timing compare', 'Use subtle.ConstantTimeCompare', 'Replace ==', 'fp-1', 'RESOLVED', $4),
			($5, $2, $3, 'handler.go', 22, 24, 'MEDIUM', 'bug', 'Nil pointer', 'Check err before deref', 'Add nil check', 'fp-2', 'OPEN', $4)
		`, finding1, reviewID, wsID, now.Add(-9*time.Minute), finding2); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO platform_pull_requests (workspace_id, repository_id, number, title, status, merged, provider, opened_at, closed_at, user_data)
			VALUES ($1, $2, 42, 'Harden webhook verifier', 'MERGED', true, 'github', $3, $4, '{"login":"alice"}'::jsonb)
		`, wsID, repoID.String(), now.Add(-60*time.Minute), now.Add(-30*time.Minute)); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO review_gate_evaluations (workspace_id, repository_id, pull_number, head_sha, gate_name, mode, status, reason, evaluated_at)
			VALUES
			($1, $2, 42, 'sha-head', 'security-policy', 'enforce', 'pass', 'All critical findings resolved', $3),
			($1, $2, 42, 'sha-head', 'coverage-drop', 'warn', 'warn', 'Delta -0.4%', $3)
		`, wsID, repoID.String(), now.Add(-5*time.Minute)); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed review telemetry: %v", err)
	}

	// 3. Assert hand-derived real metrics match!
	sum, err := svc.GetPRReviewsSummary(ctx, wsID, win)
	if err != nil {
		t.Fatalf("seeded GetPRReviewsSummary: %v", err)
	}
	if sum.ActiveRepositories != 1 || sum.MergedPullRequests != 1 || sum.ScanDrixCommentsPosted != 2 || sum.ToolFindingsSAST != 1 {
		t.Fatalf("unexpected summary counts: %+v", sum)
	}
	if sum.AcceptanceRate == nil || *sum.AcceptanceRate != 50.0 {
		t.Fatalf("expected acceptance rate 50.0%% (1 of 2 resolved), got %v", sum.AcceptanceRate)
	}
	if sum.MedianReadyToMergeMinutes == nil || *sum.MedianReadyToMergeMinutes < 29.0 || *sum.MedianReadyToMergeMinutes > 31.0 {
		t.Fatalf("expected ~30m median merge time, got %v", sum.MedianReadyToMergeMinutes)
	}

	qual, err := svc.GetPRQualityMetrics(ctx, wsID, win)
	if err != nil || len(qual.BySeverity) != 2 {
		t.Fatalf("GetPRQualityMetrics err=%v len=%d", err, len(qual.BySeverity))
	}

	tm, err := svc.GetPRTimeMetrics(ctx, wsID, win)
	if err != nil || tm.TimeToMerge.SampleCount != 1 {
		t.Fatalf("GetPRTimeMetrics err=%v samples=%d", err, tm.TimeToMerge.SampleCount)
	}

	kb, err := svc.GetPRKnowledgeBase(ctx, wsID, win)
	if err != nil || len(kb.ToolFindingsBySeverity) != 2 {
		t.Fatalf("GetPRKnowledgeBase err=%v", err)
	}

	tr, err := svc.GetPROrgTrends(ctx, wsID, win)
	if err != nil || len(tr.WeeklyPullRequests) == 0 || len(tr.MostActivePullRequestAuthors) != 1 {
		t.Fatalf("GetPROrgTrends err=%v prs=%d authors=%d", err, len(tr.WeeklyPullRequests), len(tr.MostActivePullRequestAuthors))
	}

	pm, err := svc.GetPreMergeChecks(ctx, wsID, win)
	if err != nil || pm.TotalChecks != 2 || pm.PassCount != 1 || pm.WarnCount != 1 {
		t.Fatalf("GetPreMergeChecks err=%v data=%+v", err, pm)
	}

	rd, err := svc.GetReviewDetails(ctx, wsID, win)
	if err != nil || rd.TotalReviews != 1 || len(rd.Reviews) != 1 || rd.Reviews[0].HighCount != 1 {
		t.Fatalf("GetReviewDetails err=%v data=%+v", err, rd)
	}

	ideRes, err := svc.GetIDECLIAnalytics(ctx, wsID, win)
	if err != nil || ideRes == nil {
		t.Fatalf("GetIDECLIAnalytics err=%v", err)
	}

	for _, dom := range []string{"secure", "triage", "chatops", "automations", "coding-agent"} {
		dres, err := svc.GetDomainAnalytics(ctx, wsID, dom, win)
		if err != nil || dres == nil {
			t.Fatalf("GetDomainAnalytics(%s) err=%v", dom, err)
		}
	}

	csvBytes, err := svc.ExportPRReviewsCSV(ctx, wsID, win)
	if err != nil || !strings.Contains(string(csvBytes), "org/payments-api") {
		t.Fatalf("ExportPRReviewsCSV err=%v csv=%q", err, string(csvBytes))
	}
}
