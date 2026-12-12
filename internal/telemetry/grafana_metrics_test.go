package telemetry

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

func TestGrafanaMetricsPusher_ExportsCounterGaugeAndHistogram(t *testing.T) {
	reg := prometheus.NewRegistry()
	ctr := prometheus.NewCounterVec(prometheus.CounterOpts{Name: "test_requests_total", Help: "help"}, []string{"status"})
	gg := prometheus.NewGauge(prometheus.GaugeOpts{Name: "test_active_jobs", Help: "help"})
	hist := prometheus.NewHistogram(prometheus.HistogramOpts{Name: "test_latency_seconds", Help: "help", Buckets: []float64{0.1, 1.0}})
	reg.MustRegister(ctr, gg, hist)

	ctr.WithLabelValues("200").Add(3)
	gg.Set(2)
	hist.Observe(0.05)
	hist.Observe(0.5)

	var mu sync.Mutex
	var authHeader string
	var payloads []map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var decoded map[string]any
		if err := json.Unmarshal(body, &decoded); err == nil {
			mu.Lock()
			authHeader = r.Header.Get("Authorization")
			payloads = append(payloads, decoded)
			mu.Unlock()
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	t.Setenv("GRAFANA_OTLP_ENDPOINT", srv.URL)
	t.Setenv("GRAFANA_STACK_ID", "1951737")
	t.Setenv("GRAFANA_API_TOKEN", "glc_test_token")

	cfg, ok := resolveGrafanaOTLPMetricsFromEnv()
	if !ok || cfg.endpoint != srv.URL+"/v1/metrics" {
		t.Fatalf("unexpected resolved config ok=%v endpoint=%q", ok, cfg.endpoint)
	}

	pusher := &grafanaMetricsPusher{
		service:  "scandrix-test",
		endpoint: cfg.endpoint,
		auth:     cfg.auth,
		gatherer: reg,
		client:   &http.Client{Timeout: 2 * time.Second},
		startNs:  "1000",
		done:     make(chan struct{}),
	}

	ctx, cancel := context.WithCancel(context.Background())
	pusher.wg.Add(1)
	go pusher.run(ctx, 10*time.Second)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(payloads)
		mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	pusher.Shutdown(context.Background())

	mu.Lock()
	defer mu.Unlock()
	if len(payloads) == 0 {
		t.Fatal("expected at least one OTLP metrics payload")
	}
	if authHeader == "" || authHeader[:6] != "Basic " {
		t.Fatalf("expected Basic auth header, got %q", authHeader)
	}

	resMetrics := payloads[0]["resourceMetrics"].([]any)[0].(map[string]any)
	scopeMetrics := resMetrics["scopeMetrics"].([]any)[0].(map[string]any)
	metricsList := scopeMetrics["metrics"].([]any)
	if len(metricsList) != 3 {
		t.Fatalf("expected 3 exported metric families, got %d", len(metricsList))
	}
}

func TestResolveGrafanaOTLPMetricsFromEnv_ServiceAccountFallback(t *testing.T) {
	t.Setenv("GRAFANA_OTLP_ENDPOINT", "https://otlp-gateway-prod-ap-south-1.grafana.net/otlp")
	t.Setenv("OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", "")
	t.Setenv("GRAFANA_STACK_ID", "")
	t.Setenv("GRAFANA_PROMETHEUS_USER", "1951737")
	t.Setenv("GRAFANA_API_TOKEN", "")
	t.Setenv("GRAFANA_OTLP_TOKEN", "")
	t.Setenv("GRAFANA_SERVICE_ACCOUNT_TOKEN", "glsa_test_token")

	cfg, ok := resolveGrafanaOTLPMetricsFromEnv()
	if !ok {
		t.Fatal("expected Grafana fallback credentials to resolve")
	}
	if cfg.endpoint != "https://otlp-gateway-prod-ap-south-1.grafana.net/otlp/v1/metrics" {
		t.Fatalf("unexpected endpoint: %q", cfg.endpoint)
	}
	if cfg.auth == "" || cfg.auth[:6] != "Basic " {
		t.Fatalf("expected Basic auth header, got %q", cfg.auth)
	}
}
