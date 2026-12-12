package ingestion

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/scandrix/backend/internal/queue/relay"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIngestionHandler_DeduplicatesHeaderlessDeliveriesViaPayloadHash(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer rdb.Close()

	secret := "test-webhook-secret"
	resolver := NewStaticSecretResolver(map[string]string{"github": secret})
	outbox := relay.NewOutboxStore()
	store := newMemReplayStore()
	handler := NewIngestionHandler(resolver, outbox).WithReplayGuard(NewReplayGuard(rdb, store))

	payload := []byte(`{"action":"opened","pull_request":{"number":88,"title":"No delivery header PR","head":{"sha":"aaa111"},"base":{"sha":"bbb222"}},"repository":{"full_name":"acme/api"},"sender":{"login":"bob"}}`)
	sig := signGitHubBody(secret, payload)

	// 1. First headerless webhook accepted and durably recorded by SHA-256 body hash
	req1 := httptest.NewRequest(http.MethodPost, "/webhooks/git", bytes.NewReader(payload))
	req1.Header.Set("X-GitHub-Event", "pull_request")
	req1.Header.Set("X-Hub-Signature-256", sig)
	rr1 := httptest.NewRecorder()
	handler.ServeHTTP(rr1, req1)
	require.Equal(t, http.StatusAccepted, rr1.Code)

	// 2. Evict Redis fast path and replay identical headerless delivery -> durable store must block it
	mr.FlushAll()
	req2 := httptest.NewRequest(http.MethodPost, "/webhooks/git", bytes.NewReader(payload))
	req2.Header.Set("X-GitHub-Event", "pull_request")
	req2.Header.Set("X-Hub-Signature-256", sig)
	rr2 := httptest.NewRecorder()
	handler.ServeHTTP(rr2, req2)
	require.Equal(t, http.StatusOK, rr2.Code)

	var res IngestionResult
	require.NoError(t, json.Unmarshal(rr2.Body.Bytes(), &res))
	assert.Equal(t, "duplicate", res.Status)

	pending, err := outbox.ClaimPending(context.Background(), "w1", 10, 60)
	require.NoError(t, err)
	assert.Len(t, pending, 1)
}
