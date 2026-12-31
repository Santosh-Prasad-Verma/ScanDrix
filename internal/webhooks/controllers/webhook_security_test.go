package controllers_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/scandrix/backend/internal/queue/relay"
	"github.com/scandrix/backend/internal/webhooks/controllers"
	"github.com/scandrix/backend/internal/webhooks/ingestion"
	"github.com/scandrix/backend/pkg/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeRedisRecorder struct {
	ln        net.Listener
	mu        sync.Mutex
	published []string
	conns     map[net.Conn]struct{}
	wg        sync.WaitGroup
}

func startFakeRedisRecorder(t *testing.T) (*fakeRedisRecorder, *redis.Client) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	rec := &fakeRedisRecorder{
		ln:    ln,
		conns: make(map[net.Conn]struct{}),
	}
	rec.wg.Add(1)
	go func() {
		defer rec.wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			rec.mu.Lock()
			rec.conns[conn] = struct{}{}
			rec.mu.Unlock()
			rec.wg.Add(1)
			go func(c net.Conn) {
				defer rec.wg.Done()
				defer func() {
					rec.mu.Lock()
					delete(rec.conns, c)
					rec.mu.Unlock()
					_ = c.Close()
				}()
				rec.serveConn(c)
			}(conn)
		}
	}()

	rdb := redis.NewClient(&redis.Options{
		Addr:         ln.Addr().String(),
		DialTimeout:  2 * time.Second,
		ReadTimeout:  2 * time.Second,
		WriteTimeout: 2 * time.Second,
	})

	t.Cleanup(func() {
		_ = ln.Close()
		rec.mu.Lock()
		for c := range rec.conns {
			_ = c.Close()
		}
		rec.mu.Unlock()
		_ = rdb.Close()
		rec.wg.Wait()
	})

	return rec, rdb
}

func (f *fakeRedisRecorder) serveConn(conn net.Conn) {
	br := bufio.NewReader(conn)
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimSuffix(line, "\r\n")
		if !strings.HasPrefix(line, "*") {
			_, _ = conn.Write([]byte("+OK\r\n"))
			continue
		}
		count, err := strconv.Atoi(line[1:])
		if err != nil || count <= 0 {
			_, _ = conn.Write([]byte("+OK\r\n"))
			continue
		}
		args := make([]string, 0, count)
		for i := 0; i < count; i++ {
			lenLine, err := br.ReadString('\n')
			if err != nil {
				return
			}
			lenLine = strings.TrimSuffix(lenLine, "\r\n")
			if !strings.HasPrefix(lenLine, "$") {
				args = append(args, lenLine)
				continue
			}
			n, err := strconv.Atoi(lenLine[1:])
			if err != nil || n < 0 {
				args = append(args, "")
				continue
			}
			buf := make([]byte, n+2)
			if _, err := io.ReadFull(br, buf); err != nil {
				return
			}
			args = append(args, string(buf[:n]))
		}
		if len(args) > 0 {
			switch strings.ToUpper(args[0]) {
			case "HELLO":
				_, _ = conn.Write([]byte("%0\r\n"))
				continue
			case "PUBLISH":
				if len(args) > 1 {
					f.mu.Lock()
					f.published = append(f.published, args[1])
					f.mu.Unlock()
				}
				_, _ = conn.Write([]byte(":1\r\n"))
				continue
			case "PING":
				_, _ = conn.Write([]byte("+PONG\r\n"))
				continue
			}
		}
		_, _ = conn.Write([]byte("+OK\r\n"))
	}
}

func (f *fakeRedisRecorder) PublishedChannels() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.published))
	copy(out, f.published)
	return out
}

