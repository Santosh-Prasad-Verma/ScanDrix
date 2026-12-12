package controllers_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/api/controllers"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/finetuning"
)

type stubFineTuningStore struct {
	gotWorkspaceID uuid.UUID
	gotLimit       int
	samples        []finetuning.ReviewSuggestionTrainingSample
	err            error
}

func (s *stubFineTuningStore) GetFineTuningSamples(_ context.Context, workspaceID uuid.UUID, limit int) ([]finetuning.ReviewSuggestionTrainingSample, error) {
	s.gotWorkspaceID = workspaceID
	s.gotLimit = limit
	if s.err != nil {
		return nil, s.err
	}
	return s.samples, nil
}

func TestFineTuningControllerTenantIsolationAndValidation(t *testing.T) {
	ctrl := controllers.NewFineTuningController(nil)
	r := chi.NewRouter()
	ctrl.RegisterRoutes(r)

	wsA := uuid.New()
	wsB := uuid.New()

	t.Run("rejects unauthenticated request missing workspace context", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/export", nil)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401 Unauthorized, got %d (body %q)", rec.Code, rec.Body.String())
		}
	})

	t.Run("rejects path override when unauthenticated", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/"+wsB.String()+"/export", nil)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401 Unauthorized, got %d (body %q)", rec.Code, rec.Body.String())
		}
	})

	t.Run("rejects cross-tenant workspaceId path IDOR with 403", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/"+wsB.String()+"/export", nil)
		req = req.WithContext(auth.WithWorkspaceContext(req.Context(), wsA))
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403 Forbidden on cross-tenant workspaceId, got %d (body %q)", rec.Code, rec.Body.String())
		}
	})

	t.Run("rejects malformed path workspaceId with 400", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/not-a-uuid/export", nil)
		req = req.WithContext(auth.WithWorkspaceContext(req.Context(), wsA))
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 Bad Request, got %d (body %q)", rec.Code, rec.Body.String())
		}
	})

	t.Run("fails closed with 503 when repository unavailable for same-tenant request", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/"+wsA.String()+"/export", nil)
		req = req.WithContext(auth.WithWorkspaceContext(req.Context(), wsA))
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("expected 503 Service Unavailable, got %d (body %q)", rec.Code, rec.Body.String())
		}
	})

	t.Run("exports only authenticated tenant and caps limit at 5000", func(t *testing.T) {
		store := &stubFineTuningStore{
			samples: []finetuning.ReviewSuggestionTrainingSample{
				{
					ID:                 uuid.New(),
					WorkspaceID:        wsA,
					SystemPrompt:       "You are ScanDrix",
					InputCodeDiff:      "+ token := os.Getenv(\"API_KEY\")",
					ExpectedSuggestion: "Validate non-empty env secret at startup",
					Status:             finetuning.FeedbackAccepted,
					CapturedAt:         time.Now(),
				},
			},
		}
		storeCtrl := controllers.NewFineTuningControllerWithStore(store)
		storeRouter := chi.NewRouter()
		storeCtrl.RegisterRoutes(storeRouter)

		req := httptest.NewRequest(http.MethodGet, "/export?limit=999999", nil)
		req = req.WithContext(auth.WithWorkspaceContext(req.Context(), wsA))
		rec := httptest.NewRecorder()
		storeRouter.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200 OK, got %d (body %q)", rec.Code, rec.Body.String())
		}
		if store.gotWorkspaceID != wsA {
			t.Fatalf("expected workspace %s queried, got %s", wsA, store.gotWorkspaceID)
		}
		if store.gotLimit != 5000 {
			t.Fatalf("expected capped limit 5000, got %d", store.gotLimit)
		}
		if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("expected X-Content-Type-Options nosniff, got %q", rec.Header().Get("X-Content-Type-Options"))
		}
		if !strings.Contains(rec.Body.String(), "Validate non-empty env secret") {
			t.Errorf("expected exported JSONL body, got %q", rec.Body.String())
		}
	})

	t.Run("returns 500 without setting download headers on export failure", func(t *testing.T) {
		store := &stubFineTuningStore{err: errors.New("pq: simulated internal failure")}
		storeCtrl := controllers.NewFineTuningControllerWithStore(store)
		storeRouter := chi.NewRouter()
		storeCtrl.RegisterRoutes(storeRouter)

		req := httptest.NewRequest(http.MethodGet, "/export", nil)
		req = req.WithContext(auth.WithWorkspaceContext(req.Context(), wsA))
		rec := httptest.NewRecorder()
		storeRouter.ServeHTTP(rec, req)

		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("expected 500 Internal Server Error, got %d", rec.Code)
		}
		if rec.Header().Get("Content-Disposition") != "" {
			t.Errorf("expected no Content-Disposition header on error, got %q", rec.Header().Get("Content-Disposition"))
		}
		if strings.Contains(rec.Body.String(), "pq: simulated internal failure") {
			t.Errorf("response leaked internal error detail: %q", rec.Body.String())
		}
	})
}
