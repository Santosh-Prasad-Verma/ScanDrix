package retention

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPurger_SafeNilClientNoPanic(t *testing.T) {
	p := NewPurger(nil, nil)
	sum, err := p.PurgeWorkspaceImmediate(context.Background(), uuid.New())
	require.NoError(t, err)
	require.Equal(t, int64(0), sum.ReviewArtifactsDeleted)

	sum2, err := p.SweepExpired(context.Background(), time.Now().UTC())
	require.NoError(t, err)
	require.Equal(t, int64(0), sum2.IdempotencyKeysDeleted)
}

type fakePurgeRunner struct {
	artifactBatches    [][][2]string
	verifyBatches      [][][4]string
	verifyTableExists  bool
	workspacePolicies  []workspaceRetentionPolicy
	suspendedIDBatches [][]uuid.UUID
	execCounts         map[string]int64
	execBatches        map[string][]int64
	queries            []string
	tenantCalls        []uuid.UUID
	zeroEnabled        bool
}

type fakeUUIDRows struct {
	pgx.Rows
	items []uuid.UUID
	idx   int
}

func (r *fakeUUIDRows) Close()     {}
func (r *fakeUUIDRows) Err() error { return nil }
func (r *fakeUUIDRows) Next() bool {
	r.idx++
	return r.idx < len(r.items)
}
func (r *fakeUUIDRows) Scan(dest ...any) error {
	*dest[0].(*uuid.UUID) = r.items[r.idx]
	return nil
}

type fakePurgeRow struct {
	val bool
}

func (r *fakePurgeRow) Scan(dest ...any) error {
	*dest[0].(*bool) = r.val
	return nil
}

type fakeWorkspaceRows struct {
	pgx.Rows
	items []workspaceRetentionPolicy
	idx   int
}

func (r *fakeWorkspaceRows) Close()     {}
func (r *fakeWorkspaceRows) Err() error { return nil }
func (r *fakeWorkspaceRows) Next() bool {
	r.idx++
	return r.idx < len(r.items)
}
func (r *fakeWorkspaceRows) Scan(dest ...any) error {
	wp := r.items[r.idx]
	*dest[0].(*uuid.UUID) = wp.id
	*dest[1].(*bool) = wp.zeroRetentionEnabled
	*dest[2].(*int) = wp.dataRetentionDays
	return nil
}

type fakePurgeRows struct {
	pgx.Rows
	items [][2]string
	idx   int
}

func (r *fakePurgeRows) Close() {}
func (r *fakePurgeRows) Err() error { return nil }
func (r *fakePurgeRows) Next() bool {
	r.idx++
	return r.idx < len(r.items)
}
func (r *fakePurgeRows) Scan(dest ...any) error {
	*dest[0].(*string) = r.items[r.idx][0]
	*dest[1].(*string) = r.items[r.idx][1]
	return nil
}

type fakeVerifyRows struct {
	pgx.Rows
	items [][4]string
	idx   int
}

func (r *fakeVerifyRows) Close()     {}
func (r *fakeVerifyRows) Err() error { return nil }
func (r *fakeVerifyRows) Next() bool {
	r.idx++
	return r.idx < len(r.items)
}
func (r *fakeVerifyRows) Scan(dest ...any) error {
	*dest[0].(*string) = r.items[r.idx][0]
	*dest[1].(*string) = r.items[r.idx][1]
	*dest[2].(*string) = r.items[r.idx][2]
	*dest[3].(*string) = r.items[r.idx][3]
	return nil
}

type fakePurgeTx struct {
	pgx.Tx
	runner *fakePurgeRunner
}

func (tx *fakePurgeTx) QueryRow(_ context.Context, sql string, _ ...any) pgx.Row {
	tx.runner.queries = append(tx.runner.queries, sql)
	if strings.Contains(sql, "to_regclass") {
		return &fakePurgeRow{val: tx.runner.verifyTableExists}
	}
	return &fakePurgeRow{val: tx.runner.zeroEnabled}
}

