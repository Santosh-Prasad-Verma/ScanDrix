package github_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/scandrix/backend/internal/platform/domain/types"
	"github.com/scandrix/backend/internal/platform/github"
)

func TestGitHubService_ResolveTokenPrioritizesAuthTokenAndTokenOverride(t *testing.T) {
	var seenAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"state":"closed"}`))
	}))
	defer srv.Close()

	svc := github.NewGitHubService(github.GitHubServiceConfig{BaseURL: srv.URL})
	repo := &types.RepositoryDescriptor{Owner: "acme", Name: "web"}

	orgData := types.OrganizationAndTeamData{
		AuthToken: "user-oauth-token",
		IntegrationCredentials: map[string]any{
			"token": "org-app-token",
		},
	}

	if err := svc.ClosePullRequest(context.Background(), orgData, repo, 12, ""); err != nil {
		t.Fatalf("ClosePullRequest failed: %v", err)
	}
	if seenAuth != "Bearer user-oauth-token" {
		t.Fatalf("expected AuthToken to take precedence over IntegrationCredentials, got %q", seenAuth)
	}

	if err := svc.ClosePullRequest(context.Background(), orgData, repo, 12, "override-token"); err != nil {
		t.Fatalf("ClosePullRequest with override failed: %v", err)
	}
	if seenAuth != "Bearer override-token" {
		t.Fatalf("expected tokenOverride to win, got %q", seenAuth)
	}
}

func TestGitHubService_LabelsAndClosePullRequest(t *testing.T) {
	var patchedState string
	var addedLabels []string
	var deletedPaths []string

	mux := http.NewServeMux()
	mux.HandleFunc("/repos/acme/web/pulls/7", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPatch {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		patchedState = body["state"]
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"state":"closed"}`))
	})
	mux.HandleFunc("/repos/acme/web/issues/7/labels", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var body struct {
			Labels []string `json:"labels"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		addedLabels = body.Labels
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`[]`))
	})
	mux.HandleFunc("/repos/acme/web/issues/7/labels/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		deletedPaths = append(deletedPaths, r.URL.Path)
		if strings.HasSuffix(r.URL.Path, "/missing-label") {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"Label does not exist"}`))
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	svc := github.NewGitHubService(github.GitHubServiceConfig{BaseURL: srv.URL})
	org := types.OrganizationAndTeamData{AuthToken: "tok"}
	repo := &types.RepositoryDescriptor{Owner: "acme", Name: "web"}

	if err := svc.ClosePullRequest(context.Background(), org, repo, 7, ""); err != nil {
		t.Fatalf("ClosePullRequest: %v", err)
	}
	if patchedState != "closed" {
		t.Fatalf("expected state=closed, got %q", patchedState)
	}

	if err := svc.AddLabels(context.Background(), org, repo, 7, []string{"triage:auto-close", "needs-rebase"}, ""); err != nil {
		t.Fatalf("AddLabels: %v", err)
	}
	if len(addedLabels) != 2 || addedLabels[0] != "triage:auto-close" {
		t.Fatalf("unexpected added labels: %+v", addedLabels)
	}

	if err := svc.RemoveLabels(context.Background(), org, repo, 7, []string{"stale", "missing-label"}, ""); err != nil {
		t.Fatalf("RemoveLabels should ignore 404 on missing label, got: %v", err)
	}
	if len(deletedPaths) != 2 {
		t.Fatalf("expected 2 delete calls, got %d", len(deletedPaths))
	}
}

func TestGitHubService_ListCheckRuns_PaginationAndRollup(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/acme/web/commits/sha-trunc/check-runs", func(w http.ResponseWriter, r *http.Request) {
		page := r.URL.Query().Get("page")
		runs := make([]map[string]any, 100)
		for i := range runs {
			runs[i] = map[string]any{
				"id":         i + 1,
				"name":       fmt.Sprintf("check-%s-%d", page, i),
				"status":     "completed",
				"conclusion": "success",
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"total_count": 650,
			"check_runs":  runs,
		})
	})
	mux.HandleFunc("/repos/acme/web/commits/sha-trunc/status", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"statuses": []any{}})
	})

	mux.HandleFunc("/repos/acme/web/commits/sha-fail/check-runs", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"total_count": 1,
			"check_runs": []map[string]any{
				{"id": 1, "name": "ci/build", "status": "completed", "conclusion": "success"},
			},
		})
	})
	mux.HandleFunc("/repos/acme/web/commits/sha-fail/status", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"statuses": []map[string]any{
				{"id": 9, "context": "legacy/lint", "state": "error", "updated_at": time.Now().UTC()},
			},
		})
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	svc := github.NewGitHubService(github.GitHubServiceConfig{BaseURL: srv.URL})
	org := types.OrganizationAndTeamData{AuthToken: "tok"}
	repo := &types.RepositoryDescriptor{Owner: "acme", Name: "web"}

	truncRes, err := svc.ListCheckRuns(context.Background(), org, repo, "sha-trunc", "")
	if err != nil {
		t.Fatalf("ListCheckRuns truncated: %v", err)
	}
	if !truncRes.Truncated || truncRes.State != "truncated" || len(truncRes.Checks) != 500 || truncRes.Total != 650 {
		t.Fatalf("expected truncated rollup with 500 checks and total 650, got %+v (len=%d)", truncRes, len(truncRes.Checks))
	}

	failRes, err := svc.ListCheckRuns(context.Background(), org, repo, "sha-fail", "")
	if err != nil {
		t.Fatalf("ListCheckRuns fail: %v", err)
	}
	if failRes.State != "fail" || failRes.Truncated || len(failRes.Checks) != 2 {
		t.Fatalf("expected fail rollup from legacy status error, got %+v", failRes)
	}
}

