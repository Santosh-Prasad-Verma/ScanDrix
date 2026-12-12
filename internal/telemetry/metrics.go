package telemetry

import (
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Metrics holds the registered Prometheus instrumentation collectors.
type Metrics struct {
	HTTPRequestsTotal          *prometheus.CounterVec
	HTTPResponsesTotal         *prometheus.CounterVec
	HTTPRequestDuration        *prometheus.HistogramVec
	ReviewsProcessedTotal      *prometheus.CounterVec
	ReviewDurationSeconds      *prometheus.HistogramVec
	ActiveWorkerCount          prometheus.Gauge
	FindingsDiscovered         *prometheus.CounterVec
	AuthAttemptsTotal          *prometheus.CounterVec
	OutboxRelayLagSeconds      prometheus.Gauge
	OutboxPendingEvents        prometheus.Gauge
	OutboxEventsProcessedTotal *prometheus.CounterVec
	LLMAttemptsTotal           *prometheus.CounterVec
	DBQueryDurationSeconds     *prometheus.HistogramVec
	DBPoolAcquiredConns            prometheus.Gauge
	DBPoolMaxConns                 prometheus.Gauge
	WebhookReplayDuplicatesTotal   *prometheus.CounterVec
}

var (
	globalMetrics *Metrics
	metricsOnce   sync.Once
)

// InitMetrics initializes and registers production Prometheus metrics collectors once.
func InitMetrics() *Metrics {
	metricsOnce.Do(func() {
		m := &Metrics{
			HTTPRequestsTotal: prometheus.NewCounterVec(
				prometheus.CounterOpts{
					Name: "scandrix_http_requests_total",
					Help: "Total number of HTTP requests received",
				},
				[]string{"method", "path", "status"},
			),
			HTTPResponsesTotal: prometheus.NewCounterVec(
				prometheus.CounterOpts{
					Name: "scandrix_http_responses_total",
					Help: "Total HTTP responses grouped by method, route pattern, and status class",
				},
				[]string{"method", "route", "status_class"},
			),
			HTTPRequestDuration: prometheus.NewHistogramVec(
				prometheus.HistogramOpts{
					Name:    "scandrix_http_request_duration_seconds",
					Help:    "Latency histogram of HTTP requests",
					Buckets: []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5},
				},
				[]string{"method", "path"},
			),
			ReviewsProcessedTotal: prometheus.NewCounterVec(
				prometheus.CounterOpts{
					Name: "scandrix_reviews_processed_total",
					Help: "Total count of pull request reviews processed by the engine",
				},
				[]string{"status", "provider"},
			),
			ReviewDurationSeconds: prometheus.NewHistogramVec(
				prometheus.HistogramOpts{
					Name:    "scandrix_review_duration_seconds",
					Help:    "Execution time of complete review lifecycle in seconds",
					Buckets: []float64{1.0, 2.5, 5.0, 10.0, 20.0, 30.0, 60.0, 120.0, 300.0},
				},
				[]string{"provider"},
			),
			ActiveWorkerCount: prometheus.NewGauge(
				prometheus.GaugeOpts{
					Name: "scandrix_active_workers",
					Help: "Current number of worker goroutines executing reviews",
				},
			),
			FindingsDiscovered: prometheus.NewCounterVec(
				prometheus.CounterOpts{
					Name: "scandrix_findings_discovered_total",
					Help: "Count of security, bug, and quality findings flagged",
				},
				[]string{"severity", "category"},
			),
			AuthAttemptsTotal: prometheus.NewCounterVec(
				prometheus.CounterOpts{
					Name: "scandrix_auth_attempts_total",
					Help: "Total count of authentication attempts by status and failure reason",
				},
				[]string{"status", "reason"},
			),
			OutboxRelayLagSeconds: prometheus.NewGauge(
				prometheus.GaugeOpts{
					Name: "scandrix_outbox_relay_lag_seconds",
					Help: "Age in seconds of the oldest pending transactional outbox event",
				},
			),
			OutboxPendingEvents: prometheus.NewGauge(
				prometheus.GaugeOpts{
					Name: "scandrix_outbox_pending_events",
					Help: "Number of pending outbox events awaiting publication",
				},
			),
			OutboxEventsProcessedTotal: prometheus.NewCounterVec(
				prometheus.CounterOpts{
					Name: "scandrix_outbox_events_processed_total",
					Help: "Total transactional outbox events processed by outcome",
				},
				[]string{"outcome"},
			),
			LLMAttemptsTotal: prometheus.NewCounterVec(
				prometheus.CounterOpts{
					Name: "scandrix_llm_attempts_total",
					Help: "Total LLM provider calls partitioned by provider, model, fallback usage, and outcome",
				},
				[]string{"provider", "model", "used_fallback", "status"},
			),
			DBQueryDurationSeconds: prometheus.NewHistogramVec(
				prometheus.HistogramOpts{
					Name:    "scandrix_db_query_duration_seconds",
					Help:    "Execution duration of database transactions partitioned by scope and outcome",
					Buckets: []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1.0, 2.5, 5.0},
				},
				[]string{"scope", "status"},
			),
			DBPoolAcquiredConns: prometheus.NewGauge(
				prometheus.GaugeOpts{
					Name: "scandrix_db_pool_acquired_conns",
					Help: "Number of currently acquired PostgreSQL pool connections",
				},
			),
			DBPoolMaxConns: prometheus.NewGauge(
				prometheus.GaugeOpts{
					Name: "scandrix_db_pool_max_conns",
					Help: "Configured maximum PostgreSQL pool connections",
				},
			),
			WebhookReplayDuplicatesTotal: prometheus.NewCounterVec(
				prometheus.CounterOpts{
					Name: "scandrix_webhook_replay_duplicates_total",
					Help: "Total webhook deliveries deduplicated cleanly via idempotency guard",
				},
				[]string{"provider"},
			),
		}

		prometheus.MustRegister(
			m.HTTPRequestsTotal,
			m.HTTPResponsesTotal,
			m.HTTPRequestDuration,
			m.ReviewsProcessedTotal,
			m.ReviewDurationSeconds,
			m.ActiveWorkerCount,
			m.FindingsDiscovered,
			m.AuthAttemptsTotal,
			m.OutboxRelayLagSeconds,
			m.OutboxPendingEvents,
			m.OutboxEventsProcessedTotal,
			m.LLMAttemptsTotal,
			m.DBQueryDurationSeconds,
			m.DBPoolAcquiredConns,
			m.DBPoolMaxConns,
			m.WebhookReplayDuplicatesTotal,
		)

		globalMetrics = m
	})
	return globalMetrics
}

