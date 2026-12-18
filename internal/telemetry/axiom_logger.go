package telemetry

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/scandrix/backend/internal/core/observability"
)

type logSinkTarget struct {
	name     string
	endpoint string
	token    string
	orgID    string
}

type asyncLogShipper struct {
	service    string
	instanceID string
	envName    string
	targets    []logSinkTarget
	client     *http.Client
	ch         chan map[string]any
	wg         sync.WaitGroup
	once       sync.Once
	done       chan struct{}
	errMu      sync.Mutex
	lastErrAt  time.Time
}

// NewConfiguredJSONLogger creates a JSON slog.Logger writing scrubbed JSON to os.Stdout
// and, when AXIOM_INGEST_TOKEN + AXIOM_LOGS_DATASET (or BETTERSTACK_SOURCE_TOKEN) are set,
// also asynchronously batches structured logs to Axiom / Better Stack Telemetry.
func NewConfiguredJSONLogger(serviceName string, opts *slog.HandlerOptions) (*slog.Logger, func(context.Context)) {
	if opts == nil {
		opts = &slog.HandlerOptions{Level: slog.LevelInfo}
	}
	stdoutHandler := slog.NewJSONHandler(os.Stdout, opts)
	sanitizer := observability.NewSanitizationProcessor()

	targets := resolveLogTargetsFromEnv()
	if len(targets) == 0 {
		return slog.New(&fanoutSlogHandler{
			primary:   stdoutHandler,
			sanitizer: sanitizer,
			level:     opts.Level,
		}), func(context.Context) {}
	}

	shipper := newAsyncLogShipper(serviceName, targets)
	return slog.New(&fanoutSlogHandler{
		primary:   stdoutHandler,
		shipper:   shipper,
		sanitizer: sanitizer,
		level:     opts.Level,
	}), shipper.Shutdown
}

func resolveTelemetryLogSinkMode() string {
	mode := strings.ToLower(strings.TrimSpace(os.Getenv("TELEMETRY_LOG_SINK")))
	switch mode {
	case "", "auto":
		return "auto"
	case "grafana", "betterstack", "axiom", "stdout":
		return mode
	default:
		_, _ = fmt.Fprintf(os.Stderr, "[telemetry] unknown TELEMETRY_LOG_SINK=%q; defaulting to auto\n", mode)
		return "auto"
	}
}