func TestGitHubService_EnqueueMergeQueue_CompareAndHistory(t *testing.T) {
	var gqlCalls atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/graphql", func(w http.ResponseWriter, r *http.Request) {
		n := gqlCalls.Add(1)
		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if n == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"repository": map[string]any{
						"pullRequest": map[string]any{"id": "PR_kwDO123"},
					},
				},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"enqueuePullRequest": map[string]any{
					"mergeQueueEntry": map[string]any{
						"state":    "QUEUED",
						"position": 3,
					},
				},
			},
		})
	})
	mux.HandleFunc("/repos/acme/web/compare/main...abc123", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ahead_by":  2,
			"behind_by": 7,
			"status":    "diverged",
		})
	})
	mux.HandleFunc("/repos/acme/web/contents/exists.go", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"name":"exists.go"}`))
	})
	mux.HandleFunc("/repos/acme/web/contents/deleted.go", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"Not Found"}`))
	})
	mux.HandleFunc("/repos/acme/web/commits", func(w http.ResponseWriter, r *http.Request) {
		now := time.Now().UTC().Truncate(time.Second)
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{
				"commit": map[string]any{
					"author": map[string]any{"name": "Alice", "email": "alice@acme.dev", "date": now},
				},
				"author": map[string]any{"login": "alice"},
			},
			{
				"commit": map[string]any{
					"author": map[string]any{"name": "Alice", "email": "alice@acme.dev", "date": now.Add(-time.Hour)},
				},
				"author": map[string]any{"login": "alice"},
			},
			{
				"commit": map[string]any{
					"author": map[string]any{"name": "Bob", "email": "bob@acme.dev", "date": now.Add(-2 * time.Hour)},
				},
				"author": map[string]any{"login": "bob"},
			},
		})
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	svc := github.NewGitHubService(github.GitHubServiceConfig{BaseURL: srv.URL, GraphQLURL: srv.URL + "/graphql"})
	org := types.OrganizationAndTeamData{AuthToken: "tok"}
	repo := &types.RepositoryDescriptor{Owner: "acme", Name: "web"}

	mq, err := svc.EnqueueMergeQueue(context.Background(), org, repo, 42, "abc123", "")
	if err != nil {
		t.Fatalf("EnqueueMergeQueue: %v", err)
	}
	if !mq.Queued || mq.State != "queued" || mq.Position != 3 {
		t.Fatalf("unexpected MergeQueueResult: %+v", mq)
	}

	comp, err := svc.CompareCommits(context.Background(), org, repo, "main", "abc123", []string{"exists.go", "deleted.go"}, "")
	if err != nil {
		t.Fatalf("CompareCommits: %v", err)
	}
	if comp.AheadBy != 2 || comp.BehindBy != 7 || comp.Status != "diverged" || len(comp.BaseFilesMissing) != 1 || comp.BaseFilesMissing[0] != "deleted.go" {
		t.Fatalf("unexpected CompareCommits result: %+v", comp)
	}

	hist, err := svc.GetFileCommitHistory(context.Background(), org, repo, "main", []string{"pkg/auth.go"}, 10, "")
	if err != nil {
		t.Fatalf("GetFileCommitHistory: %v", err)
	}
	if len(hist) != 2 || hist[0].AuthorLogin != "alice" || hist[0].CommitCount != 2 || hist[1].AuthorLogin != "bob" {
		t.Fatalf("unexpected file commit history: %+v", hist)
	}
}

func TestGitHubService_ListAccessibleRepositories_FailClosedAndPaginated(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/user/repos", func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		if auth == "Bearer expired" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"message":"Bad credentials"}`))
			return
		}
		if auth == "Bearer forbidden" {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"message":"Forbidden"}`))
			return
		}
		if r.URL.Query().Get("page") == "1" {
			items := make([]map[string]any, 100)
			for i := range items {
				items[i] = map[string]any{
					"full_name": fmt.Sprintf("acme/repo-%d", i),
					"archived":  i == 0,
				}
			}
			_ = json.NewEncoder(w).Encode(items)
			return
		}
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{"full_name": "acme/final-repo", "archived": false},
		})
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()
	svc := github.NewGitHubService(github.GitHubServiceConfig{BaseURL: srv.URL})

	if _, err := svc.ListAccessibleRepositories(context.Background(), "   "); err == nil {
		t.Fatal("expected empty token to fail closed")
	}
	if _, err := svc.ListAccessibleRepositories(context.Background(), "expired"); err == nil {
		t.Fatal("expected 401 to fail closed")
	}
	if _, err := svc.ListAccessibleRepositories(context.Background(), "forbidden"); err == nil {
		t.Fatal("expected 403 to fail closed")
	}

	repos, err := svc.ListAccessibleRepositories(context.Background(), "valid-token")
	if err != nil {
		t.Fatalf("ListAccessibleRepositories valid: %v", err)
	}
	if len(repos) != 100 { // 99 non-archived from page 1 + 1 from page 2
		t.Fatalf("expected 100 non-archived repos across 2 pages, got %d", len(repos))
	}
	if repos[len(repos)-1] != "acme/final-repo" {
		t.Fatalf("unexpected last repo: %q", repos[len(repos)-1])
	}
	if errors.Is(err, context.Canceled) {
		t.Fatal("unexpected context error")
	}
}
