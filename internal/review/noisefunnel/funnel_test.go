// ═══════════════════════════════════════════════════════════════
// ScanDrix AI - Deterministic false-positive funnel tests
// Copyright (c) 2026 ScanDrix AI.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).
// ═══════════════════════════════════════════════════════════════

package noisefunnel

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/pkg/models"
)

func finding(title string, severity models.FindingSeverity, line int) models.CodeFinding {
	return models.CodeFinding{
		ID:        uuid.New(),
		FilePath:  "auth/service.go",
		Category:  "security",
		Title:     title,
		Severity:  severity,
		StartLine: line,
		EndLine:   line,
	}
}

func resultByTitle(results []Result, title string) Result {
	for _, r := range results {
		if r.Finding.Title == title {
			return r
		}
	}
	panic("result not found: " + title)
}

func TestProcessDoesNotInventConfidence(t *testing.T) {
	results := Process([]Input{{Finding: finding("possible nil deref", models.SeverityMedium, 12)}}, nil)
	if len(results) != 1 {
		t.Fatalf("expected one result, got %d", len(results))
	}
	r := results[0]
	if r.Finding.Evidence == nil {
		t.Fatal("expected evidence to be initialized")
	}
	if r.Finding.Evidence.Confidence != nil {
		t.Fatalf("confidence must stay nil when unmeasured, got %v", *r.Finding.Evidence.Confidence)
	}
	if r.Verdict != VerdictUnverified || r.Reason != ReasonUnmeasuredConfidence {
		t.Fatalf("expected unverified/unmeasured, got %s/%s", r.Verdict, r.Reason)
	}
	if !contains(r.Finding.Evidence.Unavailable, "confidence") {
		t.Fatal("expected machine-readable unavailable=confidence")
	}
}

func TestProcessRefutesOnlyWithInRangeEvidence(t *testing.T) {
	cited := "row := db.QueryRowContext(ctx, \"SELECT id FROM users WHERE name = ?\", user)\n// args are bound, not interpolated"
	inputs := []Input{
		{Finding: finding("SQL injection in lookup", models.SeverityMedium, 10), CitedCode: cited},
		{Finding: finding("SQL injection in lookup", models.SeverityCritical, 10), CitedCode: cited},
		{Finding: finding("SQL injection in lookup", models.SeverityMedium, 10)},
	}

	results := Process(inputs, nil)
	if len(results) != 3 {
		t.Fatalf("expected three results, got %d", len(results))
	}

	// All three share the same dedup key; the critical (higher severity) wins
	// and the others are dropped as duplicates, so check via a distinct-title
	// run for the refutation semantics.
	separate := Process([]Input{
		{Finding: finding("SQL injection weak A", models.SeverityMedium, 10), CitedCode: cited},
		{Finding: finding("SQL injection critical B", models.SeverityCritical, 10), CitedCode: cited},
		{Finding: finding("SQL injection weak C", models.SeverityMedium, 10)},
	}, nil)

	weak := resultByTitle(separate, "SQL injection weak A")
	if weak.Verdict != VerdictDrop || weak.Reason != ReasonRefutedInRangeEvidence {
		t.Fatalf("expected in-range refutation, got %s/%s: %s", weak.Verdict, weak.Reason, weak.Detail)
	}
	critical := resultByTitle(separate, "SQL injection critical B")
	if critical.Verdict != VerdictDrop || critical.Reason != ReasonRefutedInRangeEvidence {
		t.Fatalf("expected evidence-backed refutation even for critical severity when parameterized without interpolation, got %s/%s", critical.Verdict, critical.Reason)
	}
	noEvidence := resultByTitle(separate, "SQL injection weak C")
	if noEvidence.Verdict == VerdictDrop {
		t.Fatalf("missing cited code must not be treated as proof of absence: %s", noEvidence.Reason)
	}
	if noEvidence.Verdict != VerdictUnverified {
		t.Fatalf("expected unverified without evidence, got %s", noEvidence.Verdict)
	}
}

