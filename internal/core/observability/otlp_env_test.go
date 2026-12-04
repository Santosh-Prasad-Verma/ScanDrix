package observability

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestOTLPExporter_EmitsCompliantOTLPJSON(t *testing.T) {
	var capturedAuth, capturedDataset string
	var bodyBytes []byte

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedAuth = r.Header.Get("Authorization")
		capturedDataset = r.Header.Get("X-Axiom-Dataset")
		bodyBytes, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	exp := NewOTLPExporter(OTLPConfig{
		Endpoint: srv.URL,
		Headers: map[string]string{
			"Authorization":   "Bearer test-token",
			"X-Axiom-Dataset": "scandrix-prd-traces",
		},
		Timeout: 2 * time.Second,
	})

	start := time.Unix(1700000000, 0).UTC()
	err := exp.Export(context.Background(), []*SpanData{
		{
			Name: "GET /healthz",
			Context: SpanContext{
				TraceID: "0123456789abcdef0123456789abcdef",
				SpanID:  "0123456789abcdef",
			},
			Kind:       SpanKindServer,
			StartTime:  start,
			EndTime:    start.Add(25 * time.Millisecond),
			Attributes: map[string]any{"http.status_code": 200, "http.method": "GET"},
			Status:     SpanStatus{Code: StatusOK},
			Resource:   map[string]string{"service.name": "scandrix-api"},
		},
	})
	if err != nil {
		t.Fatalf("Export failed: %v", err)
	}
	if capturedAuth != "Bearer test-token" || capturedDataset != "scandrix-prd-traces" {
		t.Fatalf("unexpected headers auth=%q dataset=%q", capturedAuth, capturedDataset)
	}

	var decoded struct {
		ResourceSpans []struct {
			ScopeSpans []struct {
				Spans []struct {
					TraceID           string `json:"traceId"`
					SpanID            string `json:"spanId"`
					Kind              int    `json:"kind"`
					StartTimeUnixNano string `json:"startTimeUnixNano"`
					EndTimeUnixNano   string `json:"endTimeUnixNano"`
					Status            struct {
						Code int `json:"code"`
					} `json:"status"`
				} `json:"spans"`
			} `json:"scopeSpans"`
		} `json:"resourceSpans"`
	}
	if err := json.Unmarshal(bodyBytes, &decoded); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	span := decoded.ResourceSpans[0].ScopeSpans[0].Spans[0]
	if span.Kind != 2 || span.Status.Code != 1 || span.StartTimeUnixNano == "" || span.TraceID == "" {
		t.Fatalf("unexpected encoded span: %+v", span)
	}
}

func TestResolveOTLPConfigFromEnv_AxiomFallback(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("OTLP_ENDPOINT", "")
	t.Setenv("AXIOM_INGEST_TOKEN", "xaat-test")
	t.Setenv("AXIOM_ENDPOINT", "https://us-east-1.aws.edge.axiom.co")
	t.Setenv("AXIOM_TRACES_DATASET", "scandrix-prd-traces")

	endpoint, headers := resolveOTLPConfigFromEnv()
	if endpoint != "https://us-east-1.aws.edge.axiom.co/v1/traces" {
		t.Fatalf("unexpected endpoint: %q", endpoint)
	}
	if headers["Authorization"] != "Bearer xaat-test" || headers["X-Axiom-Dataset"] != "scandrix-prd-traces" {
		t.Fatalf("unexpected headers: %#v", headers)
	}
}
