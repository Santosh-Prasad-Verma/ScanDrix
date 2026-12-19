package e2b_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/scandrix/backend/internal/sandbox/e2b"
)

func TestRunForensicExport_CapturesV2BeforeDelete_AndIsolatesEnv(t *testing.T) {
	var actions []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v2/sandboxes":
			actions = append(actions, "LIST:"+r.URL.RawQuery)
			if r.URL.Query().Get("state") != "running,paused" {
				t.Errorf("expected state=running,paused, got %q", r.URL.RawQuery)
			}
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Query().Get("nextToken") == "" {
				w.Header().Set("X-Next-Token", "page2")
				_ = json.NewEncoder(w).Encode([]e2b.SandboxV2Record{
					{SandboxID: "sbx-prod-run", State: "running", Metadata: map[string]string{"env": "production", "workspace_id": "ws-1"}},
					{SandboxID: "sbx-stg-run", State: "running", Metadata: map[string]string{"env": "staging"}},
				})
				return
			}
			_ = json.NewEncoder(w).Encode([]e2b.SandboxV2Record{
				{SandboxID: "sbx-prod-paused", State: "paused", Metadata: map[string]string{"env": "prod", "workspace_id": "ws-2"}},
			})
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/sandboxes/"):
			sbxID := strings.TrimPrefix(r.URL.Path, "/sandboxes/")
			actions = append(actions, "DELETE:"+sbxID)
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected HTTP request %s %s", r.Method, r.URL.String())
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	// 1. Read-only export (ConfirmDelete=false) exports production records & leases with 0 deletes.
	outDir := filepath.Join(t.TempDir(), "bundle-ro")
	rep, err := e2b.RunForensicExport(context.Background(), e2b.ForensicConfig{
		APIKey:        "e2b_test_forensic",
		Endpoint:      srv.URL,
		TargetEnv:     "production",
		OutDir:        outDir,
		ConfirmDelete: false,
		HTTPClient:    srv.Client(),
		LeaseFetcher: func(_ context.Context, _ time.Time) ([]e2b.ForensicLeaseRecord, error) {
			return []e2b.ForensicLeaseRecord{
				{PrKey: "ws-1:repo-1:42:job-1", SandboxID: "sbx-prod-run", State: "READY"},
			}, nil
		},
	})
	if err != nil {
		t.Fatalf("RunForensicExport read-only failed: %v", err)
	}
	if rep.TotalV2Listed != 3 || rep.MatchedSandboxes != 1 || rep.DeletedCount != 0 || rep.ExportedLeases != 1 {
		t.Fatalf("unexpected forensic report: %+v", rep)
	}
	if _, err := os.Stat(filepath.Join(outDir, "manifest.sha256")); err != nil {
		t.Fatalf("expected manifest.sha256: %v", err)
	}
	for _, act := range actions {
		if strings.HasPrefix(act, "DELETE:") {
			t.Fatalf("read-only export must never issue DELETE: %v", actions)
		}
	}

	// 2. ConfirmDelete=true writes export artifacts first, then deletes ONLY matched production IDs.
	actions = nil
	outDirDel := filepath.Join(t.TempDir(), "bundle-del")
	repDel, err := e2b.RunForensicExport(context.Background(), e2b.ForensicConfig{
		APIKey:        "e2b_test_forensic",
		Endpoint:      srv.URL,
		TargetEnv:     "production",
		OutDir:        outDirDel,
		ConfirmDelete: true,
		HTTPClient:    srv.Client(),
	})
	if err != nil {
		t.Fatalf("RunForensicExport confirm-delete failed: %v", err)
	}
	if repDel.DeletedCount != 1 || repDel.DeleteErrors != 0 {
		t.Fatalf("expected 1 deleted matching production sandbox, got %+v", repDel)
	}
	if _, err := os.Stat(filepath.Join(outDirDel, "deletions.json")); err != nil {
		t.Fatalf("expected deletions.json after ConfirmDelete: %v", err)
	}
	for _, act := range actions {
		if act == "DELETE:sbx-stg-run" {
			t.Fatalf("cross-environment staging sandbox was deleted during production forensic sweep!")
		}
	}
}

func TestCollectLiveV2Counts_ExposureReport(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v2/sandboxes" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode([]e2b.SandboxV2Record{
			{SandboxID: "sbx-1", State: "running", Metadata: map[string]string{"env": "production"}},
			{SandboxID: "sbx-2", State: "paused", Metadata: map[string]string{"env": "production"}},
			{SandboxID: "sbx-3", State: "paused", Metadata: map[string]string{"env": "staging"}},
		})
	}))
	defer srv.Close()

	rep := &e2b.ExposureReport{
		GeneratedAt: time.Now().UTC(),
		TargetEnv:   "production",
	}
	if err := e2b.CollectLiveV2Counts(context.Background(), rep, "e2b_exposure_secret", srv.URL, "production", srv.Client()); err != nil {
		t.Fatalf("CollectLiveV2Counts failed: %v", err)
	}
	if rep.LiveV2RunningCount == nil || *rep.LiveV2RunningCount != 1 {
		t.Fatalf("expected 1 running production sandbox, got %v", rep.LiveV2RunningCount)
	}
	if rep.LiveV2PausedCount == nil || *rep.LiveV2PausedCount != 1 {
		t.Fatalf("expected 1 paused production sandbox, got %v", rep.LiveV2PausedCount)
	}
	raw, _ := json.Marshal(rep)
	if strings.Contains(string(raw), "e2b_exposure_secret") {
		t.Fatal("exposure report output must never leak API key")
	}
}
