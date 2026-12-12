package observability

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// MemoryExporter retains exported spans in memory, primarily for unit testing and local inspection.
type MemoryExporter struct {
	mu    sync.RWMutex
	spans []*SpanData
}

// NewMemoryExporter instantiates an in-memory exporter.
func NewMemoryExporter() *MemoryExporter {
	return &MemoryExporter{
		spans: make([]*SpanData, 0, 64),
	}
}

func (m *MemoryExporter) Export(ctx context.Context, spans []*SpanData) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, s := range spans {
		m.spans = append(m.spans, s)
	}
	return nil
}

func (m *MemoryExporter) ForceFlush(ctx context.Context) error {
	return nil
}

func (m *MemoryExporter) Shutdown(ctx context.Context) error {
	return nil
}

// GetSpans returns a defensive copy of all captured spans.
func (m *MemoryExporter) GetSpans() []*SpanData {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]*SpanData, len(m.spans))
	copy(out, m.spans)
	return out
}

// Clear resets the accumulated spans.
func (m *MemoryExporter) Clear() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.spans = m.spans[:0]
}

// OTLPExporter sends spans to an OpenTelemetry Collector HTTP endpoint (e.g., /v1/traces).
type OTLPExporter struct {
	endpoint string
	headers  map[string]string
	client   *http.Client
}

// OTLPConfig configures the OTLPExporter.
type OTLPConfig struct {
	Endpoint string
	Headers  map[string]string
	Timeout  time.Duration
}

// NewOTLPExporter instantiates an OTLP HTTP exporter.
func NewOTLPExporter(cfg OTLPConfig) *OTLPExporter {
	if cfg.Timeout == 0 {
		cfg.Timeout = 10 * time.Second
	}
	if cfg.Endpoint == "" {
		cfg.Endpoint = "http://localhost:4318/v1/traces"
	}
	return &OTLPExporter{
		endpoint: cfg.Endpoint,
		headers:  cfg.Headers,
		client: &http.Client{
			Timeout: cfg.Timeout,
		},
	}
}

