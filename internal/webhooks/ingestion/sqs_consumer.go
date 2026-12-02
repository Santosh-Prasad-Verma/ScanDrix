// internal/webhooks/ingestion/sqs_consumer.go
package ingestion

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/scandrix/backend/pkg/models"
)

// SQSMessage represents a single event message pulled from AWS SQS FIFO.
type SQSMessage struct {
	MessageID      string
	ReceiptHandle  string
	Body           string
	DeliveryID     string
	EventType      string
	RepositoryName string
	IsCompressed   bool
}

// SQSAPI defines the minimal interface for receiving and deleting SQS messages.
type SQSAPI interface {
	ReceiveMessages(ctx context.Context, queueURL string, maxMessages int32, waitTimeSeconds int32) ([]SQSMessage, error)
	DeleteMessage(ctx context.Context, queueURL string, receiptHandle string) error
}

// EventEnqueuer defines the contract for ingesting parsed webhook events.
type EventEnqueuer interface {
	EnqueueRawEvent(ctx context.Context, provider models.SCMProvider, eventType string, body []byte, deliveryID string) error
}

// SQSConsumer drains webhook ingress payloads from an AWS SQS FIFO queue.
type SQSConsumer struct {
	client       SQSAPI
	enqueuer     EventEnqueuer
	queueURL     string
	pollInterval time.Duration
	logger       *slog.Logger
	stopCh       chan struct{}
	wg           sync.WaitGroup
}

// NewSQSConsumer creates a new asynchronous SQS FIFO queue consumer.
func NewSQSConsumer(
	client SQSAPI,
	enqueuer EventEnqueuer,
	queueURL string,
	logger *slog.Logger,
) *SQSConsumer {
	if logger == nil {
		logger = slog.Default()
	}
	return &SQSConsumer{
		client:       client,
		enqueuer:     enqueuer,
		queueURL:     queueURL,
		pollInterval: 1 * time.Second,
		logger:       logger,
		stopCh:       make(chan struct{}),
	}
}

// Start spawns the background worker drain loop.
func (c *SQSConsumer) Start(ctx context.Context) {
	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		c.logger.Info("Starting SQS FIFO webhook ingress drain loop", "queue", c.queueURL)

		currentBackoff := c.pollInterval
		const maxBackoff = 30 * time.Second

		for {
			select {
			case <-ctx.Done():
				c.logger.Info("Stopping SQS consumer (context canceled)")
				return
			case <-c.stopCh:
				c.logger.Info("Stopping SQS consumer (stop signal)")
				return
			default:
				messages, err := c.client.ReceiveMessages(ctx, c.queueURL, 10, 5)
				if err != nil {
					if !errors.Is(err, context.Canceled) {
						c.logger.Warn("Failed receiving messages from SQS", "error", err, "retry_in", currentBackoff.String())
					}
					select {
					case <-time.After(currentBackoff):
					case <-ctx.Done():
						return
					case <-c.stopCh:
						return
					}
					currentBackoff *= 2
					if currentBackoff > maxBackoff {
						currentBackoff = maxBackoff
					}
					continue
				}

				currentBackoff = c.pollInterval

				for _, msg := range messages {
					if err := c.processMessage(ctx, msg); err != nil {
						c.logger.Error("Failed processing SQS message, skipping deletion for retry", "msg_id", msg.MessageID, "error", err)
					} else {
						if delErr := c.client.DeleteMessage(ctx, c.queueURL, msg.ReceiptHandle); delErr != nil {
							c.logger.Warn("Failed deleting acknowledged SQS message", "msg_id", msg.MessageID, "error", delErr)
						}
					}
				}
			}
		}
	}()
}

// Stop gracefully shuts down the SQS polling loop.
func (c *SQSConsumer) Stop() {
	close(c.stopCh)
	c.wg.Wait()
}

// processMessage extracts, decompresses, and enqueues an SQS payload.
func (c *SQSConsumer) processMessage(ctx context.Context, msg SQSMessage) error {
	rawPayload, err := DecodeSQSBody(msg.Body, msg.IsCompressed)
	if err != nil {
		return fmt.Errorf("decode sqs body: %w", err)
	}

	eventType := msg.EventType
	if eventType == "" {
		eventType = "pull_request"
	}

	return c.enqueuer.EnqueueRawEvent(ctx, models.ProviderGitHub, eventType, rawPayload, msg.DeliveryID)
}

const maxSQSDecompressedBytes = 5 * 1024 * 1024

// DecodeSQSBody handles decompression and decoding of SQS payloads.
func DecodeSQSBody(body string, isCompressed bool) ([]byte, error) {
	trimmed := strings.TrimSpace(body)
	if isCompressed || strings.HasPrefix(trimmed, "H4sI") {
		if len(trimmed) > 8*1024*1024 {
			return nil, fmt.Errorf("compressed SQS body exceeds maximum allowed size")
		}
		decoded, err := base64.StdEncoding.DecodeString(trimmed)
		if err != nil {
			return nil, fmt.Errorf("base64 decode: %w", err)
		}

		gz, err := gzip.NewReader(bytes.NewReader(decoded))
		if err != nil {
			return nil, fmt.Errorf("gzip reader: %w", err)
		}
		defer gz.Close()

		decompressed, err := io.ReadAll(io.LimitReader(gz, maxSQSDecompressedBytes+1))
		if err != nil {
			return nil, fmt.Errorf("gzip decompress: %w", err)
		}
		if len(decompressed) > maxSQSDecompressedBytes {
			return nil, fmt.Errorf("decompressed SQS body exceeds limit (%d bytes)", maxSQSDecompressedBytes)
		}
		return decompressed, nil
	}

	return []byte(body), nil
}

