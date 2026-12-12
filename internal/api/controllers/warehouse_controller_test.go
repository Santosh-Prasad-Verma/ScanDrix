package controllers

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/analytics/warehouse"
	"github.com/scandrix/backend/internal/auth"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubCtrlWarehouseStore struct {
	mu      sync.RWMutex
	configs map[uuid.UUID]*warehouse.WarehouseConfig
	runs    map[uuid.UUID][]warehouse.IngestionRun
	batches map[uuid.UUID]*warehouse.WarehouseBatch
}

func newStubCtrlWarehouseStore() *stubCtrlWarehouseStore {
	return &stubCtrlWarehouseStore{
		configs: make(map[uuid.UUID]*warehouse.WarehouseConfig),
		runs:    make(map[uuid.UUID][]warehouse.IngestionRun),
		batches: make(map[uuid.UUID]*warehouse.WarehouseBatch),
	}
}

func (s *stubCtrlWarehouseStore) GetWarehouseConfig(_ context.Context, wsID uuid.UUID) (*warehouse.WarehouseConfig, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	cfg, ok := s.configs[wsID]
	if !ok {
		return nil, nil
	}
	clone := *cfg
	if clone.SnowflakePassword != "" {
		clone.SnowflakePassword = warehouse.WarehouseSecretMask
	}
	return &clone, nil
}

func (s *stubCtrlWarehouseStore) GetDecryptedWarehouseConfig(_ context.Context, wsID uuid.UUID) (*warehouse.WarehouseConfig, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	cfg, ok := s.configs[wsID]
	if !ok {
		return nil, nil
	}
	clone := *cfg
	return &clone, nil
}

func (s *stubCtrlWarehouseStore) UpsertWarehouseConfig(_ context.Context, cfg *warehouse.WarehouseConfig) (*warehouse.WarehouseConfig, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	stored := *cfg
	stored.CreatedAt = now
	stored.UpdatedAt = now
	s.configs[cfg.WorkspaceID] = &stored
	clone := stored
	if clone.SnowflakePassword != "" {
		clone.SnowflakePassword = warehouse.WarehouseSecretMask
	}
	return &clone, nil
}

func (s *stubCtrlWarehouseStore) UpdateWarehouseSyncWatermarks(_ context.Context, wsID uuid.UUID, syncedAt time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cfg, ok := s.configs[wsID]; ok {
		cfg.LastSyncAt = &syncedAt
		cfg.LastWatermark = &syncedAt
	}
	return nil
}

func (s *stubCtrlWarehouseStore) RecordWarehouseIngestionRun(_ context.Context, run warehouse.IngestionRun) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.runs[run.WorkspaceID] = append([]warehouse.IngestionRun{run}, s.runs[run.WorkspaceID]...)
	return nil
}

func (s *stubCtrlWarehouseStore) ListWarehouseIngestionRuns(_ context.Context, wsID uuid.UUID, limit int) ([]warehouse.IngestionRun, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.runs[wsID], nil
}

func (s *stubCtrlWarehouseStore) ExtractWarehouseBatch(_ context.Context, wsID uuid.UUID) (*warehouse.WarehouseBatch, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if b, ok := s.batches[wsID]; ok {
		return b, nil
	}
	return &warehouse.WarehouseBatch{WorkspaceID: wsID}, nil
}

type warehouseRoundTripFunc func(*http.Request) (*http.Response, error)

func (f warehouseRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func setupWarehouseRouter() (*WarehouseController, *chi.Mux, *stubCtrlWarehouseStore) {
	store := newStubCtrlWarehouseStore()
	ctrl := NewWarehouseControllerWithStore(store)
	ctrl.RegisterDriver(warehouse.NewSnowflakeDriver(&http.Client{
		Transport: warehouseRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(`{"data":[["8.0"]]}`)),
				Header:     make(http.Header),
			}, nil
		}),
	}))
	r := chi.NewRouter()
	r.Route("/api/v1/analytics/warehouse", ctrl.RegisterRoutes)
	return ctrl, r, store
}

