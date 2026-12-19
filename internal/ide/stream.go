package ide

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

func streamRedisKey(reviewID string) string {
	return "ide:review:stream:" + reviewID
}

func cancelRedisKey(reviewID string) string {
	return "ide:review:cancel:" + reviewID
}

func hourlyRateLimitKey(wsID, userID string, now time.Time) string {
	return fmt.Sprintf("ratelimit:ide:%s:%s:%s", wsID, userID, now.UTC().Format("2006010215"))
}

// PublishStreamEvent appends an event frame to the review's Redis Stream and refreshes TTL.
func PublishStreamEvent(ctx context.Context, rdb *redis.Client, reviewID, eventType string, payload any, ttl time.Duration) (string, error) {
	if rdb == nil {
		return "", nil
	}
	if ttl <= 0 {
		ttl = defaultStreamTTL
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("marshal stream event payload: %w", err)
	}
	key := streamRedisKey(reviewID)
	id, err := rdb.XAdd(ctx, &redis.XAddArgs{
		Stream: key,
		MaxLen: 2000,
		Approx: true,
		Values: map[string]any{
			"event": eventType,
			"data":  string(raw),
		},
	}).Result()
	if err != nil {
		return "", fmt.Errorf("redis XADD stream event: %w", err)
	}
	_ = rdb.Expire(ctx, key, ttl).Err()
	return id, nil
}

// MarkStreamCancelled sets a short-lived cancellation flag checked by workers.
func MarkStreamCancelled(ctx context.Context, rdb *redis.Client, reviewID string) error {
	if rdb == nil {
		return nil
	}
	return rdb.Set(ctx, cancelRedisKey(reviewID), "1", redisCancelFlagTTL).Err()
}

// IsStreamCancelled reports whether the user cancelled the active IDE review.
func IsStreamCancelled(ctx context.Context, rdb *redis.Client, reviewID string) bool {
	if rdb == nil {
		return false
	}
	val, err := rdb.Get(ctx, cancelRedisKey(reviewID)).Result()
	return err == nil && val == "1"
}

// ServeRedisStreamSSE streams events from Redis Streams with Last-Event-ID replay and 15s heartbeats.
func ServeRedisStreamSSE(w http.ResponseWriter, r *http.Request, rdb *redis.Client, reviewID string) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeJSONError(w, http.StatusInternalServerError, "streaming_unsupported", "Streaming unsupported by server")
		return
	}
	if rdb == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "stream_unavailable", "Real-time stream store unavailable")
		return
	}

	// Clear net/http WriteTimeout so long-lived SSE connections stay open safely.
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Time{})

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	ctx := r.Context()
	streamKey := streamRedisKey(reviewID)
	cursor := strings.TrimSpace(r.Header.Get("Last-Event-ID"))
	if cursor == "" {
		cursor = "0-0"
	}

	// First drain any already-queued events from cursor (handles reconnect replay & early events).
	if terminal, nextCursor, err := replayStreamBacklog(ctx, w, flusher, rdb, streamKey, cursor); err != nil {
		return
	} else {
		cursor = nextCursor
		if terminal {
			return
		}
	}

	heartbeat := time.NewTicker(sseHeartbeatInterval)
	defer heartbeat.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-heartbeat.C:
			if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil {
				return
			}
			flusher.Flush()
		default:
			streams, err := rdb.XRead(ctx, &redis.XReadArgs{
				Streams: []string{streamKey, cursor},
				Count:   64,
				Block:   redisStreamBlockTimeout,
			}).Result()
			if err != nil {
				if errors.Is(err, redis.Nil) {
					if _, pingErr := fmt.Fprint(w, ": ping\n\n"); pingErr != nil {
						return
					}
					flusher.Flush()
					continue
				}
				return
			}
			for _, st := range streams {
				for _, msg := range st.Messages {
					cursor = msg.ID
					eventName, dataStr := extractStreamMessage(msg)
					if err := writeSSEEvent(w, msg.ID, eventName, dataStr); err != nil {
						return
					}
					flusher.Flush()
					if eventName == "complete" || eventName == "error" {
						return
					}
				}
			}
		}
	}
}

func replayStreamBacklog(
	ctx context.Context,
	w http.ResponseWriter,
	flusher http.Flusher,
	rdb *redis.Client,
	streamKey string,
	cursor string,
) (bool, string, error) {
	start := cursor
	if start != "0-0" {
		start = "(" + cursor
	}
	msgs, err := rdb.XRange(ctx, streamKey, start, "+").Result()
	if err != nil {
		return false, cursor, err
	}
	nextCursor := cursor
	for _, msg := range msgs {
		nextCursor = msg.ID
		eventName, dataStr := extractStreamMessage(msg)
		if writeErr := writeSSEEvent(w, msg.ID, eventName, dataStr); writeErr != nil {
			return false, nextCursor, writeErr
		}
		flusher.Flush()
		if eventName == "complete" || eventName == "error" {
			return true, nextCursor, nil
		}
	}
	return false, nextCursor, nil
}

func extractStreamMessage(msg redis.XMessage) (string, string) {
	eventName := "message"
	if v, ok := msg.Values["event"].(string); ok && v != "" {
		eventName = v
	}
	dataStr := "{}"
	if v, ok := msg.Values["data"].(string); ok && v != "" {
		dataStr = v
	}
	return eventName, dataStr
}

func writeSSEEvent(w http.ResponseWriter, id, eventName, dataJSON string) error {
	_, err := fmt.Fprintf(w, "id: %s\nevent: %s\ndata: %s\n\n", id, eventName, dataJSON)
	return err
}
