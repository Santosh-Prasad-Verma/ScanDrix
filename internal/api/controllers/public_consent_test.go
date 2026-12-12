package controllers_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/api/controllers"
	"github.com/scandrix/backend/internal/database"
)

type stubConsentRecorder struct {
	records []database.PublicConsentRecord
	err     error
}

func (s *stubConsentRecorder) RecordPublicConsent(_ context.Context, rec database.PublicConsentRecord) (uuid.UUID, error) {
	if s.err != nil {
		return uuid.Nil, s.err
	}
	rec.ID = uuid.New()
	s.records = append(s.records, rec)
	return rec.ID, nil
}

func TestPublicConsentEndpoint(t *testing.T) {
	t.Run("returns 503 when consent store is unavailable", func(t *testing.T) {
		ctrl := controllers.NewPublicTryController(nil)
		defer ctrl.Stop()

		req := httptest.NewRequest(http.MethodPost, "/consent", strings.NewReader(`{"source":"scandrix-website/contact","email":"dev@acme.dev","consentPrivacyTerms":true}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		ctrl.Routes().ServeHTTP(rec, req)

		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("expected 503, got %d (%s)", rec.Code, rec.Body.String())
		}
	})

	t.Run("rejects unchecked privacy/terms consent", func(t *testing.T) {
		store := &stubConsentRecorder{}
		ctrl := controllers.NewPublicTryController(nil).WithConsentStore(store)
		defer ctrl.Stop()

		req := httptest.NewRequest(http.MethodPost, "/consent", strings.NewReader(`{"source":"scandrix-website/contact","email":"dev@acme.dev","consentPrivacyTerms":false}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		ctrl.Routes().ServeHTTP(rec, req)

		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 when consentPrivacyTerms is false, got %d (%s)", rec.Code, rec.Body.String())
		}
		if len(store.records) != 0 {
			t.Fatalf("expected 0 records persisted, got %d", len(store.records))
		}
	})

	t.Run("persists hashed identifiers and returns 201", func(t *testing.T) {
		store := &stubConsentRecorder{}
		ctrl := controllers.NewPublicTryController(nil).WithConsentStore(store)
		defer ctrl.Stop()

		req := httptest.NewRequest(http.MethodPost, "/consent", strings.NewReader(`{"source":"scandrix-website/contact","inquiryId":"inq_abc123","email":"Dev@Acme.Dev","consentPrivacyTerms":true,"marketingOptIn":false}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", "ScanDrix-Test/1.0")
		rec := httptest.NewRecorder()
		ctrl.Routes().ServeHTTP(rec, req)

		if rec.Code != http.StatusCreated {
			t.Fatalf("expected 201, got %d (%s)", rec.Code, rec.Body.String())
		}
		if len(store.records) != 1 {
			t.Fatalf("expected 1 persisted consent record, got %d", len(store.records))
		}
		saved := store.records[0]
		if saved.EmailSHA256 != database.HashConsentIdentifier("dev@acme.dev") {
			t.Fatalf("unexpected email hash: %s", saved.EmailSHA256)
		}
		if saved.EmailSHA256 == "Dev@Acme.Dev" {
			t.Fatalf("raw email must never be stored in public_consent_records")
		}
		var resp map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode response failed: %v", err)
		}
		if resp["recorded"] != true || resp["consentNoticeVersion"] != "2026-12" {
			t.Fatalf("unexpected response payload: %+v", resp)
		}
	})

	t.Run("returns 500 when persistence errors", func(t *testing.T) {
		store := &stubConsentRecorder{err: errors.New("db write failed")}
		ctrl := controllers.NewPublicTryController(nil).WithConsentStore(store)
		defer ctrl.Stop()

		req := httptest.NewRequest(http.MethodPost, "/consent", strings.NewReader(`{"source":"scandrix-website/contact","email":"dev@acme.dev","consentPrivacyTerms":true}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		ctrl.Routes().ServeHTTP(rec, req)

		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("expected 500, got %d", rec.Code)
		}
	})
}