// ═══════════════════════════════════════════════════════════════
// Standard REST SQS Client (compatible with AWS SQS & LocalStack)
// ═══════════════════════════════════════════════════════════════

type RestSQSClient struct {
	httpClient *http.Client
	endpoint   string
}

// NewRestSQSClient initializes a lightweight HTTP-based SQS client.
func NewRestSQSClient(endpoint string, httpClient *http.Client) *RestSQSClient {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 10 * time.Second}
	}
	return &RestSQSClient{
		httpClient: httpClient,
		endpoint:   strings.TrimRight(endpoint, "/"),
	}
}

// resolveTargetURL overrides the scheme and host of queueURL with c.endpoint if configured.
func (c *RestSQSClient) resolveTargetURL(queueURL string) string {
	if c.endpoint == "" {
		return queueURL
	}
	parsedEndpoint, err := url.Parse(c.endpoint)
	if err != nil || parsedEndpoint.Host == "" {
		return queueURL
	}
	parsedQueue, err := url.Parse(queueURL)
	if err != nil {
		return queueURL
	}
	parsedQueue.Scheme = parsedEndpoint.Scheme
	parsedQueue.Host = parsedEndpoint.Host
	return parsedQueue.String()
}

func (c *RestSQSClient) ReceiveMessages(ctx context.Context, queueURL string, maxMessages int32, waitTimeSeconds int32) ([]SQSMessage, error) {
	if maxMessages <= 0 {
		maxMessages = 10
	}
	if waitTimeSeconds < 0 {
		waitTimeSeconds = 0
	}

	form := url.Values{}
	form.Set("Action", "ReceiveMessage")
	form.Set("MaxNumberOfMessages", fmt.Sprintf("%d", maxMessages))
	form.Set("WaitTimeSeconds", fmt.Sprintf("%d", waitTimeSeconds))
	form.Set("AttributeName.1", "All")
	form.Set("MessageAttributeName.1", "All")
	form.Set("Version", "2012-11-05")

	targetURL := c.resolveTargetURL(queueURL)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("create sqs receive request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		b, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("sqs receive rejected (HTTP %d): %s", resp.StatusCode, string(b))
	}

	bodyBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read sqs response: %w", err)
	}

	return parseSQSJSONMessages(bodyBytes)
}

func (c *RestSQSClient) DeleteMessage(ctx context.Context, queueURL string, receiptHandle string) error {
	form := url.Values{}
	form.Set("Action", "DeleteMessage")
	form.Set("ReceiptHandle", receiptHandle)
	form.Set("Version", "2012-11-05")

	targetURL := c.resolveTargetURL(queueURL)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, strings.NewReader(form.Encode()))
	if err != nil {
		return fmt.Errorf("create sqs delete request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		b, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("sqs delete rejected (HTTP %d): %s", resp.StatusCode, string(b))
	}

	return nil
}

// parseSQSJSONMessages parses the AWS/LocalStack JSON format response.
func parseSQSJSONMessages(data []byte) ([]SQSMessage, error) {
	var parsed struct {
		ReceiveMessageResponse struct {
			ReceiveMessageResult struct {
				Messages []struct {
					MessageId     string `json:"MessageId"`
					ReceiptHandle string `json:"ReceiptHandle"`
					Body          string `json:"Body"`
					MessageAttributes map[string]struct {
						StringValue string `json:"StringValue"`
					} `json:"MessageAttributes"`
				} `json:"messages"`
			} `json:"ReceiveMessageResult"`
		} `json:"ReceiveMessageResponse"`
	}

	if err := json.Unmarshal(data, &parsed); err != nil {
		return nil, nil // If empty or format variation, return empty gracefully
	}

	rawList := parsed.ReceiveMessageResponse.ReceiveMessageResult.Messages
	messages := make([]SQSMessage, 0, len(rawList))
	for _, m := range rawList {
		msg := SQSMessage{
			MessageID:     m.MessageId,
			ReceiptHandle: m.ReceiptHandle,
			Body:          m.Body,
		}

		if attr, ok := m.MessageAttributes["DeliveryId"]; ok {
			msg.DeliveryID = attr.StringValue
		}
		if attr, ok := m.MessageAttributes["EventType"]; ok {
			msg.EventType = attr.StringValue
		}
		if attr, ok := m.MessageAttributes["Repository"]; ok {
			msg.RepositoryName = attr.StringValue
		}
		if attr, ok := m.MessageAttributes["IsCompressed"]; ok {
			msg.IsCompressed = strings.EqualFold(attr.StringValue, "true")
		}

		messages = append(messages, msg)
	}

	return messages, nil
}
