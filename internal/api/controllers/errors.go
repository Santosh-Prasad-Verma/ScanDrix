package controllers

import (
	"encoding/json"
	"log/slog"
	"net/http"

	chimw "github.com/go-chi/chi/v5/middleware"
)

// APIError is the standardized JSON error envelope emitted by REST controllers (ARCH-004).
type APIError struct {
	Error     string `json:"error"`
	Code      string `json:"code,omitempty"`
	RequestID string `json:"request_id,omitempty"`
}

// writeJSONError logs internal error context server-side and returns an encoded
// JSON error response with a safe public message and request correlation ID.
func writeJSONError(w http.ResponseWriter, r *http.Request, status int, publicMsg string, err error) {
	writeJSONErrorWithCode(w, r, status, "", publicMsg, err)
}

// writeJSONErrorWithCode writes a standardized APIError envelope with an optional machine error code.
func writeJSONErrorWithCode(w http.ResponseWriter, r *http.Request, status int, code, publicMsg string, err error) {
	var method, path, reqID string
	if r != nil {
		method = r.Method
		if r.URL != nil {
			path = r.URL.Path
		}
		reqID = chimw.GetReqID(r.Context())
	}
	if err != nil {
		slog.Error("controller request failed",
			"status", status,
			"code", code,
			"method", method,
			"path", path,
			"request_id", reqID,
			"public_message", publicMsg,
			"error", err,
		)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(APIError{
		Error:     publicMsg,
		Code:      code,
		RequestID: reqID,
	})
}
