package azuredevops

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/scandrix/backend/internal/platform/domain/contracts"
	"github.com/scandrix/backend/internal/platform/domain/types"
)

func TestAzureDevOpsService_Wave6ExtensionsAndUnsupported(t *testing.T) {
	var seenStatus string
	var createdLabels []string
	deletedLabel := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPatch:
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			seenStatus, _ = body["status"].(string)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"pullRequestId":5,"status":"abandoned"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/myproj/_apis/git/repositories/myrepo/pullRequests/5/labels":
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			createdLabels = append(createdLabels, body["name"])
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":"lbl-1","name":"` + body["name"] + `"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/myproj/_apis/git/repositories/myrepo/pullRequests/5/labels":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"value": []map[string]string{{"id": "lbl-1", "name": "stale"}},
			})
		case r.Method == http.MethodDelete && r.URL.Path == "/myproj/_apis/git/repositories/myrepo/pullRequests/5/labels/lbl-1":
			deletedLabel = true
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && r.URL.Path == "/myproj/_apis/git/repositories/myrepo/commits/sha/statuses":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"value": []map[string]any{
					{"id": 11, "state": "succeeded", "description": "CI Build", "context": map[string]string{"name": "ci/build"}},
					{"id": 12, "state": "failed", "description": "Lint", "context": map[string]string{"name": "ci/lint"}},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/myproj/_apis/git/repositories/myrepo/diffs/commits":
			_ = json.NewEncoder(w).Encode(map[string]any{"aheadCount": 3, "behindCount": 1})
		case r.Method == http.MethodGet && r.URL.Path == "/myproj/_apis/git/repositories/myrepo/items":
			if r.URL.Query().Get("path") == "/gone.go" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"path": r.URL.Query().Get("path")})
		case r.Method == http.MethodGet && r.URL.Path == "/myproj/_apis/git/repositories/myrepo/commits":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"value": []map[string]any{
					{"commitId": "c1", "author": map[string]string{"name": "Alice", "email": "alice@example.com", "date": "2026-12-01T10:00:00Z"}},
					{"commitId": "c2", "author": map[string]string{"name": "Alice", "email": "alice@example.com", "date": "2026-12-02T10:00:00Z"}},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	svc := NewAzureDevOpsService(AzureDevOpsServiceConfig{HTTPClient: srv.Client()})

	org := types.OrganizationAndTeamData{
		AuthToken: "ado-token",
		IntegrationCredentials: map[string]any{
			"org": srv.URL,
		},
	}
	repo := &types.RepositoryDescriptor{FullName: "myorg/myproj/myrepo"}

	if err := svc.ClosePullRequest(context.Background(), org, repo, 5, ""); err != nil {
		t.Fatalf("ClosePullRequest: %v", err)
	}
	if seenStatus != "abandoned" {
		t.Fatalf("expected status abandoned, got %q", seenStatus)
	}

	if err := svc.AddLabels(context.Background(), org, repo, 5, []string{"triage:ready"}, ""); err != nil {
		t.Fatalf("AddLabels: %v", err)
	}
	if len(createdLabels) != 1 || createdLabels[0] != "triage:ready" {
		t.Fatalf("expected label triage:ready created, got %v", createdLabels)
	}
	if err := svc.RemoveLabels(context.Background(), org, repo, 5, []string{"stale"}, ""); err != nil || !deletedLabel {
		t.Fatalf("RemoveLabels failed: err=%v deleted=%v", err, deletedLabel)
	}
	rollup, err := svc.ListCheckRuns(context.Background(), org, repo, "sha", "")
	if err != nil || rollup.State != "fail" || rollup.Total != 2 {
		t.Fatalf("ListCheckRuns: err=%v rollup=%+v", err, rollup)
	}
	comp, err := svc.CompareCommits(context.Background(), org, repo, "main", "sha", []string{"ok.go", "gone.go"}, "")
	if err != nil || comp.AheadBy != 3 || comp.BehindBy != 1 || comp.Status != "diverged" || len(comp.BaseFilesMissing) != 1 || comp.BaseFilesMissing[0] != "gone.go" {
		t.Fatalf("CompareCommits unexpected result: err=%v comp=%+v", err, comp)
	}
	hist, err := svc.GetFileCommitHistory(context.Background(), org, repo, "main", []string{"a.go"}, 5, "")
	if err != nil || len(hist) != 1 || hist[0].CommitCount != 2 || hist[0].AuthorEmail != "alice@example.com" {
		t.Fatalf("GetFileCommitHistory unexpected: err=%v hist=%+v", err, hist)
	}
	if _, err := svc.EnqueueMergeQueue(context.Background(), org, repo, 5, "sha", ""); !errors.Is(err, contracts.ErrCapabilityUnsupported) {
		t.Fatalf("expected ErrCapabilityUnsupported for EnqueueMergeQueue, got %v", err)
	}
	if _, err := svc.ListAccessibleRepositories(context.Background(), "tok"); !errors.Is(err, contracts.ErrCapabilityUnsupported) {
		t.Fatalf("expected ErrCapabilityUnsupported for ListAccessibleRepositories, got %v", err)
	}
}
