// ═══════════════════════════════════════════════════════════════
// ScanDrix AI - Enterprise Rule System
// File: drixy_rules_sync_listener_test.go
// ═══════════════════════════════════════════════════════════════

package listeners_test

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/scandrix/backend/internal/rules/drixy/domain/interfaces"
	"github.com/scandrix/backend/internal/rules/drixy/infrastructure/adapters/listeners"
	"github.com/scandrix/backend/internal/rules/drixy/infrastructure/adapters/repositories"
	"github.com/scandrix/backend/internal/rules/drixy/infrastructure/adapters/services"
)

type spySyncEnqueuer struct {
	mu      sync.Mutex
	calls   []services.SyncRepositoryParams
	started chan struct{}
	release chan struct{}
}

func (s *spySyncEnqueuer) EnqueueRuleSync(_ context.Context, params services.SyncRepositoryParams) error {
	if s.started != nil {
		select {
		case s.started <- struct{}{}:
		default:
		}
	}
	if s.release != nil {
		<-s.release
	}
	s.mu.Lock()
	s.calls = append(s.calls, params)
	s.mu.Unlock()
	return nil
}

func TestDrixyRulesSyncListener(t *testing.T) {
	rulesRepo := repositories.NewPostgresDrixyRulesRepository(nil)
	ruleLikeRepo := repositories.NewPostgresRuleLikeRepository(nil)
	ruleLikeSvc := services.NewRuleLikeService(ruleLikeRepo)
	rulesSvc := services.NewDrixyRulesService(rulesRepo, ruleLikeSvc)
	syncSvc := services.NewDrixyRulesSyncService(rulesSvc)

	listener := listeners.NewDrixyRulesSyncListener(syncSvc, rulesSvc)

	t.Run("Non-merged PR is ignored", func(t *testing.T) {
		err := listener.HandlePullRequestClosed(context.Background(), listeners.PullRequestClosedEvent{
			OrganizationID: "org-1",
			TeamID:         "team-1",
			RepositoryID:   "repo-1",
			Merged:         false,
			ModifiedFiles:  []string{".scandrix/rules/security.md"},
		})
		if err != nil {
			t.Fatalf("expected nil error for unmerged PR, got: %v", err)
		}
	})

	t.Run("Merged PR with non-rule files is ignored", func(t *testing.T) {
		err := listener.HandlePullRequestClosed(context.Background(), listeners.PullRequestClosedEvent{
			OrganizationID: "org-1",
			TeamID:         "team-1",
			RepositoryID:   "repo-1",
			Merged:         true,
			ModifiedFiles:  []string{"src/main.ts", "package.json"},
		})
		if err != nil {
			t.Fatalf("expected nil error for unrelated files, got: %v", err)
		}
	})

	t.Run("Merged PR with rule files triggers sync check", func(t *testing.T) {
		err := listener.HandlePullRequestClosed(context.Background(), listeners.PullRequestClosedEvent{
			OrganizationID: "org-1",
			TeamID:         "team-1",
			RepositoryID:   "repo-1",
			Merged:         true,
			ModifiedFiles:  []string{".scandrix/rules/perf.md"},
		})
		if err != nil {
			t.Fatalf("expected nil error, got: %v", err)
		}
	})

	t.Run("Recognizes broad IDE and agent instruction paths", func(t *testing.T) {
		paths := []string{
			".github/copilot-instructions.md",
			".github/instructions/security.instructions.md",
			".cursor/rules/backend.mdc",
			"packages/api/CLAUDE.md",
			"packages/web/AGENTS.md",
			".windsurfrules",
			".sourcegraph/go.rule.md",
			".aider.conf.yml",
		}
		for _, p := range paths {
			if !listeners.IsSupportedRuleChangePath(p) {
				t.Errorf("expected rule path %q to trigger sync listener", p)
			}
		}
	})

	t.Run("Coalesces same-repo merges via singleflight without blocking parallel repos", func(t *testing.T) {
		started := make(chan struct{}, 4)
		release := make(chan struct{})
		enq := &spySyncEnqueuer{started: started, release: release}
		asyncListener := listeners.NewDrixyRulesSyncListener(syncSvc, rulesSvc).WithSyncEnqueuer(enq)

		var wg sync.WaitGroup
		var errCount atomic.Int32

		// Fire 4 concurrent identical events for repo-A
		for i := 0; i < 4; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := asyncListener.HandlePullRequestClosed(context.Background(), listeners.PullRequestClosedEvent{
					OrganizationID: "org-1",
					RepositoryID:   "repo-A",
					BaseBranch:     "main",
					Merged:         true,
					ModifiedFiles:  []string{"AGENTS.md"},
				}); err != nil {
					errCount.Add(1)
				}
			}()
		}

		// Wait for repo-A enqueue to enter singleflight, then fire repo-B
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for repo-A enqueue start")
		}

		doneB := make(chan error, 1)
		go func() {
			doneB <- asyncListener.HandlePullRequestClosed(context.Background(), listeners.PullRequestClosedEvent{
				OrganizationID: "org-1",
				RepositoryID:   "repo-B",
				BaseBranch:     "main",
				Merged:         true,
				ModifiedFiles:  []string{".github/copilot-instructions.md"},
			})
		}()

		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("repo-B blocked behind repo-A; listener must not serialize across distinct repos")
		}

		// Give the other 3 repo-A callers time to block inside singleflight before releasing
		time.Sleep(15 * time.Millisecond)
		close(release)
		if err := <-doneB; err != nil {
			t.Fatalf("repo-B sync error: %v", err)
		}
		wg.Wait()
		if errCount.Load() != 0 {
			t.Fatalf("expected 0 errors across coalesced workers, got %d", errCount.Load())
		}

		enq.mu.Lock()
		totalCalls := len(enq.calls)
		enq.mu.Unlock()
		if totalCalls != 2 {
			t.Fatalf("expected singleflight to coalesce repo-A (1 call) + repo-B (1 call) = 2 calls, got %d", totalCalls)
		}
	})

	t.Run("IsGlobalSourceRepository correctly identifies configured sources", func(t *testing.T) {
		config := &interfaces.GlobalRulesSourceConfig{
			Repositories: []interfaces.GlobalRulesSourceRepository{
				{ID: "global-repo-1", Name: "company/global-rules"},
			},
		}

		if !listener.IsGlobalSourceRepository(config, "global-repo-1") {
			t.Errorf("expected global-repo-1 to be recognized as source")
		}
		if listener.IsGlobalSourceRepository(config, "other-repo") {
			t.Errorf("expected other-repo to NOT be recognized as source")
		}
		if listener.IsGlobalSourceRepository(nil, "global-repo-1") {
			t.Errorf("expected nil config to return false")
		}
	})
}
