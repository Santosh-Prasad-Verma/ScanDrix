package review_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/integrations/github"
	"github.com/scandrix/backend/internal/llm"
	"github.com/scandrix/backend/internal/review"
	"github.com/scandrix/backend/internal/rules"
	"github.com/scandrix/backend/pkg/models"
)

type stickyMockSCMPublisher struct {
	mockSCMPublisher
	createdComments []string
	updatedComments []struct {
		ID   int64
		Body string
	}
}

func (s *stickyMockSCMPublisher) CreateIssueComment(ctx context.Context, owner, repo string, pullNumber int, body string) (int64, error) {
	s.createdComments = append(s.createdComments, body)
	return int64(5000 + len(s.createdComments)), nil
}

func (s *stickyMockSCMPublisher) UpdateIssueComment(ctx context.Context, owner, repo string, commentID int64, body string) error {
	s.updatedComments = append(s.updatedComments, struct {
		ID   int64
		Body string
	}{ID: commentID, Body: body})
	return nil
}

func TestOrchestratorEmptyDiffFailsClosedAndAlertsPR(t *testing.T) {
	ctx := context.Background()
	stickyPub := &stickyMockSCMPublisher{}
	orch := review.NewOrchestrator(nil, nil, nil, nil)
	orch.SetSCMPublisher(stickyPub)

	err := orch.ProcessReview(ctx, review.ExecutionTask{
		ReviewID:      uuid.New(),
		WorkspaceID:   uuid.New(),
		RepositoryID:  uuid.New(),
		RepoNamespace: "acme/core",
		PullNumber:    16,
		RawDiff:       "   \n  ",
		Provider:      models.ProviderGitHub,
	})
	if err == nil {
		t.Fatal("expected error for empty pull request diff, got nil")
	}
	if len(stickyPub.createdComments) != 1 || !strings.Contains(stickyPub.createdComments[0], "ScanDrix Review Failed") {
		t.Fatalf("expected failure alert comment on PR, got %+v", stickyPub.createdComments)
	}
	if len(stickyPub.submittedReviews) != 0 {
		t.Fatalf("expected zero submitted approvals on empty diff, got %d", len(stickyPub.submittedReviews))
	}
}

