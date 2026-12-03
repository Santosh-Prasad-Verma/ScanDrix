// ═══════════════════════════════════════════════════════════════
// ScanDrix AI - Enterprise Rule System Controller Tests
// File: drixy_rules_controller_test.go
// ═══════════════════════════════════════════════════════════════

package controllers_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/api/controllers"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/rules/drixy/application/usecases"
	"github.com/scandrix/backend/internal/rules/drixy/domain/interfaces"
	"github.com/scandrix/backend/internal/rules/drixy/dtos"
	"github.com/scandrix/backend/internal/rules/drixy/infrastructure/adapters/repositories"
	"github.com/scandrix/backend/internal/rules/drixy/infrastructure/adapters/services"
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