func TestProcessMultiLanguageRefutationAndFilterForInline(t *testing.T) {
	pySQL := finding("SQL injection in python lookup", models.SeverityHigh, 10)
	pySQL.FilePath = "api/users.py"
	pyUnsafe := finding("SQL injection in python fstring", models.SeverityHigh, 12)
	pyUnsafe.FilePath = "api/users.py"
	pyPctUnsafe := finding("SQL injection in python percent format", models.SeverityHigh, 14)
	pyPctUnsafe.FilePath = "api/users.py"
	pyPath := finding("Path traversal in download", models.SeverityHigh, 20)
	pyPath.FilePath = "api/files.py"
	tsXSS := finding("XSS in comment render", models.SeverityHigh, 30)
	tsXSS.FilePath = "web/comment.tsx"
	tsUnsafe := finding("XSS in raw html", models.SeverityHigh, 32)
	tsUnsafe.FilePath = "web/comment.tsx"

	res := Process([]Input{
		{Finding: pySQL, CitedCode: `cursor.execute("SELECT * FROM users WHERE id = %s", (user_id,))`},
		{Finding: pyUnsafe, CitedCode: `cursor.execute(f"SELECT * FROM users WHERE id = {user_id}")`},
		{Finding: pyPctUnsafe, CitedCode: `cursor.execute("SELECT * FROM users WHERE id = %s" % user_id)`},
		{Finding: pyPath, CitedCode: `target = (base / name).resolve(); assert target.is_relative_to(base)`},
		{Finding: tsXSS, CitedCode: `const clean = DOMPurify.sanitize(comment.body);`},
		{Finding: tsUnsafe, CitedCode: `const clean = DOMPurify.sanitize(x); return <div dangerouslySetInnerHTML={{__html: y}} />`},
	}, nil)

	if resultByTitle(res, "SQL injection in python lookup").Verdict != VerdictDrop {
		t.Fatal("expected parameterized Python query to be refuted")
	}
	if resultByTitle(res, "SQL injection in python fstring").Verdict == VerdictDrop {
		t.Fatal("must NOT refute SQLi containing Python f-string interpolation")
	}
	if resultByTitle(res, "SQL injection in python percent format").Verdict == VerdictDrop {
		t.Fatal("must NOT refute SQLi containing Python % string formatting")
	}
	if resultByTitle(res, "Path traversal in download").Verdict != VerdictDrop {
		t.Fatal("expected Python Path.resolve + is_relative_to to be refuted")
	}
	if resultByTitle(res, "XSS in comment render").Verdict != VerdictDrop {
		t.Fatal("expected DOMPurify.sanitize to be refuted")
	}
	if resultByTitle(res, "XSS in raw html").Verdict == VerdictDrop {
		t.Fatal("must NOT refute XSS when dangerouslySetInnerHTML is present")
	}

	inline := FilterForInline([]models.CodeFinding{
		finding("style nit", models.SeverityLow, 1),
		finding("fyi", models.SeverityInfo, 2),
		finding("real bug", models.SeverityMedium, 3),
		finding("auth bug", models.SeverityHigh, 4),
	}, 5)
	if len(inline) != 2 {
		t.Fatalf("expected FilterForInline to exclude LOW/INFO and keep 2 findings, got %d", len(inline))
	}
}

func TestProcessRefutesNoOpFix(t *testing.T) {
	f := finding("rename local variable", models.SeverityLow, 20)
	f.SuggestedDiff = "diff --git a/auth/service.go b/auth/service.go\n--- a/auth/service.go\n+++ b/auth/service.go\n@@ -20,1 +20,1 @@\n-token := value\n+token := value\n"

	results := Process([]Input{{Finding: f}}, nil)
	if len(results) != 1 || results[0].Verdict != VerdictDrop || results[0].Reason != ReasonRefutedNoOpFix {
		t.Fatalf("expected no-op fix refutation, got %+v", results)
	}
}

