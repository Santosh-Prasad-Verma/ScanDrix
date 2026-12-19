package controllers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	chimw "github.com/go-chi/chi/v5/middleware"
)

func TestWriteJSONErrorWithCodeIncludesRequestIDWithoutLeakingErr(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/api/v1/test", nil)
	req = req.WithContext(context.WithValue(req.Context(), chimw.RequestIDKey, "req-xyz-123"))
	rec := httptest.NewRecorder()

	writeJSONErrorWithCode(rec, req, http.StatusConflict, "NO_PAYMENT_METHOD", "Save a card first", errors.New("pq: internal constraint violation"))

	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409, got %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("expected application/json, got %q", ct)
	}
	var body APIError
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode APIError: %v", err)
	}
	if body.Error != "Save a card first" || body.Code != "NO_PAYMENT_METHOD" || body.RequestID != "req-xyz-123" {
		t.Fatalf("unexpected APIError payload: %+v", body)
	}
}

func TestParsePaginationAndEnvelope(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/items?page=3&limit=999", nil)
	p := ParsePagination(req, PaginationOptions{DefaultLimit: 20, MaxLimit: 100})
	if p.Page != 3 || p.Limit != 100 || p.Offset != 200 {
		t.Fatalf("unexpected pagination params: %+v", p)
	}

	reqOffset := httptest.NewRequest(http.MethodGet, "/items?limit=500&offset=40", nil)
	pOff := ParsePagination(reqOffset, PaginationOptions{DefaultLimit: 50, MaxLimit: 200})
	if pOff.Limit != 200 || pOff.Offset != 40 || pOff.Page != 1 {
		t.Fatalf("unexpected offset pagination params: %+v", pOff)
	}

	env := BuildPaginatedEnvelope([]string{"a", "b"}, 205, p.Page, p.Limit)
	if env.Total != 205 || env.TotalPages != 3 || len(env.Data) != 2 {
		t.Fatalf("unexpected envelope: %+v", env)
	}

	emptyEnv := BuildPaginatedEnvelope[string](nil, 0, 0, 0)
	if emptyEnv.Data == nil || emptyEnv.Page != 1 || emptyEnv.TotalPages != 0 {
		t.Fatalf("unexpected empty envelope: %+v", emptyEnv)
	}
}
