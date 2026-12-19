package middleware

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/database"
)

func TestIdempotencyKeyMiddleware_ReplayAndMismatch_LiveNeon(t *testing.T) {
	dsn := os.Getenv("SCANDRIX_E2E_RUNTIME_DSN")
	if dsn == "" {
		t.Skip("set SCANDRIX_E2E_RUNTIME_DSN to test distributed Idempotency-Key persistence against Neon")
	}
	ctx := context.Background()
	db, err := database.NewClient(ctx, dsn)
	if err != nil {
		t.Fatalf("connect neon: %v", err)
	}
	defer db.Close()

	wsID := uuid.New()
	defer func() {
		_ = db.ExecAsSystem(context.Background(), func(tx pgx.Tx) error {
			_, _ = tx.Exec(context.Background(), `DELETE FROM public.workspaces WHERE id = $1`, wsID)
			return nil
		})
	}()
	if err := db.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO public.workspaces (id, name, slug) VALUES ($1, $2, $2)`, wsID, "idem-"+wsID.String()[:8])
		return err
	}); err != nil {
		t.Fatalf("seed workspace: %v", err)
	}

	calls := 0
	handler := IdempotencyKeyMiddleware(db)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"created":true}`))
	}))

	key := "idem-key-" + uuid.NewString()
	doReq := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/ide/reviews", bytes.NewBufferString(body))
		req.Header.Set(HeaderIdempotencyKey, key)
		req = req.WithContext(auth.WithWorkspaceContext(req.Context(), wsID))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	r1 := doReq(`{"title":"first"}`)
	if r1.Code != http.StatusCreated || calls != 1 {
		t.Fatalf("first call unexpected: code=%d calls=%d", r1.Code, calls)
	}
	r2 := doReq(`{"title":"first"}`)
	if r2.Code != http.StatusCreated || calls != 1 || r2.Header().Get(HeaderIdempotentHit) != "true" {
		t.Fatalf("expected idempotent replay without re-executing handler: code=%d calls=%d hdr=%q", r2.Code, calls, r2.Header().Get(HeaderIdempotentHit))
	}
	r3 := doReq(`{"title":"different"}`)
	if r3.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 on payload mismatch, got %d", r3.Code)
	}

	// Verify conflicting in_progress returns 409 Conflict instead of running concurrently
	inflightStarted := make(chan struct{})
	releaseInflight := make(chan struct{})
	slowHandler := IdempotencyKeyMiddleware(db)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(inflightStarted)
		<-releaseInflight
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"done":true}`))
	}))
	inFlightKey := "idem-inflight-" + uuid.NewString()
	done1 := make(chan int, 1)
	go func() {
		req := httptest.NewRequest(http.MethodPost, "/v1/ide/reviews", bytes.NewBufferString(`{"x":1}`))
		req.Header.Set(HeaderIdempotencyKey, inFlightKey)
		req = req.WithContext(auth.WithWorkspaceContext(req.Context(), wsID))
		rec := httptest.NewRecorder()
		slowHandler.ServeHTTP(rec, req)
		done1 <- rec.Code
	}()
	<-inflightStarted
	reqDup := httptest.NewRequest(http.MethodPost, "/v1/ide/reviews", bytes.NewBufferString(`{"x":1}`))
	reqDup.Header.Set(HeaderIdempotencyKey, inFlightKey)
	reqDup = reqDup.WithContext(auth.WithWorkspaceContext(reqDup.Context(), wsID))
	recDup := httptest.NewRecorder()
	slowHandler.ServeHTTP(recDup, reqDup)
	close(releaseInflight)
	if recDup.Code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict for concurrent in-flight Idempotency-Key, got %d", recDup.Code)
	}
	if code := <-done1; code != http.StatusOK {
		t.Fatalf("expected first request 200 OK, got %d", code)
	}
}