func (tx *fakePurgeTx) Query(_ context.Context, sql string, _ ...any) (pgx.Rows, error) {
	tx.runner.queries = append(tx.runner.queries, sql)
	if strings.Contains(sql, "FROM public.workspaces w") && strings.Contains(sql, "status = 'SUSPENDED'") {
		if len(tx.runner.suspendedIDBatches) > 0 {
			batch := tx.runner.suspendedIDBatches[0]
			tx.runner.suspendedIDBatches = tx.runner.suspendedIDBatches[1:]
			return &fakeUUIDRows{items: batch, idx: -1}, nil
		}
		return &fakeUUIDRows{idx: -1}, nil
	}
	if strings.Contains(sql, "FROM public.workspaces") {
		items := tx.runner.workspacePolicies
		tx.runner.workspacePolicies = nil
		return &fakeWorkspaceRows{items: items, idx: -1}, nil
	}
	if strings.Contains(sql, "verify_scenario_executions") {
		if len(tx.runner.verifyBatches) > 0 {
			batch := tx.runner.verifyBatches[0]
			tx.runner.verifyBatches = tx.runner.verifyBatches[1:]
			return &fakeVerifyRows{items: batch, idx: -1}, nil
		}
		return &fakeVerifyRows{idx: -1}, nil
	}
	if len(tx.runner.artifactBatches) > 0 {
		batch := tx.runner.artifactBatches[0]
		tx.runner.artifactBatches = tx.runner.artifactBatches[1:]
		return &fakePurgeRows{items: batch, idx: -1}, nil
	}
	return &fakePurgeRows{idx: -1}, nil
}

func (tx *fakePurgeTx) Exec(_ context.Context, sql string, _ ...any) (pgconn.CommandTag, error) {
	tx.runner.queries = append(tx.runner.queries, sql)
	for key, queue := range tx.runner.execBatches {
		if strings.Contains(sql, key) {
			if len(queue) == 0 {
				return pgconn.NewCommandTag("DELETE 0"), nil
			}
			cnt := queue[0]
			tx.runner.execBatches[key] = queue[1:]
			return pgconn.NewCommandTag(fmt.Sprintf("DELETE %d", cnt)), nil
		}
	}
	for key, cnt := range tx.runner.execCounts {
		if strings.Contains(sql, key) {
			return pgconn.NewCommandTag(fmt.Sprintf("DELETE %d", cnt)), nil
		}
	}
	return pgconn.NewCommandTag("DELETE 0"), nil
}

func (f *fakePurgeRunner) ExecWithTenant(ctx context.Context, wsID uuid.UUID, fn func(tx pgx.Tx) error) error {
	f.tenantCalls = append(f.tenantCalls, wsID)
	return fn(&fakePurgeTx{runner: f})
}

func (f *fakePurgeRunner) ExecAsSystem(ctx context.Context, fn func(tx pgx.Tx) error) error {
	return fn(&fakePurgeTx{runner: f})
}

type spyRetentionStorage struct {
	deleted []string
}

func (s *spyRetentionStorage) DeleteArtifact(_ context.Context, bucketID, fileID string) error {
	s.deleted = append(s.deleted, bucketID+"/"+fileID)
	return nil
}

type spyCacheFlusher struct {
	flushed []uuid.UUID
}

func (f *spyCacheFlusher) FlushWorkspaceCache(_ context.Context, wsID uuid.UUID) {
	f.flushed = append(f.flushed, wsID)
}

