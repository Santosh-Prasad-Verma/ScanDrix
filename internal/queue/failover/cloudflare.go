package failover

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"
)

const defaultCloudflareAPIBaseURL = "https://api.cloudflare.com/client/v4"

// CloudflareConfig configures Cloudflare Queues REST publish + HTTP Pull consumer.
type CloudflareConfig struct {
	BaseURL      string
	AccountID    string
	QueueID      string
	APIToken     string
	PollInterval time.Duration
	HTTPClient   *http.Client
}

// CloudflarePulledMessage represents one leased message from POST .../messages/pull.
type CloudflarePulledMessage struct {
	ID          string          `json:"id"`
	Body        json.RawMessage `json:"body"`
	Attempts    int             `json:"attempts"`
	TimestampMs int64           `json:"timestamp_ms"`
	LeaseID     string          `json:"lease_id"`
}

// CloudflareClient communicates with Cloudflare Queues HTTP v4 API.
type CloudflareClient struct {
	baseURL    string
	accountID  string
	queueID    string
	apiToken   string
	httpClient *http.Client
}

// NewCloudflareClient initializes a Cloudflare Queues REST client.
func NewCloudflareClient(cfg CloudflareConfig) *CloudflareClient {
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if baseURL == "" {
		baseURL = defaultCloudflareAPIBaseURL
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	return &CloudflareClient{
		baseURL:    baseURL,
		accountID:  strings.TrimSpace(cfg.AccountID),
		queueID:    strings.TrimSpace(cfg.QueueID),
		apiToken:   strings.TrimSpace(cfg.APIToken),
		httpClient: client,
	}
}

func (c *CloudflareClient) queueEndpoint(suffix string) string {
	return fmt.Sprintf("%s/accounts/%s/queues/%s%s", c.baseURL, c.accountID, c.queueID, suffix)
}

func (c *CloudflareClient) doJSON(ctx context.Context, suffix string, reqPayload any, out any) error {
	raw, err := json.Marshal(reqPayload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.queueEndpoint(suffix), bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.apiToken)
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	if err != nil {
		return fmt.Errorf("read cloudflare response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("cloudflare queues %s rejected (HTTP %d): %s", suffix, resp.StatusCode, strings.TrimSpace(string(respBytes)))
	}

	var envelopeCheck struct {
		Success bool `json:"success"`
		Errors  []struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(respBytes, &envelopeCheck); err == nil && !envelopeCheck.Success && len(envelopeCheck.Errors) > 0 {
		return fmt.Errorf("cloudflare queues API error (%d): %s", envelopeCheck.Errors[0].Code, envelopeCheck.Errors[0].Message)
	}

	if out != nil {
		if err := json.Unmarshal(respBytes, out); err != nil {
			return fmt.Errorf("decode cloudflare queues response: %w", err)
		}
	}
	return nil
}

// SendMessage publishes a JSON envelope into the configured Cloudflare Queue, honoring env.DelayMs up to 12h.
func (c *CloudflareClient) SendMessage(ctx context.Context, env Envelope) error {
	payload := map[string]any{
		"body": env,
	}
	if delaySeconds := clampDelaySeconds(env.DelayMs, 43200); delaySeconds > 0 {
		payload["delay_seconds"] = delaySeconds
	}
	return c.doJSON(ctx, "/messages", payload, nil)
}

// PullMessages leases up to batchSize messages using Cloudflare's HTTP pull consumer API.
func (c *CloudflareClient) PullMessages(ctx context.Context, batchSize, visibilityTimeoutMs int) ([]CloudflarePulledMessage, error) {
	if batchSize <= 0 {
		batchSize = 10
	}
	if visibilityTimeoutMs <= 0 {
		visibilityTimeoutMs = 60000
	}

	var parsed struct {
		Result struct {
			Messages []CloudflarePulledMessage `json:"messages"`
		} `json:"result"`
		Messages []CloudflarePulledMessage `json:"messages"`
	}
	err := c.doJSON(ctx, "/messages/pull", map[string]any{
		"batch_size":            batchSize,
		"visibility_timeout_ms": visibilityTimeoutMs,
	}, &parsed)
	if err != nil {
		return nil, err
	}
	if len(parsed.Result.Messages) > 0 {
		return parsed.Result.Messages, nil
	}
	return parsed.Messages, nil
}

// AckMessages acknowledges completed leases or explicitly requests delayed retry.
func (c *CloudflareClient) AckMessages(ctx context.Context, ackLeaseIDs, retryLeaseIDs []string) error {
	return c.AckMessagesWithDelay(ctx, ackLeaseIDs, retryLeaseIDs, 5)
}

// AckMessagesWithDelay acknowledges completed leases or extends/retries leases by delaySeconds.
func (c *CloudflareClient) AckMessagesWithDelay(ctx context.Context, ackLeaseIDs, retryLeaseIDs []string, delaySeconds int) error {
	if len(ackLeaseIDs) == 0 && len(retryLeaseIDs) == 0 {
		return nil
	}
	if delaySeconds < 0 {
		delaySeconds = 0
	} else if delaySeconds > 43200 {
		delaySeconds = 43200
	}
	acks := make([]map[string]string, 0, len(ackLeaseIDs))
	for _, id := range ackLeaseIDs {
		if id != "" {
			acks = append(acks, map[string]string{"lease_id": id})
		}
	}
	retries := make([]map[string]any, 0, len(retryLeaseIDs))
	for _, id := range retryLeaseIDs {
		if id != "" {
			retries = append(retries, map[string]any{"lease_id": id, "delay_seconds": delaySeconds})
		}
	}
	return c.doJSON(ctx, "/messages/ack", map[string]any{
		"acks":    acks,
		"retries": retries,
	}, nil)
}

// CloudflareProvider implements Fallback #3 using Cloudflare Queues REST API.
type CloudflareProvider struct {
	client *CloudflareClient
	wakeCh chan struct{}
}

// NewCloudflareProvider returns nil unless account ID, queue ID, and API token are all set.
func NewCloudflareProvider(cfg CloudflareConfig) *CloudflareProvider {
	if strings.TrimSpace(cfg.AccountID) == "" ||
		strings.TrimSpace(cfg.QueueID) == "" ||
		strings.TrimSpace(cfg.APIToken) == "" {
		return nil
	}
	return &CloudflareProvider{
		client: NewCloudflareClient(cfg),
		wakeCh: make(chan struct{}, 1),
	}
}

func (p *CloudflareProvider) Name() string {
	return "cloudflare_queues"
}

func (p *CloudflareProvider) Client() *CloudflareClient {
	return p.client
}

// WakeChannel signals local pull consumers immediately after a Cloudflare publish succeeds
// so idle pull intervals stay conservative (free tier: 10,000 ops/day) without delaying local jobs.
func (p *CloudflareProvider) WakeChannel() <-chan struct{} {
	if p == nil {
		return nil
	}
	return p.wakeCh
}

func (p *CloudflareProvider) Publish(ctx context.Context, env Envelope) error {
	if err := p.client.SendMessage(ctx, env); err != nil {
		return err
	}
	select {
	case p.wakeCh <- struct{}{}:
	default:
	}
	return nil
}

// CloudflarePoller runs an adaptive, free-tier-aware HTTP Pull consumer for Cloudflare Queues.
type CloudflarePoller struct {
	client            *CloudflareClient
	defaultTopic      string
	handler           EnvelopeHandler
	pollInterval      time.Duration
	visibilityTimeout time.Duration
	heartbeatInterval time.Duration
	maxConcurrency    int
	wakeCh            <-chan struct{}
	logger            *slog.Logger
	stopCh            chan struct{}
	stopOnce          sync.Once
	wg                sync.WaitGroup
}

// NewCloudflarePoller initializes a Cloudflare Queues pull consumer.
// If pollInterval <= 0, Start() is a no-op (use push-worker mode instead).
func NewCloudflarePoller(
	client *CloudflareClient,
	defaultTopic string,
	pollInterval time.Duration,
	wakeCh <-chan struct{},
	handler EnvelopeHandler,
	logger *slog.Logger,
) *CloudflarePoller {
	if logger == nil {
		logger = slog.Default()
	}
	return &CloudflarePoller{
		client:            client,
		defaultTopic:      strings.TrimSpace(defaultTopic),
		handler:           handler,
		pollInterval:      pollInterval,
		visibilityTimeout: 60 * time.Second,
		maxConcurrency:    4,
		wakeCh:            wakeCh,
		logger:            logger,
		stopCh:            make(chan struct{}),
	}
}

func (p *CloudflarePoller) Start(ctx context.Context) {
	if p == nil || p.client == nil || p.handler == nil || p.pollInterval <= 0 {
		return
	}
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		p.logger.Info("Starting Cloudflare Queues HTTP pull consumer", "interval", p.pollInterval.String())

		backoff := p.pollInterval
		maxBackoff := 2 * time.Minute
		if p.pollInterval > maxBackoff {
			maxBackoff = p.pollInterval
		}

		visMs := int(p.visibilityTimeout.Milliseconds())
		if visMs <= 0 {
			visMs = 60000
		}

		for {
			msgs, err := p.client.PullMessages(ctx, 10, visMs)
			if err != nil {
				if !errors.Is(err, context.Canceled) {
					p.logger.Warn("Cloudflare Queues pull failed, backing off", "error", err, "retry_in", backoff.String())
				}
				if !p.wait(ctx, backoff) {
					return
				}
				if backoff < maxBackoff {
					backoff *= 2
					if backoff > maxBackoff {
						backoff = maxBackoff
					}
				}
				continue
			}

			if len(msgs) > 0 {
				backoff = 2 * time.Second
				p.processBatch(ctx, msgs)
				continue
			}

			backoff = p.pollInterval
			if !p.wait(ctx, backoff) {
				return
			}
		}
	}()
}

func (p *CloudflarePoller) effectiveVisibility() (timeout time.Duration, heartbeat time.Duration) {
	timeout = p.visibilityTimeout
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	heartbeat = p.heartbeatInterval
	if heartbeat <= 0 {
		heartbeat = timeout / 3
	}
	if heartbeat <= 0 {
		heartbeat = 1 * time.Second
	}
	return timeout, heartbeat
}

func (p *CloudflarePoller) processBatch(ctx context.Context, msgs []CloudflarePulledMessage) {
	concurrency := p.maxConcurrency
	if concurrency <= 0 {
		concurrency = 4
	}
	visTimeout, hbInterval := p.effectiveVisibility()
	extendSecs := int(visTimeout.Seconds())
	if extendSecs < 1 {
		extendSecs = 60
	}

	var mu sync.Mutex
	var acks []string
	var retries []string

	sem := make(chan struct{}, concurrency)
	var batchWG sync.WaitGroup

	for _, m := range msgs {
		msg := m
		sem <- struct{}{}
		batchWG.Add(1)
		go func() {
			defer batchWG.Done()
			defer func() { <-sem }()

			bodyBytes := unwrapCloudflareBodyBytes(msg.Body)
			if len(bytes.TrimSpace(bodyBytes)) == 0 {
				p.logger.Warn("Dropping empty Cloudflare Queues payload", "msg_id", msg.ID)
				mu.Lock()
				acks = append(acks, msg.LeaseID)
				mu.Unlock()
				return
			}
			env, _ := UnwrapEnvelope(bodyBytes, p.defaultTopic)
			if len(bytes.TrimSpace(env.Payload)) == 0 {
				p.logger.Warn("Dropping empty unwrapped Cloudflare Queues payload", "msg_id", msg.ID)
				mu.Lock()
				acks = append(acks, msg.LeaseID)
				mu.Unlock()
				return
			}

			hbCtx, stopHB := context.WithCancel(ctx)
			var hbWG sync.WaitGroup
			if msg.LeaseID != "" {
				hbWG.Add(1)
				go func() {
					defer hbWG.Done()
					ticker := time.NewTicker(hbInterval)
					defer ticker.Stop()
					for {
						select {
						case <-hbCtx.Done():
							return
						case <-p.stopCh:
							return
						case <-ticker.C:
							if hbErr := p.client.AckMessagesWithDelay(hbCtx, nil, []string{msg.LeaseID}, extendSecs); hbErr != nil && !errors.Is(hbErr, context.Canceled) {
								p.logger.Warn("Cloudflare Queues lease extension failed", "msg_id", msg.ID, "error", hbErr)
							}
						}
					}
				}()
			}

			err := p.handler(ctx, env)
			stopHB()
			hbWG.Wait()

			mu.Lock()
			if err != nil {
				p.logger.Error("Failed handling Cloudflare Queues envelope; requesting retry", "msg_id", msg.ID, "topic", env.Topic, "error", err)
				retries = append(retries, msg.LeaseID)
			} else {
				acks = append(acks, msg.LeaseID)
			}
			mu.Unlock()
		}()
	}
	batchWG.Wait()

	if len(acks) > 0 || len(retries) > 0 {
		if ackErr := p.client.AckMessages(ctx, acks, retries); ackErr != nil {
			p.logger.Warn("Cloudflare Queues ack failed", "error", ackErr, "acks", len(acks), "retries", len(retries))
		}
	}
}

func unwrapCloudflareBodyBytes(raw json.RawMessage) []byte {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) > 0 && trimmed[0] == '"' {
		var str string
		if err := json.Unmarshal(trimmed, &str); err == nil {
			return []byte(str)
		}
	}
	return trimmed
}

func (p *CloudflarePoller) wait(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-p.stopCh:
		return false
	case <-p.wakeCh:
		return true
	case <-timer.C:
		return true
	}
}

func (p *CloudflarePoller) Stop() {
	if p == nil {
		return
	}
	p.stopOnce.Do(func() {
		close(p.stopCh)
	})
	p.wg.Wait()
}