func TestWarehouseController_CRUD_And_Sync(t *testing.T) {
	ctrl, r, store := setupWarehouseRouter()
	wsID := uuid.New()
	store.batches[wsID] = &warehouse.WarehouseBatch{
		WorkspaceID: wsID,
		PRs: []warehouse.PRRecord{{
			ID:          "pr-1",
			WorkspaceID: wsID.String(),
			RepoID:      "repo-1",
			PRNumber:    12,
			Title:       "feat: audit compliance export",
			Author:      "dev@scandrix.dev",
			State:       "COMPLETED",
			CreatedAt:   time.Now().UTC(),
		}},
		GeneratedAt: time.Now().UTC(),
	}

	authedReq := func(method, target string, body *bytes.Buffer) *http.Request {
		var req *http.Request
		if body != nil {
			req = httptest.NewRequest(method, target, body)
		} else {
			req = httptest.NewRequest(method, target, nil)
		}
		return req.WithContext(auth.WithWorkspaceContext(req.Context(), wsID))
	}

	// 1. GET /config
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, authedReq(http.MethodGet, "/api/v1/analytics/warehouse/"+wsID.String()+"/config", nil))

	assert.Equal(t, http.StatusOK, rec.Code)
	var config warehouse.WarehouseConfig
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &config))
	assert.Equal(t, wsID, config.WorkspaceID)

	// 2. PUT /config
	updatePayload := warehouse.WarehouseConfig{
		Type:               warehouse.WarehouseTypeSnowflake,
		Enabled:            true,
		AutoSync:           true,
		SnowflakeAccount:   "acme-prod.snowflakecomputing.com",
		SnowflakeWarehouse: "INGEST_WH",
		SnowflakeDatabase:  "CORP_DW",
		SnowflakeSchema:    "PUBLIC",
		SnowflakeUsername:  "INGEST_USER",
		SnowflakePassword:  "Secret123$",
	}
	bodyBytes, _ := json.Marshal(updatePayload)
	putReq := authedReq(http.MethodPut, "/api/v1/analytics/warehouse/"+wsID.String()+"/config", bytes.NewBuffer(bodyBytes))
	putReq.Header.Set("Content-Type", "application/json")
	putRec := httptest.NewRecorder()
	r.ServeHTTP(putRec, putReq)

	assert.Equal(t, http.StatusOK, putRec.Code)
	var saved warehouse.WarehouseConfig
	require.NoError(t, json.Unmarshal(putRec.Body.Bytes(), &saved))
	assert.True(t, saved.Enabled)
	assert.Equal(t, warehouse.WarehouseSecretMask, saved.SnowflakePassword)

	// 3. POST /test
	testReq := authedReq(http.MethodPost, "/api/v1/analytics/warehouse/"+wsID.String()+"/test", bytes.NewBuffer(bodyBytes))
	testReq.Header.Set("Content-Type", "application/json")
	testRec := httptest.NewRecorder()
	r.ServeHTTP(testRec, testReq)

	assert.Equal(t, http.StatusOK, testRec.Code)
	var testResult warehouse.ConnectionTestResult
	require.NoError(t, json.Unmarshal(testRec.Body.Bytes(), &testResult))
	assert.True(t, testResult.Success)

	// 3b. POST /test must fail closed (422) on upstream non-200 response
	ctrl.RegisterDriver(warehouse.NewSnowflakeDriver(&http.Client{
		Transport: warehouseRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusUnauthorized,
				Body:       io.NopCloser(strings.NewReader(`{"message":"invalid token"}`)),
				Header:     make(http.Header),
			}, nil
		}),
	}))
	failRec := httptest.NewRecorder()
	failReq := authedReq(http.MethodPost, "/api/v1/analytics/warehouse/"+wsID.String()+"/test", bytes.NewBuffer(bodyBytes))
	failReq.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(failRec, failReq)
	assert.Equal(t, http.StatusUnprocessableEntity, failRec.Code)
	var failResult warehouse.ConnectionTestResult
	require.NoError(t, json.Unmarshal(failRec.Body.Bytes(), &failResult))
	assert.False(t, failResult.Success)

	// 4. POST /sync?dry_run=true
	syncRec := httptest.NewRecorder()
	r.ServeHTTP(syncRec, authedReq(http.MethodPost, "/api/v1/analytics/warehouse/"+wsID.String()+"/sync?dry_run=true", nil))

	assert.Equal(t, http.StatusOK, syncRec.Code)
	var run warehouse.IngestionRun
	require.NoError(t, json.Unmarshal(syncRec.Body.Bytes(), &run))
	assert.Equal(t, "SUCCESS", run.Status)
	assert.True(t, run.DryRun)
	assert.Equal(t, 1, run.TotalRecords)

	// 5. GET /history
	histRec := httptest.NewRecorder()
	r.ServeHTTP(histRec, authedReq(http.MethodGet, "/api/v1/analytics/warehouse/"+wsID.String()+"/history", nil))

	assert.Equal(t, http.StatusOK, histRec.Code)
	var runs []warehouse.IngestionRun
	require.NoError(t, json.Unmarshal(histRec.Body.Bytes(), &runs))
	assert.Len(t, runs, 1)

	// 6. GET /schema-ddl?type=snowflake
	ddlRec := httptest.NewRecorder()
	r.ServeHTTP(ddlRec, authedReq(http.MethodGet, "/api/v1/analytics/warehouse/"+wsID.String()+"/schema-ddl?type=snowflake", nil))

	assert.Equal(t, http.StatusOK, ddlRec.Code)
	assert.Contains(t, ddlRec.Body.String(), "CREATE TABLE IF NOT EXISTS SCANDRIX_PRS")
}
