// ═══════════════════════════════════════════════════════════════
// ScanDrix AI - Enterprise Rule System Controller Tests
// File: drixy_rules_controller_test.go
// ═══════════════════════════════════════════════════════════════

package controllers_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/api/controllers"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/platform/domain/commands"
	"github.com/scandrix/backend/internal/rules/drixy/application/usecases"
	"github.com/scandrix/backend/internal/rules/drixy/domain/interfaces"
	"github.com/scandrix/backend/internal/rules/drixy/dtos"
	"github.com/scandrix/backend/internal/rules/drixy/infrastructure/adapters/repositories"
	"github.com/scandrix/backend/internal/rules/drixy/infrastructure/adapters/services"
	"github.com/scandrix/backend/pkg/models"
)

func setupTestDrixyRulesController() (chi.Router, *controllers.DrixyRulesController) {
	ruleLikeRepo := repositories.NewPostgresRuleLikeRepository(nil)
	ruleLikeSvc := services.NewRuleLikeService(ruleLikeRepo)
	rulesRepo := repositories.NewPostgresDrixyRulesRepository(nil)
	rulesSvc := services.NewDrixyRulesService(rulesRepo, ruleLikeSvc)

	summarySvc := services.NewDrixyRuleSummaryService(nil)
	detectorCompiler := services.NewDrixyRuleDetectorCompiler(rulesSvc, nil)
	refLoader := services.NewExternalReferenceLoaderService()

	createUC := usecases.NewCreateOrUpdateDrixyRuleUseCase(rulesSvc, detectorCompiler, summarySvc, refLoader)
	findByOrgUC := usecases.NewFindByOrganizationIDDrixyRulesUseCase(rulesSvc, refLoader)
	findRulesByFilterUC := usecases.NewFindRulesInOrganizationByFilterDrixyRulesUseCase(rulesSvc, refLoader)
	deleteRuleInOrgUC := usecases.NewDeleteRuleInOrganizationByIDDrixyRulesUseCase(rulesSvc)
	findLibraryRulesUC := usecases.NewFindLibraryDrixyRulesUseCase(rulesSvc)
	findLibraryFeedbackUC := usecases.NewFindLibraryDrixyRulesWithFeedbackUseCase(rulesSvc)
	findLibraryBucketsUC := usecases.NewFindLibraryDrixyRulesBucketsUseCase(rulesSvc)
	findRecommendedRulesUC := usecases.NewFindRecommendedDrixyRulesUseCase(rulesSvc, nil)
	addLibraryRulesUC := usecases.NewAddLibraryDrixyRulesUseCase(createUC)
	changeStatusUC := usecases.NewChangeStatusDrixyRulesUseCase(rulesSvc)
	applyPendingUC := usecases.NewApplyPendingDrixyRulesUseCase(rulesSvc)
	getPendingUC := usecases.NewGetPendingDrixyRulesUseCase(rulesSvc)
	getInheritedUC := usecases.NewGetInheritedDrixyRulesUseCase(rulesSvc)
	getLimitsUC := usecases.NewGetRulesLimitStatusUseCase(rulesSvc)

	ctrl := controllers.NewDrixyRulesController(controllers.DrixyRulesUseCases{
		CreateOrUpdateUseCase:               createUC,
		FindByOrganizationIDUseCase:         findByOrgUC,
		FindRulesByFilterUseCase:            findRulesByFilterUC,
		DeleteRuleInOrgByIDUseCase:          deleteRuleInOrgUC,
		FindLibraryDrixyRulesUseCase:        findLibraryRulesUC,
		FindLibraryDrixyRulesWithFeedbackUC: findLibraryFeedbackUC,
		FindLibraryDrixyRulesBucketsUC:      findLibraryBucketsUC,
		FindRecommendedDrixyRulesUC:         findRecommendedRulesUC,
		AddLibraryDrixyRulesUseCase:         addLibraryRulesUC,
		ChangeStatusDrixyRulesUseCase:       changeStatusUC,
		ApplyPendingDrixyRulesUseCase:       applyPendingUC,
		GetPendingDrixyRulesUseCase:         getPendingUC,
		GetInheritedRulesUseCase:            getInheritedUC,
		GetRulesLimitStatusUseCase:          getLimitsUC,
	})

	r := chi.NewRouter()
	r.Mount("/api/v1/drixy-rules", ctrl.Routes())
	return r, ctrl
}

