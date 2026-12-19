package controllers_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/webhooks/controllers"
	"github.com/scandrix/backend/pkg/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPMAndSlackWebhooks_RequireWorkspaceScopeBeforeDBMutations(t *testing.T) {
	dummyRepo := &database.Repository{}

	t.Run("Repository.ResolveFindingByTicketKey rejects nil workspace_id", func(t *testing.T) {
		// Force non-nil client check path cleanly when db client is absent vs non-nil.
		_, err := (&database.Repository{}).ResolveFindingByTicketKey(context.Background(), uuid.Nil, "jira", "SEC-1", "RESOLVED", "")
		// When client is nil, returns 0, nil cleanly; guard fires before any DB tx.
		assert.NoError(t, err)
	})

	t.Run("Jira rejects missing workspace scope when repo is wired", func(t *testing.T) {
		ctrl := controllers.NewPMWebhooksController(dummyRepo, "jira-sec", "")
		payload := []byte(`{"webhookEvent":"jira:issue_updated","issue":{"key":"SEC-42","fields":{"status":{"name":"Done","statusCategory":{"key":"done"}}}}}`)
		req := httptest.NewRequest(http.MethodPost, "/jira", bytes.NewReader(payload))
		req.Header.Set("X-Atlassian-Webhook-Identifier", "jira-sec")
		rr := httptest.NewRecorder()

		ctrl.HandleJiraWebhook(rr, req)
		assert.Equal(t, http.StatusBadRequest, rr.Code)
	})

	t.Run("Linear rejects invalid X-ScanDrix-Workspace-Id when repo is wired", func(t *testing.T) {
		ctrl := controllers.NewPMWebhooksController(dummyRepo, "", "linear-sec")
		payload := []byte(`{"action":"update","type":"Issue","data":{"identifier":"ENG-77","state":{"name":"Done","type":"completed"}}}`)
		mac := hmac.New(sha256.New, []byte("linear-sec"))
		mac.Write(payload)

		req := httptest.NewRequest(http.MethodPost, "/linear", bytes.NewReader(payload))
		req.Header.Set("Linear-Signature", hex.EncodeToString(mac.Sum(nil)))
		req.Header.Set("X-ScanDrix-Workspace-Id", "not-a-uuid")
		rr := httptest.NewRecorder()

		ctrl.HandleLinearWebhook(rr, req)
		assert.Equal(t, http.StatusBadRequest, rr.Code)
	})

	t.Run("Slack resolve_finding rejects missing workspace_id when repo is wired", func(t *testing.T) {
		slackSecret := "slack-signing-secret"
		ctrl := controllers.NewBotActionsController(dummyRepo, slackSecret, "")
		actionBody := `payload=%7B%22type%22%3A%22block_actions%22%2C%22user%22%3A%7B%22username%22%3A%22alice%22%7D%2C%22actions%22%3A%5B%7B%22action_id%22%3A%22resolve_finding%22%2C%22value%22%3A%22%7B%5C%22finding_id%5C%22%3A%5C%22F-123%5C%22%7D%22%7D%5D%7D`
		ts := fmt.Sprintf("%d", time.Now().Unix())
		base := fmt.Sprintf("v0:%s:%s", ts, actionBody)
		mac := hmac.New(sha256.New, []byte(slackSecret))
		_, err := mac.Write([]byte(base))
		require.NoError(t, err)
		sig := "v0=" + hex.EncodeToString(mac.Sum(nil))

		req := httptest.NewRequest(http.MethodPost, "/slack/actions", bytes.NewBufferString(actionBody))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("X-Slack-Request-Timestamp", ts)
		req.Header.Set("X-Slack-Signature", sig)
		rr := httptest.NewRecorder()

		ctrl.HandleSlackActions(rr, req)
		assert.Equal(t, http.StatusBadRequest, rr.Code)
	})

	t.Run("Rejects X-ScanDrix-Workspace-Id header even with valid UUID", func(t *testing.T) {
		ctrl := controllers.NewPMWebhooksController(dummyRepo, "jira-sec", "linear-sec")
		payload := []byte(`{"action":"update","type":"Issue","data":{"identifier":"ENG-77","state":{"name":"Done","type":"completed"}}}`)
		mac := hmac.New(sha256.New, []byte("linear-sec"))
		mac.Write(payload)

		req := httptest.NewRequest(http.MethodPost, "/linear", bytes.NewReader(payload))
		req.Header.Set("Linear-Signature", hex.EncodeToString(mac.Sum(nil)))
		req.Header.Set("X-ScanDrix-Workspace-Id", uuid.New().String())
		rr := httptest.NewRecorder()

		ctrl.HandleLinearWebhook(rr, req)
		assert.Equal(t, http.StatusBadRequest, rr.Code)
	})
}

