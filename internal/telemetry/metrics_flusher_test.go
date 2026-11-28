package telemetry

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestResponseWriterDelegatorSupportsFlusherAndUnwrap(t *testing.T) {
	rec := httptest.NewRecorder()
	d := &responseWriterDelegator{ResponseWriter: rec, statusCode: http.StatusOK}

	flusher, ok := any(d).(http.Flusher)
	if !ok {
		t.Fatal("responseWriterDelegator must implement http.Flusher for SSE streaming")
	}
	flusher.Flush()
	if !rec.Flushed {
		t.Fatal("expected underlying ResponseWriter to be flushed")
	}
	if d.Unwrap() != rec {
		t.Fatal("expected Unwrap() to return wrapped ResponseWriter")
	}
}