func TestDrixyRulesController_CreateAndFetch(t *testing.T) {
	router, _ := setupTestDrixyRulesController()

	// 1. Create rule
	dto := dtos.CreateDrixyRuleDto{
		Title:        "Enforce Secure Headers",
		Rule:         "Always set X-Content-Type-Options nosniff in HTTP responses",
		Path:         "**/*.go",
		Severity:     "HIGH",
		Scope:        interfaces.DrixyRulesScopeFile,
		RepositoryID: "repo-core",
		Status:       interfaces.DrixyRulesStatusActive,
		Type:         interfaces.DrixyRulesTypeStandard,
	}

	payload, _ := json.Marshal(dto)
	wsID := uuid.New()

	// 0. Unauthenticated header/query organization spoofing MUST fail closed (401)
	unauthReq := httptest.NewRequest("POST", "/api/v1/drixy-rules?organizationId="+wsID.String(), bytes.NewReader(payload))
	unauthReq.Header.Set("Content-Type", "application/json")
	unauthReq.Header.Set("x-organization-id", wsID.String())
	wUnauth := httptest.NewRecorder()
	router.ServeHTTP(wUnauth, unauthReq)
	if wUnauth.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 when relying only on x-organization-id/organizationId without auth context, got %d: %s", wUnauth.Code, wUnauth.Body.String())
	}

	// 1. Create rule with verified workspace context
	req := httptest.NewRequest("POST", "/api/v1/drixy-rules", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(auth.WithWorkspaceContext(req.Context(), wsID))

	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 OK on create rule, got %d: %s", w.Code, w.Body.String())
	}

	var createdRule interfaces.DrixyRule
	if err := json.Unmarshal(w.Body.Bytes(), &createdRule); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}
	if createdRule.UUID == "" {
		t.Fatal("expected non-empty rule UUID")
	}

	// 2. Fetch rules for org
	fetchReq := httptest.NewRequest("GET", "/api/v1/drixy-rules", nil)
	fetchReq = fetchReq.WithContext(auth.WithWorkspaceContext(fetchReq.Context(), wsID))

	wFetch := httptest.NewRecorder()
	router.ServeHTTP(wFetch, fetchReq)

	if wFetch.Code != http.StatusOK {
		t.Fatalf("expected 200 OK on fetch rules, got %d: %s", wFetch.Code, wFetch.Body.String())
	}

	// 3. Query library buckets
	bucketReq := httptest.NewRequest("GET", "/api/v1/drixy-rules/find-library-drixy-rules-buckets", nil)
	bucketReq = bucketReq.WithContext(auth.WithWorkspaceContext(bucketReq.Context(), wsID))
	wBucket := httptest.NewRecorder()
	router.ServeHTTP(wBucket, bucketReq)

	if wBucket.Code != http.StatusOK {
		t.Fatalf("expected 200 OK on library buckets, got %d: %s", wBucket.Code, wBucket.Body.String())
	}

	// 4. Fetch projected /index array for command palette (with rules + empty org)
	indexReq := httptest.NewRequest("GET", "/api/v1/drixy-rules/index", nil)
	indexReq = indexReq.WithContext(auth.WithWorkspaceContext(indexReq.Context(), wsID))
	wIndex := httptest.NewRecorder()
	router.ServeHTTP(wIndex, indexReq)
	if wIndex.Code != http.StatusOK {
		t.Fatalf("expected 200 OK on /index, got %d: %s", wIndex.Code, wIndex.Body.String())
	}
	var indexed []map[string]any
	if err := json.Unmarshal(wIndex.Body.Bytes(), &indexed); err != nil {
		t.Fatalf("expected JSON array from /index, got error %v: %s", err, wIndex.Body.String())
	}
	if len(indexed) != 1 || indexed[0]["title"] != "Enforce Secure Headers" {
		t.Fatalf("unexpected /index payload: %+v", indexed)
	}
	if _, hasBody := indexed[0]["rule"]; hasBody {
		t.Fatalf("expected /index projection to omit full rule body, got %+v", indexed[0])
	}

	emptyOrgReq := httptest.NewRequest("GET", "/api/v1/drixy-rules/index", nil)
	emptyOrgReq = emptyOrgReq.WithContext(auth.WithWorkspaceContext(emptyOrgReq.Context(), uuid.New()))
	wEmpty := httptest.NewRecorder()
	router.ServeHTTP(wEmpty, emptyOrgReq)
	if wEmpty.Code != http.StatusOK || bytes.TrimSpace(wEmpty.Body.Bytes()) == nil || string(bytes.TrimSpace(wEmpty.Body.Bytes())) != "[]" {
		t.Fatalf("expected [] for empty org on /index, got %d: %s", wEmpty.Code, wEmpty.Body.String())
	}
}

