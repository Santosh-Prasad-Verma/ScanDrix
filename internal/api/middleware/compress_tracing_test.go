package middleware

import (
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/scandrix/backend/internal/core/observability"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCompressMiddleware_CompressesLargeJSONAndSkipsSmallAndSSE(t *testing.T) {
	handler := Compress(5)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/large":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(strings.Repeat(`{"ok":true},`, 80)))
		case "/small":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/api/v1/stream":
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, ok := w.(http.Flusher)
			assert.True(t, ok, "Compress wrapper must preserve http.Flusher")
			_, _ = w.Write([]byte("data: " + strings.Repeat("event-", 120) + "\n\n"))
			if ok {
				flusher.Flush()
			}
		}
	}))

	// 1. Large compressible JSON payload receives gzip Content-Encoding and valid gzip stream.
	req := httptest.NewRequest(http.MethodGet, "/large", nil)
	req.Header.Set("Accept-Encoding", "gzip, deflate")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "gzip", rec.Header().Get("Content-Encoding"))
	assert.Contains(t, rec.Header().Values("Vary"), "Accept-Encoding")
	gz, err := gzip.NewReader(rec.Body)
	require.NoError(t, err)
	raw, err := io.ReadAll(gz)
	require.NoError(t, err)
	require.NoError(t, gz.Close())
	assert.Equal(t, strings.Repeat(`{"ok":true},`, 80), string(raw))

	// 2. Small payloads (< 512B) bypass gzip overhead.
	reqSmall := httptest.NewRequest(http.MethodGet, "/small", nil)
	reqSmall.Header.Set("Accept-Encoding", "gzip")
	recSmall := httptest.NewRecorder()
	handler.ServeHTTP(recSmall, reqSmall)
	require.Equal(t, http.StatusOK, recSmall.Code)
	assert.Empty(t, recSmall.Header().Get("Content-Encoding"))
	assert.Equal(t, `{"ok":true}`, recSmall.Body.String())

	// 3. SSE endpoints never gzip and preserve http.Flusher.
	reqSSE := httptest.NewRequest(http.MethodGet, "/api/v1/stream", nil)
	reqSSE.Header.Set("Accept-Encoding", "gzip")
	reqSSE.Header.Set("Accept", "text/event-stream")
	recSSE := httptest.NewRecorder()
	handler.ServeHTTP(recSSE, reqSSE)
	require.Equal(t, http.StatusOK, recSSE.Code)
	assert.Empty(t, recSSE.Header().Get("Content-Encoding"))
	assert.True(t, recSSE.Flushed)
	assert.Contains(t, recSSE.Body.String(), "data: event-")
}

func TestTracingMiddleware_PropagatesW3CTraceContextAndSetsHeaders(t *testing.T) {
	tracer := observability.NewTracer("test-service")
	parentTraceID := "4bf92f3577b34da6a3ce929d0e0e4736"
	parentSpanID := "00f067aa0ba902b7"

	handler := Tracing(tracer)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		span := observability.SpanFromContext(r.Context())
		assert.True(t, span.SpanContext().IsValid())
		assert.Equal(t, parentTraceID, span.SpanContext().TraceID)
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte("traced"))
	}))

	req := httptest.NewRequest(http.MethodGet, "/api/v1/workspace/bootstrap", nil)
	req.Header.Set(observability.TraceParentHeader, "00-"+parentTraceID+"-"+parentSpanID+"-01")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	require.Equal(t, http.StatusAccepted, rec.Code)
	assert.Equal(t, parentTraceID, rec.Header().Get("X-Trace-Id"))
	assert.Contains(t, rec.Header().Get(observability.TraceParentHeader), "00-"+parentTraceID+"-")
}
