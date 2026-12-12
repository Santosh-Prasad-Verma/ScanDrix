package controllers_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/api/controllers"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/platformdata/application/usecases"
	"github.com/scandrix/backend/internal/platformdata/infrastructure/repositories"
	"github.com/scandrix/backend/pkg/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func unavailableMetrics(entries []models.AnalyticsUnavailable) []string {
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Metric)
	}
	return names
}

type mockPullRequestRepo struct {
	executions models.PaginatedEnrichedPullRequests
	digest     models.PullRequestsDailyDigest
	facets     models.PullRequestsFacets
	authors    []models.PullRequestAuthorSuggestion
	awaiting   []models.AwaitingPullRequest
	files      []models.PullRequestChangedFile
	findings   []models.CodeFinding
}

func (m *mockPullRequestRepo) ListPullRequestExecutions(ctx context.Context, wsID uuid.UUID, filter models.PullRequestExecutionFilter) (*models.PaginatedEnrichedPullRequests, error) {
	return &m.executions, nil
}

func (m *mockPullRequestRepo) GetPullRequestDailyDigest(ctx context.Context, wsID uuid.UUID, teamID *uuid.UUID) (*models.PullRequestsDailyDigest, error) {
	return &m.digest, nil
}

func (m *mockPullRequestRepo) GetPullRequestFacets(ctx context.Context, wsID uuid.UUID, teamID *uuid.UUID, scope string, userEmail string) (*models.PullRequestsFacets, error) {
	return &m.facets, nil
}

func (m *mockPullRequestRepo) GetPullRequestAuthors(ctx context.Context, wsID uuid.UUID, teamID *uuid.UUID, search string, limit int) ([]models.PullRequestAuthorSuggestion, error) {
	return m.authors, nil
}

func (m *mockPullRequestRepo) GetAwaitingPullRequests(ctx context.Context, wsID uuid.UUID, teamID *uuid.UUID) ([]models.AwaitingPullRequest, error) {
	return m.awaiting, nil
}

func (m *mockPullRequestRepo) GetPullRequestChangedFiles(ctx context.Context, wsID, repoID uuid.UUID, prNumber int) ([]models.PullRequestChangedFile, error) {
	return m.files, nil
}

func (m *mockPullRequestRepo) GetReviewFindings(ctx context.Context, reviewID uuid.UUID, optionalWsID ...uuid.UUID) ([]models.CodeFinding, error) {
	return m.findings, nil
}