func resolveLogTargetsFromEnv() []logSinkTarget {
	mode := resolveTelemetryLogSinkMode()
	if mode == "grafana" || mode == "stdout" {
		return nil
	}

	var targets []logSinkTarget

	if mode == "auto" || mode == "axiom" {
		axiomToken := firstNonEmptyStr(os.Getenv("AXIOM_INGEST_TOKEN"), os.Getenv("AXIOM_API_TOKEN"), os.Getenv("AXIOM_TOKEN"))
		axiomLogsDataset := firstNonEmptyStr(os.Getenv("AXIOM_LOGS_DATASET"), os.Getenv("AXIOM_DATASET"))
		if axiomToken != "" && axiomLogsDataset != "" {
			base := strings.TrimRight(strings.TrimSpace(os.Getenv("AXIOM_ENDPOINT")), "/")
			if base == "" {
				base = "https://api.axiom.co"
			}
			targets = append(targets, logSinkTarget{
				name:     "axiom",
				endpoint: base + "/v1/ingest/" + axiomLogsDataset,
				token:    axiomToken,
				orgID:    strings.TrimSpace(os.Getenv("AXIOM_ORG_ID")),
			})
		} else if axiomToken != "" {
			_, _ = fmt.Fprintln(os.Stderr, "[telemetry] AXIOM token set without AXIOM_LOGS_DATASET (or AXIOM_DATASET); Axiom log shipping disabled")
		}
	}

	if mode == "auto" || mode == "betterstack" {
		bsToken := strings.TrimSpace(os.Getenv("BETTERSTACK_SOURCE_TOKEN"))
		if bsToken != "" {
			bsEndpoint := strings.TrimRight(strings.TrimSpace(os.Getenv("BETTERSTACK_LOGS_ENDPOINT")), "/")
			if bsEndpoint == "" {
				bsEndpoint = "https://in.logs.betterstack.com"
			}
			targets = append(targets, logSinkTarget{
				name:     "betterstack",
				endpoint: bsEndpoint,
				token:    bsToken,
			})
		}
	}

	return targets
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func newAsyncLogShipper(service string, targets []logSinkTarget) *asyncLogShipper {
	host, _ := os.Hostname()
	host = strings.TrimSpace(host)
	if host == "" {
		host = service
	}
	envName := firstNonEmptyStr(os.Getenv("APP_ENV"), os.Getenv("ENVIRONMENT"), os.Getenv("SCANDRIX_ENV"), "development")
	s := &asyncLogShipper{
		service:    service,
		instanceID: fmt.Sprintf("%s-%d", host, os.Getpid()),
		envName:    envName,
		targets:    targets,
		client:     &http.Client{Timeout: 5 * time.Second},
		ch:         make(chan map[string]any, 512),
		done:       make(chan struct{}),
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

func (s *asyncLogShipper) logShipErr(targetName, detail string) {
	s.errMu.Lock()
	now := time.Now()
	shouldLog := s.lastErrAt.IsZero() || now.Sub(s.lastErrAt) >= 30*time.Second
	if shouldLog {
		s.lastErrAt = now
	}
	s.errMu.Unlock()
	if shouldLog {
		_, _ = fmt.Fprintf(os.Stderr, "[telemetry] %s log push error (%s): %s\n", targetName, s.service, detail)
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
			s.logShipErr(target.name, err.Error())
			continue
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+target.token)
		if target.orgID != "" {
			req.Header.Set("X-Axiom-Org-Id", target.orgID)
		}
		resp, err := s.client.Do(req)
		if err != nil {
			cancel()
			s.logShipErr(target.name, err.Error())
			continue
		}
		if resp.StatusCode >= 300 {
			snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
			s.logShipErr(target.name, fmt.Sprintf("HTTP %d %s", resp.StatusCode, strings.TrimSpace(string(snippet))))
		} else {
			_, _ = io.Copy(io.Discard, resp.Body)
		}
		_ = resp.Body.Close()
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
	primary   slog.Handler
	shipper   *asyncLogShipper
	sanitizer *observability.SanitizationProcessor
	level     slog.Leveler
	attrs     []slog.Attr
	groups    []string
}

func (h *fanoutSlogHandler) ensureSanitizer() *observability.SanitizationProcessor {
	if h.sanitizer != nil {
		return h.sanitizer
	}
	return observability.NewSanitizationProcessor()
}

func (h *fanoutSlogHandler) Enabled(ctx context.Context, lvl slog.Level) bool {
	return h.primary.Enabled(ctx, lvl)
}

func (h *fanoutSlogHandler) Handle(ctx context.Context, r slog.Record) error {
	sanitizer := h.ensureSanitizer()
	cleanMsg := sanitizer.SanitizeString(r.Message)
	cleanRec := slog.NewRecord(r.Time, r.Level, cleanMsg, r.PC)

	var entry map[string]any
	if h.shipper != nil {
		entry = map[string]any{
			"_time":                  r.Time.UTC().Format(time.RFC3339Nano),
			"dt":                     r.Time.UTC().Format(time.RFC3339Nano),
			"service":                h.shipper.service,
			"service.name":           h.shipper.service,
			"service.instance.id":    h.shipper.instanceID,
			"deployment.environment": h.shipper.envName,
			"level":                  strings.ToLower(r.Level.String()),
			"message":                cleanMsg,
		}
		if sc, ok := observability.SpanContextFromContext(ctx); ok && sc.IsValid() {
			entry["trace_id"] = sc.TraceID
			entry["span_id"] = sc.SpanID
		}
	}

	prefix := ""
	if len(h.groups) > 0 {
		prefix = strings.Join(h.groups, ".") + "."
	}
	for _, a := range h.attrs {
		sanitized := sanitizeSlogAttr(sanitizer, prefix, a)
		if entry != nil {
			addAttrToEntry(entry, prefix, sanitized)
		}
	}
	r.Attrs(func(a slog.Attr) bool {
		sanitized := sanitizeSlogAttr(sanitizer, prefix, a)
		cleanRec.AddAttrs(sanitized)
		if entry != nil {
			addAttrToEntry(entry, prefix, sanitized)
		}
		return true
	})

	err := h.primary.Handle(ctx, cleanRec)
	if h.shipper != nil {
		h.shipper.enqueue(entry)
	}
	return err
}

func (h *fanoutSlogHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	sanitizer := h.ensureSanitizer()
	prefix := ""
	if len(h.groups) > 0 {
		prefix = strings.Join(h.groups, ".") + "."
	}
	sanitizedAttrs := make([]slog.Attr, 0, len(attrs))
	for _, a := range attrs {
		sanitizedAttrs = append(sanitizedAttrs, sanitizeSlogAttr(sanitizer, prefix, a))
	}

	merged := make([]slog.Attr, 0, len(h.attrs)+len(sanitizedAttrs))
	merged = append(merged, h.attrs...)
	merged = append(merged, sanitizedAttrs...)
	return &fanoutSlogHandler{
		primary:   h.primary.WithAttrs(sanitizedAttrs),
		shipper:   h.shipper,
		sanitizer: sanitizer,
		level:     h.level,
		attrs:     merged,
		groups:    h.groups,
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
		primary:   h.primary.WithGroup(name),
		shipper:   h.shipper,
		sanitizer: h.sanitizer,
		level:     h.level,
		attrs:     h.attrs,
		groups:    nextGroups,
	}
}

func sanitizeSlogAttr(sanitizer *observability.SanitizationProcessor, prefix string, a slog.Attr) slog.Attr {
	if a.Key == "" {
		return a
	}
	val := a.Value.Resolve()
	if val.Kind() == slog.KindGroup {
		subPrefix := prefix + a.Key + "."
		subs := val.Group()
		cleanSubs := make([]slog.Attr, 0, len(subs))
		for _, sub := range subs {
			cleanSubs = append(cleanSubs, sanitizeSlogAttr(sanitizer, subPrefix, sub))
		}
		return slog.Group(a.Key, attrsToAnySlice(cleanSubs)...)
	}
	fullKey := prefix + a.Key
	if isSensitiveLogKey(fullKey) || isSensitiveLogKey(a.Key) {
		return slog.String(a.Key, "[REDACTED]")
	}
	switch val.Kind() {
	case slog.KindString:
		return slog.String(a.Key, sanitizer.SanitizeString(val.String()))
	case slog.KindAny:
		return slog.Any(a.Key, sanitizer.SanitizeAny(val.Any()))
	default:
		return slog.Attr{Key: a.Key, Value: val}
	}
}

func attrsToAnySlice(attrs []slog.Attr) []any {
	out := make([]any, 0, len(attrs))
	for _, a := range attrs {
		out = append(out, a)
	}
	return out
}

func addAttrToEntry(dst map[string]any, prefix string, a slog.Attr) {
	if a.Key == "" {
		return
	}
	val := a.Value.Resolve()
	if val.Kind() == slog.KindGroup {
		subPrefix := prefix + a.Key + "."
		for _, sub := range val.Group() {
			addAttrToEntry(dst, subPrefix, sub)
		}
		return
	}
	dst[prefix+a.Key] = val.Any()
}

func isSensitiveLogKey(key string) bool {
	lower := strings.ToLower(key)
	for _, fragment := range []string{"password", "passwd", "secret", "token", "api_key", "apikey", "authorization", "private_key", "dsn", "cookie", "credential"} {
		if strings.Contains(lower, fragment) {
			return true
		}
	}
	return false
}