func TestProcessDedupKeepsDistinctFindings(t *testing.T) {
	a := finding("nil dereference in handler", models.SeverityHigh, 30)
	b := finding("SQL injection in lookup", models.SeverityHigh, 30)
	results := Process([]Input{{Finding: a}, {Finding: b}}, nil)
	if len(results) != 2 {
		t.Fatalf("expected two results, got %d", len(results))
	}
	for _, r := range results {
		if r.Verdict == VerdictDrop {
			t.Fatalf("distinct defects must not merge: %s", r.Reason)
		}
	}
}

func TestProcessDedupMergesExactDuplicate(t *testing.T) {
	a := finding("nil dereference in handler", models.SeverityHigh, 30)
	b := finding("nil dereference in handler!", models.SeverityMedium, 31)
	results := Process([]Input{{Finding: a}, {Finding: b}}, nil)
	if len(results) != 2 {
		t.Fatalf("expected two results, got %d", len(results))
	}
	dropped := 0
	for _, r := range results {
		if r.Verdict == VerdictDrop && r.Reason == ReasonDuplicate {
			dropped++
		}
	}
	if dropped != 1 {
		t.Fatalf("expected exactly one duplicate dropped, got %d", dropped)
	}
}

func TestProcessDropsUnanchoredFinding(t *testing.T) {
	anchored := finding("nil dereference", models.SeverityHigh, 44)
	unanchored := finding("stale claim", models.SeverityMedium, 999)
	anchor := func(f models.CodeFinding) (models.CodeFinding, bool) {
		return f, f.StartLine < 100
	}

	results := Process([]Input{{Finding: anchored}, {Finding: unanchored}}, anchor)
	if resultByTitle(results, "nil dereference").Verdict == VerdictDrop {
		t.Fatal("anchored finding must survive")
	}
	r := resultByTitle(results, "stale claim")
	if r.Verdict != VerdictDrop || r.Reason != ReasonUnanchored {
		t.Fatalf("expected unanchored drop, got %s/%s", r.Verdict, r.Reason)
	}
}

func TestFileLevelFindingSurvivesWithoutAnchor(t *testing.T) {
	f := finding("module-level configuration gap", models.SeverityMedium, 0)
	results := Process([]Input{{Finding: f}}, func(f models.CodeFinding) (models.CodeFinding, bool) {
		return f, false
	})
	if results[0].Verdict == VerdictDrop {
		t.Fatalf("file-level advisory must survive without line coordinates: %s", results[0].Reason)
	}
}

func TestRankForInlineIsStableAndCapped(t *testing.T) {
	low := finding("low priority", models.SeverityLow, 1)
	high := finding("high priority", models.SeverityHigh, 2)
	critical := finding("critical priority", models.SeverityCritical, 3)
	medium := finding("medium priority", models.SeverityMedium, 4)

	ranked := RankForInline([]models.CodeFinding{low, high, critical, medium}, 2)
	if len(ranked) != 2 {
		t.Fatalf("expected cap of 2, got %d", len(ranked))
	}
	if ranked[0].Title != "critical priority" || ranked[1].Title != "high priority" {
		t.Fatalf("unexpected ranking: %q, %q", ranked[0].Title, ranked[1].Title)
	}
	if got := RankForInline([]models.CodeFinding{low, high}, 10); len(got) != 2 || got[0].ID != low.ID {
		t.Fatal("no cap should preserve input order")
	}
}

func TestIsNoOpUnifiedDiff(t *testing.T) {
	if IsNoOpUnifiedDiff("") {
		t.Fatal("empty diff is advisory, not a no-op")
	}
	if !IsNoOpUnifiedDiff("--- a/f.go\n+++ b/f.go\n@@ -1 +1 @@\n-x := 1\n+x := 1\n") {
		t.Fatal("byte-identical replacement must be detected as a no-op")
	}
	if IsNoOpUnifiedDiff("--- a/f.go\n+++ b/f.go\n@@ -1 +1 @@\n-x := 1\n+x := 2\n") {
		t.Fatal("substantive change must not be detected as a no-op")
	}
	if !strings.Contains(normalizeTitle("Nil Derivation! in Handler"), "nil") {
		t.Fatal("title normalization should keep letters and digits")
	}
}

