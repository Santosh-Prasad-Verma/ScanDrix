package application

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

const notificationSSEPubSubChannel = "scandrix:notifications:sse"

// SSEMessage represents a formatted server-sent event packet.
type SSEMessage struct {
	Event string      `json:"event"`
	Data  interface{} `json:"data"`
}

type ssePubSubEnvelope struct {
	OriginInstanceID string          `json:"origin_instance_id"`
	UserID           string          `json:"user_id,omitempty"`
	Broadcast        bool            `json:"broadcast,omitempty"`
	Event            string          `json:"event"`
	Data             json.RawMessage `json:"data"`
}

// NotificationSseService manages real-time SSE stream listeners for connected web UI users
// and bridges events across API/worker pods over Redis Pub/Sub when configured.
type NotificationSseService struct {
	mu          sync.RWMutex
	connections map[string]map[chan []byte]struct{}
	instanceID  string
	rdb         *redis.Client
	cancelSub   context.CancelFunc
	subDone     chan struct{}
}

// NewNotificationSseService initializes an SSE broker for notifications.
func NewNotificationSseService() *NotificationSseService {
	return &NotificationSseService{
		connections: make(map[string]map[chan []byte]struct{}),
		instanceID:  uuid.NewString(),
	}
}

// AttachRedis attaches Redis Pub/Sub so PushEvent and Broadcast fan out across API and worker pods.
func (s *NotificationSseService) AttachRedis(parentCtx context.Context, rdb *redis.Client) {
	if s == nil || rdb == nil {
		return
	}
	if parentCtx == nil {
		parentCtx = context.Background()
	}

	s.mu.Lock()
	if s.cancelSub != nil {
		s.cancelSub()
		prevDone := s.subDone
		s.mu.Unlock()
		if prevDone != nil {
			<-prevDone
		}
		s.mu.Lock()
	}
	s.rdb = rdb
	ctx, cancel := context.WithCancel(parentCtx)
	done := make(chan struct{})
	s.cancelSub = cancel
	s.subDone = done
	s.mu.Unlock()

	sub := rdb.Subscribe(ctx, notificationSSEPubSubChannel)
	// Best-effort initial readiness check without blocking startup indefinitely.
	readyCtx, readyCancel := context.WithTimeout(ctx, time.Second)
	_, _ = sub.Receive(readyCtx)
	readyCancel()

	go func() {
		defer close(done)
		defer func() { _ = sub.Close() }()
		ch := sub.Channel()
		for {
			select {
			case <-ctx.Done():
				return
			case msg, ok := <-ch:
				if !ok {
					return
				}
				var env ssePubSubEnvelope
				if err := json.Unmarshal([]byte(msg.Payload), &env); err != nil {
					continue
				}
				if env.OriginInstanceID == s.instanceID {
					continue
				}
				raw := []byte(fmt.Sprintf("event: %s\ndata: %s\n\n", env.Event, string(env.Data)))
				if env.Broadcast {
					s.deliverLocalBroadcast(raw)
				} else if env.UserID != "" {
					s.deliverLocalUser(env.UserID, raw)
				}
			}
		}
	}()
}

// Close stops the background Redis Pub/Sub subscriber cleanly if running.
func (s *NotificationSseService) Close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	cancel := s.cancelSub
	done := s.subDone
	s.cancelSub = nil
	s.subDone = nil
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
}

// AddConnection registers a client SSE stream channel for a specific user ID.
func (s *NotificationSseService) AddConnection(userID string, ch chan []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()

	userConns, exists := s.connections[userID]
	if !exists {
		userConns = make(map[chan []byte]struct{})
		s.connections[userID] = userConns
	}
	userConns[ch] = struct{}{}
}

// RemoveConnection unregisters a client SSE stream channel.
func (s *NotificationSseService) RemoveConnection(userID string, ch chan []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()

	userConns, exists := s.connections[userID]
	if !exists {
		return
	}
	delete(userConns, ch)
	if len(userConns) == 0 {
		delete(s.connections, userID)
	}
}

// PushEvent formats and delivers an SSE message to all active tabs/devices of a user across pods.
func (s *NotificationSseService) PushEvent(userID string, eventType string, data interface{}) {
	payloadJSON, err := json.Marshal(data)
	if err != nil {
		return
	}
	raw := []byte(fmt.Sprintf("event: %s\ndata: %s\n\n", eventType, string(payloadJSON)))

	s.deliverLocalUser(userID, raw)
	s.publishRemote(ssePubSubEnvelope{
		OriginInstanceID: s.instanceID,
		UserID:           userID,
		Event:            eventType,
		Data:             payloadJSON,
	})
}

// Broadcast sends an SSE message to all connected users across pods.
func (s *NotificationSseService) Broadcast(eventType string, data interface{}) {
	payloadJSON, err := json.Marshal(data)
	if err != nil {
		return
	}
	raw := []byte(fmt.Sprintf("event: %s\ndata: %s\n\n", eventType, string(payloadJSON)))

	s.deliverLocalBroadcast(raw)
	s.publishRemote(ssePubSubEnvelope{
		OriginInstanceID: s.instanceID,
		Broadcast:        true,
		Event:            eventType,
		Data:             payloadJSON,
	})
}

func (s *NotificationSseService) publishRemote(env ssePubSubEnvelope) {
	s.mu.RLock()
	rdb := s.rdb
	s.mu.RUnlock()
	if rdb == nil {
		return
	}
	encoded, err := json.Marshal(env)
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := rdb.Publish(ctx, notificationSSEPubSubChannel, string(encoded)).Err(); err != nil {
		slog.Debug("Failed publishing notification SSE event to Redis", "error", err)
	}
}

func (s *NotificationSseService) deliverLocalUser(userID string, raw []byte) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	userConns, exists := s.connections[userID]
	if !exists || len(userConns) == 0 {
		return
	}
	for ch := range userConns {
		select {
		case ch <- raw:
		default:
		}
	}
}

func (s *NotificationSseService) deliverLocalBroadcast(raw []byte) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	for _, userConns := range s.connections {
		for ch := range userConns {
			select {
			case ch <- raw:
			default:
			}
		}
	}
}
