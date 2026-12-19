package commands_test

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/platform/domain/commands"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubPermChecker struct {
	role commands.Role
	err  error
}

func (s *stubPermChecker) ResolveSenderRole(_ context.Context, _ uuid.UUID, _ string, _ int, _ string) (commands.Role, error) {
	return s.role, s.err
}

type stubPromoter struct {
	mu    sync.Mutex
	items []commands.ConversationLearningRecord
}

func (s *stubPromoter) PromoteLearning(_ context.Context, rec commands.ConversationLearningRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.items = append(s.items, rec)
	return nil
}

type stubThreadResolver struct {
	resolved int
}

func (s *stubThreadResolver) ResolveThreads(_ context.Context, _ uuid.UUID, _ string, _ int, _ string, findingIDs []string, _ string) (int, error) {
	if len(findingIDs) > 0 {
		s.resolved += len(findingIDs)
		return len(findingIDs), nil
	}
	s.resolved++
	return 1, nil
}

type stubStickyUpdater struct {
	calls atomic.Int32
}

func (s *stubStickyUpdater) UpsertStickyComment(_ context.Context, _ uuid.UUID, _ string, _ int, _, _ string) (string, error) {
	n := s.calls.Add(1)
	return "sticky-" + time.Now().Format("150405") + string(rune('0'+n)), nil
}

func TestCommandExecutor_FailClosedPermissions(t *testing.T) {
	store := commands.NewMemPreferencesStore()
	wsID := uuid.New()

	// 1. Reader denied for write commands (`pause`, `remember`, `resolve`)
	exec := commands.NewCommandExecutor(commands.ExecutorDependencies{
		Store:       store,
		Permissions: &stubPermChecker{role: commands.RoleReader},
	})
	res, err := exec.Execute(context.Background(), commands.ExecutionInput{
		WorkspaceID:   wsID,
		RepoNamespace: "acme/api",
		PullNumber:    10,
		Sender:        "outside-user",
		Body:          "@scandrix pause docs/**",
		Context:       commands.CommentContext{Scope: commands.ScopePRThread},
	})
	require.NoError(t, err)
	assert.Equal(t, http.StatusForbidden, res.StatusCode)
	assert.Equal(t, "insufficient_permissions", res.RejectionReason)

	// 2. Upstream SCM error fails closed
	execErr := commands.NewCommandExecutor(commands.ExecutorDependencies{
		Store:       store,
		Permissions: &stubPermChecker{err: errors.New("github 502")},
	})
	resErr, err := execErr.Execute(context.Background(), commands.ExecutionInput{
		WorkspaceID:   wsID,
		RepoNamespace: "acme/api",
		PullNumber:    10,
		Sender:        "alice",
		Body:          "@scandrix remember Use WithTenantTx",
		Context:       commands.CommentContext{Scope: commands.ScopePRThread},
	})
	require.NoError(t, err)
	assert.Equal(t, http.StatusForbidden, resErr.StatusCode)
	assert.Equal(t, "permission_verification_failed", resErr.RejectionReason)

	// 3. Reader IS allowed read-only `status`
	resStatus, err := exec.Execute(context.Background(), commands.ExecutionInput{
		WorkspaceID:   wsID,
		RepoNamespace: "acme/api",
		PullNumber:    10,
		Sender:        "outside-user",
		Body:          "@scandrix status",
		Context:       commands.CommentContext{Scope: commands.ScopePRThread},
	})
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resStatus.StatusCode)
	assert.Contains(t, resStatus.ReplyMarkdown, "not evaluated")
	assert.Contains(t, resStatus.ReplyMarkdown, "not configured")
}