func TestOrchestratorStickyReviewFlowAndDiffBoundaryInlineFiltering(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("OPENROUTER_API_KEY", "")
	t.Setenv("API_AGENT_REVIEW_ENABLED", "false")

	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		respPayload := map[string]any{
			"id":    "cmpl-scandrix-flow",
			"model": "test-configured-model",
			"choices": []map[string]any{
				{
					"index": 0,
					"message": map[string]any{
						"role": "assistant",
						"content": `{
							"summary": "Adds authentication check and flags an unparameterized query inside login.go.",
							"positive_observations": ["Uses context cancellation cleanly"],
							"findings": [
								{
									"file_path": "auth/login.go",
									"start_line": 3,
									"end_line": 3,
									"severity": "HIGH",
									"category": "security",
									"title": "Unsanitized SQL query in login",
									"description": "User email is interpolated directly into SQL.",
									"remediation": "Use parameterized query arguments."
								},
								{
									"file_path": "auth/login.go",
									"start_line": 999,
									"end_line": 999,
									"severity": "LOW",
									"category": "bug",
									"title": "Out-of-hunk legacy note",
									"description": "Far outside diff hunk.",
									"remediation": "Refactor helper."
								}
							]
						}`,
					},
					"finish_reason": "stop",
				},
			},
		}
		_ = json.NewEncoder(w).Encode(respPayload)
	}))
	defer llmSrv.Close()

	gw := llm.NewGateway("", "", "", llmSrv.URL)
	evaluator, _ := rules.NewEvaluator(rules.DefaultCatalog())
	orch := review.NewOrchestrator(nil, gw, nil, evaluator)
	stickyPub := &stickyMockSCMPublisher{}
	orch.SetSCMPublisher(stickyPub)

	rawDiff := `diff --git a/auth/login.go b/auth/login.go
--- a/auth/login.go
+++ b/auth/login.go
@@ -1,3 +1,5 @@
 package auth
 func Login(email string) {
+	q := "SELECT * FROM users WHERE email='" + email + "'"
+	execQuery(q)
 }
`
	err := orch.ProcessReview(context.Background(), review.ExecutionTask{
		ReviewID:      uuid.New(),
		WorkspaceID:   uuid.New(),
		RepositoryID:  uuid.New(),
		RepoNamespace: "acme/core",
		PullNumber:    16,
		Title:         "Add user login",
		HeadSHA:       "deadbeef1234",
		RawDiff:       rawDiff,
		CheckRunID:    42,
		Provider:      models.ProviderGitHub,
	})
	if err != nil {
		t.Fatalf("ProcessReview failed: %v", err)
	}

	if len(stickyPub.createdComments) != 1 || !strings.Contains(stickyPub.createdComments[0], "Code Review Started!") {
		t.Fatalf("expected initial sticky progress comment, got %+v", stickyPub.createdComments)
	}
	if len(stickyPub.updatedComments) != 1 || stickyPub.updatedComments[0].ID != 5001 {
		t.Fatalf("expected sticky comment #5001 to be updated in-place, got %+v", stickyPub.updatedComments)
	}
	finalSticky := stickyPub.updatedComments[0].Body
	if !strings.Contains(finalSticky, "Code Review Completed!") || !strings.Contains(finalSticky, "Adds authentication check") {
		t.Fatalf("expected ScanDrix summary in updated sticky comment, got:\n%s", finalSticky)
	}

	if len(stickyPub.submittedReviews) != 1 {
		t.Fatalf("expected 1 submitted inline PR review, got %d", len(stickyPub.submittedReviews))
	}
	sub := stickyPub.submittedReviews[0]
	if sub.Event != "REQUEST_CHANGES" {
		t.Fatalf("expected REQUEST_CHANGES on HIGH severity finding, got %s", sub.Event)
	}
	for _, c := range sub.Comments {
		if c.Line == 999 {
			t.Fatalf("expected out-of-hunk line 999 to be filtered from inline comments, got %+v", sub.Comments)
		}
	}
	// Single-shot gateway runs without an adversarial verifier, so unverified LLM candidates
	// MUST stay out of inline PR comments and appear inside the collapsed non-blocking summary tier.
	if len(sub.Comments) != 0 {
		t.Fatalf("expected unverified single-shot LLM findings withheld from inline comments, got %+v", sub.Comments)
	}
	if !strings.Contains(finalSticky, "Additional Notes & Unverified Candidates") || !strings.Contains(finalSticky, "Unsanitized SQL query in login") {
		t.Fatalf("expected unverified in-hunk finding inside collapsed summary tier, got:\n%s", finalSticky)
	}
}

func TestOrchestratorLLMErrorUpdatesStickyCommentAsIncomplete(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("OPENROUTER_API_KEY", "")
	t.Setenv("API_AGENT_REVIEW_ENABLED", "false")

	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":{"message":"upstream quota exceeded"}}`, http.StatusTooManyRequests)
	}))
	defer llmSrv.Close()

	gw := llm.NewGateway("", "", "", llmSrv.URL)
	orch := review.NewOrchestrator(nil, gw, nil, nil)
	stickyPub := &stickyMockSCMPublisher{}
	orch.SetSCMPublisher(stickyPub)

	rawDiff := `diff --git a/main.go b/main.go
--- a/main.go
+++ b/main.go
@@ -1 +1,2 @@
 package main
+func x() {}
`
	err := orch.ProcessReview(context.Background(), review.ExecutionTask{
		ReviewID:      uuid.New(),
		WorkspaceID:   uuid.New(),
		RepositoryID:  uuid.New(),
		RepoNamespace: "acme/core",
		PullNumber:    17,
		HeadSHA:       "abc1234",
		RawDiff:       rawDiff,
		Provider:      models.ProviderGitHub,
	})
	if err != nil {
		t.Fatalf("unexpected fatal error return: %v", err)
	}
	if len(stickyPub.updatedComments) != 1 {
		t.Fatalf("expected sticky comment update on LLM failure, got %d", len(stickyPub.updatedComments))
	}
	if !strings.Contains(stickyPub.updatedComments[0].Body, "Code Review Could Not Complete") {
		t.Fatalf("expected explicit incomplete error notice in sticky comment, got:\n%s", stickyPub.updatedComments[0].Body)
	}
	if len(stickyPub.submittedReviews) != 1 || stickyPub.submittedReviews[0].Event != "COMMENT" {
		t.Fatalf("expected COMMENT on incomplete review with no blocking findings, got %+v", stickyPub.submittedReviews)
	}
}

