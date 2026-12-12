package pm

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/pkg/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNotionAdapter_SSRFSafeAndCreatesFetchesComments(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		assert.Equal(t, notionAPIVersion, r.Header.Get("Notion-Version"))
		assert.Equal(t, "Bearer notion-test-token", r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/pages":
			_, _ = w.Write([]byte(`{"id":"12345678-1234-1234-1234-1234567890ab","url":"https://www.notion.so/12345678"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/pages/page-1":
			_, _ = w.Write([]byte(`{"id":"12345678-1234-1234-1234-1234567890ab","url":"https://www.notion.so/12345678","properties":{"Name":{"type":"title","title":[{"plain_text":"Enforce tenant RLS checks"}]}}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1/comments":
			_, _ = w.Write([]byte(`{"id":"comment-1"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	adapter := NewNotionAdapter("notion-test-token")
	// Test against local httptest server using test client override while keeping prod constructor netguard-enforced
	adapter.baseURL = srv.URL
	adapter.httpClient = srv.Client()

	created, err := adapter.CreateIssue(context.Background(), IssueCreationRequest{
		ProjectKey:  "db-uuid-1",
		Title:       "SQLi finding",
		Description: "Sanitize query parameter",
	})
	require.NoError(t, err)
	assert.Equal(t, PlatformNotion, created.Platform)
	assert.Equal(t, "NOTION-12345678", created.Key)

	fetched, err := adapter.GetIssue(context.Background(), "page-1")
	require.NoError(t, err)
	assert.Equal(t, "Enforce tenant RLS checks", fetched.Title)

	require.NoError(t, adapter.LinkPR(context.Background(), "page-1", "https://github.com/acme/api/pull/9"))
	assert.Equal(t, int32(3), hits.Load())

	// Verify production constructor enforces netguard against metadata SSRF if baseURL tampered
	prodAdapter := NewNotionAdapter("tok")
	prodAdapter.baseURL = "http://169.254.169.254/latest/meta-data"
	_, ssrfErr := prodAdapter.GetIssue(context.Background(), "page-1")
	require.Error(t, ssrfErr)
}

type mockLinearLikeAdapter struct {
	createdCalls atomic.Int32
}

func (m *mockLinearLikeAdapter) Platform() PMPlatform { return PlatformLinear }
func (m *mockLinearLikeAdapter) CreateIssue(_ context.Context, req IssueCreationRequest) (*PMIssue, error) {
	m.createdCalls.Add(1)
	return &PMIssue{Key: "ENG-901", ID: "eng-901", Platform: PlatformLinear, Title: req.Title, Status: "Todo", URL: "https://linear.app/acme/issue/ENG-901"}, nil
}
func (m *mockLinearLikeAdapter) GetIssue(_ context.Context, key string) (*PMIssue, error) {
	return &PMIssue{Key: key, Platform: PlatformLinear, Title: "Implement rate limiter backoff", Status: "In Progress", URL: "https://linear.app/acme/issue/" + key}, nil
}
func (m *mockLinearLikeAdapter) AddComment(_ context.Context, _, _ string) error { return nil }
func (m *mockLinearLikeAdapter) LinkPR(_ context.Context, _, _ string) error     { return nil }

func TestTicketSyncService_DeduplicatesAndChecksAcceptance(t *testing.T) {
	disp := NewPMDispatcher()
	wsID := uuid.New()
	mockAdapter := &mockLinearLikeAdapter{}
	disp.RegisterAdapter(wsID, mockAdapter)

	syncSvc := NewTicketSyncService(disp)
	finding := models.CodeFinding{
		ID:          uuid.New(),
		Fingerprint: "fp-ssrf-42",
		Title:       "SSRF guard missing",
		Category:    "SECURITY",
		Severity:    models.SeverityHigh,
		FilePath:    "internal/api/webhook.go",
		StartLine:   25,
	}

	iss1, dup1, err := syncSvc.CreateTicketFromFinding(context.Background(), wsID, "repo-1", PlatformLinear, "ENG", finding, "https://github.com/acme/api/pull/42")
	require.NoError(t, err)
	assert.False(t, dup1)
	assert.Equal(t, "ENG-901", iss1.Key)

	iss2, dup2, err := syncSvc.CreateTicketFromFinding(context.Background(), wsID, "repo-1", PlatformLinear, "ENG", finding, "https://github.com/acme/api/pull/42")
	require.NoError(t, err)
	assert.True(t, dup2)
	assert.Equal(t, "ENG-901", iss2.Key)
	assert.Equal(t, int32(1), mockAdapter.createdCalls.Load())

	checks := syncSvc.CheckAcceptance(context.Background(), wsID, PlatformLinear, []string{"ENG-901"}, "feat: add rate limiter backoff", "Implements backoff.", []string{"limiter.go"})
	require.Len(t, checks, 1)
	assert.Equal(t, "verified", checks[0].Status)
}
