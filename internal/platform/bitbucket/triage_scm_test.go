package bitbucket_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/scandrix/backend/internal/platform/bitbucket"
	"github.com/scandrix/backend/internal/platform/domain/contracts"
	"github.com/scandrix/backend/internal/platform/domain/types"
)

func TestBitbucketServices_Wave6ExtensionsAndUnsupported(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/repositories/ws/repo/pullrequests/9/decline", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"state":"DECLINED"}`))
	})
	mux.HandleFunc("/repositories/ws/repo/commit/sha1/statuses", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"values": []map[string]any{
				{"uuid": "{1}", "key": "ci", "name": "CI", "state": "SUCCESSFUL"},
			},
		})
	})
	mux.HandleFunc("/repositories", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer bad" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"values": []map[string]any{{"full_name": "ws/repo"}},
		})
	})
	mux.HandleFunc("/rest/api/1.0/projects/PRJ/repos/r1/pull-requests/4", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"id": 4, "version": 2})
	})
	mux.HandleFunc("/rest/api/1.0/projects/PRJ/repos/r1/pull-requests/4/decline", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("version") != "2" {
			w.WriteHeader(http.StatusConflict)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"state":"DECLINED"}`))
	})
	mux.HandleFunc("/rest/build-status/1.0/commits/sha2", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"values":     []map[string]any{{"key": "b1", "name": "Build", "state": "FAILED"}},
			"isLastPage": true,
		})
	})
	mux.HandleFunc("/repositories/ws/repo/commits/sha1", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"values": []map[string]any{{"hash": "c1"}, {"hash": "c2"}}})
	})
	mux.HandleFunc("/repositories/ws/repo/commits/main", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("path") == "a.go" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"values": []map[string]any{
					{"date": "2026-12-01T10:00:00Z", "author": map[string]any{"raw": "Bob <bob@example.com>", "user": map[string]string{"nickname": "bob", "display_name": "Bob"}}},
				},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"values": []map[string]any{}})
	})
	mux.HandleFunc("/repositories/ws/repo/src/main/missing.go", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	mux.HandleFunc("/rest/api/1.0/projects/PRJ/repos/r1/commits", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("path") == "a.go" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"values": []map[string]any{
					{"authorTimestamp": 1764583200000, "author": map[string]string{"name": "carol", "emailAddress": "carol@example.com", "displayName": "Carol"}},
				},
			})
			return
		}
		if r.URL.Query().Get("until") == "sha2" {
			_ = json.NewEncoder(w).Encode(map[string]any{"values": []map[string]any{{"id": "1"}}})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"values": []map[string]any{{"id": "0"}}})
	})
	mux.HandleFunc("/rest/api/1.0/projects/PRJ/repos/r1/browse/missing.go", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	cloud := bitbucket.NewBitbucketCloudService(bitbucket.BitbucketCloudConfig{BaseURL: srv.URL})
	server := bitbucket.NewBitbucketServerService(bitbucket.BitbucketServerConfig{BaseURL: srv.URL})
	router := bitbucket.NewBitbucketService(cloud, server)

	orgCloud := types.OrganizationAndTeamData{AuthToken: "bb-tok"}
	repoCloud := &types.RepositoryDescriptor{Owner: "ws", Name: "repo"}

	if err := router.ClosePullRequest(context.Background(), orgCloud, repoCloud, 9, ""); err != nil {
		t.Fatalf("Cloud ClosePullRequest: %v", err)
	}
	if rollup, err := router.ListCheckRuns(context.Background(), orgCloud, repoCloud, "sha1", ""); err != nil || rollup.State != "pass" {
		t.Fatalf("Cloud ListCheckRuns: err=%v rollup=%+v", err, rollup)
	}
	if _, err := router.ListAccessibleRepositories(context.Background(), ""); err == nil {
		t.Fatal("expected empty token error on ListAccessibleRepositories")
	}
	if _, err := router.ListAccessibleRepositories(context.Background(), "bad"); err == nil {
		t.Fatal("expected 401 error on ListAccessibleRepositories")
	}
	if repos, err := router.ListAccessibleRepositories(context.Background(), "good"); err != nil || len(repos) != 1 || repos[0] != "ws/repo" {
		t.Fatalf("Cloud ListAccessibleRepositories: err=%v repos=%+v", err, repos)
	}

	orgServer := types.OrganizationAndTeamData{
		AuthToken:              "bbs-tok",
		IntegrationCredentials: map[string]any{"isServer": true},
	}
	repoServer := &types.RepositoryDescriptor{Owner: "PRJ", Name: "r1"}
	if err := router.ClosePullRequest(context.Background(), orgServer, repoServer, 4, ""); err != nil {
		t.Fatalf("Server ClosePullRequest: %v", err)
	}
	if rollup, err := router.ListCheckRuns(context.Background(), orgServer, repoServer, "sha2", ""); err != nil || rollup.State != "fail" {
		t.Fatalf("Server ListCheckRuns: err=%v rollup=%+v", err, rollup)
	}

	compCloud, err := router.CompareCommits(context.Background(), orgCloud, repoCloud, "main", "sha1", []string{"missing.go"}, "")
	if err != nil || compCloud.AheadBy != 2 || compCloud.Status != "ahead" || len(compCloud.BaseFilesMissing) != 1 {
		t.Fatalf("Cloud CompareCommits unexpected: err=%v comp=%+v", err, compCloud)
	}
	histCloud, err := router.GetFileCommitHistory(context.Background(), orgCloud, repoCloud, "main", []string{"a.go"}, 5, "")
	if err != nil || len(histCloud) != 1 || histCloud[0].AuthorLogin != "bob" {
		t.Fatalf("Cloud GetFileCommitHistory unexpected: err=%v hist=%+v", err, histCloud)
	}
	compServer, err := router.CompareCommits(context.Background(), orgServer, repoServer, "main", "sha2", []string{"missing.go"}, "")
	if err != nil || compServer.AheadBy != 1 || compServer.BehindBy != 1 || compServer.Status != "diverged" || len(compServer.BaseFilesMissing) != 1 {
		t.Fatalf("Server CompareCommits unexpected: err=%v comp=%+v", err, compServer)
	}
	histServer, err := router.GetFileCommitHistory(context.Background(), orgServer, repoServer, "main", []string{"a.go"}, 5, "")
	if err != nil || len(histServer) != 1 || histServer[0].AuthorLogin != "carol" {
		t.Fatalf("Server GetFileCommitHistory unexpected: err=%v hist=%+v", err, histServer)
	}

	for _, svc := range []contracts.ICodeManagementService{cloud, server} {
		if err := svc.AddLabels(context.Background(), orgCloud, repoCloud, 1, []string{"a"}, ""); !errors.Is(err, contracts.ErrCapabilityUnsupported) {
			t.Fatalf("expected ErrCapabilityUnsupported for AddLabels, got %v", err)
		}
		if err := svc.RemoveLabels(context.Background(), orgCloud, repoCloud, 1, []string{"a"}, ""); !errors.Is(err, contracts.ErrCapabilityUnsupported) {
			t.Fatalf("expected ErrCapabilityUnsupported for RemoveLabels, got %v", err)
		}
		if _, err := svc.EnqueueMergeQueue(context.Background(), orgCloud, repoCloud, 1, "sha", ""); !errors.Is(err, contracts.ErrCapabilityUnsupported) {
			t.Fatalf("expected ErrCapabilityUnsupported for EnqueueMergeQueue, got %v", err)
		}
	}
	if _, err := server.ListAccessibleRepositories(context.Background(), "tok"); !errors.Is(err, contracts.ErrCapabilityUnsupported) {
		t.Fatalf("expected ErrCapabilityUnsupported for server ListAccessibleRepositories, got %v", err)
	}
}