func TestOrchestratorMultiAgentSpecialistMode(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("OPENROUTER_API_KEY", "")
	t.Setenv("API_AGENT_REVIEW_ENABLED", "true")

	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id":"cmpl-specialist",
			"model":"test-configured-model",
			"choices":[{"index":0,"message":{"role":"assistant","content":"{\"findings\":[{\"file_path\":\"handler.go\",\"start_line\":3,\"end_line\":3,\"severity\":\"HIGH\",\"confidence\":\"HIGH\",\"category\":\"security\",\"title\":\"Nil check skipped\",\"description\":\"Pointer dereference on request body\",\"remediation\":\"Validate before dereference\",\"blocking\":true}]}"},"finish_reason":"stop"}],
			"usage":{"prompt_tokens":30,"completion_tokens":20,"total_tokens":50}
		}`))
	}))
	defer llmSrv.Close()

	gw := llm.NewGateway("", "", "", llmSrv.URL)
	orch := review.NewOrchestrator(nil, gw, nil, nil)
	stickyPub := &stickyMockSCMPublisher{}
	orch.SetSCMPublisher(stickyPub)

	rawDiff := `diff --git a/handler.go b/handler.go
--- a/handler.go
+++ b/handler.go
@@ -1,3 +1,4 @@
 package api
 func Handle(x *int) int {
+	return *x + 1
 }
