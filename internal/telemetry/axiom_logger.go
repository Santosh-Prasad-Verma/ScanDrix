package telemetry

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

type logSinkTarget struct {
	endpoint string
	token    string
}

type asyncLogShipper struct {
	service string
	targets []logSinkTarget
	client  *http.Client
	ch      chan map[string]any
	wg      sync.WaitGroup
	once    sync.Once
	done    chan struct{}
}

// NewConfiguredJSONLogger creates a JSON slog.Logger writing to os.Stdout and, when
// AXIOM_INGEST_TOKEN + AXIOM_LOGS_DATASET (or BETTERSTACK_SOURCE_TOKEN) are set,
// also asynchronously batches structured logs to Axiom / Better Stack Telemetry.
func NewConfiguredJSONLogger(serviceName string, opts *slog.HandlerOptions) (*slog.Logger, func(context.Context)) {
	if opts == nil {
		opts = &slog.HandlerOptions{Level: slog.LevelInfo}
	}
	stdoutHandler := slog.NewJSONHandler(os.Stdout, opts)

	targets := resolveLogTargetsFromEnv()
	if len(targets) == 0 {
		return slog.New(stdoutHandler), func(context.Context) {}
	}

	shipper := newAsyncLogShipper(serviceName, targets)
	return slog.New(&fanoutSlogHandler{
		primary: stdoutHandler,
		shipper: shipper,
		level:   opts.Level,
	}), shipper.Shutdown
}

func resolveLogTargetsFromEnv() []logSinkTarget {
	var targets []logSinkTarget

	axiomToken := strings.TrimSpace(os.Getenv("AXIOM_INGEST_TOKEN"))
	axiomLogsDataset := strings.TrimSpace(os.Getenv("AXIOM_LOGS_DATASET"))
	if axiomToken != "" && axiomLogsDataset != "" {
		base := strings.TrimRight(strings.TrimSpace(os.Getenv("AXIOM_ENDPOINT")), "/")
		if base == "" {
			base = "https://us-east-1.aws.edge.axiom.co"
		}
		targets = append(targets, logSinkTarget{
			endpoint: base + "/v1/ingest/" + axiomLogsDataset,
			token:    axiomToken,
		})
	}

	bsToken := strings.TrimSpace(os.Getenv("BETTERSTACK_SOURCE_TOKEN"))
	if bsToken != "" {
		bsEndpoint := strings.TrimRight(strings.TrimSpace(os.Getenv("BETTERSTACK_LOGS_ENDPOINT")), "/")
		if bsEndpoint == "" {
			bsEndpoint = "https://in.logs.betterstack.com"
		}
		targets = append(targets, logSinkTarget{
			endpoint: bsEndpoint,
			token:    bsToken,
		})
	}

	return targets
}

func newAsyncLogShipper(service string, targets []logSinkTarget) *asyncLogShipper {
	s := &asyncLogShipper{
		service: service,
		targets: targets,
		client:  &http.Client{Timeout: 5 * time.Second},
		ch:      make(chan map[string]any, 512),
		done:    make(chan struct{}),
	}
	s.wg.Add(1)
	go s.run()
	return s
}

func (s *asyncLogShipper) enqueue(entry map[string]any) {
	select {
	case <-s.done:
		return
	default:
	}
	select {
	case s.ch <- entry:
	default:
		// Drop rather than blocking request paths if downstream log sink stalls.
	}
}

func (s *asyncLogShipper) run() {
	defer s.wg.Done()
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()

	batch := make([]map[string]any, 0, 50)
	flush := func() {
		if len(batch) == 0 {
			return
		}
		s.postBatch(batch)
		batch = batch[:0]
	}

	for {
		select {
		case entry := <-s.ch:
			batch = append(batch, entry)
			if len(batch) >= 50 {
				flush()
			}
		case <-ticker.C:
			flush()
		case <-s.done:
			for {
				select {
				case entry := <-s.ch:
					batch = append(batch, entry)
					if len(batch) >= 50 {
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

func (s *asyncLogShipper) postBatch(batch []map[string]any) {
	payload, err := json.Marshal(batch)
	if err != nil {
		return
	}
	for _, target := range s.targets {
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, target.endpoint, bytes.NewReader(payload))
		if err != nil {
			cancel()
			continue
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+target.token)
		resp, err := s.client.Do(req)
		if err == nil {
			_ = resp.Body.Close()
		}
		cancel()
	}
}

func (s *asyncLogShipper) Shutdown(ctx context.Context) {
	s.once.Do(func() {
		close(s.done)
	})
	finished := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(finished)
	}()
	select {
	case <-finished:
	case <-ctx.Done():
	}
}

type fanoutSlogHandler struct {
	primary slog.Handler
	shipper *asyncLogShipper
	level   slog.Leveler
	attrs   []slog.Attr
	groups  []string
}

func (h *fanoutSlogHandler) Enabled(ctx context.Context, lvl slog.Level) bool {
	return h.primary.Enabled(ctx, lvl)
}

func (h *fanoutSlogHandler) Handle(ctx context.Context, r slog.Record) error {
	err := h.primary.Handle(ctx, r)

	entry := map[string]any{
		"_time":   r.Time.UTC().Format(time.RFC3339Nano),
		"dt":      r.Time.UTC().Format(time.RFC3339Nano),
		"service": h.shipper.service,
		"level":   strings.ToLower(r.Level.String()),
		"message": r.Message,
	}

	prefix := ""
	if len(h.groups) > 0 {
		prefix = strings.Join(h.groups, ".") + "."
	}
	for _, a := range h.attrs {
		addRedactedAttr(entry, prefix, a)
	}
	r.Attrs(func(a slog.Attr) bool {
		addRedactedAttr(entry, prefix, a)
		return true
	})

	h.shipper.enqueue(entry)
	return err
}

func (h *fanoutSlogHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	merged := make([]slog.Attr, 0, len(h.attrs)+len(attrs))
	merged = append(merged, h.attrs...)
	merged = append(merged, attrs...)
	return &fanoutSlogHandler{
		primary: h.primary.WithAttrs(attrs),
		shipper: h.shipper,
		level:   h.level,
		attrs:   merged,
		groups:  h.groups,
	}
}

func (h *fanoutSlogHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	nextGroups := make([]string, 0, len(h.groups)+1)
	nextGroups = append(nextGroups, h.groups...)
	nextGroups = append(nextGroups, name)
	return &fanoutSlogHandler{
		primary: h.primary.WithGroup(name),
		shipper: h.shipper,
		level:   h.level,
		attrs:   h.attrs,
		groups:  nextGroups,
	}
}

func addRedactedAttr(dst map[string]any, prefix string, a slog.Attr) {
	if a.Key == "" {
		return
	}
	val := a.Value.Resolve()
	if val.Kind() == slog.KindGroup {
		subPrefix := prefix + a.Key + "."
		for _, sub := range val.Group() {
			addRedactedAttr(dst, subPrefix, sub)
		}
		return
	}
	fullKey := prefix + a.Key
	if isSensitiveLogKey(fullKey) {
		dst[fullKey] = "[REDACTED]"
		return
	}
	dst[fullKey] = val.Any()
}

func isSensitiveLogKey(key string) bool {
	lower := strings.ToLower(key)
	for _, fragment := range []string{"password", "secret", "token", "api_key", "apikey", "authorization", "private_key", "dsn"} {
		if strings.Contains(lower, fragment) {
			return true
		}
	}
	return false
}
