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

// TerminalStreamState describes a terminal review state fetched from PostgreSQL when a Redis stream has expired.
type TerminalStreamState struct {
	ReviewID      string
	Status        string
	FindingsCount int
	NitpicksCount int
	ErrorMessage  string
}

func isValidRedisStreamID(id string) bool {
	if id == "0-0" {
		return true
	}
	parts := strings.Split(id, "-")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return false
	}
	for _, part := range parts {
		for i := 0; i < len(part); i++ {
			if part[i] < '0' || part[i] > '9' {
				return false
			}
		}
	}
	return true
}

func emitTerminalFallback(w http.ResponseWriter, flusher http.Flusher, st *TerminalStreamState) error {
	if st == nil {
		return nil
	}
	eventName := "complete"
	payload := map[string]any{
		"review_id":      st.ReviewID,
		"status":         st.Status,
		"findings_count": st.FindingsCount,
		"nitpicks_count": st.NitpicksCount,
		"duration_ms":    0,
	}
	if st.Status == "FAILED" || st.Status == "CANCELLED" {
		eventName = "error"
		msg := st.ErrorMessage
		if msg == "" {
			if st.Status == "CANCELLED" {
				msg = "Review cancelled by developer."
			} else {
				msg = "Review failed."
			}
		}
		payload = map[string]any{
			"review_id": st.ReviewID,
			"status":    st.Status,
			"message":   msg,
		}
	}
	b, _ := json.Marshal(payload)
	if err := writeSSEEvent(w, "0-0", eventName, string(b)); err != nil {
		return err
	}
	flusher.Flush()
	return nil
}

// ServeRedisStreamSSE streams events from Redis Streams with Last-Event-ID replay and 15s heartbeats.
func ServeRedisStreamSSE(w http.ResponseWriter, r *http.Request, rdb *redis.Client, reviewID string) {
	ServeRedisStreamSSEWithStateLookup(w, r, rdb, reviewID, nil)
}

// ServeRedisStreamSSEWithStateLookup streams events from Redis Streams and terminates cleanly if the
// stream has expired while PostgreSQL holds a terminal review state.
func ServeRedisStreamSSEWithStateLookup(
	w http.ResponseWriter,
	r *http.Request,
	rdb *redis.Client,
	reviewID string,
	lookupTerminal func() *TerminalStreamState,
) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeJSONError(w, http.StatusInternalServerError, "streaming_unsupported", "Streaming unsupported by server")
		return
	}
	if rdb == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "stream_unavailable", "Real-time stream store unavailable")
		return
	}

	cursor := strings.TrimSpace(r.Header.Get("Last-Event-ID"))
	if cursor == "" {
		cursor = "0-0"
	} else if !isValidRedisStreamID(cursor) {
		writeJSONError(w, http.StatusBadRequest, "invalid_cursor", "Invalid Last-Event-ID stream cursor")
		return
	}

	ctx := r.Context()
	streamKey := streamRedisKey(reviewID)

	// Clear net/http WriteTimeout so long-lived SSE connections stay open safely.
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Time{})

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	// If Redis stream already expired and DB is terminal, send terminal frame immediately instead of spinning forever.
	if exists, exErr := rdb.Exists(ctx, streamKey).Result(); exErr == nil && exists == 0 && lookupTerminal != nil {
		if st := lookupTerminal(); st != nil {
			_ = emitTerminalFallback(w, flusher, st)
			return
		}
	}

	// First drain any already-queued events from cursor (handles reconnect replay & early events).
	if terminal, nextCursor, err := replayStreamBacklog(ctx, w, flusher, rdb, streamKey, cursor); err != nil {
		b, _ := json.Marshal(map[string]any{
			"review_id": reviewID,
			"status":    "ERROR",
			"message":   "Failed replaying review stream events.",
		})
		_ = writeSSEEvent(w, cursor, "error", string(b))
		flusher.Flush()
		return
	} else {
		cursor = nextCursor
		if terminal {
			return
		}
	}

	lastPing := time.Now()
	for {
		select {
		case <-ctx.Done():
			return
		default:
			streams, err := rdb.XRead(ctx, &redis.XReadArgs{
				Streams: []string{streamKey, cursor},
				Count:   64,
				Block:   redisStreamBlockTimeout,
			}).Result()
			if err != nil {
				if errors.Is(err, redis.Nil) {
					if lookupTerminal != nil {
						if exists, exErr := rdb.Exists(ctx, streamKey).Result(); exErr == nil && exists == 0 {
							if st := lookupTerminal(); st != nil {
								_ = emitTerminalFallback(w, flusher, st)
								return
							}
						}
					}
					if time.Since(lastPing) >= sseHeartbeatInterval {
						if _, pingErr := fmt.Fprint(w, ": ping\n\n"); pingErr != nil {
							return
						}
						flusher.Flush()
						lastPing = time.Now()
					}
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
					lastPing = time.Now()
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
