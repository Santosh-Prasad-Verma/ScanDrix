package database

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/scandrix/backend/pkg/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeConfigPurgeTx struct {
	pgx.Tx
	runner *fakeConfigPurgeRunner
}

type fakeConfigPurgeRunner struct {
	tenantCalls []uuid.UUID
	systemCalls int
	queries     []string
	trackedRows [][2]any
	artRows     [][2]string
	leaseKeys   []string
	hardDelete  bool
}

type fakeTrackedRepoRows struct {
	pgx.Rows
	items [][2]any
	idx   int
}

func (r *fakeTrackedRepoRows) Close()     {}
func (r *fakeTrackedRepoRows) Err() error { return nil }
func (r *fakeTrackedRepoRows) Next() bool {
	r.idx++
	return r.idx < len(r.items)
}
func (r *fakeTrackedRepoRows) Scan(dest ...any) error {
	*dest[0].(*uuid.UUID) = r.items[r.idx][0].(uuid.UUID)
	*dest[1].(*string) = r.items[r.idx][1].(string)
	return nil
}

type fakeArtifactKeyRows struct {
	pgx.Rows
	items [][2]string
	idx   int
}

func (r *fakeArtifactKeyRows) Close()     {}
func (r *fakeArtifactKeyRows) Err() error { return nil }
func (r *fakeArtifactKeyRows) Next() bool {
	r.idx++
	return r.idx < len(r.items)
}
func (r *fakeArtifactKeyRows) Scan(dest ...any) error {
	*dest[0].(*string) = r.items[r.idx][0]
	*dest[1].(*string) = r.items[r.idx][1]
	return nil
}

type fakeLeaseKeyRows struct {
	pgx.Rows
	keys []string
	idx  int
}

func (r *fakeLeaseKeyRows) Close()     {}
func (r *fakeLeaseKeyRows) Err() error { return nil }
func (r *fakeLeaseKeyRows) Next() bool {
	r.idx++
	return r.idx < len(r.keys)
}
func (r *fakeLeaseKeyRows) Scan(dest ...any) error {
	*dest[0].(*string) = r.keys[r.idx]
	return nil
}

func (tx *fakeConfigPurgeTx) Query(_ context.Context, sql string, _ ...any) (pgx.Rows, error) {
	tx.runner.queries = append(tx.runner.queries, sql)
	switch {
	case strings.Contains(sql, "FROM tracked_repositories"):
		return &fakeTrackedRepoRows{items: tx.runner.trackedRows, idx: -1}, nil
	case strings.Contains(sql, "FROM public.review_artifacts"):
		return &fakeArtifactKeyRows{items: tx.runner.artRows, idx: -1}, nil
	case strings.Contains(sql, "UPDATE public.sandbox_leases"):
		return &fakeLeaseKeyRows{keys: tx.runner.leaseKeys, idx: -1}, nil
	default:
		return &fakeLeaseKeyRows{idx: -1}, nil
	}
}

func (tx *fakeConfigPurgeTx) Exec(_ context.Context, sql string, _ ...any) (pgconn.CommandTag, error) {
	tx.runner.queries = append(tx.runner.queries, sql)
	if strings.Contains(sql, "tracked_repositories") {
		if strings.Contains(sql, "DELETE FROM public.tracked_repositories") {
			return pgconn.NewCommandTag("DELETE 1"), nil
		}
		return pgconn.NewCommandTag("UPDATE 1"), nil
	}
	return pgconn.NewCommandTag("DELETE 1"), nil
}

func (f *fakeConfigPurgeRunner) ExecWithTenant(ctx context.Context, tenantID uuid.UUID, fn func(tx pgx.Tx) error) error {
	f.tenantCalls = append(f.tenantCalls, tenantID)
	return fn(&fakeConfigPurgeTx{runner: f})
}

func (f *fakeConfigPurgeRunner) ExecAsSystem(ctx context.Context, fn func(tx pgx.Tx) error) error {
	f.systemCalls++
	return fn(&fakeConfigPurgeTx{runner: f})
}

func TestPurgeRepositoriesCascade_DeletesAllChildStoresAndInvalidatesLeases(t *testing.T) {
	wsID := uuid.New()
	repoID := uuid.New()
	artID := uuid.New().String()

	runner := &fakeConfigPurgeRunner{
		trackedRows: [][2]any{{repoID, "acme/service"}},
		artRows:     [][2]string{{artID, "artifacts/pr-42.diff"}},
		leaseKeys:   []string{"ws/acme/service#42"},
	}

	var flushed []uuid.UUID
	flushFn := func(_ context.Context, id uuid.UUID) {
		flushed = append(flushed, id)
	}

	res, err := purgeRepositoriesCascadeWithRunner(
		context.Background(),
		runner,
		flushFn,
		wsID,
		models.ProviderGitHub,
		nil,
		[]string{"acme/service"},
		false,
	)
	require.NoError(t, err)
	require.NotNil(t, res)

	assert.Equal(t, wsID, res.WorkspaceID)
	assert.Equal(t, []uuid.UUID{repoID}, res.RepositoryIDs)
	assert.Equal(t, []string{"acme/service"}, res.Namespaces)
	assert.Equal(t, []string{"artifacts/pr-42.diff", artID}, res.ArtifactKeys)
	assert.Equal(t, []string{"ws/acme/service#42"}, res.SandboxLeaseKeys)
	assert.Equal(t, int64(1), res.RepositoriesPurge)
	assert.Equal(t, []uuid.UUID{wsID}, runner.tenantCalls)
	assert.Equal(t, 1, runner.systemCalls)
	assert.Equal(t, []uuid.UUID{wsID}, flushed)

	joined := strings.Join(runner.queries, "\n")
	assert.Contains(t, joined, "DELETE FROM public.code_ast_edges")
	assert.Contains(t, joined, "DELETE FROM public.code_ast_nodes")
	assert.Contains(t, joined, "DELETE FROM public.review_stream_events")
	assert.Contains(t, joined, "DELETE FROM public.code_chunks")
	assert.Contains(t, joined, "DELETE FROM public.code_symbols")
	assert.Contains(t, joined, "DELETE FROM public.review_artifacts")
	assert.Contains(t, joined, "DELETE FROM public.security_memory")
	assert.Contains(t, joined, "DELETE FROM public.drixy_embedding_vectors")
	assert.Contains(t, joined, "jsonb_array_elements(rules)")
	assert.Contains(t, joined, "UPDATE public.tracked_repositories")
	assert.Contains(t, joined, "UPDATE public.sandbox_leases")
	assert.NotContains(t, joined, "SELECT uuid::uuid")

	// Hard delete mode removes tracked_repositories rows on full uninstall
	runner.queries = nil
	resHard, err := purgeRepositoriesCascadeWithRunner(
		context.Background(),
		runner,
		flushFn,
		wsID,
		models.ProviderGitHub,
		nil,
		nil,
		true,
	)
	require.NoError(t, err)
	assert.Equal(t, int64(1), resHard.RepositoriesPurge)
	assert.Contains(t, strings.Join(runner.queries, "\n"), "DELETE FROM public.tracked_repositories")
}
