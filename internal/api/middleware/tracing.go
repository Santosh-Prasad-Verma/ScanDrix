package middleware

import (
	"bufio"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/scandrix/backend/internal/core/observability"
)

const slowRequestThreshold = 250 * time.Millisecond

type traceStatusWriter struct {
	http.ResponseWriter
	statusCode int
	bytes      int
}

func (w *traceStatusWriter) WriteHeader(code int) {
	if w.statusCode == 0 {
		w.statusCode = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *traceStatusWriter) Write(p []byte) (int, error) {
	if w.statusCode == 0 {
		w.statusCode = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(p)
	w.bytes += n
	return n, err
}

func (w *traceStatusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *traceStatusWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if h, ok := w.ResponseWriter.(http.Hijacker); ok {
		return h.Hijack()
	}
	return nil, nil, fmt.Errorf("underlying ResponseWriter does not implement http.Hijacker")
}

func (w *traceStatusWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

// Tracing extracts W3C trace context, starts an OpenTelemetry-compatible server span,
// propagates X-Trace-Id/traceparent response headers, and emits structured warnings
// whenever a request exceeds the slow-request threshold.
func Tracing(tracer observability.Tracer) func(http.Handler) http.Handler {
	propagator := observability.W3CTraceContextPropagator{}

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			activeTracer := tracer
			if activeTracer == nil {
				activeTracer = observability.GetGlobalTracer()
			}

			carrier := make(map[string]string, 4)
			for _, key := range []string{
				observability.TraceParentHeader,
				observability.TraceStateHeader,
				observability.BaggageHeader,
			} {
				if val := strings.TrimSpace(r.Header.Get(key)); val != "" {
					carrier[key] = val
				}
			}

			ctx := propagator.Extract(r.Context(), carrier)
			spanName := r.Method + " " + r.URL.Path
			ctx, span := activeTracer.Start(
				ctx,
				spanName,
				observability.WithSpanKind(observability.SpanKindServer),
				observability.WithAttributes(map[string]any{
					"http.method": r.Method,
					"http.url":    r.URL.Path,
				}),
			)

			sc := span.SpanContext()
			if sc.IsValid() {
				w.Header().Set("X-Trace-Id", sc.TraceID)
				flags := fmt.Sprintf("%02x", sc.TraceFlags)
				w.Header().Set(observability.TraceParentHeader, fmt.Sprintf("00-%s-%s-%s", sc.TraceID, sc.SpanID, flags))
			}

			sw := &traceStatusWriter{ResponseWriter: w}
			start := time.Now()
			defer func() {
				duration := time.Since(start)
				status := sw.statusCode
				if status == 0 {
					status = http.StatusOK
				}
				if rctx := chi.RouteContext(ctx); rctx != nil {
					if pattern := strings.TrimSpace(rctx.RoutePattern()); pattern != "" {
						span.SetAttribute("http.route", pattern)
					}
				}
				span.SetAttribute("http.status_code", status)
				span.SetAttribute("http.response_content_length", sw.bytes)
				span.SetAttribute("http.duration_ms", duration.Milliseconds())
				if status >= 500 {
					span.SetStatus(observability.StatusError, http.StatusText(status))
				} else {
					span.SetStatus(observability.StatusOK, "")
				}
				span.End()

				if duration >= slowRequestThreshold && !strings.HasSuffix(r.URL.Path, "/stream") && !strings.HasSuffix(r.URL.Path, "/executions/events") {
					slog.Warn("slow_http_request",
						"trace_id", sc.TraceID,
						"method", r.Method,
						"path", r.URL.Path,
						"status", status,
						"duration_ms", duration.Milliseconds(),
					)
				}
			}()

			next.ServeHTTP(sw, r.WithContext(ctx))
		})
	}
}