type mockInstructionSourceStore struct {
	items []database.InstructionFileSourceRecord
}

func (m *mockInstructionSourceStore) ListInstructionSources(_ context.Context, wsID uuid.UUID, repoID, status string, _ int) ([]database.InstructionFileSourceRecord, error) {
	var out []database.InstructionFileSourceRecord
	for _, it := range m.items {
		if it.WorkspaceID != wsID {
			continue
		}
		if repoID != "" && it.RepositoryID != repoID {
			continue
		}
		if status != "" && it.ApprovalStatus != status {
			continue
		}
		out = append(out, it)
	}
	return out, nil
}

func (m *mockInstructionSourceStore) SetInstructionSourceApproval(_ context.Context, wsID, sourceID, actorID uuid.UUID, status string) (*database.InstructionFileSourceRecord, error) {
	for i := range m.items {
		if m.items[i].WorkspaceID == wsID && m.items[i].ID == sourceID {
			m.items[i].ApprovalStatus = status
			m.items[i].ApprovedBy = &actorID
			cp := m.items[i]
			return &cp, nil
		}
	}
	return nil, database.ErrInstructionSourceNotFound
}

func TestDrixyRulesController_DiscoveredInstructionSourcesEndpoints(t *testing.T) {
	wsID := uuid.New()
	otherWS := uuid.New()
	srcID := uuid.New()

	store := &mockInstructionSourceStore{
		items: []database.InstructionFileSourceRecord{
			{
				ID:             srcID,
				WorkspaceID:    wsID,
				RepositoryID:   "repo-1",
				SourcePath:     "AGENTS.md",
				SourceKind:     "agent_doc",
				ApprovalStatus: "PENDING",
			},
		},
	}

	ctrl := controllers.NewDrixyRulesController(controllers.DrixyRulesUseCases{}).WithInstructionSourceStore(store)
	router := chi.NewRouter()
	router.Mount("/api/v1/drixy-rules", ctrl.Routes())

	req := httptest.NewRequest(http.MethodGet, "/api/v1/drixy-rules/discovered?status=PENDING", nil)
	req = req.WithContext(auth.WithWorkspaceContext(req.Context(), wsID))
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte("AGENTS.md")) {
		t.Fatalf("expected 200 OK with AGENTS.md, got %d: %s", rec.Code, rec.Body.String())
	}

	// Cross-tenant approve blocked with 404
	crossReq := httptest.NewRequest(http.MethodPost, "/api/v1/drixy-rules/"+srcID.String()+"/approve", nil)
	crossReq = crossReq.WithContext(auth.WithWorkspaceContext(crossReq.Context(), otherWS))
	crossRec := httptest.NewRecorder()
	router.ServeHTTP(crossRec, crossReq)
	if crossRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for cross-tenant approval, got %d", crossRec.Code)
	}

	// Owner workspace approve succeeds
	appReq := httptest.NewRequest(http.MethodPost, "/api/v1/drixy-rules/"+srcID.String()+"/approve", nil)
	appReq = appReq.WithContext(auth.WithWorkspaceContext(appReq.Context(), wsID))
	appRec := httptest.NewRecorder()
	router.ServeHTTP(appRec, appReq)
	if appRec.Code != http.StatusOK || !bytes.Contains(appRec.Body.Bytes(), []byte("APPROVED")) {
		t.Fatalf("expected 200 APPROVED, got %d: %s", appRec.Code, appRec.Body.String())
	}
}

