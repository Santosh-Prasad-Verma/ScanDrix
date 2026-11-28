// internal/webhooks/ingestion/sqs_consumer_test.go
package ingestion

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"sync"
	"testing"
	"time"

	"github.com/scandrix/backend/pkg/models"
)

type mockSQSClient struct {
	mu           sync.Mutex
	messages     []SQSMessage
	deletedIDs   []string
	receiveCalls int
}

func (m *mockSQSClient) ReceiveMessages(ctx context.Context, queueURL string, maxMessages int32, waitTimeSeconds int32) ([]SQSMessage, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.receiveCalls++
	if len(m.messages) == 0 {
		return nil, nil
	}
	res := m.messages
	m.messages = nil
	return res, nil
}

func (m *mockSQSClient) DeleteMessage(ctx context.Context, queueURL string, receiptHandle string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.deletedIDs = append(m.deletedIDs, receiptHandle)
	return nil
}

type mockEnqueuer struct {
	mu       sync.Mutex
	enqueued []string
}

func (e *mockEnqueuer) EnqueueRawEvent(ctx context.Context, provider models.SCMProvider, eventType string, body []byte, deliveryID string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.enqueued = append(e.enqueued, string(body))
	return nil
}

func TestSQSConsumer_PlainPayload(t *testing.T) {
	mockSQS := &mockSQSClient{
		messages: []SQSMessage{
			{
				MessageID:     "msg-1",
				ReceiptHandle: "handle-1",
				Body:          `{"action":"opened","pull_request":{"id":123}}`,
				DeliveryID:    "del-1",
				EventType:     "pull_request",
			},
		},
	}
	enqueuer := &mockEnqueuer{}
	consumer := NewSQSConsumer(mockSQS, enqueuer, "http://localhost:4566/scandrix-webhooks-ingress.fifo", nil)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	consumer.Start(ctx)
	time.Sleep(50 * time.Millisecond)
	consumer.Stop()

	enqueuer.mu.Lock()
	defer enqueuer.mu.Unlock()
	if len(enqueuer.enqueued) != 1 {
		t.Fatalf("expected 1 enqueued event, got %d", len(enqueuer.enqueued))
	}

	mockSQS.mu.Lock()
	defer mockSQS.mu.Unlock()
	if len(mockSQS.deletedIDs) != 1 || mockSQS.deletedIDs[0] != "handle-1" {
		t.Fatalf("expected handle-1 deleted, got %v", mockSQS.deletedIDs)
	}
}

func TestSQSConsumer_GzipCompressedPayload(t *testing.T) {
	originalText := `{"action":"synchronize","pull_request":{"title":"Compressed large diff"}}`
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	_, _ = gw.Write([]byte(originalText))
	_ = gw.Close()
	b64Gzip := base64.StdEncoding.EncodeToString(buf.Bytes())

	mockSQS := &mockSQSClient{
		messages: []SQSMessage{
			{
				MessageID:     "msg-compressed",
				ReceiptHandle: "handle-compressed",
				Body:          b64Gzip,
				DeliveryID:    "del-compressed",
				EventType:     "pull_request",
				IsCompressed:  true,
			},
		},
	}
	enqueuer := &mockEnqueuer{}
	consumer := NewSQSConsumer(mockSQS, enqueuer, "http://localhost:4566/scandrix-webhooks-ingress.fifo", nil)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	consumer.Start(ctx)
	time.Sleep(50 * time.Millisecond)
	consumer.Stop()

	enqueuer.mu.Lock()
	defer enqueuer.mu.Unlock()
	if len(enqueuer.enqueued) != 1 || enqueuer.enqueued[0] != originalText {
		t.Fatalf("expected decompressed payload %s, got %v", originalText, enqueuer.enqueued)
	}
}

func TestRestSQSClient_ResolveTargetURL(t *testing.T) {
	tests := []struct {
		name     string
		endpoint string
		queueURL string
		expected string
	}{
		{
			name:     "no custom endpoint preserves queue URL",
			endpoint: "",
			queueURL: "http://localhost:4566/000000000000/scandrix-webhooks-ingress.fifo",
			expected: "http://localhost:4566/000000000000/scandrix-webhooks-ingress.fifo",
		},
		{
			name:     "custom endpoint overrides host and scheme",
			endpoint: "http://scandrix-localstack:4566",
			queueURL: "http://localhost:4566/000000000000/scandrix-webhooks-ingress.fifo",
			expected: "http://scandrix-localstack:4566/000000000000/scandrix-webhooks-ingress.fifo",
		},
		{
			name:     "custom https endpoint overrides scheme and port",
			endpoint: "https://sqs.custom.internal:8443",
			queueURL: "http://localhost:4566/000000000000/scandrix-webhooks-ingress.fifo",
			expected: "https://sqs.custom.internal:8443/000000000000/scandrix-webhooks-ingress.fifo",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := NewRestSQSClient(tt.endpoint, nil)
			actual := client.resolveTargetURL(tt.queueURL)
			if actual != tt.expected {
				t.Errorf("expected %s, got %s", tt.expected, actual)
			}
		})
	}
}

