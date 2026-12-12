package workflows

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestCloudflareClient_FailOpenAndSSRFGuard(t *testing.T) {
	c, err := NewCloudflareClient(Config{})
	if err != nil || c != nil {
		t.Fatalf("expected nil,nil when unconfigured; got %+v, %v", c, err)
	}

	_, err = NewCloudflareClient(Config{
		AccountID:    "acc-1",
		WorkflowName: "scandrix-ops",
		APIToken:     "tok",
		BaseURL:      "http://insecure.example.com",
	})
	if err == nil {
		t.Fatalf("expected error for non-HTTPS non-local endpoint")
	}
}

func TestCloudflareClient_TriggerInstanceAndVerifyCallback(t *testing.T) {
	var capturedPath string
	var capturedBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedPath = r.URL.Path
		if r.Header.Get("Authorization") != "Bearer cf-wf-tok" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&capturedBody); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"success":true,"result":{"id":"wf-inst-99","status":"queued"}}`))
	}))
	defer srv.Close()

	client, err := NewCloudflareClient(Config{
		AccountID:      "acc-xyz",
		WorkflowName:   "scandrix-ops-workflow",
		APIToken:       "cf-wf-tok",
		BaseURL:        srv.URL,
		CallbackSecret: "cb-secret-123",
	})
	if err != nil || client == nil {
		t.Fatalf("unexpected client build error: %v", err)
	}

	res, err := client.Trigger(context.Background(), TriggerParams{
		InstanceID:  "reindex-repo-42",
		Action:      ActionRepoReindex,
		WorkspaceID: "ws-1",
		RepoName:    "acme/monorepo",
		HeadSHA:     "deadbeef",
		ChunkSize:   500,
	})
	if err != nil {
		t.Fatalf("trigger failed: %v", err)
	}
	if res.ID != "wf-inst-99" || res.Status != "queued" {
		t.Fatalf("unexpected workflow trigger result: %+v", res)
	}
	if capturedPath != "/acc-xyz/workflows/scandrix-ops-workflow/instances" {
		t.Fatalf("unexpected path: %s", capturedPath)
	}
	if capturedBody["id"] != "reindex-repo-42" {
		t.Fatalf("expected idempotency id to propagate, got %+v", capturedBody["id"])
	}

	raw := []byte(`{"event":"workflow.watchdog_sweep"}`)
	now := time.Now().UTC()
	ts := now.Unix()
	sig := SignCallback("cb-secret-123", ts, raw)
	if err := VerifyCallback("cb-secret-123", stringInt64(ts), sig, raw, now); err != nil {
		t.Fatalf("expected valid signature to verify cleanly: %v", err)
	}
	if err := VerifyCallback("cb-secret-123", stringInt64(ts), "v1=0000", raw, now); err == nil {
		t.Fatalf("expected signature mismatch rejection")
	}
	if err := VerifyCallback("cb-secret-123", stringInt64(ts-600), sig, raw, now); err == nil {
		t.Fatalf("expected expired timestamp rejection")
	}
}

func stringInt64(v int64) string {
	return time.Unix(v, 0).UTC().Format("0")[:0] + int64Decimal(v)
}

func int64Decimal(v int64) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var buf [32]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