func (e *OTLPExporter) Export(ctx context.Context, spans []*SpanData) error {
	if len(spans) == 0 {
		return nil
	}

	var resourceAttrs []map[string]any
	if len(spans[0].Resource) > 0 {
		resourceAttrs = encodeOTLPAttributes(spans[0].Resource)
	}

	otlpSpans := make([]map[string]any, 0, len(spans))
	for _, s := range spans {
		if s == nil {
			continue
		}
		item := map[string]any{
			"traceId":           s.Context.TraceID,
			"spanId":            s.Context.SpanID,
			"name":              s.Name,
			"kind":              otlpSpanKind(s.Kind),
			"startTimeUnixNano": strconv.FormatInt(s.StartTime.UnixNano(), 10),
			"endTimeUnixNano":   strconv.FormatInt(s.EndTime.UnixNano(), 10),
			"status":            otlpSpanStatus(s.Status),
		}
		if s.ParentSpanID != "" {
			item["parentSpanId"] = s.ParentSpanID
		}
		if len(s.Attributes) > 0 {
			item["attributes"] = encodeOTLPAttributeMap(s.Attributes)
		}
		if len(s.Events) > 0 {
			events := make([]map[string]any, 0, len(s.Events))
			for _, ev := range s.Events {
				evObj := map[string]any{
					"timeUnixNano": strconv.FormatInt(ev.Timestamp.UnixNano(), 10),
					"name":         ev.Name,
				}
				if len(ev.Attributes) > 0 {
					evObj["attributes"] = encodeOTLPAttributeMap(ev.Attributes)
				}
				events = append(events, evObj)
			}
			item["events"] = events
		}
		otlpSpans = append(otlpSpans, item)
	}

	resourceSpan := map[string]any{
		"scopeSpans": []map[string]any{
			{
				"scope": map[string]any{
					"name":    "scandrix-go",
					"version": "1.0.0",
				},
				"spans": otlpSpans,
			},
		},
	}
	if len(resourceAttrs) > 0 {
		resourceSpan["resource"] = map[string]any{"attributes": resourceAttrs}
	}

	payload, err := json.Marshal(map[string]any{
		"resourceSpans": []map[string]any{resourceSpan},
	})
	if err != nil {
		return fmt.Errorf("failed to marshal otlp spans: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.endpoint, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("failed to create otlp http request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")
	for k, v := range e.headers {
		req.Header.Set(k, v)
	}

	resp, err := e.client.Do(req)
	if err != nil {
		return fmt.Errorf("otlp http post failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		snippetBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		snippet := strings.TrimSpace(string(snippetBytes))
		if snippet != "" {
			return fmt.Errorf("otlp collector returned status %d: %s", resp.StatusCode, snippet)
		}
		return fmt.Errorf("otlp collector returned non-2xx status: %d", resp.StatusCode)
	}
	_, _ = io.Copy(io.Discard, resp.Body)

	return nil
}

func otlpSpanKind(kind SpanKind) int {
	switch kind {
	case SpanKindServer:
		return 2
	case SpanKindClient:
		return 3
	case SpanKindProducer:
		return 4
	case SpanKindConsumer:
		return 5
	default:
		return 1
	}
}

func otlpSpanStatus(status SpanStatus) map[string]any {
	code := 0
	switch status.Code {
	case StatusOK:
		code = 1
	case StatusError:
		code = 2
	}
	out := map[string]any{"code": code}
	if status.Description != "" {
		out["message"] = status.Description
	}
	return out
}

func encodeOTLPAttributes(attrs map[string]string) []map[string]any {
	out := make([]map[string]any, 0, len(attrs))
	for k, v := range attrs {
		out = append(out, map[string]any{
			"key":   k,
			"value": map[string]any{"stringValue": v},
		})
	}
	return out
}

func encodeOTLPAttributeMap(attrs map[string]any) []map[string]any {
	out := make([]map[string]any, 0, len(attrs))
	for k, v := range attrs {
		out = append(out, map[string]any{
			"key":   k,
			"value": encodeOTLPValue(v),
		})
	}
	return out
}

func encodeOTLPValue(v any) map[string]any {
	switch val := v.(type) {
	case bool:
		return map[string]any{"boolValue": val}
	case int:
		return map[string]any{"intValue": strconv.Itoa(val)}
	case int32:
		return map[string]any{"intValue": strconv.FormatInt(int64(val), 10)}
	case int64:
		return map[string]any{"intValue": strconv.FormatInt(val, 10)}
	case float32:
		return map[string]any{"doubleValue": float64(val)}
	case float64:
		return map[string]any{"doubleValue": val}
	case []string:
		items := make([]map[string]any, 0, len(val))
		for _, item := range val {
			items = append(items, map[string]any{"stringValue": item})
		}
		return map[string]any{"arrayValue": map[string]any{"values": items}}
	case string:
		return map[string]any{"stringValue": val}
	default:
		return map[string]any{"stringValue": fmt.Sprint(val)}
	}
}

func (e *OTLPExporter) ForceFlush(ctx context.Context) error {
	return nil
}

func (e *OTLPExporter) Shutdown(ctx context.Context) error {
	return nil
}

// PostgresTelemetryExporter persists span telemetry into Supabase PostgreSQL JSONB tables.
type PostgresTelemetryExporter struct {
	db *sql.DB
}

// NewPostgresTelemetryExporter creates a Postgres JSONB telemetry exporter.
func NewPostgresTelemetryExporter(db *sql.DB) *PostgresTelemetryExporter {
	return &PostgresTelemetryExporter{db: db}
}

func (p *PostgresTelemetryExporter) Export(ctx context.Context, spans []*SpanData) error {
	if p.db == nil || len(spans) == 0 {
		return nil
	}

	const query = `
		INSERT INTO telemetry_spans (
			trace_id, span_id, parent_span_id, name, kind,
			start_time, end_time, duration_ms, status_code,
			status_description, attributes, events, resource
		) VALUES (
			$1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13
		) ON CONFLICT (trace_id, span_id) DO NOTHING;
	`

	for _, s := range spans {
		attrsJSON, _ := json.Marshal(s.Attributes)
		eventsJSON, _ := json.Marshal(s.Events)
		resJSON, _ := json.Marshal(s.Resource)

		_, err := p.db.ExecContext(
			ctx, query,
			s.Context.TraceID,
			s.Context.SpanID,
			s.ParentSpanID,
			s.Name,
			string(s.Kind),
			s.StartTime,
			s.EndTime,
			s.DurationMs,
			string(s.Status.Code),
			s.Status.Description,
			attrsJSON,
			eventsJSON,
			resJSON,
		)
		if err != nil {
			return fmt.Errorf("failed to persist span %s: %w", s.Context.SpanID, err)
		}
	}

	return nil
}

func (p *PostgresTelemetryExporter) ForceFlush(ctx context.Context) error {
	return nil
}

func (p *PostgresTelemetryExporter) Shutdown(ctx context.Context) error {
	return nil
}

// BatchSpanProcessor implements SpanProcessor with buffering and background periodic flushing.
type BatchSpanProcessor struct {
	exporter      SpanExporter
	queue         chan *SpanData
	maxBatchSize  int
	flushInterval time.Duration
	stopCh        chan struct{}
	doneCh        chan struct{}
	mu            sync.Mutex
	stopped       bool
}

// BatchProcessorConfig configures the BatchSpanProcessor.
type BatchProcessorConfig struct {
	MaxQueueSize  int
	MaxBatchSize  int
	FlushInterval time.Duration
}

// NewBatchSpanProcessor instantiates a concurrent background batch span processor.
func NewBatchSpanProcessor(exporter SpanExporter, cfg ...func(*BatchProcessorConfig)) *BatchSpanProcessor {
	c := BatchProcessorConfig{
		MaxQueueSize:  2048,
		MaxBatchSize:  512,
		FlushInterval: 3 * time.Second,
	}
	for _, fn := range cfg {
		fn(&c)
	}

	b := &BatchSpanProcessor{
		exporter:      exporter,
		queue:         make(chan *SpanData, c.MaxQueueSize),
		maxBatchSize:  c.MaxBatchSize,
		flushInterval: c.FlushInterval,
		stopCh:        make(chan struct{}),
		doneCh:        make(chan struct{}),
	}

	go b.worker()
	return b
}

func (b *BatchSpanProcessor) OnStart(parent context.Context, span Span) {}

func (b *BatchSpanProcessor) OnEnd(span *SpanData) {
	if span == nil {
		return
	}
	b.mu.Lock()
	if b.stopped {
		b.mu.Unlock()
		return
	}
	b.mu.Unlock()

	select {
	case b.queue <- span:
	default:
		// Queue full, drop span to prevent memory bloat
	}
}

func (b *BatchSpanProcessor) worker() {
	defer close(b.doneCh)
	ticker := time.NewTicker(b.flushInterval)
	defer ticker.Stop()

	batch := make([]*SpanData, 0, b.maxBatchSize)
	var lastErrLog time.Time

	flush := func() {
		if len(batch) == 0 {
			return
		}
		toExport := make([]*SpanData, len(batch))
		copy(toExport, batch)
		batch = batch[:0]

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := b.exporter.Export(ctx, toExport); err != nil {
			now := time.Now()
			if lastErrLog.IsZero() || now.Sub(lastErrLog) >= 30*time.Second {
				lastErrLog = now
				slog.Warn("OTLP span batch export failed", "spans", len(toExport), "error", err.Error())
			}
		}
		cancel()
	}

	for {
		select {
		case s := <-b.queue:
			batch = append(batch, s)
			if len(batch) >= b.maxBatchSize {
				flush()
			}
		case <-ticker.C:
			flush()
		case <-b.stopCh:
			// Drain remaining in queue
			for {
				select {
				case s := <-b.queue:
					batch = append(batch, s)
					if len(batch) >= b.maxBatchSize {
						flush()
					}
				default:
					flush()
					return
				}
			}
		}
	}
}

func (b *BatchSpanProcessor) ForceFlush(ctx context.Context) error {
	return b.exporter.ForceFlush(ctx)
}

func (b *BatchSpanProcessor) Shutdown(ctx context.Context) error {
	b.mu.Lock()
	if b.stopped {
		b.mu.Unlock()
		return nil
	}
	b.stopped = true
	close(b.stopCh)
	b.mu.Unlock()

	select {
	case <-b.doneCh:
		return b.exporter.Shutdown(ctx)
	case <-ctx.Done():
		return errors.New("timeout waiting for batch processor shutdown")
	}
}
