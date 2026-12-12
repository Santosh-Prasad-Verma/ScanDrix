package failover

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Envelope is the canonical transport-neutral wrapper used when ScanDrix fails
// over beyond AMQP (AWS SQS FIFO, Cloudflare Queues, Upstash QStash).
type Envelope struct {
	ID          string          `json:"id"`
	Topic       string          `json:"topic"`
	Exchange    string          `json:"exchange,omitempty"`
	RoutingKey  string          `json:"routing_key,omitempty"`
	Priority    uint8           `json:"priority,omitempty"`
	WorkspaceID string          `json:"workspace_id,omitempty"`
	DelayMs     int64           `json:"delay_ms,omitempty"`
	Payload     json.RawMessage `json:"payload"`
	CreatedAt   time.Time       `json:"created_at"`
}

// Wrap builds an Envelope with a unique ID and UTC timestamp.
func Wrap(topic, exchange, routingKey string, priority uint8, workspaceID string, delayMs int64, payload []byte) Envelope {
	trimmed := strings.TrimSpace(string(payload))
	raw := json.RawMessage(trimmed)
	if !json.Valid(raw) {
		// Preserve arbitrary non-JSON payloads inside a valid JSON string.
		encoded, _ := json.Marshal(string(payload))
		raw = encoded
	}
	return Envelope{
		ID:          uuid.NewString(),
		Topic:       strings.TrimSpace(topic),
		Exchange:    strings.TrimSpace(exchange),
		RoutingKey:  strings.TrimSpace(routingKey),
		Priority:    priority,
		WorkspaceID: strings.TrimSpace(workspaceID),
		DelayMs:     delayMs,
		Payload:     raw,
		CreatedAt:   time.Now().UTC(),
	}
}

// UnwrapEnvelope decodes a canonical Envelope from raw message bytes.
// If the payload is not wrapped in an Envelope, it synthesizes one using
// defaultTopic so raw queue payloads continue working seamlessly.
func UnwrapEnvelope(raw []byte, defaultTopic string) (Envelope, bool) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return Envelope{}, false
	}

	var probe struct {
		ID          string          `json:"id"`
		Topic       string          `json:"topic"`
		Exchange    string          `json:"exchange"`
		RoutingKey  string          `json:"routing_key"`
		Priority    uint8           `json:"priority"`
		WorkspaceID string          `json:"workspace_id"`
		DelayMs     int64           `json:"delay_ms"`
		Payload     json.RawMessage `json:"payload"`
		CreatedAt   time.Time       `json:"created_at"`
	}
	if err := json.Unmarshal([]byte(trimmed), &probe); err == nil &&
		(probe.Topic != "" || probe.Exchange != "") &&
		len(probe.Payload) > 0 {
		// Extract JSON string payloads as raw UTF-8 bytes if originally wrapped from non-JSON bytes.
		payload := probe.Payload
		if len(payload) > 0 && payload[0] == '"' {
			var str string
			if uErr := json.Unmarshal(payload, &str); uErr == nil {
				payload = json.RawMessage(str)
			}
		}
		return Envelope{
			ID:          probe.ID,
			Topic:       strings.TrimSpace(probe.Topic),
			Exchange:    strings.TrimSpace(probe.Exchange),
			RoutingKey:  strings.TrimSpace(probe.RoutingKey),
			Priority:    probe.Priority,
			WorkspaceID: strings.TrimSpace(probe.WorkspaceID),
			DelayMs:     probe.DelayMs,
			Payload:     payload,
			CreatedAt:   probe.CreatedAt,
		}, true
	}

	return Envelope{
		ID:        uuid.NewString(),
		Topic:     strings.TrimSpace(defaultTopic),
		Payload:   json.RawMessage(trimmed),
		CreatedAt: time.Now().UTC(),
	}, false
}

// MessageGroupID returns a stable ordering key for FIFO queues.
func (e Envelope) MessageGroupID() string {
	if strings.TrimSpace(e.WorkspaceID) != "" {
		return strings.TrimSpace(e.WorkspaceID)
	}
	if strings.TrimSpace(e.Topic) != "" {
		return strings.TrimSpace(e.Topic)
	}
	if strings.TrimSpace(e.RoutingKey) != "" {
		return strings.TrimSpace(e.RoutingKey)
	}
	return "scandrix-default"
}