func TestCommandExecutor_RememberPauseResumeResolveAndStickyDebounce(t *testing.T) {
	store := commands.NewMemPreferencesStore()
	promoter := &stubPromoter{}
	threads := &stubThreadResolver{}
	sticky := &stubStickyUpdater{}
	clockNow := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

	exec := commands.NewCommandExecutor(commands.ExecutorDependencies{
		Store:         store,
		Permissions:   &stubPermChecker{role: commands.RoleWriter},
		Promoter:      promoter,
		Threads:       threads,
		StickyUpdater: sticky,
		Now:           func() time.Time { return clockNow },
	})

	wsID := uuid.New()
	ctx := context.Background()

	// 1. Remember persists learning + promotes
	r1, err := exec.Execute(ctx, commands.ExecutionInput{
		WorkspaceID:   wsID,
		RepositoryID:  "repo-1",
		RepoNamespace: "acme/api",
		PullNumber:    7,
		Sender:        "alice",
		CommentID:     "c-1",
		Body:          "@scandrix remember Always validate SQL UUIDs via WithTenantTx",
		Context:       commands.CommentContext{Scope: commands.ScopePRThread},
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, r1.StatusCode)
	require.NotNil(t, r1.Learning)
	require.Len(t, promoter.items, 1)
	assert.Equal(t, int32(1), sticky.calls.Load())

	// 2. Pause docs/** with TTL (sticky update debounced within 5s window!)
	clockNow = clockNow.Add(1 * time.Second)
	r2, err := exec.Execute(ctx, commands.ExecutionInput{
		WorkspaceID:   wsID,
		RepositoryID:  "repo-1",
		RepoNamespace: "acme/api",
		PullNumber:    7,
		Sender:        "alice",
		Body:          "@scandrix pause docs/** --ttl 2h",
		Context:       commands.CommentContext{Scope: commands.ScopePRThread},
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, r2.StatusCode)
	require.NotNil(t, r2.Preferences)
	assert.True(t, commands.IsPathPaused(r2.Preferences, "docs/guide/intro.md", clockNow))
	assert.False(t, commands.IsPathPaused(r2.Preferences, "internal/auth/login.go", clockNow))
	// TTL expiration unpauses automatically
	assert.False(t, commands.IsPathPaused(r2.Preferences, "docs/guide/intro.md", clockNow.Add(3*time.Hour)))
	assert.Equal(t, int32(1), sticky.calls.Load()) // debounced

	// 3. Resume docs/** after debounce window updates sticky again
	clockNow = clockNow.Add(10 * time.Second)
	r3, err := exec.Execute(ctx, commands.ExecutionInput{
		WorkspaceID:   wsID,
		RepositoryID:  "repo-1",
		RepoNamespace: "acme/api",
		PullNumber:    7,
		Sender:        "alice",
		Body:          "@scandrix resume docs/**",
		Context:       commands.CommentContext{Scope: commands.ScopePRThread},
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, r3.StatusCode)
	assert.False(t, commands.IsPathPaused(r3.Preferences, "docs/guide/intro.md", clockNow))
	assert.Equal(t, int32(2), sticky.calls.Load())

	// 4. Resolve inline thread
	r4, err := exec.Execute(ctx, commands.ExecutionInput{
		WorkspaceID:   wsID,
		RepositoryID:  "repo-1",
		RepoNamespace: "acme/api",
		PullNumber:    7,
		Sender:        "alice",
		CommentID:     "inline-99",
		Body:          "@scandrix resolve finding-1 finding-2",
		Context:       commands.CommentContext{Scope: commands.ScopeInline},
	})
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, r4.StatusCode)
	assert.Equal(t, 2, r4.ResolvedCount)
}

func TestCommandExecutor_RateLimitingAndAdminRememberToggle(t *testing.T) {
	t.Setenv("SCANDRIX_COMMANDS_REMEMBER_REQUIRE_ADMIN", "true")
	t.Setenv("SCANDRIX_COMMANDS_RATE_LIMIT_PER_USER", "2")

	store := commands.NewMemPreferencesStore()
	exec := commands.NewCommandExecutor(commands.ExecutorDependencies{
		Store:       store,
		Permissions: &stubPermChecker{role: commands.RoleWriter},
	})
	wsID := uuid.New()

	// Admin toggle blocks RoleWriter from `remember`
	resDenied, err := exec.Execute(context.Background(), commands.ExecutionInput{
		WorkspaceID:   wsID,
		RepoNamespace: "acme/api",
		PullNumber:    9,
		Sender:        "dev1",
		Body:          "@scandrix remember Do not skip error checks",
		Context:       commands.CommentContext{Scope: commands.ScopePRThread},
	})
	require.NoError(t, err)
	assert.Equal(t, http.StatusForbidden, resDenied.StatusCode)
	assert.Equal(t, "remember_requires_admin", resDenied.RejectionReason)

	// Per-user token bucket (limit=2): 3rd pause hits 429
	for i := 0; i < 2; i++ {
		res, execErr := exec.Execute(context.Background(), commands.ExecutionInput{
			WorkspaceID:   wsID,
			RepoNamespace: "acme/api",
			PullNumber:    9,
			Sender:        "dev1",
			Body:          "@scandrix pause *.md",
			Context:       commands.CommentContext{Scope: commands.ScopePRThread},
		})
		require.NoError(t, execErr)
		assert.Equal(t, http.StatusOK, res.StatusCode)
	}
	resThrottled, err := exec.Execute(context.Background(), commands.ExecutionInput{
		WorkspaceID:   wsID,
		RepoNamespace: "acme/api",
		PullNumber:    9,
		Sender:        "dev1",
		Body:          "@scandrix pause *.md",
		Context:       commands.CommentContext{Scope: commands.ScopePRThread},
	})
	require.NoError(t, err)
	assert.Equal(t, http.StatusTooManyRequests, resThrottled.StatusCode)
}

type stubConfigIntrospector struct{}

func (s *stubConfigIntrospector) ShowConfiguration(_ context.Context, _ uuid.UUID, repoNS string, _ int) (string, error) {
	return "Active configuration for `" + repoNS + "`: 7-step cascade.", nil
}

func (s *stubConfigIntrospector) GenerateConfiguration(_ context.Context, _ uuid.UUID, repoNS, _, _ string) (string, error) {
	return "```yaml\nversion: 1\nrepo: " + repoNS + "\n```", nil
}

func (s *stubConfigIntrospector) EmitPathInstructions(_ context.Context, _ uuid.UUID, _, pathArg string) (string, error) {
	return "Instructions for `" + pathArg + "`", nil
}

func (s *stubConfigIntrospector) GenerateProjectVocabulary(_ context.Context, _ uuid.UUID, repoNS, _, _ string) (string, error) {
	return "Vocabulary generated for `" + repoNS + "`", nil
}

type stubApprovalDispatcher struct{}

func (s *stubApprovalDispatcher) ApprovePullRequest(_ context.Context, _ uuid.UUID, repoNS string, pr int, actor, _ string) (string, error) {
	return "Approved " + repoNS + "#" + string(rune('0'+pr)) + " by @" + actor, nil
}

type stubPreMergeEvaluator struct{}

func (s *stubPreMergeEvaluator) EvaluateCustomChecks(_ context.Context, _ uuid.UUID, _ string, _ int, name, _ string) (string, error) {
	return "Pre-merge check `" + name + "`: `passed`", nil
}

func TestCommandExecutor_ExtendedSuiteTrackFixedRateLimitAndStrictUnavailable(t *testing.T) {
	ctx := context.Background()
	tracked := commands.NewMemTrackedFindingsStore()
	exec := commands.NewCommandExecutor(commands.ExecutorDependencies{
		TrackedStore:   tracked,
		Permissions:    &stubPermChecker{role: commands.RoleWriter},
		ConfigService:  &stubConfigIntrospector{},
		Approvals:      &stubApprovalDispatcher{},
		PreMergeChecks: &stubPreMergeEvaluator{},
	})
	wsID := uuid.New()

	// 1. Track & mark fixed persisted in TrackedFindingsStore
	rTrack, err := exec.Execute(ctx, commands.ExecutionInput{
		WorkspaceID:   wsID,
		RepoNamespace: "acme/api",
		PullNumber:    5,
		Sender:        "alice",
		Body:          "@scandrix track fp-sql-1",
		Context:       commands.CommentContext{Scope: commands.ScopeInline, FilePath: "db.go", Line: 42},
	})
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, rTrack.StatusCode)
	items, err := tracked.ListTracked(ctx, wsID, "acme/api", 5)
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, "tracked", items[0].Status)

	rFixed, err := exec.Execute(ctx, commands.ExecutionInput{
		WorkspaceID:   wsID,
		RepoNamespace: "acme/api",
		PullNumber:    5,
		Sender:        "alice",
		Body:          "@scandrix fixed fp-sql-1",
		Context:       commands.CommentContext{Scope: commands.ScopePRThread},
	})
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, rFixed.StatusCode)
	items, _ = tracked.ListTracked(ctx, wsID, "acme/api", 5)
	require.Len(t, items, 1)
	assert.Equal(t, "fixed", items[0].Status)

	// 2. Skip post-merge actions persisted
	rSkip, err := exec.Execute(ctx, commands.ExecutionInput{
		WorkspaceID:   wsID,
		RepoNamespace: "acme/api",
		PullNumber:    5,
		Sender:        "alice",
		Body:          "@scandrix skip post-merge actions",
		Context:       commands.CommentContext{Scope: commands.ScopePRThread},
	})
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, rSkip.StatusCode)
	skip, err := tracked.ShouldSkipPostMerge(ctx, wsID, "acme/api", 5)
	require.NoError(t, err)
	assert.True(t, skip)

	// 3. Rate limit inspection returns real buckets
	rRate, err := exec.Execute(ctx, commands.ExecutionInput{
		WorkspaceID:   wsID,
		RepoNamespace: "acme/api",
		PullNumber:    5,
		Sender:        "alice",
		Body:          "@scandrix rate limit",
		Context:       commands.CommentContext{Scope: commands.ScopePRThread},
	})
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, rRate.StatusCode)
	assert.Contains(t, rRate.ReplyMarkdown, "ScanDrix Command Rate Limits")

	// 4. Configuration / PreMerge / Approve execute real dependencies; missing Autofix returns 503 honestly
	rCfg, err := exec.Execute(ctx, commands.ExecutionInput{
		WorkspaceID:   wsID,
		RepoNamespace: "acme/api",
		PullNumber:    5,
		Sender:        "alice",
		Body:          "@scandrix configuration",
		Context:       commands.CommentContext{Scope: commands.ScopePRThread},
	})
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, rCfg.StatusCode)

	rPM, err := exec.Execute(ctx, commands.ExecutionInput{
		WorkspaceID:   wsID,
		RepoNamespace: "acme/api",
		PullNumber:    5,
		Sender:        "alice",
		Body:          "@scandrix evaluate custom pre-merge check SOC2",
		Context:       commands.CommentContext{Scope: commands.ScopePRThread},
	})
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, rPM.StatusCode)
	assert.Contains(t, rPM.ReplyMarkdown, "passed")

	rFix, err := exec.Execute(ctx, commands.ExecutionInput{
		WorkspaceID:   wsID,
		RepoNamespace: "acme/api",
		PullNumber:    5,
		Sender:        "alice",
		Body:          "@scandrix autofix",
		Context:       commands.CommentContext{Scope: commands.ScopeInline},
	})
	require.NoError(t, err)
	assert.Equal(t, http.StatusServiceUnavailable, rFix.StatusCode)
	assert.Equal(t, "autofix_dispatcher_unavailable", rFix.RejectionReason)
}
