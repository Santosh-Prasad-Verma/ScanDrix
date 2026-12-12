package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/scandrix/backend/internal/config"
	"github.com/scandrix/backend/internal/workflows"
	"github.com/scandrix/backend/pkg/models"
)

type mockWorkflowOutbox struct {
	mu      sync.Mutex
	records []models.OutboxRecord
}

func (m *mockWorkflowOutbox) InsertOutboxEvent(_ context.Context, evt *models.OutboxRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.records = append(m.records, *evt)
	return nil
}

func TestCloudflareWorkflowCallbackHandler_SignatureAndOutbox(t *testing.T) {
	const secret = "wf-callback-test-secret"
	cfg := &config.Config{
		CloudflareWorkflowCallbackSecret: secret,
	}
	outbox := &mockWorkflowOutbox{}
	handler := buildCloudflareWorkflowCallbackHandler(cfg, outbox, nil, nil)

	body := []byte(`{"event":"workflow.repo_reindex","workspace_id":"11111111-1111-1111-1111-111111111111","repo_name":"acme/core"}`)
	ts := time.Now().UTC().Unix()
	sig := workflows.SignCallback(secret, ts, body)

	// 1. Valid signed callback persists into outbox
	req := httptest.NewRequest(http.MethodPost, "/webhooks/cloudflare-workflow", strings.NewReader(string(body)))
	req.Header.Set("X-ScanDrix-Workflow-Timestamp", strconv.FormatInt(ts, 10))
	req.Header.Set("X-ScanDrix-Workflow-Signature", sig)
	rec := httptest.NewRecorder()
	handler(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d (%s)", rec.Code, rec.Body.String())
	}
	if len(outbox.records) != 1 || outbox.records[0].EventType != "workflow.repo_reindex" {
		t.Fatalf("expected workflow.repo_reindex outbox record, got %+v", outbox.records)
	}

	// 2. Invalid signature rejected cleanly with 401
	badReq := httptest.NewRequest(http.MethodPost, "/webhooks/cloudflare-workflow", strings.NewReader(string(body)))
	badReq.Header.Set("X-ScanDrix-Workflow-Timestamp", strconv.FormatInt(ts, 10))
	badReq.Header.Set("X-ScanDrix-Workflow-Signature", "v1=deadbeef")
	badRec := httptest.NewRecorder()
	handler(badRec, badReq)
	if badRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 Unauthorized, got %d", badRec.Code)
	}
}
