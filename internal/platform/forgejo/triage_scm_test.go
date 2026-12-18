package forgejo_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/scandrix/backend/internal/platform/domain/contracts"
	"github.com/scandrix/backend/internal/platform/domain/types"
	"github.com/scandrix/backend/internal/platform/forgejo"
)

func TestForgejoService_Wave6ExtensionsAndUnsupported(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/repos/acme/app/pulls/5", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"state":"closed"}`))
	})
	mux.HandleFunc("/api/v1/repos/acme/app/labels", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{"id": 11, "name": "triage:auto-close"},
		})
	})
	mux.HandleFunc("/api/v1/repos/acme/app/issues/5/labels", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`[]`))
	})
	mux.HandleFunc("/api/v1/repos/acme/app/issues/5/labels/11", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/api/v1/repos/acme/app/commits/sha1/statuses", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{"id": 1, "context": "ci", "status": "success", "updated_at": time.Now().UTC()},
		})
	})
	mux.HandleFunc("/api/v1/repos/acme/app/commits", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{
				"commit": map[string]any{"author": map[string]any{"name": "Alice", "email": "alice@fg.dev", "date": time.Now().UTC()}},
				"author": map[string]any{"login": "alice"},
			},
		})
	})
	mux.HandleFunc("/api/v1/repos/acme/app/compare/main...sha1", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"total_commits": 2})
	})
	mux.HandleFunc("/api/v1/repos/acme/app/compare/sha1...main", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"total_commits": 0})
	})
	mux.HandleFunc("/api/v1/repos/acme/app/contents/gone.go", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	mux.HandleFunc("/api/v1/user/repos", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "token bad" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{"full_name": "acme/app", "archived": false},
			{"full_name": "acme/old", "archived": true},
		})
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	svc := forgejo.NewForgejoService(forgejo.ForgejoServiceConfig{BaseURL: srv.URL})
	org := types.OrganizationAndTeamData{AuthToken: "fg-tok"}
	repo := &types.RepositoryDescriptor{Owner: "acme", Name: "app"}

	if err := svc.ClosePullRequest(context.Background(), org, repo, 5, ""); err != nil {
		t.Fatalf("ClosePullRequest: %v", err)
	}
	if err := svc.AddLabels(context.Background(), org, repo, 5, []string{"triage:auto-close"}, ""); err != nil {
		t.Fatalf("AddLabels: %v", err)
	}
	if err := svc.AddLabels(context.Background(), org, repo, 5, []string{"unknown-label"}, ""); !errors.Is(err, contracts.ErrCapabilityUnsupported) {
		t.Fatalf("expected ErrCapabilityUnsupported for missing label, got %v", err)
	}
	if err := svc.RemoveLabels(context.Background(), org, repo, 5, []string{"triage:auto-close"}, ""); err != nil {
		t.Fatalf("RemoveLabels: %v", err)
	}
	if rollup, err := svc.ListCheckRuns(context.Background(), org, repo, "sha1", ""); err != nil || rollup.State != "pass" {
		t.Fatalf("ListCheckRuns: err=%v rollup=%+v", err, rollup)
	}
	if _, err := svc.EnqueueMergeQueue(context.Background(), org, repo, 5, "sha1", ""); !errors.Is(err, contracts.ErrCapabilityUnsupported) {
		t.Fatalf("expected ErrCapabilityUnsupported for EnqueueMergeQueue, got %v", err)
	}
	if comp, err := svc.CompareCommits(context.Background(), org, repo, "main", "sha1", []string{"gone.go"}, ""); err != nil || comp.AheadBy != 2 || comp.Status != "ahead" || len(comp.BaseFilesMissing) != 1 {
		t.Fatalf("CompareCommits unexpected: err=%v comp=%+v", err, comp)
	}
	if hist, err := svc.GetFileCommitHistory(context.Background(), org, repo, "main", []string{"main.go"}, 5, ""); err != nil || len(hist) != 1 {
		t.Fatalf("GetFileCommitHistory: err=%v hist=%+v", err, hist)
	}
	if _, err := svc.ListAccessibleRepositories(context.Background(), ""); err == nil {
		t.Fatal("expected empty token error")
	}
	if _, err := svc.ListAccessibleRepositories(context.Background(), "bad"); err == nil {
		t.Fatal("expected 401 error")
	}
	if repos, err := svc.ListAccessibleRepositories(context.Background(), "fg-tok"); err != nil || len(repos) != 1 || repos[0] != "acme/app" {
		t.Fatalf("ListAccessibleRepositories: err=%v repos=%+v", err, repos)
	}
}
