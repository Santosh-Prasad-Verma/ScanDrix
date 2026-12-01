package controllers_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/api/controllers"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/issues"
)

type mockIssuesRepo struct {
	lastLimit  int
	lastOffset int
}

func (m *mockIssuesRepo) ListTrackedIssues(ctx context.Context, wsID uuid.UUID, status issues.IssueStatus, limit, offset int) ([]issues.TrackedIssue, int, error) {
	m.lastLimit = limit
	m.lastOffset = offset
	return []issues.TrackedIssue{}, 0, nil
}

func (m *mockIssuesRepo) CountTrackedIssues(ctx context.Context, wsID uuid.UUID, status issues.IssueStatus) (int, error) {
	return 0, nil
}

func (m *mockIssuesRepo) GetTrackedIssue(ctx context.Context, wsID, issueID uuid.UUID) (*issues.TrackedIssue, error) {
	return nil, nil
}

func (m *mockIssuesRepo) UpdateTrackedIssueStatus(ctx context.Context, wsID, issueID uuid.UUID, status issues.IssueStatus) error {
	return nil
}

func TestIssuesControllerEndpoints(t *testing.T) {
	repo := &mockIssuesRepo{}
	ctrl := controllers.NewIssuesController(repo)
	router := ctrl.Routes()
	wsID := uuid.New()

	// 1. Missing workspace auth header -> 401 Unauthorized
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Errorf("expected status 401 Unauthorized, got %d", w.Code)
	}

	// 2. Authorized request with tenant context -> 200 OK
	ctx := context.WithValue(context.Background(), auth.WorkspaceContextKey, wsID)
	reqAuth := httptest.NewRequest(http.MethodGet, "/?status=OPEN", nil).WithContext(ctx)
	wAuth := httptest.NewRecorder()
	router.ServeHTTP(wAuth, reqAuth)
	if wAuth.Code != http.StatusOK {
		t.Errorf("expected status 200 OK, got %d", wAuth.Code)
	}
	if !strings.Contains(wAuth.Body.String(), `"data"`) {
		t.Errorf("expected json response containing 'data', got %s", wAuth.Body.String())
	}

	// 3. Count issues with status filter -> 200 OK
	reqCount := httptest.NewRequest(http.MethodGet, "/count?status=OPEN", nil).WithContext(ctx)
	wCount := httptest.NewRecorder()
	router.ServeHTTP(wCount, reqCount)
	if wCount.Code != http.StatusOK {
		t.Errorf("expected status 200 OK, got %d", wCount.Code)
	}
	if !strings.Contains(wCount.Body.String(), `"count"`) {
		t.Errorf("expected json response containing 'count', got %s", wCount.Body.String())
	}

	// 4. Server pagination bounds (clamps limit=999 -> 200 and passes offset=40)
	reqPaged := httptest.NewRequest(http.MethodGet, "/?limit=999&offset=40", nil).WithContext(ctx)
	wPaged := httptest.NewRecorder()
	router.ServeHTTP(wPaged, reqPaged)
	if wPaged.Code != http.StatusOK {
		t.Fatalf("expected status 200 OK on paged request, got %d", wPaged.Code)
	}
	if repo.lastLimit != 200 || repo.lastOffset != 40 {
		t.Errorf("expected clamped limit=200 and offset=40, got limit=%d offset=%d", repo.lastLimit, repo.lastOffset)
	}
}