// GetMetrics returns the global singleton metrics instance.
func GetMetrics() *Metrics {
	return InitMetrics()
}

// Handler returns the HTTP handler for Prometheus scraping (/metrics).
func Handler() http.Handler {
	return promhttp.Handler()
}

// RecordOutboxRelayStats updates outbox depth, oldest-event lag, and publish/failure counters.
func (m *Metrics) RecordOutboxRelayStats(pending int, oldestAge time.Duration, published, failed int) {
	if m == nil {
		return
	}
	if pending < 0 {
		pending = 0
	}
	lagSec := oldestAge.Seconds()
	if lagSec < 0 {
		lagSec = 0
	}
	m.OutboxPendingEvents.Set(float64(pending))
	m.OutboxRelayLagSeconds.Set(lagSec)
	if published > 0 {
		m.OutboxEventsProcessedTotal.WithLabelValues("published").Add(float64(published))
	}
	if failed > 0 {
		m.OutboxEventsProcessedTotal.WithLabelValues("failed").Add(float64(failed))
	}
}

// RecordLLMAttempt records a primary or fallback LLM attempt for fallback-rate SLOs.
func (m *Metrics) RecordLLMAttempt(provider, model string, usedFallback bool, status string) {
	if m == nil {
		return
	}
	if provider == "" {
		provider = "unknown"
	}
	if model == "" {
		model = "unknown"
	}
	if status == "" {
		status = "ok"
	}
	m.LLMAttemptsTotal.WithLabelValues(provider, model, strconv.FormatBool(usedFallback), status).Inc()
}

// ObserveDBQuery records database transaction latency for SQL p95 SLOs.
func (m *Metrics) ObserveDBQuery(scope string, duration time.Duration, err error) {
	if m == nil {
		return
	}
	if scope == "" {
		scope = "default"
	}
	status := "ok"
	if err != nil {
		status = "error"
	}
	m.DBQueryDurationSeconds.WithLabelValues(scope, status).Observe(duration.Seconds())
}

// UpdateDBPoolStats refreshes current PostgreSQL pool utilization gauges.
func (m *Metrics) UpdateDBPoolStats(acquired, max int32) {
	if m == nil {
		return
	}
	m.DBPoolAcquiredConns.Set(float64(acquired))
	m.DBPoolMaxConns.Set(float64(max))
}

func resolveHTTPRouteLabel(r *http.Request, statusCode int) string {
	if rctx := chi.RouteContext(r.Context()); rctx != nil {
		if pattern := rctx.RoutePattern(); pattern != "" {
			return pattern
		}
		if statusCode == http.StatusNotFound {
			return "/unmatched"
		}
	}
	return r.URL.Path
}

func httpStatusClass(code int) string {
	if code < 100 || code >= 600 {
		return "unknown"
	}
	return fmt.Sprintf("%dxx", code/100)
}

// MeasureHTTP is a Chi middleware that records request latency and status codes.
func MeasureHTTP(next http.Handler) http.Handler {
	m := GetMetrics()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rw := &responseWriterDelegator{ResponseWriter: w, statusCode: http.StatusOK}

		next.ServeHTTP(rw, r)

		duration := time.Since(start).Seconds()
		statusStr := http.StatusText(rw.statusCode)
		if statusStr == "" {
			statusStr = strconv.Itoa(rw.statusCode)
		}
		routeLabel := resolveHTTPRouteLabel(r, rw.statusCode)

		m.HTTPRequestsTotal.WithLabelValues(r.Method, routeLabel, statusStr).Inc()
		m.HTTPResponsesTotal.WithLabelValues(r.Method, routeLabel, httpStatusClass(rw.statusCode)).Inc()
		m.HTTPRequestDuration.WithLabelValues(r.Method, routeLabel).Observe(duration)
	})
}

type responseWriterDelegator struct {
	http.ResponseWriter
	statusCode int
}

func (d *responseWriterDelegator) WriteHeader(code int) {
	d.statusCode = code
	d.ResponseWriter.WriteHeader(code)
}

// Flush forwards streaming flushes (needed for SSE endpoints).
func (d *responseWriterDelegator) Flush() {
	if flusher, ok := d.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

// Unwrap exposes the underlying ResponseWriter for http.ResponseController.
func (d *responseWriterDelegator) Unwrap() http.ResponseWriter {
	return d.ResponseWriter
}

// RecordWebhookReplayDuplicate increments the duplicate webhook replay counter.
func (m *Metrics) RecordWebhookReplayDuplicate(provider string) {
	if m == nil || m.WebhookReplayDuplicatesTotal == nil {
		return
	}
	if provider == "" {
		provider = "unknown"
	}
	m.WebhookReplayDuplicatesTotal.WithLabelValues(provider).Inc()
}
