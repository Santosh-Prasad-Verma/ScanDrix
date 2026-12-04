package observability

import (
	"log/slog"
	"os"
	"strings"
	"time"
)

// InitGlobalTracerFromEnv configures the global tracer for serviceName using
// OTEL_EXPORTER_OTLP_* / OTLP_ENDPOINT environment variables or Axiom OTLP fallback
// (AXIOM_INGEST_TOKEN + AXIOM_TRACES_DATASET). Returns the active BatchSpanProcessor
// when OTLP export is enabled so callers can flush it cleanly on shutdown.
func InitGlobalTracerFromEnv(serviceName string) *BatchSpanProcessor {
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

	tracer := NewTracer(serviceName, func(tc *TracerConfig) {
		if tc.Resource == nil {
			tc.Resource = map[string]string{}
		}
		tc.Resource["service.name"] = serviceName
		if batchSpanProc != nil {
			tc.Processors = []SpanProcessor{batchSpanProc}
		}
	})
	SetGlobalTracer(tracer)
	return batchSpanProc
}

func resolveOTLPConfigFromEnv() (string, map[string]string) {
	headers := make(map[string]string)
	otlpEndpoint := strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"))
	if otlpEndpoint == "" {
		otlpEndpoint = strings.TrimSpace(os.Getenv("OTLP_ENDPOINT"))
	}
	if otlpEndpoint != "" {
		for _, pair := range strings.Split(os.Getenv("OTEL_EXPORTER_OTLP_HEADERS"), ",") {
			if k, v, ok := strings.Cut(pair, "="); ok && strings.TrimSpace(k) != "" {
				headers[strings.TrimSpace(k)] = strings.TrimSpace(v)
			}
		}
		return otlpEndpoint, headers
	}

	axiomToken := strings.TrimSpace(os.Getenv("AXIOM_INGEST_TOKEN"))
	axiomTracesDataset := strings.TrimSpace(os.Getenv("AXIOM_TRACES_DATASET"))
	if axiomToken != "" && axiomTracesDataset != "" {
		base := strings.TrimRight(strings.TrimSpace(os.Getenv("AXIOM_ENDPOINT")), "/")
		if base == "" {
			base = "https://us-east-1.aws.edge.axiom.co"
		}
		headers["Authorization"] = "Bearer " + axiomToken
		headers["X-Axiom-Dataset"] = axiomTracesDataset
		return base + "/v1/traces", headers
	}

	return "", headers
}