func TestProcessDedup_KeepsBetterEvidenceAnalyzerAndNarrowestSpan(t *testing.T) {
	// Bug regression: previously winner/loser swap was inverted when keepNew == true.
	llmLow := finding("Nil deref in handler", models.SeverityMedium, 10)
	llmLow.EndLine = 25
	analyzerHigh := finding("Nil deref in handler", models.SeverityHigh, 12)
	analyzerHigh.EndLine = 12
	analyzerHigh.Evidence = &models.FindingEvidence{
		RuleID:          "analyzer:semgrep:go.nil",
		VerifierVerdict: "verified",
	}

	res := Process([]Input{{Finding: llmLow}, {Finding: analyzerHigh}}, nil)
	kept := SelectKept(res)
	if len(kept) != 1 {
		t.Fatalf("expected 1 surviving duplicate, got %d", len(kept))
	}
	if kept[0].Evidence == nil || kept[0].Evidence.RuleID != "analyzer:semgrep:go.nil" {
		t.Fatalf("expected deterministic analyzer finding to beat LLM prose, got %+v", kept[0].Evidence)
	}
	if kept[0].StartLine != 12 || kept[0].EndLine != 12 {
		t.Fatalf("expected narrowest span (12-12) to survive, got %d-%d", kept[0].StartLine, kept[0].EndLine)
	}

	unverifiedMed := finding("Speculative issue", models.SeverityMedium, 5)
	unverifiedMed.Evidence = &models.FindingEvidence{VerifierVerdict: "unverified"}
	lowNote := finding("Minor nit", models.SeverityLow, 6)
	inline, collapsed := PartitionForPrecisionTiers([]models.CodeFinding{analyzerHigh, unverifiedMed, lowNote}, 3)
	if len(inline) != 1 || inline[0].ID != analyzerHigh.ID {
		t.Fatalf("expected only verified/analyzer finding inline, got %+v", inline)
	}
	if len(collapsed) != 2 {
		t.Fatalf("expected unverified + LOW findings in collapsed tier, got %d", len(collapsed))
	}
}

func TestProcessDedup_CrossStreamAnalyzerVsLLMByDefectConcept(t *testing.T) {
	llmSQLi := finding("SQL injection vulnerability due to string interpolation in query", models.SeverityCritical, 15)
	llmSQLi.EndLine = 17
	llmSQLi.Evidence = &models.FindingEvidence{VerifierVerdict: "verified"}

	ruleSQLi := models.CodeFinding{
		ID:        uuid.New(),
		FilePath:  "auth/service.go",
		Category:  "SECURITY_INJECTION",
		Title:     "SQL Injection via String Formatting",
		Severity:  models.SeverityCritical,
		StartLine: 16,
		EndLine:   16,
		Evidence: &models.FindingEvidence{
			RuleID:          "analyzer:rule:SECURITY_INJECTION",
			VerifierVerdict: "verified",
		},
	}

	res := Process([]Input{{Finding: llmSQLi}, {Finding: ruleSQLi}}, nil)
	kept := SelectKept(res)
	if len(kept) != 1 {
		t.Fatalf("expected cross-stream rule + LLM SQLi finding on lines 15-17 to deduplicate to 1, got %d", len(kept))
	}
	if kept[0].Evidence == nil || kept[0].Evidence.RuleID != "analyzer:rule:SECURITY_INJECTION" {
		t.Fatalf("expected deterministic analyzer finding to survive PreferAnalyzerKeep, got %+v", kept[0].Evidence)
	}
}
