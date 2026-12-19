package middleware

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/database"
)

const (
	HeaderIdempotencyKey  = "Idempotency-Key"
	HeaderIdempotentHit   = "X-Idempotent-Replayed"
	maxIdempotentBodySize = 1 << 20 // 1 MiB response capture cap
)

// IdempotencyKeyMiddleware enforces distributed Postgres-backed `Idempotency-Key` semantics
// across mutating `/v1` POST/PUT/PATCH routes under strict tenant FORCE RLS.
func IdempotencyKeyMiddleware(db *database.Client) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if db == nil || db.Pool == nil {
				next.ServeHTTP(w, r)
				return
			}
			if r.Method != http.MethodPost && r.Method != http.MethodPut && r.Method != http.MethodPatch {
				next.ServeHTTP(w, r)
				return
			}
			key := strings.TrimSpace(r.Header.Get(HeaderIdempotencyKey))
			if key == "" {
				next.ServeHTTP(w, r)
				return
			}
			if len(key) > 256 {
				http.Error(w, `{"error":"Idempotency-Key exceeds 256 characters"}`, http.StatusBadRequest)
				return
			}

			wsID, wsErr := auth.WorkspaceFromContext(r.Context())
			if wsErr != nil || wsID == uuid.Nil {
				next.ServeHTTP(w, r)
				return
			}

			// Canonical path includes query parameters so differing query params don't collide cleanly.
			canonicalPath := r.URL.Path
			if r.URL.RawQuery != "" {
				canonicalPath += "?" + r.URL.RawQuery
			}

			// Hash bounded request body (4 MiB max) so reusing the same key with a different payload returns 422.
			var bodyBytes []byte
			if r.Body != nil {
				var err error
				bodyBytes, err = io.ReadAll(io.LimitReader(r.Body, (4<<20)+1))
				if err != nil {
					http.Error(w, `{"error":"failed reading request body"}`, http.StatusBadRequest)
					return
				}
				if len(bodyBytes) > 4<<20 {
					http.Error(w, `{"error":"request body exceeds 4 MiB idempotency limit"}`, http.StatusRequestEntityTooLarge)
					return
				}
				_ = r.Body.Close()
				r.Body = io.NopCloser(bytes.NewReader(bodyBytes))
			}
			reqHashSum := sha256.Sum256(append([]byte(r.Method+"|"+canonicalPath+"|"), bodyBytes...))
			reqHash := hex.EncodeToString(reqHashSum[:])

			// Atomic claim via INSERT ... ON CONFLICT DO NOTHING prevents concurrent double execution.
			var claimed bool
			var storedHash, storedStatusText, storedCT string
			var storedStatus int
			var storedBody []byte
			var found bool

			qErr := db.ExecWithTenant(r.Context(), wsID, func(tx pgx.Tx) error {
				tag, insErr := tx.Exec(r.Context(), `
					INSERT INTO public.api_idempotency_keys (
						workspace_id, idempotency_key, request_method, request_path, request_hash, response_status, response_body, status, content_type, expires_at
					) VALUES ($1,$2,$3,$4,$5,0,''::bytea,'in_progress','application/json',$6)
					ON CONFLICT (workspace_id, idempotency_key, request_method, request_path) DO NOTHING
				`, wsID, key, r.Method, canonicalPath, reqHash, time.Now().UTC().Add(24*time.Hour))
				if insErr != nil {
					return insErr
				}
				if tag.RowsAffected() == 1 {
					claimed = true
					return nil
				}
				err := tx.QueryRow(r.Context(), `
					SELECT request_hash, response_status, response_body, status, content_type
					FROM public.api_idempotency_keys
					WHERE workspace_id = $1 AND idempotency_key = $2 AND request_method = $3 AND request_path = $4 AND expires_at > now()
				`, wsID, key, r.Method, canonicalPath).Scan(&storedHash, &storedStatus, &storedBody, &storedStatusText, &storedCT)
				if errors.Is(err, pgx.ErrNoRows) {
					// Expired entry existed; atomically reset it to in_progress
					_, uErr := tx.Exec(r.Context(), `
						UPDATE public.api_idempotency_keys
						SET request_hash = $5, response_status = 0, response_body = ''::bytea, status = 'in_progress', expires_at = $6
						WHERE workspace_id = $1 AND idempotency_key = $2 AND request_method = $3 AND request_path = $4
					`, wsID, key, r.Method, canonicalPath, reqHash, time.Now().UTC().Add(24*time.Hour))
					claimed = uErr == nil
					return uErr
				}
				if err != nil {
					return err
				}
				found = true
				return nil
			})
			if qErr == nil && found && !claimed {
				if storedStatusText == "in_progress" {
					http.Error(w, `{"error":"Idempotency-Key request is already in progress"}`, http.StatusConflict)
					return
				}
				if storedHash != reqHash {
					http.Error(w, `{"error":"Idempotency-Key reused with different request payload"}`, http.StatusUnprocessableEntity)
					return
				}
				if storedCT == "" {
					storedCT = "application/json"
				}
				w.Header().Set("Content-Type", storedCT)
				w.Header().Set(HeaderIdempotentHit, "true")
				w.WriteHeader(storedStatus)
				_, _ = w.Write(storedBody)
				return
			}

			rec := &responseCaptureWriter{ResponseWriter: w, status: http.StatusOK}
			completed := false
			defer func() {
				if !completed && claimed {
					_ = db.ExecWithTenant(r.Context(), wsID, func(tx pgx.Tx) error {
						_, _ = tx.Exec(r.Context(), `
							DELETE FROM public.api_idempotency_keys
							WHERE workspace_id = $1 AND idempotency_key = $2 AND request_method = $3 AND request_path = $4 AND status = 'in_progress'
						`, wsID, key, r.Method, canonicalPath)
						return nil
					})
				}
			}()

			next.ServeHTTP(rec, r)

			if rec.status >= 200 && rec.status < 500 && rec.buf.Len() <= maxIdempotentBodySize {
				ct := rec.Header().Get("Content-Type")
				if ct == "" {
					ct = "application/json"
				}
				_ = db.ExecWithTenant(r.Context(), wsID, func(tx pgx.Tx) error {
					_, err := tx.Exec(r.Context(), `
						UPDATE public.api_idempotency_keys
						SET response_status = $5, response_body = $6, status = 'completed', content_type = $7, expires_at = $8
						WHERE workspace_id = $1 AND idempotency_key = $2 AND request_method = $3 AND request_path = $4
					`, wsID, key, r.Method, canonicalPath, rec.status, rec.buf.Bytes(), ct, time.Now().UTC().Add(24*time.Hour))
					return err
				})
				completed = true
			}
		})
	}
}

type responseCaptureWriter struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
	buf         bytes.Buffer
}

func (w *responseCaptureWriter) WriteHeader(code int) {
	if !w.wroteHeader {
		w.status = code
		w.wroteHeader = true
		w.ResponseWriter.WriteHeader(code)
	}
}

func (w *responseCaptureWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.wroteHeader = true
	}
	if w.buf.Len()+len(p) <= maxIdempotentBodySize {
		_, _ = w.buf.Write(p)
	}
	return w.ResponseWriter.Write(p)
}
