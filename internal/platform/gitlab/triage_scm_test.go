package gitlab_test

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
	"github.com/scandrix/backend/internal/platform/gitlab"
)

func TestGitLabService_Wave6Extensions(t *testing.T) {
	var seenMethod string
	var seenBody map[string]any

	mux := http.NewServeMux()
	mux.HandleFunc("/api/v4/projects/10/merge_requests/3", func(w http.ResponseWriter, r *http.Request) {
		seenMethod = r.Method
		_ = json.NewDecoder(r.Body).Decode(&seenBody)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"iid":3}`))
	})
	mux.HandleFunc("/api/v4/projects/10/repository/commits/sha1/statuses", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{"id": 1, "name": "test", "status": "success", "target_url": "https://gl/1"},
			{"id": 2, "name": "deploy", "status": "running", "target_url": "https://gl/2"},
		})
	})
	mux.HandleFunc("/api/v4/projects/10/merge_trains/merge_requests", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"message":"403 Forbidden"}`))
	})
	mux.HandleFunc("/api/v4/projects/10/repository/compare", func(w http.ResponseWriter, r *http.Request) {
		from := r.URL.Query().Get("from")
		if from == "main" {
			_ = json.NewEncoder(w).Encode(map[string]any{"commits": []any{map[string]any{"id": "c1"}}})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"commits": []any{map[string]any{"id": "c2"}, map[string]any{"id": "c3"}}})
	})
	mux.HandleFunc("/api/v4/projects/10/repository/files/gone.go", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"404 File Not Found"}`))
	})
	mux.HandleFunc("/api/v4/projects/10/repository/commits", func(w http.ResponseWriter, r *http.Request) {
		now := time.Now().UTC()
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{"author_name": "Alice", "author_email": "alice@gl.dev", "committed_date": now},
		})
	})
	mux.HandleFunc("/api/v4/projects", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("PRIVATE-TOKEN") == "bad" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"message":"401 Unauthorized"}`))
			return
		}
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{"path_with_namespace": "grp/app", "archived": false},
			{"path_with_namespace": "grp/old", "archived": true},
		})
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	svc := gitlab.NewGitLabService(gitlab.GitLabServiceConfig{BaseURL: srv.URL})
	org := types.OrganizationAndTeamData{AuthToken: "glpat-valid"}
	repo := &types.RepositoryDescriptor{ID: "10"}

	if err := svc.ClosePullRequest(context.Background(), org, repo, 3, ""); err != nil {
		t.Fatalf("ClosePullRequest: %v", err)
	}
	if seenMethod != http.MethodPut || seenBody["state_event"] != "close" {
		t.Fatalf("unexpected close payload: method=%s body=%+v", seenMethod, seenBody)
	}

	if err := svc.AddLabels(context.Background(), org, repo, 3, []string{"a", "b"}, ""); err != nil {
		t.Fatalf("AddLabels: %v", err)
	}
	if seenBody["add_labels"] != "a,b" {
		t.Fatalf("unexpected add_labels: %+v", seenBody)
	}
	if err := svc.RemoveLabels(context.Background(), org, repo, 3, []string{"a"}, ""); err != nil {
		t.Fatalf("RemoveLabels: %v", err)
	}
	if seenBody["remove_labels"] != "a" {
		t.Fatalf("unexpected remove_labels: %+v", seenBody)
	}

	rollup, err := svc.ListCheckRuns(context.Background(), org, repo, "sha1", "")
	if err != nil {
		t.Fatalf("ListCheckRuns: %v", err)
	}
	if rollup.State != "pending" || len(rollup.Checks) != 2 {
		t.Fatalf("expected pending rollup with 2 checks, got %+v", rollup)
	}

	if _, err := svc.EnqueueMergeQueue(context.Background(), org, repo, 3, "sha1", ""); !errors.Is(err, contracts.ErrCapabilityUnsupported) {
		t.Fatalf("expected ErrCapabilityUnsupported on 403 merge train, got %v", err)
	}

	comp, err := svc.CompareCommits(context.Background(), org, repo, "main", "sha1", []string{"gone.go"}, "")
	if err != nil {
		t.Fatalf("CompareCommits: %v", err)
	}
	if comp.AheadBy != 1 || comp.BehindBy != 2 || comp.Status != "diverged" || len(comp.BaseFilesMissing) != 1 {
		t.Fatalf("unexpected CompareCommits: %+v", comp)
	}

	hist, err := svc.GetFileCommitHistory(context.Background(), org, repo, "main", []string{"pkg/a.go"}, 5, "")
	if err != nil || len(hist) != 1 || hist[0].CommitCount != 1 {
		t.Fatalf("unexpected GetFileCommitHistory: err=%v hist=%+v", err, hist)
	}

	if _, err := svc.ListAccessibleRepositories(context.Background(), ""); err == nil {
		t.Fatal("expected empty token error")
	}
	if _, err := svc.ListAccessibleRepositories(context.Background(), "bad"); err == nil {
		t.Fatal("expected 401 error")
	}
	repos, err := svc.ListAccessibleRepositories(context.Background(), "glpat-valid")
	if err != nil || len(repos) != 1 || repos[0] != "grp/app" {
		t.Fatalf("unexpected ListAccessibleRepositories: err=%v repos=%+v", err, repos)
	}
}