func signSHA256HexPrefixed(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func signSHA256HexRaw(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}

func TestWebhookFailClosed_GitHubPreAuthCancellation(t *testing.T) {
	syncBody := []byte(`{
		"action":"synchronize",
		"number":7,
		"repository":{"id":9001,"full_name":"acme/repo"},
		"sender":{"login":"attacker"},
		"pull_request":{"number":7,"title":"Test","head":{"sha":"deadbeefcafebabe"}}
	}`)

	t.Run("missing signature does not trigger PublishSuperseded and returns 401", func(t *testing.T) {
		rec, rdb := startFakeRedisRecorder(t)
		outbox := relay.NewOutboxStore()
		resolver := ingestion.NewStaticSecretResolver(map[string]string{"github": "gh-secret-123"})
		handler := ingestion.NewIngestionHandler(resolver, outbox).WithCancellationRedis(rdb)

		req := httptest.NewRequest(http.MethodPost, "/github/webhook", bytes.NewReader(syncBody))
		req.Header.Set("X-GitHub-Event", "pull_request")
		w := httptest.NewRecorder()

		handler.ServeProvider(models.ProviderGitHub)(w, req)

		assert.Equal(t, http.StatusUnauthorized, w.Code)
		assert.Empty(t, rec.PublishedChannels(), "unauthenticated webhook must never publish cancellation signal")
		claimed, err := outbox.ClaimPending(context.Background(), "test", 10, time.Minute)
		require.NoError(t, err)
		assert.Empty(t, claimed)
	})

	t.Run("invalid signature does not trigger PublishSuperseded and returns 401", func(t *testing.T) {
		rec, rdb := startFakeRedisRecorder(t)
		outbox := relay.NewOutboxStore()
		resolver := ingestion.NewStaticSecretResolver(map[string]string{"github": "gh-secret-123"})
		handler := ingestion.NewIngestionHandler(resolver, outbox).WithCancellationRedis(rdb)

		req := httptest.NewRequest(http.MethodPost, "/github/webhook", bytes.NewReader(syncBody))
		req.Header.Set("X-GitHub-Event", "pull_request")
		req.Header.Set("X-Hub-Signature-256", "sha256=0000000000000000000000000000000000000000000000000000000000000000")
		w := httptest.NewRecorder()

		handler.ServeProvider(models.ProviderGitHub)(w, req)

		assert.Equal(t, http.StatusUnauthorized, w.Code)
		assert.Empty(t, rec.PublishedChannels())
	})

	t.Run("empty resolved secret fails closed with 401 and no cancellation", func(t *testing.T) {
		rec, rdb := startFakeRedisRecorder(t)
		outbox := relay.NewOutboxStore()
		resolver := ingestion.NewStaticSecretResolver(map[string]string{})
		handler := ingestion.NewIngestionHandler(resolver, outbox).WithCancellationRedis(rdb)

		req := httptest.NewRequest(http.MethodPost, "/github/webhook", bytes.NewReader(syncBody))
		req.Header.Set("X-GitHub-Event", "pull_request")
		req.Header.Set("X-Hub-Signature-256", signSHA256HexPrefixed("", syncBody))
		w := httptest.NewRecorder()

		handler.ServeProvider(models.ProviderGitHub)(w, req)

		assert.Equal(t, http.StatusUnauthorized, w.Code)
		assert.Empty(t, rec.PublishedChannels())
	})

	t.Run("valid signature on synchronize still publishes cancellation and returns 202", func(t *testing.T) {
		rec, rdb := startFakeRedisRecorder(t)
		outbox := relay.NewOutboxStore()
		secret := "gh-secret-123"
		resolver := ingestion.NewStaticSecretResolver(map[string]string{"github": secret})
		handler := ingestion.NewIngestionHandler(resolver, outbox).WithCancellationRedis(rdb)

		req := httptest.NewRequest(http.MethodPost, "/github/webhook", bytes.NewReader(syncBody))
		req.Header.Set("X-GitHub-Event", "pull_request")
		req.Header.Set("X-Hub-Signature-256", signSHA256HexPrefixed(secret, syncBody))
		w := httptest.NewRecorder()

		handler.ServeProvider(models.ProviderGitHub)(w, req)

		assert.Equal(t, http.StatusAccepted, w.Code)
		require.Eventually(t, func() bool {
			for _, ch := range rec.PublishedChannels() {
				if ch == "cancel:pr:acme/repo:7" {
					return true
				}
			}
			return false
		}, 2*time.Second, 10*time.Millisecond, "expected async cancellation signal on cancel:pr:acme/repo:7")
	})
}

func TestWebhookFailClosed_Forgejo(t *testing.T) {
	body := []byte(`{"action":"opened","pull_request":{"number":10,"title":"Forgejo PR"},"repository":{"full_name":"acme/repo"}}`)

	t.Run("empty secret rejects request with 401", func(t *testing.T) {
		outbox := relay.NewOutboxStore()
		resolver := ingestion.NewStaticSecretResolver(map[string]string{})
		handler := ingestion.NewIngestionHandler(resolver, outbox)

		req := httptest.NewRequest(http.MethodPost, "/forgejo/webhook", bytes.NewReader(body))
		req.Header.Set("X-Forgejo-Event", "pull_request")
		req.Header.Set("X-Gitea-Signature", signSHA256HexPrefixed("", body))
		w := httptest.NewRecorder()

		handler.ServeProvider(models.ProviderForgejo)(w, req)
		assert.Equal(t, http.StatusUnauthorized, w.Code)
	})

	t.Run("missing signature with configured secret rejects request with 401", func(t *testing.T) {
		outbox := relay.NewOutboxStore()
		resolver := ingestion.NewStaticSecretResolver(map[string]string{"forgejo": "forgejo-secret"})
		handler := ingestion.NewIngestionHandler(resolver, outbox)

		req := httptest.NewRequest(http.MethodPost, "/forgejo/webhook", bytes.NewReader(body))
		req.Header.Set("X-Forgejo-Event", "pull_request")
		w := httptest.NewRecorder()

		handler.ServeProvider(models.ProviderForgejo)(w, req)
		assert.Equal(t, http.StatusUnauthorized, w.Code)
	})
}

func TestWebhookFailClosed_Bitbucket(t *testing.T) {
	body := []byte(`{"repository":{"full_name":"acme/repo"},"actor":{"username":"dev"},"pullrequest":{"id":1,"title":"BB test","source":{"commit":{"hash":"abc"}},"destination":{"commit":{"hash":"def"}}}}`)

	t.Run("empty secret rejects request with 401", func(t *testing.T) {
		outbox := relay.NewOutboxStore()
		resolver := ingestion.NewStaticSecretResolver(map[string]string{})
		handler := ingestion.NewIngestionHandler(resolver, outbox)

		req := httptest.NewRequest(http.MethodPost, "/bitbucket/webhook", bytes.NewReader(body))
		req.Header.Set("X-Event-Key", "pullrequest:created")
		req.Header.Set("X-Hub-Signature", signSHA256HexPrefixed("", body))
		w := httptest.NewRecorder()

		handler.ServeProvider(models.ProviderBitbucket)(w, req)
		assert.Equal(t, http.StatusUnauthorized, w.Code)
	})

	t.Run("missing signature with configured secret rejects request with 401", func(t *testing.T) {
		outbox := relay.NewOutboxStore()
		resolver := ingestion.NewStaticSecretResolver(map[string]string{"bitbucket": "bb-secret"})
		handler := ingestion.NewIngestionHandler(resolver, outbox)

		req := httptest.NewRequest(http.MethodPost, "/bitbucket/webhook", bytes.NewReader(body))
		req.Header.Set("X-Event-Key", "pullrequest:created")
		w := httptest.NewRecorder()

		handler.ServeProvider(models.ProviderBitbucket)(w, req)
		assert.Equal(t, http.StatusUnauthorized, w.Code)
	})
}

func TestWebhookFailClosed_JiraAndLinear(t *testing.T) {
	jiraPayload := []byte(`{"webhookEvent":"jira:issue_updated","issue":{"key":"SEC-42","fields":{"status":{"name":"Done","statusCategory":{"key":"done"}}}}}`)
	linearPayload := []byte(`{"action":"update","type":"Issue","data":{"identifier":"ENG-99","state":{"name":"Canceled","type":"canceled"}}}`)

	t.Run("jira empty secret fails closed with 401", func(t *testing.T) {
		ctrl := controllers.NewPMWebhooksController(nil, "", "linear-sec")
		req := httptest.NewRequest(http.MethodPost, "/jira", bytes.NewReader(jiraPayload))
		w := httptest.NewRecorder()
		ctrl.HandleJiraWebhook(w, req)
		assert.Equal(t, http.StatusUnauthorized, w.Code)
	})

	t.Run("jira query parameter secret is rejected with 401", func(t *testing.T) {
		ctrl := controllers.NewPMWebhooksController(nil, "jira-sec", "linear-sec")
		req := httptest.NewRequest(http.MethodPost, "/jira?secret=jira-sec", bytes.NewReader(jiraPayload))
		w := httptest.NewRecorder()
		ctrl.HandleJiraWebhook(w, req)
		assert.Equal(t, http.StatusUnauthorized, w.Code)
	})

	t.Run("jira header or bearer secret authenticates cleanly", func(t *testing.T) {
		ctrl := controllers.NewPMWebhooksController(nil, "jira-sec", "linear-sec")

		reqHeader := httptest.NewRequest(http.MethodPost, "/jira", bytes.NewReader(jiraPayload))
		reqHeader.Header.Set("X-Atlassian-Webhook-Identifier", "jira-sec")
		w1 := httptest.NewRecorder()
		ctrl.HandleJiraWebhook(w1, reqHeader)
		assert.Equal(t, http.StatusOK, w1.Code)

		reqBearer := httptest.NewRequest(http.MethodPost, "/jira", bytes.NewReader(jiraPayload))
		reqBearer.Header.Set("Authorization", "Bearer jira-sec")
		w2 := httptest.NewRecorder()
		ctrl.HandleJiraWebhook(w2, reqBearer)
		assert.Equal(t, http.StatusOK, w2.Code)
	})

	t.Run("linear empty secret fails closed with 401", func(t *testing.T) {
		ctrl := controllers.NewPMWebhooksController(nil, "jira-sec", "")
		req := httptest.NewRequest(http.MethodPost, "/linear", bytes.NewReader(linearPayload))
		w := httptest.NewRecorder()
		ctrl.HandleLinearWebhook(w, req)
		assert.Equal(t, http.StatusUnauthorized, w.Code)
	})

	t.Run("linear missing or bad signature fails closed with 401 and valid signature passes", func(t *testing.T) {
		ctrl := controllers.NewPMWebhooksController(nil, "jira-sec", "linear-sec")

		reqMissing := httptest.NewRequest(http.MethodPost, "/linear", bytes.NewReader(linearPayload))
		wMissing := httptest.NewRecorder()
		ctrl.HandleLinearWebhook(wMissing, reqMissing)
		assert.Equal(t, http.StatusUnauthorized, wMissing.Code)

		reqValid := httptest.NewRequest(http.MethodPost, "/linear", bytes.NewReader(linearPayload))
		reqValid.Header.Set("Linear-Signature", signSHA256HexRaw("linear-sec", linearPayload))
		wValid := httptest.NewRecorder()
		ctrl.HandleLinearWebhook(wValid, reqValid)
		assert.Equal(t, http.StatusOK, wValid.Code)
	})
}
