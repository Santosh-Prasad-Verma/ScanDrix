package triage

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestWithdrawSignalsAndWorkflowStateMachine(t *testing.T) {
	sigSHA := "sha-old"
	sev := "high"
	rev := "approved"
	clean := "clean"
	fail := "fail"

	pr := TriagePR{
		ID:                     uuid.New(),
		State:                  "open",
		HeadSHA:                "sha-new",
		SignalsCommitSHA:       &sigSHA,
		MaxIssueSeverity:       &sev,
		ProviderReviewDecision: &rev,
		MergeableState:         &clean,
		LastHumanActivityAt:    time.Now().UTC(),
	}

	// Synchronous push invalidates stale commit signals -> bucket must fall back to not_reviewed.
	ScoreSinglePR(&pr, nil, false)
	if pr.SignalsFresh {
		t.Fatalf("expected SignalsFresh=false after head SHA advanced")
	}
	if pr.SignalsCommitSHA != nil || pr.MaxIssueSeverity != nil {
		t.Fatalf("expected stale commit-bound signals to be cleared synchronously")
	}
	if pr.WorkflowBucket != BucketNotReviewed {
		t.Fatalf("expected not_reviewed after stale withdrawal, got %s", pr.WorkflowBucket)
	}

	// Matching commit SHA restores fresh signal evaluation.
	pr.HeadSHA = "sha-old"
	pr.SignalsCommitSHA = &sigSHA
	pr.CheckRollupState = &fail
	ScoreSinglePR(&pr, nil, false)
	if !pr.SignalsFresh {
		t.Fatalf("expected SignalsFresh=true when head matches signals_commit_sha")
	}
	if pr.WorkflowBucket != BucketChecksFailing {
		t.Fatalf("expected checks_failing, got %s", pr.WorkflowBucket)
	}
}

func TestFourLayerPriorityAndFocusLanes(t *testing.T) {
	secHigh := "critical"
	clean := "clean"
	approved := "approved"
	now := time.Now().UTC()

	guidance := &PriorityGuidance{
		CompiledRules: CompilePriorityGuidance("label:urgent should be P0\nsecurity changes stay high"),
	}

	prs := []TriagePR{
		{
			ID:                     uuid.New(),
			State:                  "open",
			Title:                  "Small approved fix",
			HeadSHA:                "s1",
			SignalsCommitSHA:       strPtr("s1"),
			ProviderReviewDecision: &approved,
			MergeableState:         &clean,
			Additions:              20,
			Deletions:              5,
			LastHumanActivityAt:    now.Add(-48 * time.Hour),
		},
		{
			ID:                  uuid.New(),
			State:               "open",
			Title:               "Hotfix billing leak",
			HeadSHA:             "s2",
			SignalsCommitSHA:    strPtr("s2"),
			SecurityArchRisk:    &secHigh,
			Labels:              []string{"urgent"},
			Additions:           100,
			Deletions:           40,
			LastHumanActivityAt: now.Add(-2 * time.Hour),
		},
		{
			ID:                  uuid.New(),
			State:               "open",
			Title:               "WIP refactor",
			IsDraft:             true,
			HeadSHA:             "s3",
			Additions:           500,
			Deletions:           200,
			LastHumanActivityAt: now,
		},
	}

	for i := range prs {
		ScoreSinglePR(&prs[i], guidance, false)
	}
	cap30 := 24.0 // 4.0 units Now window
	focus := ApplyComparativeLayer4(prs, &cap30)

	if focus.TotalEvaluated != 3 {
		t.Fatalf("expected 3 open PRs evaluated, got %d", focus.TotalEvaluated)
	}
	if len(focus.Now) == 0 || focus.Now[0].EffectivePriority != string(PriorityP0) {
		t.Fatalf("expected P0 hotfix PR first in Now lane, got %+v", focus.Now)
	}
	if len(focus.Later) != 1 || !focus.Later[0].IsDraft {
		t.Fatalf("expected draft PR in Later lane, got %+v", focus.Later)
	}
}

