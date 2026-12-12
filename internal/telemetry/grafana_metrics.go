package telemetry

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
)

type otlpMetricsConfig struct {
	endpoint string
	auth     string
}

// StartGrafanaMetricsPusher periodically gathers registered Prometheus metric families
// and ships them via OTLP/JSON to Grafana Cloud when GRAFANA_OTLP_ENDPOINT,
// GRAFANA_STACK_ID, and GRAFANA_API_TOKEN are configured. Returns a shutdown hook
// that performs one final flush.
func StartGrafanaMetricsPusher(ctx context.Context, serviceName string, interval time.Duration) func(context.Context) {
	cfg, ok := resolveGrafanaOTLPMetricsFromEnv()
	if !ok {
		return func(context.Context) {}
	}
	if strings.TrimSpace(serviceName) == "" {
		serviceName = "scandrix"
	}
	if interval <= 0 {
		interval = 60 * time.Second
	}

	host, _ := os.Hostname()
	host = strings.TrimSpace(host)
	if host == "" {
		host = serviceName
	}
	envName := firstNonEmptyStr(os.Getenv("APP_ENV"), os.Getenv("ENVIRONMENT"), os.Getenv("SCANDRIX_ENV"), "development")

	pusher := &grafanaMetricsPusher{
		service:    serviceName,
		instanceID: fmt.Sprintf("%s-%d", host, os.Getpid()),
		envName:    envName,
		endpoint:   cfg.endpoint,
		auth:       cfg.auth,
		gatherer:   prometheus.DefaultGatherer,
		client:     &http.Client{Timeout: 8 * time.Second},
		startNs:    strconv.FormatInt(time.Now().UTC().UnixNano(), 10),
		done:       make(chan struct{}),
	}

	pusher.wg.Add(1)
	go pusher.run(ctx, interval)
	slog.Info("Grafana Cloud OTLP metrics pusher enabled", "service", serviceName, "endpoint", cfg.endpoint, "instance", pusher.instanceID, "interval_sec", int(interval.Seconds()))

	return pusher.Shutdown
}

func resolveGrafanaOTLPMetricsFromEnv() (otlpMetricsConfig, bool) {
	endpoint := strings.TrimRight(firstNonEmptyStr(os.Getenv("GRAFANA_OTLP_ENDPOINT"), os.Getenv("OTEL_EXPORTER_OTLP_METRICS_ENDPOINT")), "/")
	stackID := firstNonEmptyStr(os.Getenv("GRAFANA_STACK_ID"), os.Getenv("GRAFANA_PROMETHEUS_USER"))
	token := firstNonEmptyStr(os.Getenv("GRAFANA_API_TOKEN"), os.Getenv("GRAFANA_OTLP_TOKEN"), os.Getenv("GRAFANA_SERVICE_ACCOUNT_TOKEN"))
	if endpoint == "" || stackID == "" || token == "" {
		if firstNonEmptyStr(os.Getenv("GRAFANA_URL"), os.Getenv("GRAFANA_PROMETHEUS_URL"), os.Getenv("GRAFANA_PROMETHEUS_REMOTE_WRITE_URL")) != "" {
			slog.Warn("Grafana URL/Prometheus env set without complete OTLP push credentials; set GRAFANA_OTLP_ENDPOINT, GRAFANA_STACK_ID (or GRAFANA_PROMETHEUS_USER), and GRAFANA_API_TOKEN (or GRAFANA_SERVICE_ACCOUNT_TOKEN)")
		}
		return otlpMetricsConfig{}, false
	}
	if !strings.HasSuffix(endpoint, "/v1/metrics") {
		endpoint += "/v1/metrics"
	}
	creds := base64.StdEncoding.EncodeToString([]byte(stackID + ":" + token))
	return otlpMetricsConfig{
		endpoint: endpoint,
		auth:     "Basic " + creds,
	}, true
}

type grafanaMetricsPusher struct {
	service    string
	instanceID string
	envName    string
	endpoint   string
	auth       string
	gatherer   prometheus.Gatherer
	client     *http.Client
	startNs    string
	wg         sync.WaitGroup
	once       sync.Once
	done       chan struct{}
	errMu      sync.Mutex
	lastErrAt  time.Time
}

func (p *grafanaMetricsPusher) run(ctx context.Context, interval time.Duration) {
	defer p.wg.Done()

	p.pushOnce(ctx)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-p.done:
			return
		case <-ticker.C:
			p.pushOnce(ctx)
		}
	}
}

func (p *grafanaMetricsPusher) Shutdown(ctx context.Context) {
	p.once.Do(func() {
		close(p.done)
		p.wg.Wait()
		flushCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
		defer cancel()
		p.pushOnce(flushCtx)
	})
}

