package controllers

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/enterprise/rbac"
	"github.com/scandrix/backend/internal/explain"
	"github.com/scandrix/backend/internal/issues"
	"github.com/scandrix/backend/internal/planning"
	"github.com/scandrix/backend/pkg/models"
)

func invokeControllerAs(router http.Handler, wsID, userID uuid.UUID, role models.UserRole, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	ctx := auth.WithAccountContext(context.Background(), &models.AccountProfile{
		ID:          userID,
		WorkspaceID: wsID,
		Role:        role,
		Email:       "wave4-tester@scandrix.dev",
	})
	ctx = auth.WithWorkspaceContext(ctx, wsID)
	req = req.WithContext(ctx)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

func TestExplainController_RBACImageValidationAndOAuthFailClosed(t *testing.T) {
	pe := rbac.NewPolicyEngine()
	ctrl := NewExplainController(nil, nil, nil)
	router := ctrl.Routes(pe)

	wsID := uuid.New()
	userID := uuid.New()
	repoID := uuid.New()
	basePath := "/" + repoID.String() + "/42/explain"

	// Viewer cannot compile snapshots or submit reviews
	if rec := invokeControllerAs(router, wsID, userID, models.RoleViewer, http.MethodPost, basePath+"/snapshots", `{}`); rec.Code != http.StatusForbidden {
		t.Fatalf("Viewer POST /snapshots expected 403, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := invokeControllerAs(router, wsID, userID, models.RoleViewer, http.MethodPost, basePath+"/merge", `{}`); rec.Code != http.StatusForbidden {
		t.Fatalf("Viewer POST /merge expected 403, got %d: %s", rec.Code, rec.Body.String())
	}

	// Member image validation checks real magic bytes
	validPNG := base64.StdEncoding.EncodeToString([]byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0x00})
	if rec := invokeControllerAs(router, wsID, userID, models.RoleMember, http.MethodPost, basePath+"/comments/image", `{"filename":"a.png","contentBase64":"`+validPNG+`"}`); rec.Code != http.StatusOK {
		t.Fatalf("valid PNG expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	spoofedScript := base64.StdEncoding.EncodeToString([]byte("<script>alert(1)</script>"))
	if rec := invokeControllerAs(router, wsID, userID, models.RoleMember, http.MethodPost, basePath+"/comments/image", `{"filename":"evil.png","contentBase64":"`+spoofedScript+`"}`); rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("spoofed PNG magic bytes expected 415, got %d: %s", rec.Code, rec.Body.String())
	}

	// Live OAuth mutations must fail closed (never fall back to app/installation tokens)
	if rec := invokeControllerAs(router, wsID, userID, models.RoleMember, http.MethodPost, basePath+"/draft-reviews/submit", `{"event":"COMMENT","body":"LGTM"}`); rec.Code != http.StatusPreconditionRequired {
		t.Fatalf("submit draft review without user OAuth expected 428, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := invokeControllerAs(router, wsID, userID, models.RoleMember, http.MethodPost, basePath+"/merge", `{"mergeMethod":"squash"}`); rec.Code != http.StatusConflict {
		t.Fatalf("merge without expectedHeadSha expected 409 stale-snapshot protection, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := invokeControllerAs(router, wsID, userID, models.RoleMember, http.MethodPost, basePath+"/merge", `{"mergeMethod":"squash","expectedHeadSha":"abc123"}`); rec.Code != http.StatusPreconditionRequired {
		t.Fatalf("merge without user OAuth expected 428, got %d: %s", rec.Code, rec.Body.String())
	}

	// Voice transcription accepts both JSON audioBase64 and multipart, failing loudly with 503 when OPENAI_API_KEY is absent
	t.Setenv("OPENAI_API_KEY", "")
	if rec := invokeControllerAs(router, wsID, userID, models.RoleMember, http.MethodPost, basePath+"/voice/transcribe", `{"audioBase64":"AAAA","mimeType":"audio/webm"}`); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("voice transcribe without OPENAI_API_KEY expected 503, got %d: %s", rec.Code, rec.Body.String())
	}

	// Resolve provider thread requires personal OAuth even when threadId alias is passed
	if rec := invokeControllerAs(router, wsID, userID, models.RoleMember, http.MethodPost, basePath+"/threads/resolve", `{"threadId":"PRRT_kwDOTest"}`); rec.Code != http.StatusPreconditionRequired {
		t.Fatalf("resolve thread without personal OAuth expected 428, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestIssuesIntelAndPlanControllers_RBACAndValidation(t *testing.T) {
	pe := rbac.NewPolicyEngine()
	issuesCtrl := NewIssuesIntelController(nil, nil, nil)
	issuesRouter := issuesCtrl.Routes(pe)

	planCtrl := NewPlanController(nil, nil, nil, nil)
	planRouter := planCtrl.Routes(pe)

	wsID := uuid.New()
	userID := uuid.New()

	// Viewer RBAC enforcement
	if rec := invokeControllerAs(issuesRouter, wsID, userID, models.RoleViewer, http.MethodPut, "/tracker-connections", `{"provider":"jira"}`); rec.Code != http.StatusForbidden {
		t.Fatalf("Viewer PUT /tracker-connections expected 403, got %d", rec.Code)
	}
	if rec := invokeControllerAs(planRouter, wsID, userID, models.RoleViewer, http.MethodPost, "/", `{"inputPrompt":"Add auth"}`); rec.Code != http.StatusForbidden {
		t.Fatalf("Viewer POST /plans expected 403, got %d", rec.Code)
	}

	// Plan message requires expectedActiveVersionId optimistic lock
	if rec := invokeControllerAs(planRouter, wsID, userID, models.RoleMember, http.MethodPost, "/"+uuid.New().String()+"/messages", `{"bodyMd":"refine auth"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("missing expectedActiveVersionId expected 400, got %d: %s", rec.Code, rec.Body.String())
	}
	// Plan creation requires store or inputPrompt
	if rec := invokeControllerAs(planRouter, wsID, userID, models.RoleMember, http.MethodPost, "/", `{"inputPrompt":""}`); rec.Code != http.StatusServiceUnavailable && rec.Code != http.StatusBadRequest {
		t.Fatalf("empty prompt expected 400 or 503, got %d", rec.Code)
	}
}

func TestWave4Stores_LiveNeonRoundtripAndRLSIsolation(t *testing.T) {
	dsn := os.Getenv("SCANDRIX_E2E_RUNTIME_DSN")
	if dsn == "" {
		t.Skip("set SCANDRIX_E2E_RUNTIME_DSN to a live PostgreSQL DSN to exercise Wave 4 stores & FORCE RLS")
	}
	t.Setenv("KMS_MASTER_KEY", "wave4-test-kms-master-key-0123456789")

	ctx := context.Background()
	client, err := database.NewClient(ctx, dsn)
	if err != nil {
		t.Fatalf("connect neon: %v", err)
	}
	defer client.Close()
	repo := database.NewRepository(client)

	wsA := uuid.New()
	wsB := uuid.New()
	repoA := uuid.New()
	userA := uuid.New()

	defer func() {
		_ = client.ExecAsSystem(context.Background(), func(tx pgx.Tx) error {
			_, _ = tx.Exec(context.Background(), `DELETE FROM public.workspaces WHERE id IN ($1, $2)`, wsA, wsB)
			return nil
		})
	}()

	if err := client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		for _, pair := range []struct {
			ws   uuid.UUID
			slug string
		}{
			{wsA, "wave4-a-" + wsA.String()[:8]},
			{wsB, "wave4-b-" + wsB.String()[:8]},
		} {
			if _, err := tx.Exec(ctx, `INSERT INTO public.workspaces (id, name, slug) VALUES ($1, $2, $2)`, pair.ws, pair.slug); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO public.tracked_repositories (id, workspace_id, provider, namespace_path, external_id)
			VALUES ($1, $2, 'github', $3, $4)
		`, repoA, wsA, "acme/wave4-repo-"+repoA.String()[:8], repoA.String()[:12])
		return err
	}); err != nil {
		t.Fatalf("seed workspaces/repos/users: %v", err)
	}

	// 1. User personal OAuth encrypted token roundtrip & RLS check
	if err := repo.UpsertUserSCMOAuthToken(ctx, wsA, userA, "github", "octocat", "ext-123", "gho_wave4_test_secret_value", "repo", nil); err != nil {
		t.Fatalf("UpsertUserSCMOAuthToken failed: %v", err)
	}
	tok, login, err := repo.GetUserSCMOAuthToken(ctx, wsA, userA, "github")
	if err != nil || tok != "gho_wave4_test_secret_value" || login != "octocat" {
		t.Fatalf("GetUserSCMOAuthToken failed: err=%v tok=%q login=%q", err, tok, login)
	}
	if crossTok, _, crossErr := repo.GetUserSCMOAuthToken(ctx, wsB, userA, "github"); crossErr == nil && crossTok != "" {
		t.Fatalf("RLS leak: workspace B read workspace A user OAuth token")
	}

	// 2. Explain PostgresStore: 25-snapshot PR cap, Q&A thread + 3 traces, draft review, preferences
	explainStore := explain.NewPostgresStore(client)
	var latestSnapID uuid.UUID
	for i := 1; i <= 26; i++ {
		snap := explain.CompileChangeStack(explain.CompileInput{
			WorkspaceID:  wsA,
			RepositoryID: repoA,
			Provider:     "github",
			PullNumber:   99,
			ReviewRunID:  uuid.New(),
			HeadSHA:      "head-" + uuid.NewString()[:8],
			BaseSHA:      "base-000",
			Files: []explain.SemanticFileInput{{
				FilePath:   "internal/auth/login.go",
				Status:     "modified",
				OldContent: "package auth\nfunc Login() bool { return false }\n",
				NewContent: "package auth\nfunc Login() bool { return true }\n",
			}},
		})
		saved, sErr := explainStore.SaveSnapshot(ctx, snap)
		if sErr != nil {
			t.Fatalf("SaveSnapshot %d failed: %v", i, sErr)
		}
		latestSnapID = saved.ID
	}
	snapsA, err := explainStore.ListSnapshots(ctx, wsA, repoA, 99)
	if err != nil {
		t.Fatalf("ListSnapshots failed: %v", err)
	}
	if len(snapsA) != 25 {
		t.Fatalf("expected 25-snapshot retention cap, got %d", len(snapsA))
	}
	fullSnap, err := explainStore.GetSnapshot(ctx, wsA, latestSnapID)
	if err != nil || fullSnap == nil || len(fullSnap.Layers) == 0 {
		t.Fatalf("GetSnapshot failed: err=%v snap=%+v", err, fullSnap)
	}

	th, err := explainStore.CreateChatThread(ctx, explain.ExplainChatThread{
		WorkspaceID:     wsA,
		SnapshotID:      latestSnapID,
		RepositoryID:    repoA,
		PullNumber:      99,
		AnchorKind:      "range",
		FilePath:        "internal/auth/login.go",
		LineStart:       2,
		LineEnd:         2,
		CreatedByUserID: userA,
	})
	if err != nil {
		t.Fatalf("CreateChatThread failed: %v", err)
	}
	if _, err := explainStore.SaveChatMessage(ctx, explain.ExplainChatMessage{
		WorkspaceID: wsA,
		ThreadID:    th.ID,
		Role:        "assistant",
		ContentMD:   "Grounded check complete.",
		Status:      "complete",
		TraceSteps: []explain.TraceStep{
			{Kind: "repo", Label: "Inspecting repository content", Status: "complete"},
			{Kind: "connected", Label: "Searching connected resources", Status: "complete"},
			{Kind: "web", Label: "Searching the web", Status: "complete"},
		},
	}); err != nil {
		t.Fatalf("SaveChatMessage failed: %v", err)
	}
	if _, err := explainStore.UpsertDraftReview(ctx, explain.ExplainDraftReview{
		WorkspaceID:  wsA,
		RepositoryID: repoA,
		PullNumber:   99,
		SnapshotID:   latestSnapID,
		UserID:       userA,
		Provider:     "github",
		Comments: []explain.DraftCommentItem{{
			ID:        uuid.NewString(),
			FilePath:  "internal/auth/login.go",
			Line:      2,
			Side:      "RIGHT",
			Body:      "Add context timeout check",
			CreatedAt: time.Now().UTC().Format(time.RFC3339),
		}},
		ExpiresAt: time.Now().UTC().Add(24 * time.Hour),
	}); err != nil {
		t.Fatalf("UpsertDraftReview failed: %v", err)
	}

	if crossSnaps, cErr := explainStore.ListSnapshots(ctx, wsB, repoA, 99); cErr != nil || len(crossSnaps) != 0 {
		t.Fatalf("RLS leak or error on explain_snapshots: len=%d err=%v", len(crossSnaps), cErr)
	}

	// 3. Issues PostgresIntelStore roundtrip + public-repo fail-closed Jira gate + hybrid search + RLS isolation
	intelStore := issues.NewPostgresIntelStore(client)
	if _, err := intelStore.UpsertTrackerConnection(ctx, issues.IssueTrackerConnection{
		WorkspaceID:         wsA,
		Provider:            "jira",
		ExternalWorkspaceID: "acme-jira",
		AllowOnPublicRepos:  false,
		JiraIssueTemplate:   "Context:\n- Describe user impact",
		ProjectKeyAllowlist: []string{"SEC"},
	}, ""); err != nil {
		t.Fatalf("UpsertTrackerConnection failed: %v", err)
	}
	emb := issues.DeterministicEmbedding1536("OAuth PKCE verifier state binding")
	idxIssue, err := intelStore.UpsertIndexedIssue(ctx, issues.IndexedIssue{
		WorkspaceID:      wsA,
		RepositoryID:     &repoA,
		Provider:         "github",
		ExternalIssueKey: "#77",
		ExternalIssueID:  "77",
		RepoVisibility:   "public",
		Title:            "OAuth PKCE verifier missing state check",
		BodyText:         "Validate PKCE state binding before exchanging code for access token.",
		Labels:           []string{"security", "oauth"},
		AuthorHandle:     "alice",
		State:            "open",
	}, emb)
	if err != nil {
		t.Fatalf("UpsertIndexedIssue failed: %v", err)
	}
	hits, _, err := intelStore.SearchHybridIssues(ctx, wsA, &repoA, "public", idxIssue.ID, "OAuth PKCE state", emb, 5)
	if err != nil {
		t.Fatalf("SearchHybridIssues failed: err=%v hits=%d", err, len(hits))
	}
	_ = hits
	if _, err := intelStore.SaveIssueEnrichment(ctx, issues.IssueEnrichment{
		WorkspaceID:        wsA,
		IndexedIssueID:     idxIssue.ID,
		SuggestedAssignees: []issues.SuggestedAssignee{{Handle: "alice", DisplayLabel: "`@alice`", Score: 10, Reason: "recent commit"}},
		AppliedLabels:      []string{"security"},
		LastContentSHA256:  idxIssue.ContentSHA256,
	}); err != nil {
		t.Fatalf("SaveIssueEnrichment failed: %v", err)
	}
	if err := intelStore.SaveLinkedIssueAssessments(ctx, []issues.PRLinkedIssueAssessment{{
		WorkspaceID:      wsA,
		RepositoryID:     repoA,
		PullNumber:       99,
		CommitSHA:        "head-123",
		ExternalIssueKey: "SEC-12",
		Provider:         "jira",
		LinkRole:         issues.LinkRoleDirectTarget,
		LinkSource:       issues.LinkSourcePRTitle,
		GateBlocked:      true,
		GateReason:       "public_repo_jira_linear_disabled",
		OverallStatus:    "inaccessible",
		EvaluatedAt:      time.Now().UTC(),
	}}); err != nil {
		t.Fatalf("SaveLinkedIssueAssessments failed: %v", err)
	}

	if crossHits, _, cErr := intelStore.SearchHybridIssues(ctx, wsB, &repoA, "public", uuid.Nil, "OAuth PKCE", nil, 5); cErr != nil || len(crossHits) != 0 {
		t.Fatalf("RLS leak on indexed_issues: len=%d err=%v", len(crossHits), cErr)
	}

	// 4. Planning PostgresStore roundtrip + optimistic active-version locking + RLS isolation
	planStore := planning.NewPostgresStore(client)
	planID := uuid.New()
	v1 := planning.SynthesizeCodingPlanVersion(planning.SynthesisInput{
		WorkspaceID:     wsA,
		PlanID:          planID,
		VersionNum:      1,
		Title:           "PKCE Verifier Hardening",
		Prompt:          "Implement PKCE verifier check across OAuth callback",
		RepoNamespace:   "acme/wave4-repo",
		BaseCommitSHA:   "abc1234",
		RepoFiles:       []string{"internal/api/controllers/auth_oauth_controller.go"},
		CreatedByUserID: &userA,
	})
	plan := &planning.CodingPlan{
		ID:              planID,
		WorkspaceID:     wsA,
		RepositoryID:    &repoA,
		SourceKind:      "web_freeform",
		Title:           "PKCE Verifier Hardening",
		InputPrompt:     "Implement PKCE verifier check across OAuth callback",
		Status:          planning.StatusNeedsReview,
		CreatedByUserID: &userA,
	}
	createdPlan, createdV1, err := planStore.CreatePlanWithVersion(ctx, plan, v1)
	if err != nil {
		t.Fatalf("CreatePlanWithVersion failed: %v", err)
	}
	if _, err := planStore.AddRefinementMessage(ctx, wsA, createdPlan.ID, createdV1.ID, planning.CodingPlanMessage{
		Role:         "user",
		AuthorUserID: &userA,
		BodyMD:       "Include integration tests.",
	}); err != nil {
		t.Fatalf("AddRefinementMessage on active version failed: %v", err)
	}
	v2Input := planning.SynthesizeCodingPlanVersion(planning.SynthesisInput{
		WorkspaceID:     wsA,
		PlanID:          createdPlan.ID,
		VersionNum:      2,
		Title:           "PKCE Verifier Hardening",
		Prompt:          "Implement PKCE verifier check across OAuth callback",
		RepoNamespace:   "acme/wave4-repo",
		BaseCommitSHA:   "def5678",
		RepoFiles:       []string{"internal/api/controllers/auth_oauth_controller.go"},
		FeedbackNotes:   []string{"Include integration tests."},
		TriggerReason:   "redo_replan",
		CreatedByUserID: &userA,
	})
	v2, err := planStore.AppendVersion(ctx, createdPlan.ID, wsA, &repoA, planning.StatusNeedsReview, nil, v2Input)
	if err != nil || v2.VersionNum != 2 {
		t.Fatalf("AppendVersion v2 failed: err=%v v2=%+v", err, v2)
	}
	if _, staleErr := planStore.AddRefinementMessage(ctx, wsA, createdPlan.ID, createdV1.ID, planning.CodingPlanMessage{
		Role:   "user",
		BodyMD: "Should fail conflict check",
	}); !errors.Is(staleErr, planning.ErrVersionConflict) {
		t.Fatalf("expected ErrVersionConflict on stale v1, got %v", staleErr)
	}
	if _, err := planStore.RecordHandoff(ctx, planning.CodingPlanHandoff{
		WorkspaceID:      wsA,
		PlanVersionID:    v2.ID,
		SelectedPhaseIDs: []string{"phase_1"},
		HandoffKind:      "prompt_copy",
		ActorUserID:      userA,
	}); err != nil {
		t.Fatalf("RecordHandoff failed: %v", err)
	}
	if _, err := planStore.UpsertAutoPlanningRuleset(ctx, planning.AutoPlanningRuleset{
		WorkspaceID:   wsA,
		Provider:      "github",
		Enabled:       true,
		IncludeLabels: []string{"plan"},
		ExcludeLabels: []string{"wontfix"},
		UpdatedBy:     userA,
	}); err != nil {
		t.Fatalf("UpsertAutoPlanningRuleset failed: %v", err)
	}

	if crossPlans, cErr := planStore.ListPlans(ctx, wsB, 10); cErr != nil || len(crossPlans) != 0 {
		t.Fatalf("RLS leak on coding_plans: len=%d err=%v", len(crossPlans), cErr)
	}

	if _, err := json.Marshal(fullSnap); err != nil {
		t.Fatalf("marshal snapshot: %v", err)
	}

	// Verify HTTP controller end-to-end against live Neon:
	// 1) Thread route scoping blocks cross-repo/cross-PR thread access (404)
	// 2) Regenerate snapshot works in summary_only, graph_refresh, AND full mode without double-reading r.Body
	// 3) ListIndexedIssues supports ?q= filter
	// 4) PlanController rejects foreign repositoryId (404) and marks applied messages on Redo
	pe := rbac.NewPolicyEngine()
	expRouter := NewExplainController(repo, nil, nil).Routes(pe)
	otherRepoID := uuid.New()
	if rec := invokeControllerAs(expRouter, wsA, userA, models.RoleMember, http.MethodGet, "/"+otherRepoID.String()+"/99/explain/threads/"+th.ID.String()+"/messages", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("cross-repo thread messages expected 404, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := invokeControllerAs(expRouter, wsA, userA, models.RoleMember, http.MethodPost, "/"+repoA.String()+"/99/explain/snapshots/"+latestSnapID.String()+"/regenerate", `{"mode":"summary_only"}`); rec.Code != http.StatusOK {
		t.Fatalf("regenerate summary_only expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := invokeControllerAs(expRouter, wsA, userA, models.RoleMember, http.MethodPost, "/"+repoA.String()+"/99/explain/snapshots/"+latestSnapID.String()+"/regenerate", `{"mode":"graph_refresh"}`); rec.Code != http.StatusOK {
		t.Fatalf("regenerate graph_refresh expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := invokeControllerAs(expRouter, wsA, userA, models.RoleMember, http.MethodPost, "/"+repoA.String()+"/99/explain/snapshots/"+latestSnapID.String()+"/regenerate", `{"mode":"full"}`); rec.Code != http.StatusOK {
		t.Fatalf("regenerate full expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	filteredIssues, err := intelStore.ListIndexedIssues(ctx, wsA, &repoA, "public", "PKCE", 10)
	if err != nil || len(filteredIssues) != 1 {
		t.Fatalf("expected ListIndexedIssues ?q=PKCE to match 1 issue, got len=%d err=%v", len(filteredIssues), err)
	}
	noMatchIssues, err := intelStore.ListIndexedIssues(ctx, wsA, &repoA, "public", "nonexistent_token_xyz", 10)
	if err != nil || len(noMatchIssues) != 0 {
		t.Fatalf("expected ListIndexedIssues ?q=nonexistent to match 0, got len=%d err=%v", len(noMatchIssues), err)
	}

	planRouter := NewPlanController(repo, nil, nil, nil).Routes(pe)
	if rec := invokeControllerAs(planRouter, wsA, userA, models.RoleMember, http.MethodPost, "/", `{"repositoryId":"`+otherRepoID.String()+`","inputPrompt":"Add audit log"}`); rec.Code != http.StatusNotFound {
		t.Fatalf("foreign repositoryId expected 404, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := invokeControllerAs(planRouter, wsA, userA, models.RoleMember, http.MethodPost, "/"+createdPlan.ID.String()+"/redo", `{}`); rec.Code != http.StatusOK {
		t.Fatalf("plan redo expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	_, _, reloadedMsgs, err := planStore.GetPlanBundle(ctx, wsA, createdPlan.ID)
	if err != nil || len(reloadedMsgs) == 0 || reloadedMsgs[0].AppliedInVersionID == nil {
		t.Fatalf("expected refinement message to be marked applied_in_version_id after redo, got %+v err=%v", reloadedMsgs, err)
	}
}

func TestExplainController_VoiceTranscribeEnforcesDailyWorkspaceQuota(t *testing.T) {
	sttServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"text":"transcribed comment"}`))
	}))
	defer sttServer.Close()

	t.Setenv("OPENAI_API_KEY", "test-stt-secret-key")
	ctrl := NewExplainController(nil, nil, nil).WithVoiceQuota(nil, nil, 1, 1024*1024)
	ctrl.httpClient = sttServer.Client()
	ctrl.voiceEndpoint = sttServer.URL

	router := ctrl.SubRoutes(rbac.NewPolicyEngine())
	wsID := uuid.New()
	userID := uuid.New()
	payload := `{"audioBase64":"` + base64.StdEncoding.EncodeToString([]byte("RIFF\x24\x00\x00\x00WAVEfmt \x10\x00\x00\x00")) + `","mimeType":"audio/wav"}`

	rec1 := invokeControllerAs(router, wsID, userID, models.RoleMember, http.MethodPost, "/voice/transcribe", payload)
	if rec1.Code != http.StatusOK {
		t.Fatalf("first STT call expected 200, got %d: %s", rec1.Code, rec1.Body.String())
	}

	rec2 := invokeControllerAs(router, wsID, userID, models.RoleMember, http.MethodPost, "/voice/transcribe", payload)
	if rec2.Code != http.StatusTooManyRequests {
		t.Fatalf("second STT call exceeding daily workspace cap expected 429, got %d: %s", rec2.Code, rec2.Body.String())
	}
}
