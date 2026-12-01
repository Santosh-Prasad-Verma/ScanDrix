package interactions

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInteractionService_RecordAndGet(t *testing.T) {
	ctx := context.Background()
	repo := NewInMemoryInteractionRepository()
	svc := NewInteractionService(repo)

	now := time.Now().UTC()
	err := svc.RecordInteraction(ctx, InteractionExecution{
		PlatformUserID:     "user-1",
		InteractionType:    "button_click",
		InteractionCommand: "fix_issue",
		ButtonLabel:        "Apply Suggestion",
		OrganizationID:     "org-1",
		TeamID:             "team-1",
		InteractionDate:    now,
	})
	require.NoError(t, err)

	items, err := svc.GetInteractions(ctx, "org-1", now.Add(-1*time.Hour), now.Add(1*time.Hour))
	require.NoError(t, err)
	require.Len(t, items, 1)

	assert.Equal(t, "user-1", items[0].PlatformUserID)
	assert.Equal(t, "button_click", items[0].InteractionType)
	assert.Equal(t, "Apply Suggestion", items[0].ButtonLabel)
	assert.NotEmpty(t, items[0].UUID)
}

func TestNewInteractionService_NilRepoFailsClosed(t *testing.T) {
	svc := NewInteractionService(nil)
	err := svc.RecordInteraction(context.Background(), InteractionExecution{
		OrganizationID:  uuid.NewString(),
		InteractionType: "button_click",
	})
	require.Error(t, err)
	require.True(t, errors.Is(err, ErrInteractionRepositoryRequired))

	_, err = svc.GetInteractions(context.Background(), uuid.NewString(), time.Now().Add(-time.Hour), time.Now())
	require.Error(t, err)
	require.True(t, errors.Is(err, ErrInteractionRepositoryRequired))
}

type fakeInteractionExecutor struct {
	mu    sync.Mutex
	items []InteractionExecution
}

func (e *fakeInteractionExecutor) ExecWithTenant(ctx context.Context, tenantID uuid.UUID, fn func(pgx.Tx) error) error {
	return fn(&fakeInteractionTx{store: e, tenantID: tenantID.String()})
}

type fakeInteractionTx struct {
	store    *fakeInteractionExecutor
	tenantID string
}

func (t *fakeInteractionTx) Begin(context.Context) (pgx.Tx, error) { return t, nil }
func (t *fakeInteractionTx) Commit(context.Context) error          { return nil }
func (t *fakeInteractionTx) Rollback(context.Context) error        { return nil }
func (t *fakeInteractionTx) CopyFrom(context.Context, pgx.Identifier, []string, pgx.CopyFromSource) (int64, error) {
	return 0, errors.New("not implemented")
}
func (t *fakeInteractionTx) SendBatch(context.Context, *pgx.Batch) pgx.BatchResults { return nil }
func (t *fakeInteractionTx) LargeObjects() pgx.LargeObjects                       { return pgx.LargeObjects{} }
func (t *fakeInteractionTx) Prepare(context.Context, string, string) (*pgconn.StatementDescription, error) {
	return nil, nil
}
func (t *fakeInteractionTx) Conn() *pgx.Conn { return nil }
func (t *fakeInteractionTx) QueryRow(context.Context, string, ...any) pgx.Row {
	return &fakeInteractionRow{}
}

func (t *fakeInteractionTx) Exec(_ context.Context, _ string, args ...any) (pgconn.CommandTag, error) {
	t.store.mu.Lock()
	defer t.store.mu.Unlock()
	t.store.items = append(t.store.items, InteractionExecution{
		UUID:               args[0].(uuid.UUID).String(),
		OrganizationID:     args[1].(uuid.UUID).String(),
		TeamID:             args[2].(string),
		PlatformUserID:     args[3].(string),
		InteractionType:    args[4].(string),
		InteractionCommand: args[5].(string),
		ButtonLabel:        args[6].(string),
		InteractionDate:    args[7].(time.Time),
	})
	return pgconn.NewCommandTag("INSERT 0 1"), nil
}

func (t *fakeInteractionTx) Query(_ context.Context, _ string, _ ...any) (pgx.Rows, error) {
	t.store.mu.Lock()
	defer t.store.mu.Unlock()
	var rows [][]any
	for _, it := range t.store.items {
		if it.OrganizationID == t.tenantID {
			rows = append(rows, []any{
				it.UUID, it.OrganizationID, it.TeamID, it.PlatformUserID,
				it.InteractionType, it.InteractionCommand, it.ButtonLabel, it.InteractionDate,
			})
		}
	}
	return &fakeInteractionRows{data: rows, idx: -1}, nil
}

type fakeInteractionRow struct{}

func (r *fakeInteractionRow) Scan(...any) error { return pgx.ErrNoRows }

type fakeInteractionRows struct {
	data [][]any
	idx  int
}

func (r *fakeInteractionRows) Close()                                       {}
func (r *fakeInteractionRows) Err() error                                   { return nil }
func (r *fakeInteractionRows) CommandTag() pgconn.CommandTag                { return pgconn.NewCommandTag("") }
func (r *fakeInteractionRows) FieldDescriptions() []pgconn.FieldDescription { return nil }
func (r *fakeInteractionRows) Next() bool {
	r.idx++
	return r.idx < len(r.data)
}
func (r *fakeInteractionRows) Scan(dest ...any) error {
	for i := range dest {
		switch d := dest[i].(type) {
		case *string:
			*d = r.data[r.idx][i].(string)
		case *time.Time:
			*d = r.data[r.idx][i].(time.Time)
		}
	}
	return nil
}
func (r *fakeInteractionRows) Values() ([]any, error) { return r.data[r.idx], nil }
func (r *fakeInteractionRows) RawValues() [][]byte    { return nil }
func (r *fakeInteractionRows) Conn() *pgx.Conn        { return nil }
func (r *fakeInteractionRows) TypeMap() *pgtype.Map   { return nil }

func TestPostgresInteractionRepository_PersistsAndIsolatesByTenant(t *testing.T) {
	exec := &fakeInteractionExecutor{}
	repo1 := NewPostgresInteractionRepositoryWithExecutor(exec)
	svc1 := NewInteractionService(repo1)

	wsA := uuid.NewString()
	wsB := uuid.NewString()
	now := time.Now().UTC()

	err := svc1.RecordInteraction(context.Background(), InteractionExecution{
		OrganizationID:     wsA,
		TeamID:             "team-1",
		PlatformUserID:     "u-42",
		InteractionType:    "apply_suggestion",
		InteractionCommand: "apply_fix",
		ButtonLabel:        "Apply Fix",
		InteractionDate:    now,
	})
	require.NoError(t, err)

	// Reconstruct service against the same Postgres executor.
	repo2 := NewPostgresInteractionRepositoryWithExecutor(exec)
	svc2 := NewInteractionService(repo2)

	gotA, err := svc2.GetInteractions(context.Background(), wsA, now.Add(-time.Minute), now.Add(time.Minute))
	require.NoError(t, err)
	require.Len(t, gotA, 1)
	require.Equal(t, "u-42", gotA[0].PlatformUserID)
	require.Equal(t, "Apply Fix", gotA[0].ButtonLabel)

	gotB, err := svc2.GetInteractions(context.Background(), wsB, now.Add(-time.Minute), now.Add(time.Minute))
	require.NoError(t, err)
	require.Empty(t, gotB)
}

