package controllers_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/api/controllers"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/pkg/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type tenantScopedHealthRepo struct {
	dlqCountsByTenant map[uuid.UUID]int
	requeuedWsIDs     []uuid.UUID
	retryErr          error
}

func (r *tenantScopedHealthRepo) GetOutboxMetrics(_ context.Context, _ uuid.UUID) (int64, int64, int64, int64, *time.Time, error) {
	return 0, 0, 0, 0, nil, nil
}
func (r *tenantScopedHealthRepo) RetryDeadLetterOutboxEvents(_ context.Context, wsID uuid.UUID, _ int) (int, error) {
	r.requeuedWsIDs = append(r.requeuedWsIDs, wsID)
	if r.retryErr != nil {
		return 0, r.retryErr
	}
	return r.dlqCountsByTenant[wsID], nil
}
func (r *tenantScopedHealthRepo) ListOutboxEvents(_ context.Context, _ uuid.UUID, _ int, _ string) ([]models.OutboxRecord, error) {
	return []models.OutboxRecord{}, nil
}
func (r *tenantScopedHealthRepo) RetrySingleOutboxEvent(_ context.Context, _ uuid.UUID, _ uuid.UUID) (bool, error) {
	return true, nil
}

type tenantScopedQueueRepo struct {
	jobsByTenant    map[uuid.UUID]map[uuid.UUID]*models.WorkflowJobRecord
	metricsByTenant map[uuid.UUID]*models.WorkflowQueueMetricsRecord
}

func (r *tenantScopedQueueRepo) GetReviewJob(_ context.Context, wsID, jobID uuid.UUID) (*models.WorkflowJobRecord, error) {
	if jobs := r.jobsByTenant[wsID]; jobs != nil {
		return jobs[jobID], nil
	}
	return nil, nil
}
func (r *tenantScopedQueueRepo) GetReviewJobDetail(ctx context.Context, wsID, jobID uuid.UUID) (*models.WorkflowJobDetailRecord, error) {
	job, err := r.GetReviewJob(ctx, wsID, jobID)
	if err != nil || job == nil {
		return nil, err
	}
	return &models.WorkflowJobDetailRecord{WorkflowJobRecord: *job, CurrentStage: job.Status}, nil
}
func (r *tenantScopedQueueRepo) GetQueueMetrics(_ context.Context, wsID uuid.UUID) (*models.WorkflowQueueMetricsRecord, error) {
	if m, ok := r.metricsByTenant[wsID]; ok {
		return m, nil
	}
	return &models.WorkflowQueueMetricsRecord{}, nil
}

func TestTenantIsolation_HealthAndQueueControllers(t *testing.T) {
	wsA := uuid.New()
	wsB := uuid.New()
	jobA := uuid.New()
	jobB := uuid.New()

	t.Run("WebhookHealth retry-dlq requires workspace context, scopes strictly to wsA, and returns 500 on error", func(t *testing.T) {
		repo := &tenantScopedHealthRepo{
			dlqCountsByTenant: map[uuid.UUID]int{wsA: 2, wsB: 9},
		}
		router := controllers.NewWebhookHealthController(repo).Routes()

		// Missing workspace context -> 401
		reqUnauth := httptest.NewRequest(http.MethodPost, "/retry-dlq", nil)
		recUnauth := httptest.NewRecorder()
		router.ServeHTTP(recUnauth, reqUnauth)
		assert.Equal(t, http.StatusUnauthorized, recUnauth.Code)

		// Tenant A -> passes wsA only and requeues only wsA's 2 rows
		reqA := httptest.NewRequest(http.MethodPost, "/retry-dlq", nil).WithContext(auth.WithWorkspaceContext(context.Background(), wsA))
		recA := httptest.NewRecorder()
		router.ServeHTTP(recA, reqA)
		assert.Equal(t, http.StatusOK, recA.Code)
		require.Equal(t, []uuid.UUID{wsA}, repo.requeuedWsIDs)

		var payload map[string]any
		require.NoError(t, json.Unmarshal(recA.Body.Bytes(), &payload))
		assert.Equal(t, float64(2), payload["requeued_messages"])

		// DB error must return 500 instead of silently reporting success
		repo.retryErr = errors.New("deadlock detected")
		recErr := httptest.NewRecorder()
		router.ServeHTTP(recErr, httptest.NewRequest(http.MethodPost, "/retry-dlq", nil).WithContext(auth.WithWorkspaceContext(context.Background(), wsA)))
		assert.Equal(t, http.StatusInternalServerError, recErr.Code)
	})

	t.Run("WorkflowQueue endpoints require workspace context and isolate jobs and metrics per tenant", func(t *testing.T) {
		repo := &tenantScopedQueueRepo{
			jobsByTenant: map[uuid.UUID]map[uuid.UUID]*models.WorkflowJobRecord{
				wsA: {jobA: {ID: jobA.String(), Status: "running", Progress: 50}},
				wsB: {jobB: {ID: jobB.String(), Status: "completed", Progress: 100}},
			},
			metricsByTenant: map[uuid.UUID]*models.WorkflowQueueMetricsRecord{
				wsA: {ActiveJobs: 1, WaitingJobs: 2, Completed24h: 3},
				wsB: {ActiveJobs: 99, WaitingJobs: 88, Completed24h: 77},
			},
		}
		router := controllers.NewWorkflowQueueController(repo).Routes()

		// Missing workspace context -> 401
		for _, target := range []string{"/metrics", "/jobs/" + jobA.String(), "/jobs/" + jobA.String() + "/detail"} {
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
			assert.Equal(t, http.StatusUnauthorized, rec.Code, "expected 401 for %s without context", target)
		}

		// Tenant A querying Tenant B's job -> 404
		for _, target := range []string{"/jobs/" + jobB.String(), "/jobs/" + jobB.String() + "/detail"} {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, target, nil).WithContext(auth.WithWorkspaceContext(context.Background(), wsA))
			router.ServeHTTP(rec, req)
			assert.Equal(t, http.StatusNotFound, rec.Code, "expected 404 for cross-tenant %s", target)
		}

		// Tenant A metrics only include wsA counts
		recMetrics := httptest.NewRecorder()
		reqMetrics := httptest.NewRequest(http.MethodGet, "/metrics", nil).WithContext(auth.WithWorkspaceContext(context.Background(), wsA))
		router.ServeHTTP(recMetrics, reqMetrics)
		assert.Equal(t, http.StatusOK, recMetrics.Code)
		var resp struct {
			Data models.WorkflowQueueMetricsRecord `json:"data"`
		}
		require.NoError(t, json.Unmarshal(recMetrics.Body.Bytes(), &resp))
		assert.Equal(t, 1, resp.Data.ActiveJobs)
		assert.Equal(t, 2, resp.Data.WaitingJobs)
		assert.Equal(t, 3, resp.Data.Completed24h)
	})
}
