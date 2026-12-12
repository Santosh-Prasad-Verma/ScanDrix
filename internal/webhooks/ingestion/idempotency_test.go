package ingestion

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/scandrix/backend/internal/queue/relay"
	"github.com/scandrix/backend/pkg/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type memReplayStore struct {
	mu   sync.Mutex
	seen map[string]ReplayKeyRecord
	err  error
}

func newMemReplayStore() *memReplayStore {
	return &memReplayStore{seen: make(map[string]ReplayKeyRecord)}
}

func (m *memReplayStore) ClaimDeliveryKey(_ context.Context, rec ReplayKeyRecord) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil {
		return false, m.err
	}
	k := rec.Provider + ":" + rec.DeliveryID
	if _, exists := m.seen[k]; exists {
		return false, nil
	}
	m.seen[k] = rec
	return true, nil
}

func (m *memReplayStore) PurgeExpiredDeliveryKeys(_ context.Context, _ int) (int64, error) {
	return 0, nil
}

func signGitHubBody(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func TestReplayGuard_RedisAndDurableDedup(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer rdb.Close()

	store := newMemReplayStore()
	guard := NewReplayGuard(rdb, store)
	wsID := uuid.New()
	body := []byte(`{"action":"opened"}`)

	// First delivery succeeds across Redis + durable store.
	claimed, err := guard.Claim(context.Background(), models.ProviderGitHub, "deliv-100", "pull_request", wsID, body)
	require.NoError(t, err)
	assert.True(t, claimed)

	// Immediate replay is stopped in Redis fast path.
	claimed, err = guard.Claim(context.Background(), models.ProviderGitHub, "deliv-100", "pull_request", wsID, body)
	require.NoError(t, err)
	assert.False(t, claimed)

	// Flush Redis to simulate restart/eviction; durable store must still block replay.
	mr.FlushAll()
	claimed, err = guard.Claim(context.Background(), models.ProviderGitHub, "deliv-100", "pull_request", wsID, body)
	require.NoError(t, err)
	assert.False(t, claimed)
}

func TestReplayGuard_RedisFailureFallsBackToDurableStore(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	mr.Close() // Simulate Redis down
	defer rdb.Close()

	store := newMemReplayStore()
	guard := NewReplayGuard(rdb, store)
	body := []byte(`{"action":"synchronize"}`)

	claimed, err := guard.Claim(context.Background(), models.ProviderGitHub, "deliv-200", "pull_request", uuid.New(), body)
	require.NoError(t, err)
	assert.True(t, claimed)

	// Second delivery blocked by Postgres tier even with Redis down.
	claimed, err = guard.Claim(context.Background(), models.ProviderGitHub, "deliv-200", "pull_request", uuid.New(), body)
	require.NoError(t, err)
	assert.False(t, claimed)

	// If both Redis & DB fail transiently, surface the durable claim error so HTTP returns 503 instead of failing open or dropping retries.
	store.err = errors.New("db timeout")
	claimed, err = guard.Claim(context.Background(), models.ProviderGitHub, "deliv-300", "pull_request", uuid.New(), body)
	require.Error(t, err)
	assert.False(t, claimed)
}

func TestIngestionHandler_DeduplicatesReplayHTTP(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer rdb.Close()

	secret := "test-webhook-secret"
	resolver := NewStaticSecretResolver(map[string]string{"github": secret})
	outbox := relay.NewOutboxStore()
	store := newMemReplayStore()
	handler := NewIngestionHandler(resolver, outbox).WithReplayGuard(NewReplayGuard(rdb, store))

	payload := []byte(`{"action":"opened","pull_request":{"number":42,"title":"Add feature","head":{"sha":"abc123"},"base":{"sha":"def456"}},"repository":{"full_name":"acme/api"},"sender":{"login":"alice"}}`)
	sig := signGitHubBody(secret, payload)

	// First request -> 202 Accepted + enqueued once
	req1 := httptest.NewRequest(http.MethodPost, "/webhooks/git", bytes.NewReader(payload))
	req1.Header.Set("X-GitHub-Event", "pull_request")
	req1.Header.Set("X-GitHub-Delivery", "11111111-1111-1111-1111-111111111111")
	req1.Header.Set("X-Hub-Signature-256", sig)
	rr1 := httptest.NewRecorder()
	handler.ServeHTTP(rr1, req1)
	require.Equal(t, http.StatusAccepted, rr1.Code)

	// Replay -> 200 OK duplicate, zero second outbox write
	req2 := httptest.NewRequest(http.MethodPost, "/webhooks/git", bytes.NewReader(payload))
	req2.Header.Set("X-GitHub-Event", "pull_request")
	req2.Header.Set("X-GitHub-Delivery", "11111111-1111-1111-1111-111111111111")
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

func TestIngestionHandler_Returns503OnDurableClaimErrorAndAllowsRetry(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer rdb.Close()

	secret := "test-webhook-secret"
	resolver := NewStaticSecretResolver(map[string]string{"github": secret})
	outbox := relay.NewOutboxStore()
	store := newMemReplayStore()
	store.err = errors.New("postgres temporarily unavailable")
	handler := NewIngestionHandler(resolver, outbox).WithReplayGuard(NewReplayGuard(rdb, store))

	payload := []byte(`{"action":"opened","pull_request":{"number":43,"title":"Retry test","head":{"sha":"abc123"},"base":{"sha":"def456"}},"repository":{"full_name":"acme/api"},"sender":{"login":"alice"}}`)
	sig := signGitHubBody(secret, payload)

	req1 := httptest.NewRequest(http.MethodPost, "/webhooks/git", bytes.NewReader(payload))
	req1.Header.Set("X-GitHub-Event", "pull_request")
	req1.Header.Set("X-GitHub-Delivery", "22222222-2222-2222-2222-222222222222")
	req1.Header.Set("X-Hub-Signature-256", sig)
	rr1 := httptest.NewRecorder()
	handler.ServeHTTP(rr1, req1)

	require.Equal(t, http.StatusServiceUnavailable, rr1.Code)
	assert.Equal(t, "30", rr1.Header().Get("Retry-After"))

	// Recover Postgres and retry same delivery ID: Redis fast path was released, so retry succeeds instead of 200 duplicate.
	store.err = nil
	req2 := httptest.NewRequest(http.MethodPost, "/webhooks/git", bytes.NewReader(payload))
	req2.Header.Set("X-GitHub-Event", "pull_request")
	req2.Header.Set("X-GitHub-Delivery", "22222222-2222-2222-2222-222222222222")
	req2.Header.Set("X-Hub-Signature-256", sig)
	rr2 := httptest.NewRecorder()
	handler.ServeHTTP(rr2, req2)

	require.Equal(t, http.StatusAccepted, rr2.Code)
	pending, err := outbox.ClaimPending(context.Background(), "w1", 10, 60)
	require.NoError(t, err)
	assert.Len(t, pending, 1)
}
