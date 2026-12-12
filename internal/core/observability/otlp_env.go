package observability

import (
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"strings"
	"time"
)

// InitGlobalTracerFromEnv configures the global tracer for serviceName using
// OTEL_EXPORTER_OTLP_* / OTLP_ENDPOINT environment variables or Axiom OTLP fallback
// (AXIOM_INGEST_TOKEN/AXIOM_API_TOKEN + AXIOM_TRACES_DATASET/AXIOM_DATASET). Returns the active
// BatchSpanProcessor when OTLP export is enabled so callers can flush it cleanly on shutdown.
func InitGlobalTracerFromEnv(serviceName string) *BatchSpanProcessor {
	if envSvc := strings.TrimSpace(os.Getenv("OTEL_SERVICE_NAME")); envSvc != "" && strings.TrimSpace(serviceName) == "" {
		serviceName = envSvc
	}
	if strings.TrimSpace(serviceName) == "" {
		serviceName = "scandrix"
	}

	otlpEndpoint, headers := resolveOTLPConfigFromEnv()

	var batchSpanProc *BatchSpanProcessor
	if otlpEndpoint != "" {
		exporter := NewOTLPExporter(OTLPConfig{
			Endpoint: otlpEndpoint,
			Headers:  headers,
			Timeout:  5 * time.Second,
		})
		batchSpanProc = NewBatchSpanProcessor(exporter)
		slog.Info("OpenTelemetry OTLP exporter enabled", "service", serviceName, "endpoint", otlpEndpoint)
	}

	instanceID := resolveInstanceID(serviceName)
	version := firstNonEmptyString(os.Getenv("SCANDRIX_VERSION"), os.Getenv("RELEASE_VERSION"), os.Getenv("APP_VERSION"), "1.0.0")
	envName := firstNonEmptyString(os.Getenv("APP_ENV"), os.Getenv("ENVIRONMENT"), os.Getenv("SCANDRIX_ENV"), "development")

	tracer := NewTracer(serviceName, func(tc *TracerConfig) {
		if tc.Resource == nil {
			tc.Resource = map[string]string{}
		}
		tc.Resource["service.name"] = serviceName
		tc.Resource["service.version"] = version
		tc.Resource["service.instance.id"] = instanceID
		tc.Resource["deployment.environment"] = envName
		if batchSpanProc != nil {
			tc.Processors = []SpanProcessor{batchSpanProc}
		}
	})
	SetGlobalTracer(tracer)
	return batchSpanProc
}

func resolveInstanceID(serviceName string) string {
	host, _ := os.Hostname()
	host = strings.TrimSpace(host)
	if host == "" {
		host = serviceName
	}
	return fmt.Sprintf("%s-%d", host, os.Getpid())
}

func firstNonEmptyString(vals ...string) string {
	for _, v := range vals {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func parseOTLPHeaders(raw string, into map[string]string) {
	for _, pair := range strings.Split(raw, ",") {
		if k, v, ok := strings.Cut(pair, "="); ok && strings.TrimSpace(k) != "" {
			into[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
}

func normalizeOTLPTracesEndpoint(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	if u.Path == "" || u.Path == "/" {
		u.Path = "/v1/traces"
	}
	return u.String()
}

func resolveOTLPConfigFromEnv() (string, map[string]string) {
	headers := make(map[string]string)
	if tracesEp := strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT")); tracesEp != "" {
		parseOTLPHeaders(os.Getenv("OTEL_EXPORTER_OTLP_HEADERS"), headers)
		parseOTLPHeaders(os.Getenv("OTEL_EXPORTER_OTLP_TRACES_HEADERS"), headers)
		return tracesEp, headers
	}
	otlpEndpoint := strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"))
	if otlpEndpoint == "" {
		otlpEndpoint = strings.TrimSpace(os.Getenv("OTLP_ENDPOINT"))
	}
	if otlpEndpoint != "" {
		parseOTLPHeaders(os.Getenv("OTEL_EXPORTER_OTLP_HEADERS"), headers)
		parseOTLPHeaders(os.Getenv("OTEL_EXPORTER_OTLP_TRACES_HEADERS"), headers)
		return normalizeOTLPTracesEndpoint(otlpEndpoint), headers
	}

	axiomToken := firstNonEmptyString(os.Getenv("AXIOM_INGEST_TOKEN"), os.Getenv("AXIOM_API_TOKEN"), os.Getenv("AXIOM_TOKEN"))
	axiomTracesDataset := firstNonEmptyString(os.Getenv("AXIOM_TRACES_DATASET"), os.Getenv("AXIOM_DATASET"))
	if axiomToken != "" && axiomTracesDataset == "" {
		slog.Warn("Axiom token is configured without AXIOM_TRACES_DATASET (or AXIOM_DATASET); OpenTelemetry trace export to Axiom is disabled")
	}
	if axiomToken != "" && axiomTracesDataset != "" {
		base := strings.TrimRight(strings.TrimSpace(os.Getenv("AXIOM_ENDPOINT")), "/")
		if base == "" {
			base = "https://api.axiom.co"
		}
		headers["Authorization"] = "Bearer " + axiomToken
		headers["X-Axiom-Dataset"] = axiomTracesDataset
		if orgID := strings.TrimSpace(os.Getenv("AXIOM_ORG_ID")); orgID != "" {
			headers["X-Axiom-Org-Id"] = orgID
		}
		return base + "/v1/traces", headers
	}

	return "", headers
}