func TestPurger_ImmediateAndSweepDrainDeleteStorageObjectsAndVectors(t *testing.T) {
	storageSpy := &spyRetentionStorage{}
	wsID := uuid.New()
	runner := &fakePurgeRunner{
		zeroEnabled: true,
		artifactBatches: [][][2]string{
			{{"art-1", "diffs/pr-1.diff"}, {"art-2", "diffs/pr-2.diff"}},
			{{"art-3", "diffs/pr-3.diff"}},
		},
		execBatches: map[string][]int64{
			"pull_request_reviews":    {2, 0},
			"drixy_embedding_vectors": {2, 1},
			"code_chunks":             {2, 1},
			"code_symbols":            {1, 0},
			"security_memory":         {2, 0},
			"review_stream_events":    {1, 0},
		},
	}

	purger := newPurgerWithRunner(runner, nil, 2).WithArtifactStore(storageSpy)
	sum, err := purger.PurgeWorkspaceImmediate(context.Background(), wsID)
	require.NoError(t, err)
	assert.Equal(t, int64(3), sum.ReviewArtifactsDeleted)
	assert.Equal(t, int64(6), sum.StorageObjectsDeleted)
	assert.Equal(t, int64(3), sum.EmbeddingVectorsDeleted)
	assert.Equal(t, int64(3), sum.CodeChunksDeleted)
	assert.Equal(t, int64(2), sum.SecurityMemoryDeleted)
	assert.Contains(t, storageSpy.deleted, "review-artifacts/diffs/pr-1.diff")
	assert.Contains(t, storageSpy.deleted, "review-artifacts/art-3")

	// SweepExpired loops batches until drained (< batchSize = 2) and runs strict-tenant RLS sweep
	storageSpy.deleted = nil
	runner.tenantCalls = nil
	runner.queries = nil
	runner.artifactBatches = [][][2]string{
		{{"sweep-1", "path/1.diff"}, {"sweep-2", "path/2.diff"}},
		{{"sweep-3", ""}},
	}
	runner.workspacePolicies = []workspaceRetentionPolicy{
		{id: wsID, zeroRetentionEnabled: true, dataRetentionDays: 30},
	}
	runner.execBatches = map[string][]int64{
		"drixy_embedding_vectors": {2, 1},
		"security_memory":         {2, 0},
	}
	sweepSum, err := purger.SweepExpired(context.Background(), time.Now().UTC())
	require.NoError(t, err)
	assert.Equal(t, int64(3), sweepSum.ReviewArtifactsDeleted)
	assert.Contains(t, runner.tenantCalls, wsID)
	assert.Equal(t, int64(3), sweepSum.EmbeddingVectorsDeleted)
	assert.Equal(t, int64(2), sweepSum.SecurityMemoryDeleted)
	assert.Contains(t, storageSpy.deleted, "review-artifacts/path/1.diff")
	assert.Contains(t, storageSpy.deleted, "review-artifacts/sweep-3")

	joinedSQL := strings.Join(runner.queries, "\n")
	assert.Contains(t, joinedSQL, "s.updated_at", "code_symbols retention query must use updated_at, not non-existent created_at")
	assert.NotContains(t, joinedSQL, "s.created_at")
}

func TestPurger_HardDeletesSuspendedWorkspacesAfter30Days(t *testing.T) {
	storageSpy := &spyRetentionStorage{}
	cacheSpy := &spyCacheFlusher{}
	ws1, ws2, ws3 := uuid.New(), uuid.New(), uuid.New()
	runner := &fakePurgeRunner{
		verifyTableExists: true,
		artifactBatches: [][][2]string{
			{{"suspended-art-1", "diffs/old-ws.diff"}},
		},
		suspendedIDBatches: [][]uuid.UUID{
			{ws1, ws2},
			{ws3},
		},
		execCounts: map[string]int64{
			"DELETE FROM public.workspaces": 1,
		},
	}

	purger := newPurgerWithRunner(runner, nil, 2).
		WithArtifactStore(storageSpy).
		WithCacheFlusher(cacheSpy)
	sum, err := purger.SweepExpired(context.Background(), time.Now().UTC())
	require.NoError(t, err)
	assert.Equal(t, int64(3), sum.SuspendedWorkspacesHardDeleted)
	assert.Equal(t, int64(1), sum.ReviewArtifactsDeleted)
	assert.Contains(t, storageSpy.deleted, "review-artifacts/diffs/old-ws.diff")
	assert.Equal(t, []uuid.UUID{ws1, ws2, ws3}, cacheSpy.flushed)

	joinedSQL := strings.Join(runner.queries, "\n")
	assert.Contains(t, joinedSQL, "NOT EXISTS (SELECT 1 FROM public.review_artifacts")
	assert.Contains(t, joinedSQL, "NOT EXISTS (SELECT 1 FROM public.verify_scenario_executions")
	assert.Contains(t, joinedSQL, "DELETE FROM public.drixy_rules")
	assert.Contains(t, joinedSQL, "DELETE FROM public.drixy_rule_likes")
	assert.Contains(t, joinedSQL, "DELETE FROM public.scandrix_agent_sessions")
	assert.Contains(t, joinedSQL, "DELETE FROM public.cli_auth_sessions")
	assert.Contains(t, joinedSQL, "DELETE FROM public.consumer_dead_letters")
	assert.Contains(t, joinedSQL, "DELETE FROM public.review_stage_checkpoints")
	assert.Contains(t, joinedSQL, "DELETE FROM public.review_stream_events")
	assert.Contains(t, joinedSQL, "DELETE FROM public.sandbox_leases")
	assert.Contains(t, joinedSQL, "DELETE FROM public.stripe_webhook_events")
	assert.Contains(t, joinedSQL, "DELETE FROM public.workspaces")
	assert.Contains(t, joinedSQL, "interval '30 days'")
}