func TestDrixyRulesController_CommandPreferencesAndLearnings(t *testing.T) {
	wsID := uuid.New()
	prefStore := commands.NewMemPreferencesStore()
	_, err := prefStore.SetPaused(context.Background(), wsID, "repo-1", 12, []string{"docs/**"}, nil, "alice")
	if err != nil {
		t.Fatalf("seed paused prefs: %v", err)
	}
	rec, err := prefStore.RecordLearning(context.Background(), commands.ConversationLearningRecord{
		WorkspaceID:  wsID,
		RepositoryID: "repo-1",
		PullNumber:   12,
		LearningKind: "remember",
		RuleText:     "Enforce idempotency keys on checkout mutations",
		Actor:        "alice",
	})
	if err != nil {
		t.Fatalf("seed learning: %v", err)
	}

	ctrl := controllers.NewDrixyRulesController(controllers.DrixyRulesUseCases{}).WithCommandPreferencesStore(prefStore)
	r := chi.NewRouter()
	r.Mount("/api/v1/drixy-rules", ctrl.Routes())

	withAuth := func(req *http.Request, role models.UserRole) *http.Request {
		ctx := auth.WithWorkspaceContext(req.Context(), wsID)
		ctx = auth.WithAccountContext(ctx, &models.AccountProfile{Role: role, Email: "eng@acme.dev"})
		return req.WithContext(ctx)
	}

	// List preferences & learnings
	recPrefs := httptest.NewRecorder()
	r.ServeHTTP(recPrefs, withAuth(httptest.NewRequest(http.MethodGet, "/api/v1/drixy-rules/command-preferences", nil), models.RoleMember))
	if recPrefs.Code != http.StatusOK || !bytes.Contains(recPrefs.Body.Bytes(), []byte("docs/**")) {
		t.Fatalf("expected paused paths, got %d: %s", recPrefs.Code, recPrefs.Body.String())
	}

	// Member blocked from deleting learning (403)
	recDelMem := httptest.NewRecorder()
	r.ServeHTTP(recDelMem, withAuth(httptest.NewRequest(http.MethodDelete, "/api/v1/drixy-rules/command-learnings/"+rec.ID.String(), nil), models.RoleMember))
	if recDelMem.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for member delete learning, got %d", recDelMem.Code)
	}

	// Admin resumes paused path & deletes learning
	recRes := httptest.NewRecorder()
	r.ServeHTTP(recRes, withAuth(httptest.NewRequest(http.MethodPost, "/api/v1/drixy-rules/command-preferences/resume", bytes.NewReader([]byte(`{"repositoryId":"repo-1","pullNumber":12}`))), models.RoleAdmin))
	if recRes.Code != http.StatusOK {
		t.Fatalf("expected 200 resume, got %d: %s", recRes.Code, recRes.Body.String())
	}

	recDelAdm := httptest.NewRecorder()
	r.ServeHTTP(recDelAdm, withAuth(httptest.NewRequest(http.MethodDelete, "/api/v1/drixy-rules/command-learnings/"+rec.ID.String(), nil), models.RoleAdmin))
	if recDelAdm.Code != http.StatusOK {
		t.Fatalf("expected 200 admin delete learning, got %d: %s", recDelAdm.Code, recDelAdm.Body.String())
	}
}