func TestPullRequestController_Endpoints(t *testing.T) {
	wsID := uuid.New()
	repoID := uuid.New()

	mockRepo := &mockPullRequestRepo{
		executions: models.PaginatedEnrichedPullRequests{
			Data: []models.EnrichedPullRequestExecution{
				{
					UUID:              uuid.New(),
					RepositoryID:      repoID.String(),
					RepositoryName:    "acme/backend",
					PullRequestNumber: 42,
					PullRequestTitle:  "feat: enterprise auth",
					Author:            "dev@acme.com",
					Status:            "success",
					CreatedAt:         time.Now().UTC(),
					CompletedAt:       func() *time.Time { t := time.Now().UTC(); return &t }(),
					SuggestionsCount:  2,
					CriticalCount:     1,
				},
			},
			Total:      1,
			Page:       1,
			Limit:      20,
			TotalPages: 1,
		},
		digest: models.PullRequestsDailyDigest{
			ReviewedCount:       5,
			NeedsAttentionCount: 1,
			ErroredCount:        0,
			AwaitingCount:       2,
		},
		facets: models.PullRequestsFacets{
			All:            10,
			NeedsAttention: 2,
			Errored:        1,
			Awaiting:       3,
			Mine:           4,
		},
		authors: []models.PullRequestAuthorSuggestion{
			{Author: "dev@acme.com", Count: 15},
		},
		awaiting: []models.AwaitingPullRequest{
			{RepositoryID: repoID.String(), PullRequestNumber: 43, PullRequestTitle: "fix: memory leak"},
		},
		files: []models.PullRequestChangedFile{
			// Only the path is known from stored findings. Diff fields stay nil so
			// the response reports them as unavailable instead of inventing them.
			{FilePath: "auth/jwt.go"},
		},
		findings: []models.CodeFinding{
			{
				ID:          uuid.New(),
				FilePath:    "auth/jwt.go",
				StartLine:   10,
				EndLine:     15,
				Severity:    models.SeverityCritical,
				Category:    "security",
				Title:       "Hardcoded JWT Secret",
				Description: "Secret should be read from environment",
			},
		},
	}

	backfillUC := usecases.NewBackfillHistoricalPRsUseCase(repositories.NewMemoryPullRequestsRepository(), nil, nil)
	ctrl := controllers.NewPullRequestController(mockRepo, nil).WithBackfillUseCase(backfillUC)
	r := chi.NewRouter()

	// Inject workspace middleware
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			ctx := context.WithValue(req.Context(), auth.WorkspaceContextKey, wsID)
			next.ServeHTTP(w, req.WithContext(ctx))
		})
	})
	r.Mount("/pull-requests", ctrl.Routes())

	// 1. Test /pull-requests/executions
	req := httptest.NewRequest("GET", "/pull-requests/executions?page=1&limit=10", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), "acme/backend")

	// 2. Test /pull-requests/executions/summary
	req = httptest.NewRequest("GET", "/pull-requests/executions/summary", nil)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), "reviewed_count")

	// 3. Test /pull-requests/executions/facets
	req = httptest.NewRequest("GET", "/pull-requests/executions/facets", nil)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), "needs_attention")

	// 4. Test /pull-requests/awaiting
	req = httptest.NewRequest("GET", "/pull-requests/awaiting", nil)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), "fix: memory leak")

	// 5. Test /pull-requests/authors
	req = httptest.NewRequest("GET", "/pull-requests/authors?q=dev", nil)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), "dev@acme.com")

	// 6. Test /pull-requests/files
	req = httptest.NewRequest("GET", "/pull-requests/files?repositoryId="+repoID.String()+"&prNumber=42", nil)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), "auth/jwt.go")

	// The diff fields are not derivable from stored findings. They must be
	// reported as absent with a reason rather than filled with a plausible
	// constant, so a client can tell "not measured" from "no changes".
	var filesResponse models.PullRequestChangedFilesResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &filesResponse))
	require.Len(t, filesResponse.Data, 1)
	assert.Equal(t, "auth/jwt.go", filesResponse.Data[0].FilePath)
	assert.Nil(t, filesResponse.Data[0].Status, "status must not be invented")
	assert.Nil(t, filesResponse.Data[0].Additions, "additions must not be invented")
	assert.Nil(t, filesResponse.Data[0].Deletions, "deletions must not be invented")
	assert.Nil(t, filesResponse.Data[0].Patch, "patch must not be invented")
	for _, metric := range []string{"status", "additions", "deletions", "patch"} {
		assert.Contains(t, unavailableMetrics(filesResponse.Unavailable), metric,
			"%s must be named in unavailable", metric)
	}
	for _, u := range filesResponse.Unavailable {
		assert.Equal(t, models.ReasonNoDataSource, u.Reason)
	}

	// 7. Test /pull-requests/suggestions (json format)
	req = httptest.NewRequest("GET", "/pull-requests/suggestions?prNumber=42", nil)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), "Hardcoded JWT Secret")

	// 8. Test /pull-requests/suggestions (markdown format for CLI)
	req = httptest.NewRequest("GET", "/pull-requests/suggestions?prNumber=42&format=markdown", nil)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), "# ScanDrix Code Review Suggestions")

	// 9. Test /pull-requests/backfill
	backfillBody := `{"repositoryIds":["` + repoID.String() + `"],"startDate":"2026-01-01","endDate":"2026-09-01"}`
	req = httptest.NewRequest("POST", "/pull-requests/backfill", strings.NewReader(backfillBody))
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	require.Equal(t, http.StatusAccepted, w.Code)
	assert.Contains(t, w.Body.String(), "PR backfill started in background")
}

func TestPullRequestController_RejectUnauthenticatedRequests(t *testing.T) {
	mockRepo := &mockPullRequestRepo{}
	ctrl := controllers.NewPullRequestController(mockRepo, nil)
	routes := ctrl.Routes()

	endpoints := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/executions"},
		{http.MethodGet, "/executions/summary"},
		{http.MethodGet, "/executions/facets"},
		{http.MethodGet, "/awaiting"},
		{http.MethodGet, "/authors"},
		{http.MethodGet, "/files?repositoryId=" + uuid.New().String() + "&prNumber=1"},
		{http.MethodPost, "/backfill"},
	}

	for _, ep := range endpoints {
		t.Run(ep.method+" "+ep.path, func(t *testing.T) {
			req := httptest.NewRequest(ep.method, ep.path, nil)
			w := httptest.NewRecorder()
			routes.ServeHTTP(w, req)
			assert.Equal(t, http.StatusUnauthorized, w.Code, "endpoint must reject unauthenticated caller with 401")
		})
	}
}