func (p *grafanaMetricsPusher) pushOnce(ctx context.Context) {
	families, err := p.gatherer.Gather()
	if err != nil || len(families) == 0 {
		return
	}

	nowNs := strconv.FormatInt(time.Now().UTC().UnixNano(), 10)
	metricsPayload := prometheusFamiliesToOTLP(families, p.startNs, nowNs)
	if len(metricsPayload) == 0 {
		return
	}

	body, err := json.Marshal(map[string]any{
		"resourceMetrics": []map[string]any{
			{
				"resource": map[string]any{
					"attributes": []map[string]any{
						{"key": "service.name", "value": map[string]string{"stringValue": p.service}},
						{"key": "service.instance.id", "value": map[string]string{"stringValue": p.instanceID}},
						{"key": "deployment.environment", "value": map[string]string{"stringValue": p.envName}},
					},
				},
				"scopeMetrics": []map[string]any{
					{
						"scope":   map[string]any{"name": "scandrix.prometheus.bridge"},
						"metrics": metricsPayload,
					},
				},
			},
		},
	})
	if err != nil {
		return
	}

	reqCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, p.endpoint, bytes.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set("Authorization", p.auth)
	req.Header.Set("Content-Type", "application/json")

	resp, err := p.client.Do(req)
	if err != nil {
		p.warnRateLimited("Grafana Cloud OTLP metrics push failed", "error", err.Error())
		return
	}
	if resp.StatusCode >= 300 {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		_ = resp.Body.Close()
		p.warnRateLimited("Grafana Cloud OTLP metrics push returned non-2xx", "status", resp.StatusCode, "body", strings.TrimSpace(string(snippet)))
		return
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
}

func (p *grafanaMetricsPusher) warnRateLimited(msg string, args ...any) {
	p.errMu.Lock()
	now := time.Now()
	shouldLog := p.lastErrAt.IsZero() || now.Sub(p.lastErrAt) >= 30*time.Second
	if shouldLog {
		p.lastErrAt = now
	}
	p.errMu.Unlock()
	if shouldLog {
		slog.Warn(msg, args...)
	}
}

func prometheusFamiliesToOTLP(families []*dto.MetricFamily, startNs, nowNs string) []map[string]any {
	out := make([]map[string]any, 0, len(families))
	for _, fam := range families {
		name := fam.GetName()
		if name == "" || len(fam.GetMetric()) == 0 {
			continue
		}

		entry := map[string]any{
			"name":        name,
			"description": fam.GetHelp(),
		}

		switch fam.GetType() {
		case dto.MetricType_COUNTER:
			pts := make([]map[string]any, 0, len(fam.GetMetric()))
			for _, m := range fam.GetMetric() {
				if m.GetCounter() == nil || math.IsNaN(m.GetCounter().GetValue()) {
					continue
				}
				pts = append(pts, map[string]any{
					"attributes":        promLabelsToOTLPAttrs(m.GetLabel()),
					"startTimeUnixNano": startNs,
					"timeUnixNano":      nowNs,
					"asDouble":          m.GetCounter().GetValue(),
				})
			}
			if len(pts) == 0 {
				continue
			}
			entry["sum"] = map[string]any{
				"aggregationTemporality": 2,
				"isMonotonic":            true,
				"dataPoints":             pts,
			}

		case dto.MetricType_GAUGE, dto.MetricType_UNTYPED:
			pts := make([]map[string]any, 0, len(fam.GetMetric()))
			for _, m := range fam.GetMetric() {
				var val float64
				switch {
				case m.GetGauge() != nil:
					val = m.GetGauge().GetValue()
				case m.GetUntyped() != nil:
					val = m.GetUntyped().GetValue()
				default:
					continue
				}
				if math.IsNaN(val) {
					continue
				}
				pts = append(pts, map[string]any{
					"attributes":   promLabelsToOTLPAttrs(m.GetLabel()),
					"timeUnixNano": nowNs,
					"asDouble":     val,
				})
			}
			if len(pts) == 0 {
				continue
			}
			entry["gauge"] = map[string]any{"dataPoints": pts}

		case dto.MetricType_HISTOGRAM:
			pts := make([]map[string]any, 0, len(fam.GetMetric()))
			for _, m := range fam.GetMetric() {
				h := m.GetHistogram()
				if h == nil {
					continue
				}
				bounds := make([]float64, 0, len(h.GetBucket()))
				counts := make([]string, 0, len(h.GetBucket())+1)
				var prev uint64
				for _, b := range h.GetBucket() {
					if math.IsInf(b.GetUpperBound(), 1) {
						continue
					}
					cum := b.GetCumulativeCount()
					delta := uint64(0)
					if cum >= prev {
						delta = cum - prev
					}
					prev = cum
					bounds = append(bounds, b.GetUpperBound())
					counts = append(counts, strconv.FormatUint(delta, 10))
				}
				totalCount := h.GetSampleCount()
				infDelta := uint64(0)
				if totalCount >= prev {
					infDelta = totalCount - prev
				}
				counts = append(counts, strconv.FormatUint(infDelta, 10))

				pts = append(pts, map[string]any{
					"attributes":        promLabelsToOTLPAttrs(m.GetLabel()),
					"startTimeUnixNano": startNs,
					"timeUnixNano":      nowNs,
					"count":             strconv.FormatUint(totalCount, 10),
					"sum":               h.GetSampleSum(),
					"explicitBounds":    bounds,
					"bucketCounts":      counts,
				})
			}
			if len(pts) == 0 {
				continue
			}
			entry["histogram"] = map[string]any{
				"aggregationTemporality": 2,
				"dataPoints":             pts,
			}

		default:
			continue
		}

		out = append(out, entry)
	}
	return out
}

func promLabelsToOTLPAttrs(labels []*dto.LabelPair) []map[string]any {
	if len(labels) == 0 {
		return nil
	}
	attrs := make([]map[string]any, 0, len(labels))
	for _, lp := range labels {
		attrs = append(attrs, map[string]any{
			"key":   lp.GetName(),
			"value": map[string]string{"stringValue": fmt.Sprint(lp.GetValue())},
		})
	}
	return attrs
}
