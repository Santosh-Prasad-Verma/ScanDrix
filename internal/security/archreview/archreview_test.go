package archreview

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/review/diff"
	"github.com/scandrix/backend/internal/review/knowledge"
)

func TestEvaluate_Stage1SkipsNonSecurityDocsAndCSS(t *testing.T) {
	raw := `diff --git a/docs/README.md b/docs/README.md
--- a/docs/README.md
+++ b/docs/README.md
@@ -1,2 +1,3 @@
 # Guide
+Updated copy for onboarding.
`
	patches, err := diff.ParseUnifiedDiff(strings.NewReader(raw))
	if err != nil {
		t.Fatalf("parse diff: %v", err)
	}
	report, blast := Evaluate(AnalyzeInput{
		WorkspaceID:   uuid.New(),
		RepoNamespace: "acme/web",
		PullNumber:    42,
		HeadSHA:       "deadbeef",
		Patches:       patches,
	})
	if report.Stage1Triggered {
		t.Fatalf("expected Stage 1 gate to skip doc change, got signals %+v", report.Stage1Signals)
	}
	if report.Status != "skipped" || report.MaxSecurityRisk != RiskSkipped {
		t.Fatalf("expected skipped status/risk, got status=%s risk=%s", report.Status, report.MaxSecurityRisk)
	}
	if blast == nil || blast.SnapshotHash != report.SnapshotHash {
		t.Fatalf("expected snapshot-pinned blast radius hash match")
	}
}

func TestEvaluate_MaterialSecurityTriadInstructionsAndBlastRadius(t *testing.T) {
	raw := `diff --git a/internal/api/payments_handler.go b/internal/api/payments_handler.go
--- a/internal/api/payments_handler.go
+++ b/internal/api/payments_handler.go
@@ -10,4 +10,7 @@ package api
 func HandlePayout(w http.ResponseWriter, r *http.Request) {
+	// token validation added via RequirePolicy
+	RequirePolicy(r.Context())
+	tx.Exec("INSERT INTO payouts VALUES ($1)", amount)
 }
`
	patches, err := diff.ParseUnifiedDiff(strings.NewReader(raw))
	if err != nil {
		t.Fatalf("parse diff: %v", err)
	}

	idx := knowledge.NewSymbolIndex()
	idx.AddDefinition(knowledge.SymbolDefinition{
		Name:     "HandlePayout",
		Package:  "api",
		Kind:     knowledge.KindFunction,
		Location: knowledge.SymbolLocation{FilePath: "internal/api/payments_handler.go", StartLine: 10, EndLine: 20},
	})
	cg := knowledge.NewCallGraph()
	cg.AddEdge(knowledge.CallGraphEdge{
		CallerName: "MountRoutes",
		CallerFile: "internal/api/router.go",
		CallerLine: 44,
		CalleeName: "HandlePayout",
		CalleeFile: "internal/api/payments_handler.go",
	})

	report, blast := Evaluate(AnalyzeInput{
		WorkspaceID:              uuid.New(),
		RepoNamespace:            "acme/core",
		PullNumber:               77,
		HeadSHA:                  "abc1234",
		Patches:                  patches,
		SecurityRiskInstructions: "Treat changes under payments or billing as critical risk requiring step-up review.",
		SymbolIndex:              idx,
		CallGraph:                cg,
	})
	if !report.Stage1Triggered || report.Status != "completed" {
		t.Fatalf("expected triggered completed arch review, got triggered=%t status=%s", report.Stage1Triggered, report.Status)
	}
	if report.MaxSecurityRisk != RiskCritical {
		t.Fatalf("expected critical security risk from security_risk_instructions, got %s", report.MaxSecurityRisk)
	}
	if len(report.TrustBoundaries) == 0 || len(report.DataFlowsAssets) == 0 || len(report.AttackVectorsControls) == 0 {
		t.Fatalf("expected full Triad populated: boundaries=%d flows=%d vectors=%d",
			len(report.TrustBoundaries), len(report.DataFlowsAssets), len(report.AttackVectorsControls))
	}
	if blast.DirectImpactCount != 1 || blast.Tier1DownstreamCount != 1 {
		t.Fatalf("expected 1 direct and 1 tier1 caller impact, got direct=%d tier1=%d", blast.DirectImpactCount, blast.Tier1DownstreamCount)
	}
	if !strings.Contains(report.WalkthroughMarkdown, "Security Architecture Review") {
		t.Fatalf("expected walkthrough card markdown section, got %q", report.WalkthroughMarkdown)
	}
}