type totalsAwareMockRepo struct {
	*mockPullRequestRepo
	lastFilter      models.PullRequestExecutionFilter
	totalItems      int
	distinctPrTotal int
}

func (m *totalsAwareMockRepo) ListPullRequestExecutions(ctx context.Context, wsID uuid.UUID, filter models.PullRequestExecutionFilter) (*models.PaginatedEnrichedPullRequests, error) {
	m.lastFilter = filter
	return m.mockPullRequestRepo.ListPullRequestExecutions(ctx, wsID, filter)
}

func (m *totalsAwareMockRepo) GetPullRequestExecutionTotals(_ context.Context, _ uuid.UUID, filter models.PullRequestExecutionFilter) (int, int, error) {
	m.lastFilter = filter
	return m.totalItems, m.distinctPrTotal, nil
}

func TestPullRequestController_ExecutionsTotalsDistinctAndFilter(t *testing.T) {
	wsID := uuid.New()
	repo := &totalsAwareMockRepo{
		mockPullRequestRepo: &mockPullRequestRepo{},
		totalItems:          12,
		distinctPrTotal:     4,
	}
	ctrl := controllers.NewPullRequestController(repo, nil)
	r := chi.NewRouter()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			next.ServeHTTP(w, req.WithContext(auth.WithWorkspaceContext(req.Context(), wsID)))
		})
	})
	r.Mount("/pull-requests", ctrl.Routes())

	req := httptest.NewRequest(http.MethodGet, "/pull-requests/executions/totals?status=success&createdAtFrom=2026-11-01T00:00:00.123Z", nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	require.NotNil(t, repo.lastFilter.CreatedAtFrom, "RFC3339Nano createdAtFrom must parse cleanly")
	assert.Equal(t, "success", repo.lastFilter.Status)

	var body struct {
		Data struct {
			TotalItems      int `json:"totalItems"`
			DistinctPrTotal int `json:"distinctPrTotal"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	assert.Equal(t, 12, body.Data.TotalItems)
	assert.Equal(t, 4, body.Data.DistinctPrTotal)
}

func TestPullRequestController_ResolvesAuthorMeIntoSQLAliases(t *testing.T) {
	wsID := uuid.New()
	repo := &totalsAwareMockRepo{
		mockPullRequestRepo: &mockPullRequestRepo{},
	}
	ctrl := controllers.NewPullRequestController(repo, nil)

	r := chi.NewRouter()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			ctx := auth.WithWorkspaceContext(req.Context(), wsID)
			ctx = auth.WithAccountContext(ctx, &models.AccountProfile{
				Email:       "Tarun@Acme.dev",
				DisplayName: "tarun-git",
			})
			next.ServeHTTP(w, req.WithContext(ctx))
		})
	})
	r.Mount("/pull-requests", ctrl.Routes())

	req := httptest.NewRequest(http.MethodGet, "/pull-requests/executions?author=me", nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	assert.Empty(t, repo.lastFilter.Author, "author=me sentinel must be replaced by exact AuthorAliases")
	assert.Equal(t, []string{"tarun@acme.dev", "tarun-git", "tarun"}, repo.lastFilter.AuthorAliases)

	repo.lastFilter = models.PullRequestExecutionFilter{}
	totReq := httptest.NewRequest(http.MethodGet, "/pull-requests/executions/totals?author=me", nil)
	totRec := httptest.NewRecorder()
	r.ServeHTTP(totRec, totReq)
	require.Equal(t, http.StatusOK, totRec.Code)
	assert.Empty(t, repo.lastFilter.Author)
	assert.Equal(t, []string{"tarun@acme.dev", "tarun-git", "tarun"}, repo.lastFilter.AuthorAliases)

	anonRouter := chi.NewRouter()
	anonRouter.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			next.ServeHTTP(w, req.WithContext(auth.WithWorkspaceContext(req.Context(), wsID)))
		})
	})
	anonRouter.Mount("/pull-requests", ctrl.Routes())
	anonReq := httptest.NewRequest(http.MethodGet, "/pull-requests/executions?author=me", nil)
	anonRec := httptest.NewRecorder()
	anonRouter.ServeHTTP(anonRec, anonReq)
	require.Equal(t, http.StatusOK, anonRec.Code)
	assert.Equal(t, []string{"__unresolved_self__"}, repo.lastFilter.AuthorAliases)
}

