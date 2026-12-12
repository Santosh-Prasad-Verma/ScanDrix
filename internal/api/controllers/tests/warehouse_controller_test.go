package controllers_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/analytics/warehouse"
	"github.com/scandrix/backend/internal/api/controllers"
	"github.com/scandrix/backend/internal/auth"
)

type spyWarehouseStore struct {
	queriedWsIDs []uuid.UUID
	configs      map[uuid.UUID]*warehouse.WarehouseConfig
}

func (s *spyWarehouseStore) GetWarehouseConfig(_ context.Context, wsID uuid.UUID) (*warehouse.WarehouseConfig, error) {
	s.queriedWsIDs = append(s.queriedWsIDs, wsID)
	return s.configs[wsID], nil
}
func (s *spyWarehouseStore) GetDecryptedWarehouseConfig(_ context.Context, wsID uuid.UUID) (*warehouse.WarehouseConfig, error) {
	s.queriedWsIDs = append(s.queriedWsIDs, wsID)
	return s.configs[wsID], nil
}
func (s *spyWarehouseStore) UpsertWarehouseConfig(_ context.Context, cfg *warehouse.WarehouseConfig) (*warehouse.WarehouseConfig, error) {
	s.queriedWsIDs = append(s.queriedWsIDs, cfg.WorkspaceID)
	return cfg, nil
}
func (s *spyWarehouseStore) UpdateWarehouseSyncWatermarks(_ context.Context, _ uuid.UUID, _ time.Time) error {
	return nil
}
func (s *spyWarehouseStore) RecordWarehouseIngestionRun(_ context.Context, _ warehouse.IngestionRun) error {
	return nil
}
func (s *spyWarehouseStore) ListWarehouseIngestionRuns(_ context.Context, _ uuid.UUID, _ int) ([]warehouse.IngestionRun, error) {
	return []warehouse.IngestionRun{}, nil
}
func (s *spyWarehouseStore) ExtractWarehouseBatch(_ context.Context, wsID uuid.UUID) (*warehouse.WarehouseBatch, error) {
	return &warehouse.WarehouseBatch{WorkspaceID: wsID}, nil
}

func TestWarehouseControllerTenantIsolationAndFailClosed(t *testing.T) {
	ctrl := controllers.NewWarehouseController(nil)
	r := chi.NewRouter()
	ctrl.RegisterRoutes(r)

	wsA := uuid.New()
	wsB := uuid.New()

	t.Run("rejects unauthenticated request instead of falling back to hardcoded workspace", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/config", nil)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401 Unauthorized, got %d (body %q)", rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "00000000-0000-0000-0000-000000000001") {
			t.Fatalf("response must never return hardcoded fallback workspace UUID")
		}
	})

	t.Run("rejects cross-tenant path workspaceId IDOR with 403", func(t *testing.T) {
		for _, tc := range []struct {
			method string
			path   string
			body   string
		}{
			{http.MethodGet, "/" + wsB.String() + "/config", ""},
			{http.MethodPut, "/" + wsB.String() + "/config", `{"type":"snowflake","enabled":true}`},
			{http.MethodPost, "/" + wsB.String() + "/test", `{"type":"snowflake"}`},
			{http.MethodPost, "/" + wsB.String() + "/sync?dry_run=true", ""},
			{http.MethodGet, "/" + wsB.String() + "/history", ""},
			{http.MethodGet, "/" + wsB.String() + "/schema-ddl", ""},
			{http.MethodGet, "/" + wsB.String() + "/preview-payload", ""},
		} {
			req := httptest.NewRequest(tc.method, tc.path, bytes.NewBufferString(tc.body))
			req = req.WithContext(auth.WithWorkspaceContext(req.Context(), wsA))
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden {
				t.Errorf("%s %s: expected 403 Forbidden, got %d (body %q)", tc.method, tc.path, rec.Code, rec.Body.String())
			}
		}
	})

	t.Run("rejects cross-tenant query workspace_id IDOR with 403", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/config?workspace_id="+wsB.String(), nil)
		req = req.WithContext(auth.WithWorkspaceContext(req.Context(), wsA))
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403 Forbidden on ?workspace_id mismatch, got %d (body %q)", rec.Code, rec.Body.String())
		}
	})

	t.Run("rejects malformed path or query workspace ID with 400", func(t *testing.T) {
		for _, target := range []string{"/not-a-uuid/config", "/config?workspace_id=not-a-uuid"} {
			req := httptest.NewRequest(http.MethodGet, target, nil)
			req = req.WithContext(auth.WithWorkspaceContext(req.Context(), wsA))
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest {
				t.Errorf("%s: expected 400 Bad Request, got %d", target, rec.Code)
			}
		}
	})

	t.Run("fails closed with 503 when persistence store unavailable", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/config", nil)
		req = req.WithContext(auth.WithWorkspaceContext(req.Context(), wsA))
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("expected 503 Service Unavailable, got %d (body %q)", rec.Code, rec.Body.String())
		}
	})

	t.Run("ignores caller-supplied body workspace_id during HandleTestConnection", func(t *testing.T) {
		spy := &spyWarehouseStore{
			configs: map[uuid.UUID]*warehouse.WarehouseConfig{
				wsA: {
					WorkspaceID:       wsA,
					Type:              warehouse.WarehouseTypeSnowflake,
					SnowflakeAccount:  "acme-a.snowflakecomputing.com",
					SnowflakeUsername: "user-a",
					SnowflakePassword: "secret-a",
				},
				wsB: {
					WorkspaceID:       wsB,
					Type:              warehouse.WarehouseTypeSnowflake,
					SnowflakeAccount:  "acme-b.snowflakecomputing.com",
					SnowflakeUsername: "user-b",
					SnowflakePassword: "secret-b",
				},
			},
		}
		spyCtrl := controllers.NewWarehouseControllerWithStore(spy)
		spyRouter := chi.NewRouter()
		spyCtrl.RegisterRoutes(spyRouter)

		payload, _ := json.Marshal(warehouse.WarehouseConfig{
			WorkspaceID:        wsB,
			Type:               warehouse.WarehouseTypeSnowflake,
			SnowflakeAccount:   "acme-a.snowflakecomputing.com",
			SnowflakeWarehouse: "COMPUTE_WH",
			SnowflakeDatabase:  "SCANDRIX_DW",
			SnowflakeUsername:  "user-a",
			SnowflakePassword:  warehouse.WarehouseSecretMask,
		})
		req := httptest.NewRequest(http.MethodPost, "/test", bytes.NewReader(payload))
		req = req.WithContext(auth.WithWorkspaceContext(req.Context(), wsA))
		rec := httptest.NewRecorder()
		spyRouter.ServeHTTP(rec, req)

		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("expected 422 Unprocessable Entity (fail-closed Snowflake check), got %d (body %q)", rec.Code, rec.Body.String())
		}
		var res warehouse.ConnectionTestResult
		if err := json.NewDecoder(rec.Body).Decode(&res); err != nil {
			t.Fatalf("failed decoding response: %v", err)
		}
		if res.Success {
			t.Fatalf("expected fail-closed Success=false against unreachable endpoint")
		}
		for _, queried := range spy.queriedWsIDs {
			if queried != wsA {
				t.Fatalf("store was queried for non-authenticated workspace %s (expected only %s)", queried, wsA)
			}
		}
	})
}
