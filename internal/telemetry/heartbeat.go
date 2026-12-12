package telemetry

import (
	"context"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// StartHeartbeatLoop launches a non-blocking periodic heartbeat pinger (e.g., for Better Stack
// cron/uptime heartbeats) whenever rawURL is non-empty and valid. Never logs the raw URL because
// Better Stack heartbeat URLs embed a capability token in their path.
func StartHeartbeatLoop(ctx context.Context, component, rawURL string, interval time.Duration) {
	parsed, ok := validateHeartbeatURL(rawURL)
	if !ok {
		return
	}
	if interval <= 0 {
		interval = 60 * time.Second
	}

	client := &http.Client{Timeout: 5 * time.Second}
	target := parsed.String()

	go func() {
		pingOnce(ctx, client, component, target)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				pingOnce(ctx, client, component, target)
			}
		}
	}()
	slog.Info("Heartbeat monitor enabled", "component", component, "interval_sec", int(interval.Seconds()))
}

func validateHeartbeatURL(rawURL string) (*url.URL, bool) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return nil, false
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Host == "" {
		return nil, false
	}
	scheme := strings.ToLower(parsed.Scheme)
	host := strings.ToLower(parsed.Hostname())
	if scheme == "https" {
		return parsed, true
	}
	if scheme == "http" && (host == "127.0.0.1" || host == "localhost" || host == "::1") {
		return parsed, true
	}
	return nil, false
}

func pingOnce(ctx context.Context, client *http.Client, component, target string) {
	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, target, nil)
	if err != nil {
		return
	}
	resp, err := client.Do(req)
	if err != nil {
		slog.Debug("Heartbeat ping failed", "component", component, "error", err.Error())
		return
	}
	_ = resp.Body.Close()
	if resp.StatusCode >= 400 {
		slog.Debug("Heartbeat endpoint returned non-2xx", "component", component, "status", resp.StatusCode)
	}
}