func TestCloseCandidateDetectors(t *testing.T) {
	now := time.Now().UTC()
	stale := TriagePR{
		ID:                  uuid.New(),
		State:               "open",
		CommitsBehindBase:   30,
		LastHumanActivityAt: now.Add(-35 * 24 * time.Hour),
	}
	src, _, ok := EvaluateCloseCandidate(stale, now)
	if !ok || src != "auto_abandoned" {
		t.Fatalf("expected auto_abandoned, got ok=%v src=%s", ok, src)
	}

	conflict := "conflicting"
	drifted := TriagePR{
		ID:                  uuid.New(),
		State:               "open",
		CommitsBehindBase:   12,
		MergeableState:      &conflict,
		LastHumanActivityAt: now.Add(-16 * 24 * time.Hour),
	}
	src, _, ok = EvaluateCloseCandidate(drifted, now)
	if !ok || src != "auto_drifted" {
		t.Fatalf("expected auto_drifted, got ok=%v src=%s", ok, src)
	}
}

func TestDNFRuleDualAuthorityAndEvaluation(t *testing.T) {
	creator := uuid.New()
	otherAdmin := uuid.New()
	repoID := uuid.New()
	closeType := "close"

	rule := TriageRule{
		ID:            uuid.New(),
		WorkspaceID:   uuid.New(),
		Title:         "Auto close stale dependabot",
		Status:        "active",
		RepoScopeMode: "selected",
		RepoFilters:   []uuid.UUID{repoID},
		GitActionType: &closeType,
		CreatedBy:     creator,
		TriggerGroups: []TriggerGroup{
			{All: []RuleCondition{
				{Field: "author", Op: "eq", Value: "dependabot[bot]"},
				{Field: "age_days", Op: "gte", Value: 14},
			}},
		},
	}

	// Self-approval or missing approval must fail closed.
	if err := ValidateRuleDualAuthority(&rule); err == nil {
		t.Fatalf("expected dual authority error when approved_by_admin is missing")
	}
	rule.ApprovedByAdmin = &creator
	if err := ValidateRuleDualAuthority(&rule); err == nil {
		t.Fatalf("expected dual authority violation when creator approves own git rule")
	}
	rule.ApprovedByAdmin = &otherAdmin
	if err := ValidateRuleDualAuthority(&rule); err != nil {
		t.Fatalf("expected valid dual authority approval, got %v", err)
	}

	pr := TriagePR{
		RepositoryID:        repoID,
		State:               "open",
		AuthorGitID:         "dependabot[bot]",
		LastHumanActivityAt: time.Now().UTC().Add(-20 * 24 * time.Hour),
		UpdatedAt:           time.Now().UTC(),
	}
	if !EvaluateRuleDNF(rule, pr, time.Now().UTC()) {
		t.Fatalf("expected DNF rule to match stale dependabot PR")
	}
}

func TestSlackDigestFingerprintAndViewsPublish(t *testing.T) {
	var publishedMethod string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		publishedMethod = r.URL.Path
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	svc := NewSlackService("https://app.scandrix.dev")
	svc.httpClient = srv.Client()
	svc.allowLocal = true
	svc.viewsURL = srv.URL + "/api/views.publish"

	prID := uuid.New()
	focus := FocusViewResponse{
		Now: []TriagePR{
			{ID: prID, PRNumber: 42, Title: "Fix auth bypass", EffectivePriority: "P0", WorkflowBucket: BucketNeedsHumanReview, HeadSHA: "abc"},
		},
	}
	blocks, fp1 := svc.BuildDailyDigestBlocks("Acme", focus, "https://app.scandrix.dev")
	_, fp2 := svc.BuildDailyDigestBlocks("Acme", focus, "https://app.scandrix.dev")
	if len(blocks) < 2 || fp1 == "" || fp1 != fp2 {
		t.Fatalf("expected deterministic digest fingerprint, got fp1=%s fp2=%s", fp1, fp2)
	}

	view := svc.BuildAppHomeView(uuid.New(), focus, map[uuid.UUID]bool{prID: true})
	if err := svc.PublishAppHome(context.Background(), "xoxb-test", "U12345", view); err != nil {
		t.Fatalf("PublishAppHome failed: %v", err)
	}
	if publishedMethod != "/api/views.publish" {
		t.Fatalf("expected /api/views.publish hit, got %s", publishedMethod)
	}
}