func TestPurger_VerifyArtifactsImmediateAndSweep(t *testing.T) {
	storageSpy := &spyRetentionStorage{}
	wsID := uuid.New()
	runner := &fakePurgeRunner{
		zeroEnabled:       true,
		verifyTableExists: true,
		verifyBatches: [][][4]string{
			{
				{
					"verify/ws-1/run-1/full.mp4",
					"verify/ws-1/run-1/shortened.mp4",
					`[{"object_key":"verify/ws-1/run-1/shot-1.webp"}]`,
					`[{"object_key":"verify/ws-1/run-1/console.txt"}]`,
				},
			},
		},
	}

	purger := newPurgerWithRunner(runner, nil, 2).WithArtifactStore(storageSpy)
	sum, err := purger.PurgeWorkspaceImmediate(context.Background(), wsID)
	require.NoError(t, err)
	assert.Equal(t, int64(1), sum.VerifyArtifactsDeleted)
	assert.Equal(t, int64(4), sum.StorageObjectsDeleted)
	assert.Contains(t, storageSpy.deleted, "verify-artifacts/verify/ws-1/run-1/full.mp4")
	assert.Contains(t, storageSpy.deleted, "verify-artifacts/verify/ws-1/run-1/shortened.mp4")
	assert.Contains(t, storageSpy.deleted, "verify-artifacts/verify/ws-1/run-1/shot-1.webp")
	assert.Contains(t, storageSpy.deleted, "verify-artifacts/verify/ws-1/run-1/console.txt")

	// SweepExpired drains verify_scenario_executions alongside review_artifacts
	storageSpy.deleted = nil
	runner.queries = nil
	runner.artifactBatches = [][][2]string{
		{{"art-1", "diffs/1.diff"}},
	}
	runner.verifyBatches = [][][4]string{
		{
			{"verify/ws-1/run-2/full.mp4", "", `[]`, `[]`},
			{"verify/ws-1/run-3/full.mp4", "", `[]`, `[]`},
		},
		{
			{"verify/ws-1/run-4/full.mp4", "", `[]`, `[]`},
		},
	}

	sweepSum, err := purger.SweepExpired(context.Background(), time.Now().UTC())
	require.NoError(t, err)
	assert.Equal(t, int64(1), sweepSum.ReviewArtifactsDeleted)
	assert.Equal(t, int64(3), sweepSum.VerifyArtifactsDeleted)
	assert.Equal(t, int64(5), sweepSum.StorageObjectsDeleted)
	assert.Contains(t, storageSpy.deleted, "review-artifacts/diffs/1.diff")
	assert.Contains(t, storageSpy.deleted, "verify-artifacts/verify/ws-1/run-4/full.mp4")
}

func TestPurger_SweepExpiredOperationalEventTables(t *testing.T) {
	runner := &fakePurgeRunner{
		execBatches: map[string][]int64{
			"public.outbox_events":            {2, 1},
			"public.inbox_records":            {2, 0},
			"public.review_stage_checkpoints": {1},
			"public.revoked_access_tokens":    {2, 1},
		},
	}

	purger := newPurgerWithRunner(runner, nil, 2)
	sum, err := purger.SweepExpired(context.Background(), time.Now().UTC())
	require.NoError(t, err)
	assert.Equal(t, int64(3), sum.OutboxPublishedDeleted)
	assert.Equal(t, int64(2), sum.InboxCompletedDeleted)
	assert.Equal(t, int64(1), sum.StageCheckpointsDeleted)
	assert.Equal(t, int64(3), sum.RevokedTokensDeleted)

	joinedSQL := strings.Join(runner.queries, "\n")
	assert.Contains(t, joinedSQL, "status = 'PUBLISHED'")
	assert.Contains(t, joinedSQL, "interval '14 days'")
	assert.Contains(t, joinedSQL, "status = 'COMPLETED'")
	assert.Contains(t, joinedSQL, "interval '30 days'")
	assert.Contains(t, joinedSQL, "c.stage_index = s.stage_index")
	assert.Contains(t, joinedSQL, "expires_at <= $1")
	assert.Contains(t, joinedSQL, "lease_expires_at < ($1::timestamptz - interval '15 minutes')")
	assert.Contains(t, joinedSQL, "lease_expires_at IS NULL AND processed_at < ($1::timestamptz - interval '24 hours')")
	assert.Contains(t, joinedSQL, "lease_expired_max_attempts")
	assert.NotContains(t, joinedSQL, "DELETE FROM public.inbox_records\n\t\t\t\t\tWHERE status = 'PROCESSING'")
}