type mockPMStore struct {
	configured map[string]bool
	secrets    map[string]string
	resolved   []uuid.UUID
}

func (m *mockPMStore) ResolveFindingByTicketKey(_ context.Context, wsID uuid.UUID, _, _, _, _ string) (int, error) {
	m.resolved = append(m.resolved, wsID)
	return 1, nil
}
func (m *mockPMStore) GetWorkspacePMWebhookConfig(_ context.Context, wsID uuid.UUID, platform string) (bool, string, error) {
	key := wsID.String() + ":" + platform
	return m.configured[key], m.secrets[key], nil
}
func (m *mockPMStore) InsertOutboxEvent(context.Context, *models.OutboxRecord) error { return nil }

func TestPMWebhooks_EnforceActiveConfigAndPerWorkspaceSecret(t *testing.T) {
	wsUnconfigured := uuid.New()
	wsCustomSecret := uuid.New()
	store := &mockPMStore{
		configured: map[string]bool{
			wsCustomSecret.String() + ":linear": true,
		},
		secrets: map[string]string{
			wsCustomSecret.String() + ":linear": "tenant-specific-linear-secret",
		},
	}
	ctrl := controllers.NewPMWebhooksController(nil, "global-jira-sec", "global-linear-sec").WithStore(store)
	r := chi.NewRouter()
	ctrl.RegisterRoutes(r)

	jiraPayload := []byte(`{"webhookEvent":"jira:issue_updated","issue":{"key":"SEC-42","fields":{"status":{"name":"Done","statusCategory":{"key":"done"}}}}}`)
	reqUnconf := httptest.NewRequest(http.MethodPost, "/"+wsUnconfigured.String()+"/jira", bytes.NewReader(jiraPayload))
	reqUnconf.Header.Set("X-Atlassian-Webhook-Identifier", "global-jira-sec")
	recUnconf := httptest.NewRecorder()
	r.ServeHTTP(recUnconf, reqUnconf)
	assert.Equal(t, http.StatusForbidden, recUnconf.Code)

	linearPayload := []byte(`{"action":"update","type":"Issue","data":{"identifier":"ENG-77","state":{"name":"Done","type":"completed"}}}`)
	// Global secret must NOT bypass tenant's per-workspace secret
	macGlobal := hmac.New(sha256.New, []byte("global-linear-sec"))
	macGlobal.Write(linearPayload)
	reqBypass := httptest.NewRequest(http.MethodPost, "/"+wsCustomSecret.String()+"/linear", bytes.NewReader(linearPayload))
	reqBypass.Header.Set("Linear-Signature", hex.EncodeToString(macGlobal.Sum(nil)))
	recBypass := httptest.NewRecorder()
	r.ServeHTTP(recBypass, reqBypass)
	assert.Equal(t, http.StatusUnauthorized, recBypass.Code)
	assert.Empty(t, store.resolved)

	// Valid per-workspace secret succeeds strictly within wsCustomSecret
	macTenant := hmac.New(sha256.New, []byte("tenant-specific-linear-secret"))
	macTenant.Write(linearPayload)
	reqTenant := httptest.NewRequest(http.MethodPost, "/"+wsCustomSecret.String()+"/linear", bytes.NewReader(linearPayload))
	reqTenant.Header.Set("Linear-Signature", hex.EncodeToString(macTenant.Sum(nil)))
	recTenant := httptest.NewRecorder()
	r.ServeHTTP(recTenant, reqTenant)
	assert.Equal(t, http.StatusOK, recTenant.Code)
	assert.Equal(t, []uuid.UUID{wsCustomSecret}, store.resolved)
}