`
	err := orch.ProcessReview(context.Background(), review.ExecutionTask{
		ReviewID:      uuid.New(),
		WorkspaceID:   uuid.New(),
		RepositoryID:  uuid.New(),
		RepoNamespace: "acme/core",
		PullNumber:    18,
		Title:         "Handle pointer safely",
		HeadSHA:       "deadbeef",
		RawDiff:       rawDiff,
		Provider:      models.ProviderGitHub,
	})
	if err != nil {
		t.Fatalf("ProcessReview multi-agent failed: %v", err)
	}
	if len(stickyPub.updatedComments) != 1 || !strings.Contains(stickyPub.updatedComments[0].Body, "Changes Requested") {
		t.Fatalf("expected multi-agent specialist finding reflected in updated sticky PR comment, got: %+v", stickyPub.updatedComments)
	}
	if len(stickyPub.submittedReviews) != 1 {
		t.Fatalf("expected 1 submitted PR review, got %d", len(stickyPub.submittedReviews))
	}
	sub := stickyPub.submittedReviews[0]
	if strings.Contains(sub.Body, "Changed Files") || !strings.Contains(sub.Body, "Changes requested") || !strings.Contains(sub.Body, review.ReviewSHAMarker("deadbeef")) {
		t.Fatalf("expected concise PR review body with requested changes and SHA marker, got:\n%s", sub.Body)
	}
	if len(sub.Comments) == 0 || strings.Contains(sub.Comments[0].Body, "Prompt for LLM") {
		t.Fatalf("expected concise inline comments without duplicated agent prompts, got %+v", sub.Comments)
	}
}

type dedupAwareStickyMockPublisher struct {
	stickyMockSCMPublisher
	existingStickyID int64
	existingReviews  []github.PullReviewSummary
}

func (d *dedupAwareStickyMockPublisher) FindStickyIssueCommentID(ctx context.Context, owner, repoName string, pullNumber int, marker string) (int64, error) {
	return d.existingStickyID, nil
}

func (d *dedupAwareStickyMockPublisher) ListPullRequestReviews(ctx context.Context, owner, repoName string, pullNumber int) ([]github.PullReviewSummary, error) {
	return d.existingReviews, nil
}

func TestOrchestratorDedupAndManualOverride(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("OPENROUTER_API_KEY", "")
	t.Setenv("API_AGENT_REVIEW_ENABLED", "false")

	var llmCalls atomic.Int32
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		llmCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id":"cmpl-manual",
			"model":"test-model",
			"choices":[{"index":0,"message":{"role":"assistant","content":"{\"summary\":\"Clean PR.\",\"findings\":[]}"},"finish_reason":"stop"}],
			"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}
		}`))
	}))
	defer llmSrv.Close()

	gw := llm.NewGateway("", "", "", llmSrv.URL)
	orch := review.NewOrchestrator(nil, gw, nil, nil)
	pub := &dedupAwareStickyMockPublisher{
		existingStickyID: 777,
		existingReviews: []github.PullReviewSummary{
			{
				ID:       1,
				State:    "APPROVED",
				CommitID: "sha-already-done",
				Body:     review.ReviewSHAMarker("sha-already-done") + "\n## ✅ ScanDrix AI Review — Approved",
			},
		},
	}
	orch.SetSCMPublisher(pub)

	rawDiff := "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1 +1,2 @@\n package a\n+var ok = 1\n"

	// 1. Duplicate automated event for same commit SHA must short-circuit before LLM and finalize CheckRun.
	if err := orch.ProcessReview(context.Background(), review.ExecutionTask{
		ReviewID:      uuid.New(),
		WorkspaceID:   uuid.New(),
		RepositoryID:  uuid.New(),
		RepoNamespace: "acme/web",
		PullNumber:    16,
		HeadSHA:       "sha-already-done",
		CheckRunID:    99,
		RawDiff:       rawDiff,
		Provider:      models.ProviderGitHub,
	}); err != nil {
		t.Fatalf("duplicate skip failed: %v", err)
	}
	if llmCalls.Load() != 0 {
		t.Fatalf("expected 0 LLM calls on duplicate automated SHA, got %d", llmCalls.Load())
	}
	if len(pub.submittedReviews) != 0 {
		t.Fatalf("expected 0 duplicate review submissions, got %d", len(pub.submittedReviews))
	}
	if len(pub.updatedCheckRuns) != 1 || pub.updatedCheckRuns[0].Conclusion != "neutral" {
		t.Fatalf("expected pending check run finalized as neutral, got %+v", pub.updatedCheckRuns)
	}

	// 2. Manual "@scandrix review" override on the same SHA executes and updates sticky comment #777 in-place without creating duplicates.
	if err := orch.ProcessReview(context.Background(), review.ExecutionTask{
		ReviewID:      uuid.New(),
		WorkspaceID:   uuid.New(),
		RepositoryID:  uuid.New(),
		RepoNamespace: "acme/web",
		PullNumber:    16,
		HeadSHA:       "sha-already-done",
		CheckRunID:    100,
		Manual:        true,
		RawDiff:       rawDiff,
		Provider:      models.ProviderGitHub,
	}); err != nil {
		t.Fatalf("manual review override failed: %v", err)
	}
	if llmCalls.Load() != 1 {
		t.Fatalf("expected 1 LLM call for manual override, got %d", llmCalls.Load())
	}
	if len(pub.createdComments) != 0 {
		t.Fatalf("expected zero duplicate top-level sticky comments when existing sticky ID 777 exists, got %d", len(pub.createdComments))
	}
	if len(pub.updatedComments) < 2 || pub.updatedComments[0].ID != 777 || pub.updatedComments[len(pub.updatedComments)-1].ID != 777 {
		t.Fatalf("expected existing sticky comment #777 updated in-place, got %+v", pub.updatedComments)
	}
	if len(pub.submittedReviews) != 1 {
		t.Fatalf("expected 1 submitted review after manual re-scan, got %d", len(pub.submittedReviews))
	}
}
