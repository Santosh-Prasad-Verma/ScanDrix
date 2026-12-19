package telemetry

import (
	"bufio"
	"fmt"
	"net"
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
	HTTPRequestsTotal                *prometheus.CounterVec
	HTTPResponsesTotal               *prometheus.CounterVec
	HTTPRequestDuration              *prometheus.HistogramVec
	ReviewsProcessedTotal            *prometheus.CounterVec
	ReviewDurationSeconds            *prometheus.HistogramVec
	ActiveWorkerCount                prometheus.Gauge
	FindingsDiscovered               *prometheus.CounterVec
	AuthAttemptsTotal                *prometheus.CounterVec
	OutboxRelayLagSeconds            prometheus.Gauge
	OutboxPendingEvents              prometheus.Gauge
	OutboxEventsProcessedTotal       *prometheus.CounterVec
	LLMAttemptsTotal                 *prometheus.CounterVec
	DBQueryDurationSeconds           *prometheus.HistogramVec
	DBPoolAcquiredConns              prometheus.Gauge
	DBPoolMaxConns                   prometheus.Gauge
	WebhookReplayDuplicatesTotal     *prometheus.CounterVec
	SandboxPreFlightFailuresTotal    *prometheus.CounterVec
	SandboxPreFlightRetriesTotal     *prometheus.CounterVec
	SandboxGlobalPaused              prometheus.Gauge
	SandboxCanaryProbesTotal         *prometheus.CounterVec
	SandboxHTTPGuardBlockedTotal     *prometheus.CounterVec
	KMSDecryptCallsTotal             *prometheus.CounterVec
	KMSDecryptAnomaliesTotal         *prometheus.CounterVec
	GitTokenRevokeFailuresTotal      *prometheus.CounterVec
	SandboxRedisSemaphoreErrorsTotal prometheus.Counter
	SandboxSlotsInUse                prometheus.Gauge
	SandboxSlotsMax                  prometheus.Gauge
	SandboxE2BAPIRequestsTotal       *prometheus.CounterVec
	SandboxE2BCreditUsedRatio        prometheus.Gauge
	WebhookHMACInvalidTotal          *prometheus.CounterVec
	WebhookRateLimitedTotal          *prometheus.CounterVec
	SandboxEnclaveClonesTotal        *prometheus.CounterVec
	SandboxEnclaveSkipsTotal         *prometheus.CounterVec
	SandboxEnclaveArchiveBytes       prometheus.Histogram
	SandboxOrphansReapedTotal        *prometheus.CounterVec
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
			SandboxPreFlightFailuresTotal: prometheus.NewCounterVec(
				prometheus.CounterOpts{
					Name: "scandrix_sandbox_preflight_failures_total",
					Help: "Total sandbox pre-flight and canary egress check failures by stage and classification",
				},
				[]string{"stage", "classification"},
			),
			SandboxPreFlightRetriesTotal: prometheus.NewCounterVec(
				prometheus.CounterOpts{
					Name: "scandrix_sandbox_preflight_retries_total",
					Help: "Sandbox pre-flight failure retries by final outcome (recovered vs tripped_global_paused)",
				},
				[]string{"outcome"},
			),
			SandboxGlobalPaused: prometheus.NewGauge(
				prometheus.GaugeOpts{
					Name: "scandrix_sandbox_global_paused",
					Help: "1 when the global sandbox kill switch is engaged, 0 otherwise",
				},
			),
			SandboxCanaryProbesTotal: prometheus.NewCounterVec(
				prometheus.CounterOpts{
					Name: "scandrix_sandbox_canary_probes_total",
					Help: "Recurring multi-template E2B canary verification outcomes",
				},
				[]string{"template", "status"},
			),
			SandboxHTTPGuardBlockedTotal: prometheus.NewCounterVec(
				prometheus.CounterOpts{
					Name: "scandrix_sandbox_http_guard_blocked_total",
					Help: "E2B HTTP client calls blocked by host/method/path/query/body PolicyGuardTransport",
				},
				[]string{"reason"},
			),
			KMSDecryptCallsTotal: prometheus.NewCounterVec(
				prometheus.CounterOpts{
					Name: "scandrix_kms_decrypt_calls_total",
					Help: "Tenant KMS envelope decryption attempts by AAD purpose and status",
				},
				[]string{"purpose", "status"},
			),
			KMSDecryptAnomaliesTotal: prometheus.NewCounterVec(
				prometheus.CounterOpts{
					Name: "scandrix_kms_decrypt_anomalies_total",
					Help: "Tenant KMS decrypt anomalies (>20/min spike, revoked CMK, or context mismatch)",
				},
				[]string{"reason"},
			),
			GitTokenRevokeFailuresTotal: prometheus.NewCounterVec(
				prometheus.CounterOpts{
					Name: "scandrix_git_token_revoke_failures_total",
					Help: "Failed short-lived SCM clone token revocations (DELETE /installation/token)",
				},
				[]string{"provider"},
			),
			SandboxRedisSemaphoreErrorsTotal: prometheus.NewCounter(
				prometheus.CounterOpts{
					Name: "scandrix_sandbox_redis_semaphore_errors_total",
					Help: "Fail-closed Redis concurrency semaphore errors preventing VM creation",
				},
			),
			SandboxSlotsInUse: prometheus.NewGauge(
				prometheus.GaugeOpts{
					Name: "scandrix_sandbox_slots_in_use",
					Help: "Current active sandbox concurrency slots reserved in Redis semaphore",
				},
			),
			SandboxSlotsMax: prometheus.NewGauge(
				prometheus.GaugeOpts{
					Name: "scandrix_sandbox_slots_max",
					Help: "Configured global sandbox concurrency slot ceiling (8 Hobby / 80 Pro)",
				},
			),
			SandboxE2BAPIRequestsTotal: prometheus.NewCounterVec(
				prometheus.CounterOpts{
					Name: "scandrix_sandbox_e2b_api_requests_total",
					Help: "E2B management API request outcomes by operation and status class",
				},
				[]string{"operation", "status_class"},
			),
			SandboxE2BCreditUsedRatio: prometheus.NewGauge(
				prometheus.GaugeOpts{
					Name: "scandrix_sandbox_e2b_credit_used_ratio",
					Help: "Configured E2B credit utilization ratio (0.0-1.0) for Hobby/Pro spend alerts",
				},
			),
			WebhookHMACInvalidTotal: prometheus.NewCounterVec(
				prometheus.CounterOpts{
					Name: "scandrix_webhook_hmac_invalid_total",
					Help: "Inbound webhook requests rejected due to invalid HMAC or signature verification",
				},
				[]string{"provider"},
			),
			WebhookRateLimitedTotal: prometheus.NewCounterVec(
				prometheus.CounterOpts{
					Name: "scandrix_webhook_rate_limited_total",
					Help: "Inbound webhook requests throttled by per-IP or per-installation limiters",
				},
				[]string{"scope", "provider"},
			),
			SandboxEnclaveClonesTotal: prometheus.NewCounterVec(
				prometheus.CounterOpts{
					Name: "scandrix_sandbox_enclave_clones_total",
					Help: "Isolated clone enclave outcomes by SCM provider and status",
				},
				[]string{"provider", "status"},
			),
			SandboxEnclaveSkipsTotal: prometheus.NewCounterVec(
				prometheus.CounterOpts{
					Name: "scandrix_sandbox_enclave_skips_total",
					Help: "Isolated clone enclave skips partitioned by skip reason (including >16 MiB cap)",
				},
				[]string{"reason"},
			),
			SandboxEnclaveArchiveBytes: prometheus.NewHistogram(
				prometheus.HistogramOpts{
					Name:    "scandrix_sandbox_enclave_archive_bytes",
					Help:    "Compressed opaque repository archive size (bytes) produced by clone enclave",
					Buckets: []float64{64 << 10, 256 << 10, 1 << 20, 4 << 20, 8 << 20, 16 << 20},
				},
			),
			SandboxOrphansReapedTotal: prometheus.NewCounterVec(
				prometheus.CounterOpts{
					Name: "scandrix_sandbox_orphans_reaped_total",
					Help: "Env-scoped orphaned/paused E2B sandboxes reaped via GET /v2/sandboxes",
				},
				[]string{"env", "state"},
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
			m.SandboxPreFlightFailuresTotal,
			m.SandboxPreFlightRetriesTotal,
			m.SandboxGlobalPaused,
			m.SandboxCanaryProbesTotal,
			m.SandboxHTTPGuardBlockedTotal,
			m.KMSDecryptCallsTotal,
			m.KMSDecryptAnomaliesTotal,
			m.GitTokenRevokeFailuresTotal,
			m.SandboxRedisSemaphoreErrorsTotal,
			m.SandboxSlotsInUse,
			m.SandboxSlotsMax,
			m.SandboxE2BAPIRequestsTotal,
			m.SandboxE2BCreditUsedRatio,
			m.WebhookHMACInvalidTotal,
			m.WebhookRateLimitedTotal,
			m.SandboxEnclaveClonesTotal,
			m.SandboxEnclaveSkipsTotal,
			m.SandboxEnclaveArchiveBytes,
			m.SandboxOrphansReapedTotal,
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

// Hijack forwards WebSocket upgrades through the metrics delegator.
func (d *responseWriterDelegator) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if h, ok := d.ResponseWriter.(http.Hijacker); ok {
		return h.Hijack()
	}
	return nil, nil, fmt.Errorf("underlying ResponseWriter does not implement http.Hijacker")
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
