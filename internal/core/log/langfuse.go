package log

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"
)

// LangfuseConfig holds the configuration for Langfuse LLM trace and observability streaming.
type LangfuseConfig struct {
	PublicKey      string
	SecretKey      string
	Host           string
	TracingEnabled bool
	FlushInterval  time.Duration
	BatchSize      int
}

// LangfuseSpan represents a trace span emitted during LLM interactions.
type LangfuseSpan struct {
	ID            string                 `json:"id"`
	TraceID       string                 `json:"traceId"`
	Name          string                 `json:"name"`
	StartTime     time.Time              `json:"startTime"`
	EndTime       *time.Time             `json:"endTime,omitempty"`
	Input         interface{}            `json:"input,omitempty"`
	Output        interface{}            `json:"output,omitempty"`
	Metadata      map[string]interface{} `json:"metadata,omitempty"`
	Level         string                 `json:"level,omitempty"`
	StatusMessage string                 `json:"statusMessage,omitempty"`
}

// LangfuseManager coordinates Langfuse span capture, batching, and graceful flushing.
type LangfuseManager struct {
	mu            sync.Mutex
	cfg           LangfuseConfig
	buffer        []*LangfuseSpan
	httpClient    *http.Client
	stopChan      chan struct{}
	flushTicker   *time.Ticker
	logger        *StructuredLogger
	isInitialized bool
}

var (
	defaultLangfuseManager *LangfuseManager
	langfuseOnce           sync.Once
)

// ShouldTraceLangfuse returns true if Langfuse tracing is enabled via environment variables.
func ShouldTraceLangfuse() bool {
	return os.Getenv("LANGFUSE_TRACING") == "true" &&
		os.Getenv("LANGFUSE_PUBLIC_KEY") != "" &&
		os.Getenv("LANGFUSE_SECRET_KEY") != ""
}

// GetLangfuseManager returns the singleton LangfuseManager instance.
func GetLangfuseManager() *LangfuseManager {
	langfuseOnce.Do(func() {
		cfg := LangfuseConfig{
			PublicKey:      os.Getenv("LANGFUSE_PUBLIC_KEY"),
			SecretKey:      os.Getenv("LANGFUSE_SECRET_KEY"),
			Host:           os.Getenv("LANGFUSE_HOST"),
			TracingEnabled: ShouldTraceLangfuse(),
			FlushInterval:  5 * time.Second,
			BatchSize:      100,
		}
		if cfg.Host == "" {
			cfg.Host = "https://cloud.langfuse.com"
		}
		defaultLangfuseManager = NewLangfuseManager(cfg)
	})
	return defaultLangfuseManager
}

// NewLangfuseManager creates a new LangfuseManager with the provided configuration.
func NewLangfuseManager(cfg LangfuseConfig) *LangfuseManager {
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = 100
	}
	if cfg.FlushInterval <= 0 {
		cfg.FlushInterval = 5 * time.Second
	}
	lm := &LangfuseManager{
		cfg:           cfg,
		buffer:        make([]*LangfuseSpan, 0, cfg.BatchSize),
		httpClient:    &http.Client{Timeout: 5 * time.Second},
		stopChan:      make(chan struct{}),
		logger:        CreateLogger("LangfuseManager"),
		isInitialized: true,
	}

	if cfg.TracingEnabled {
		lm.flushTicker = time.NewTicker(cfg.FlushInterval)
		go lm.runFlushLoop()
		lm.installGracefulShutdown()
	}

	return lm
}

func (lm *LangfuseManager) runFlushLoop() {
	for {
		select {
		case <-lm.flushTicker.C:
			_ = lm.Flush(context.Background())
		case <-lm.stopChan:
			return
		}
	}
}

func (lm *LangfuseManager) installGracefulShutdown() {
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGTERM, syscall.SIGINT)
	go func() {
		<-sigChan
		_ = lm.Shutdown(context.Background())
	}()
}

// RecordSpan buffers an LLM observation span.
func (lm *LangfuseManager) RecordSpan(span *LangfuseSpan) {
	if !lm.cfg.TracingEnabled || span == nil {
		return
	}

	lm.mu.Lock()
	lm.buffer = append(lm.buffer, span)
	shouldFlush := len(lm.buffer) >= lm.cfg.BatchSize
	lm.mu.Unlock()

	if shouldFlush {
		_ = lm.Flush(context.Background())
	}
}

