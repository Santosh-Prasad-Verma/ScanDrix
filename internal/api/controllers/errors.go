package controllers

import (
	"encoding/json"
	"log/slog"
	"net/http"
)

// writeJSONError logs internal error context server-side and returns an encoded
// JSON error response with a safe public message.
func writeJSONError(w http.ResponseWriter, r *http.Request, status int, publicMsg string, err error) {
	if err != nil {
		var method, path string
		if r != nil {
			method = r.Method
			if r.URL != nil {
				path = r.URL.Path
			}
		}
		slog.Error("controller request failed",
			"status", status,
			"method", method,
			"path", path,
			"public_message", publicMsg,
			"error", err,
		)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": publicMsg})
}
