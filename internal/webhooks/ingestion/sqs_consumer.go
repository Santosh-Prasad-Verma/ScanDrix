// internal/webhooks/ingestion/sqs_consumer.go
package ingestion

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/scandrix/backend/internal/queue/failover"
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

// DecodeSQSBody handles decompression and decoding of SQS payloads.
func DecodeSQSBody(body string, isCompressed bool) ([]byte, error) {
	attrs := map[string]string{}
	if isCompressed {
		attrs["IsCompressed"] = "true"
	}
	return failover.DecodeSQSMessageBody(body, attrs)
}

// ═══════════════════════════════════════════════════════════════
// Standard REST SQS Client (compatible with AWS SQS & LocalStack)
// ═══════════════════════════════════════════════════════════════

type RestSQSClient struct {
	inner *failover.SQSClient
}

// NewRestSQSClient initializes a lightweight HTTP-based SQS client.
func NewRestSQSClient(endpoint string, httpClient *http.Client) *RestSQSClient {
	return &RestSQSClient{
		inner: failover.NewSQSClient(endpoint, "", "", "", httpClient),
	}
}

// NewSignedRestSQSClient initializes an HTTP SQS client with optional AWS SigV4 credentials.
func NewSignedRestSQSClient(endpoint, region, accessKeyID, secretAccessKey string, httpClient *http.Client) *RestSQSClient {
	return &RestSQSClient{
		inner: failover.NewSQSClient(endpoint, region, accessKeyID, secretAccessKey, httpClient),
	}
}

// resolveTargetURL overrides the scheme and host of queueURL with the configured endpoint.
func (c *RestSQSClient) resolveTargetURL(queueURL string) string {
	return c.inner.ResolveTargetURL(queueURL)
}

func (c *RestSQSClient) ReceiveMessages(ctx context.Context, queueURL string, maxMessages int32, waitTimeSeconds int32) ([]SQSMessage, error) {
	rawMsgs, err := c.inner.ReceiveMessages(ctx, queueURL, maxMessages, waitTimeSeconds)
	if err != nil {
		return nil, err
	}
	messages := make([]SQSMessage, 0, len(rawMsgs))
	for _, m := range rawMsgs {
		messages = append(messages, SQSMessage{
			MessageID:      m.MessageID,
			ReceiptHandle:  m.ReceiptHandle,
			Body:           m.Body,
			DeliveryID:     m.Attributes["DeliveryId"],
			EventType:      m.Attributes["EventType"],
			RepositoryName: m.Attributes["Repository"],
			IsCompressed:   strings.EqualFold(m.Attributes["IsCompressed"], "true"),
		})
	}
	return messages, nil
}

func (c *RestSQSClient) DeleteMessage(ctx context.Context, queueURL string, receiptHandle string) error {
	return c.inner.DeleteMessage(ctx, queueURL, receiptHandle)
}