type langfuseIngestionEvent struct {
	ID        string                 `json:"id"`
	Type      string                 `json:"type"`
	Timestamp string                 `json:"timestamp"`
	Body      map[string]interface{} `json:"body"`
}

// Flush dispatches all buffered spans to the remote Langfuse ingestion API.
func (lm *LangfuseManager) Flush(ctx context.Context) error {
	lm.mu.Lock()
	if len(lm.buffer) == 0 {
		lm.mu.Unlock()
		return nil
	}
	spansToFlush := lm.buffer
	lm.buffer = make([]*LangfuseSpan, 0, lm.cfg.BatchSize)
	lm.mu.Unlock()

	host := strings.TrimRight(strings.TrimSpace(lm.cfg.Host), "/")
	pubKey := strings.TrimSpace(lm.cfg.PublicKey)
	secKey := strings.TrimSpace(lm.cfg.SecretKey)
	if host == "" || pubKey == "" || secKey == "" {
		return nil
	}

	batch := make([]langfuseIngestionEvent, 0, len(spansToFlush))
	for _, sp := range spansToFlush {
		if sp == nil {
			continue
		}
		ts := sp.StartTime.UTC()
		if ts.IsZero() {
			ts = time.Now().UTC()
		}
		body := map[string]interface{}{
			"id":        sp.ID,
			"traceId":   sp.TraceID,
			"name":      sp.Name,
			"startTime": ts.Format(time.RFC3339Nano),
		}
		if sp.EndTime != nil {
			body["endTime"] = sp.EndTime.UTC().Format(time.RFC3339Nano)
		}
		sanitizer := NewObservabilityService()
		if sp.Input != nil {
			body["input"] = sanitizeLangfuseValue(sanitizer, sp.Input)
		}
		if sp.Output != nil {
			body["output"] = sanitizeLangfuseValue(sanitizer, sp.Output)
		}
		if sp.Metadata != nil {
			body["metadata"] = sanitizer.SanitizeMetadata(sp.Metadata)
		}
		if sp.Level != "" {
			body["level"] = sp.Level
		}
		if sp.StatusMessage != "" {
			body["statusMessage"] = sanitizer.SanitizeString(sp.StatusMessage)
		}
		batch = append(batch, langfuseIngestionEvent{
			ID:        sp.ID,
			Type:      "span-create",
			Timestamp: ts.Format(time.RFC3339Nano),
			Body:      body,
		})
	}
	if len(batch) == 0 {
		return nil
	}

	payload, err := json.Marshal(map[string]interface{}{"batch": batch})
	if err != nil {
		return fmt.Errorf("langfuse marshal batch: %w", err)
	}

	if ctx == nil {
		ctx = context.Background()
	}
	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, host+"/api/public/ingestion", bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("langfuse request init: %w", err)
	}
	req.SetBasicAuth(pubKey, secKey)
	req.Header.Set("Content-Type", "application/json")

	resp, err := lm.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("langfuse batch dispatch failed: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("langfuse batch dispatch returned status %d", resp.StatusCode)
	}

	lm.logger.Debug(LogArguments{
		Message: "Flushed Langfuse spans",
		Context: "LangfuseManager",
		Metadata: map[string]interface{}{
			"count": len(batch),
		},
	})
	return nil
}

// Shutdown gracefully drains all buffered spans and halts the background ticker.
func (lm *LangfuseManager) Shutdown(ctx context.Context) error {
	lm.mu.Lock()
	if !lm.isInitialized {
		lm.mu.Unlock()
		return nil
	}
	lm.isInitialized = false
	if lm.flushTicker != nil {
		lm.flushTicker.Stop()
	}
	close(lm.stopChan)
	lm.mu.Unlock()

	return lm.Flush(ctx)
}

func sanitizeLangfuseValue(obs *ObservabilityService, v any) any {
	switch val := v.(type) {
	case string:
		return obs.SanitizeString(val)
	case map[string]interface{}:
		return obs.SanitizeMetadata(val)
	case []interface{}:
		out := make([]interface{}, len(val))
		for i, elem := range val {
			out[i] = sanitizeLangfuseValue(obs, elem)
		}
		return out
	default:
		return v
	}
}
