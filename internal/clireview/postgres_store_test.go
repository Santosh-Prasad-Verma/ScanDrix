package clireview

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/require"
)

type fakeDBBackend struct {
	mu       sync.Mutex
	reviews  []CliReviewSummary
	captures map[string]*CliSessionCapture
	events   map[string][]SessionEvent
}

func newFakeDBBackend() *fakeDBBackend {
	return &fakeDBBackend{
		captures: make(map[string]*CliSessionCapture),
		events:   make(map[string][]SessionEvent),
	}
}

type fakeExecutor struct {
	db *fakeDBBackend
}

func (f *fakeExecutor) ExecWithTenant(ctx context.Context, tenantID uuid.UUID, fn func(pgx.Tx) error) error {
	tx := &fakeTx{db: f.db, tenantID: tenantID.String()}
	return fn(tx)
}

func (f *fakeExecutor) ExecAsSystem(ctx context.Context, fn func(pgx.Tx) error) error {
	tx := &fakeTx{db: f.db, isSystem: true}
	return fn(tx)
}

type fakeTx struct {
	db       *fakeDBBackend
	tenantID string
	isSystem bool
}

func (t *fakeTx) Begin(ctx context.Context) (pgx.Tx, error) { return t, nil }
func (t *fakeTx) Commit(ctx context.Context) error          { return nil }
func (t *fakeTx) Rollback(ctx context.Context) error        { return nil }
func (t *fakeTx) CopyFrom(ctx context.Context, tableName pgx.Identifier, columnNames []string, rowSrc pgx.CopyFromSource) (int64, error) {
	return 0, errors.New("not implemented")
}
func (t *fakeTx) SendBatch(ctx context.Context, b *pgx.Batch) pgx.BatchResults { return nil }
func (t *fakeTx) LargeObjects() pgx.LargeObjects                               { return pgx.LargeObjects{} }
func (t *fakeTx) Prepare(ctx context.Context, name, sql string) (*pgconn.StatementDescription, error) {
	return nil, nil
}
func (t *fakeTx) Conn() *pgx.Conn { return nil }

func (t *fakeTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	t.db.mu.Lock()
	defer t.db.mu.Unlock()
	lower := strings.ToLower(sql)

	switch {
	case strings.Contains(lower, "insert into cli_review_runs"):
		sum := CliReviewSummary{
			ID:             args[0].(string),
			OrganizationID: args[1].(uuid.UUID).String(),
			CorrelationID:  args[2].(string),
			Summary:        args[3].(string),
			IssuesCount:    args[4].(int),
			FilesAnalyzed:  args[5].(int),
			Duration:       args[6].(int64),
			Status:         args[7].(string),
			UserEmail:      args[8].(string),
			Branch:         args[9].(string),
			CreatedAt:      args[10].(time.Time),
		}
		replaced := false
		for i := range t.db.reviews {
			if t.db.reviews[i].ID == sum.ID {
				t.db.reviews[i] = sum
				replaced = true
				break
			}
		}
		if !replaced {
			t.db.reviews = append(t.db.reviews, sum)
		}
		return pgconn.NewCommandTag("INSERT 0 1"), nil

	case strings.Contains(lower, "insert into cli_session_captures"):
		capRec := &CliSessionCapture{
			CaptureID:            args[0].(string),
			OrganizationID:       args[1].(uuid.UUID).String(),
			TeamID:               args[2].(string),
			Event:                args[3].(string),
			Summary:              args[4].(string),
			Status:               args[6].(string),
			ClassificationSource: args[8].(string),
			ErrorMessage:         args[9].(string),
			CreatedAt:            args[10].(time.Time),
			UpdatedAt:            args[11].(time.Time),
		}
		t.db.captures[capRec.CaptureID] = capRec
		return pgconn.NewCommandTag("INSERT 0 1"), nil

	case strings.Contains(lower, "insert into cli_session_events"):
		ev := SessionEvent{
			ID:             args[0].(string),
			OrganizationID: args[1].(uuid.UUID).String(),
			TeamID:         args[2].(string),
			SessionID:      args[3].(string),
			EventType:      args[4].(string),
			Branch:         args[5].(string),
			EventTimestamp: args[7].(time.Time),
			CreatedAt:      args[8].(time.Time),
		}
		k := ev.OrganizationID + ":" + ev.SessionID
		t.db.events[k] = append(t.db.events[k], ev)
		return pgconn.NewCommandTag("INSERT 0 1"), nil
	}
	return pgconn.NewCommandTag(""), nil
}

func (t *fakeTx) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	t.db.mu.Lock()
	defer t.db.mu.Unlock()
	lower := strings.ToLower(sql)

	if strings.Contains(lower, "from cli_review_runs") {
		var rows [][]any
		search := ""
		if len(args) > 1 {
			if s, ok := args[1].(string); ok {
				search = strings.ToLower(strings.Trim(s, "%"))
			}
		}
		for i := len(t.db.reviews) - 1; i >= 0; i-- {
			r := t.db.reviews[i]
			if r.OrganizationID != t.tenantID {
				continue
			}
			if search != "" &&
				!strings.Contains(strings.ToLower(r.Summary), search) &&
				!strings.Contains(strings.ToLower(r.Branch), search) &&
				!strings.Contains(strings.ToLower(r.UserEmail), search) {
				continue
			}
			rows = append(rows, []any{
				r.ID, r.OrganizationID, r.CorrelationID, r.Summary,
				r.IssuesCount, r.FilesAnalyzed, r.Duration, r.Status,
				r.UserEmail, r.Branch, r.CreatedAt,
			})
		}
		return &fakeRows{data: rows, idx: -1}, nil
	}

	if strings.Contains(lower, "from cli_session_events") {
		sessID := args[1].(string)
		k := t.tenantID + ":" + sessID
		var rows [][]any
		for _, ev := range t.db.events[k] {
			rows = append(rows, []any{
				ev.ID, ev.OrganizationID, ev.TeamID, ev.SessionID,
				ev.EventType, ev.Branch, []byte("{}"), ev.EventTimestamp, ev.CreatedAt,
			})
		}
		return &fakeRows{data: rows, idx: -1}, nil
	}

	return &fakeRows{idx: -1}, nil
}

func (t *fakeTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	t.db.mu.Lock()
	defer t.db.mu.Unlock()
	lower := strings.ToLower(sql)

	if strings.Contains(lower, "count(*)") && strings.Contains(lower, "cli_review_runs") {
		search := ""
		if len(args) > 1 {
			if s, ok := args[1].(string); ok {
				search = strings.ToLower(strings.Trim(s, "%"))
			}
		}
		cnt := 0
		for _, r := range t.db.reviews {
			if r.OrganizationID != t.tenantID {
				continue
			}
			if search != "" &&
				!strings.Contains(strings.ToLower(r.Summary), search) &&
				!strings.Contains(strings.ToLower(r.Branch), search) &&
				!strings.Contains(strings.ToLower(r.UserEmail), search) {
				continue
			}
			cnt++
		}
		return &fakeRow{vals: []any{cnt}}
	}

	if strings.Contains(lower, "from cli_review_runs") {
		targetID := args[1].(string)
		for _, r := range t.db.reviews {
			if r.ID == targetID && r.OrganizationID == t.tenantID {
				return &fakeRow{vals: []any{
					r.ID, r.OrganizationID, r.CorrelationID, r.Summary,
					r.IssuesCount, r.FilesAnalyzed, r.Duration, r.Status,
					r.UserEmail, r.Branch, r.CreatedAt,
				}}
			}
		}
		return &fakeRow{err: pgx.ErrNoRows}
	}

	if strings.Contains(lower, "from cli_session_captures") {
		capID := args[0].(string)
		if capRec, ok := t.db.captures[capID]; ok {
			if t.isSystem || capRec.OrganizationID == t.tenantID {
				return &fakeRow{vals: []any{
					capRec.CaptureID, capRec.OrganizationID, capRec.TeamID, capRec.Event,
					capRec.Summary, []byte("{}"), capRec.Status, []byte("[]"),
					capRec.ClassificationSource, capRec.ErrorMessage, capRec.CreatedAt, capRec.UpdatedAt,
				}}
			}
		}
		return &fakeRow{err: pgx.ErrNoRows}
	}

	return &fakeRow{err: pgx.ErrNoRows}
}

type fakeRow struct {
	vals []any
	err  error
}

func (r *fakeRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	return copyScanVals(r.vals, dest)
}

type fakeRows struct {
	data [][]any
	idx  int
}

func (r *fakeRows) Close()                                       {}
func (r *fakeRows) Err() error                                   { return nil }
func (r *fakeRows) CommandTag() pgconn.CommandTag                { return pgconn.NewCommandTag("") }
func (r *fakeRows) FieldDescriptions() []pgconn.FieldDescription { return nil }
func (r *fakeRows) Next() bool {
	r.idx++
	return r.idx < len(r.data)
}
func (r *fakeRows) Scan(dest ...any) error { return copyScanVals(r.data[r.idx], dest) }
func (r *fakeRows) Values() ([]any, error) { return r.data[r.idx], nil }
func (r *fakeRows) RawValues() [][]byte    { return nil }
func (r *fakeRows) Conn() *pgx.Conn        { return nil }
func (r *fakeRows) TypeMap() *pgtype.Map   { return nil }

func copyScanVals(vals []any, dest []any) error {
	for i := range dest {
		switch d := dest[i].(type) {
		case *string:
			*d = vals[i].(string)
		case *int:
			*d = vals[i].(int)
		case *int64:
			*d = vals[i].(int64)
		case *time.Time:
			*d = vals[i].(time.Time)
		case *[]byte:
			*d = vals[i].([]byte)
		}
	}
	return nil
}

func TestPostgresDashboardStore_PersistsAcrossReconstructedStoresAndIsolatesTenants(t *testing.T) {
	backend := newFakeDBBackend()
	exec := &fakeExecutor{db: backend}

	wsA := uuid.NewString()
	wsB := uuid.NewString()

	store1 := NewPostgresDashboardStoreWithExecutor(exec)
	require.NoError(t, store1.RecordReviewContext(context.Background(), CliReviewSummary{
		ID:             "cli-run-1",
		OrganizationID: wsA,
		CorrelationID:  "corr-1",
		Summary:        "Found hardcoded secret",
		IssuesCount:    1,
		FilesAnalyzed:  3,
		Duration:       210,
		Status:         "COMPLETED",
		UserEmail:      "dev@acme.dev",
		Branch:         "feat/payments",
		CreatedAt:      time.Now().UTC(),
	}))

	// Reconstruct a brand-new DashboardStore backed by the same Postgres executor.
	store2 := NewPostgresDashboardStoreWithExecutor(exec)

	listA := store2.GetCliReviews(CliReviewsQuery{OrganizationID: wsA, Search: "secret"})
	require.Equal(t, 1, listA.Total)
	require.Len(t, listA.Items, 1)
	require.Equal(t, "cli-run-1", listA.Items[0].ID)

	got, err := store2.GetCliReviewByID("cli-run-1", wsA)
	require.NoError(t, err)
	require.Equal(t, "dev@acme.dev", got.UserEmail)

	// Cross-tenant lookup must fail closed.
	_, err = store2.GetCliReviewByID("cli-run-1", wsB)
	require.Error(t, err)

	listB := store2.GetCliReviews(CliReviewsQuery{OrganizationID: wsB})
	require.Equal(t, 0, listB.Total)
	require.Empty(t, listB.Items)
}

func TestPostgresDashboardStore_NilDBClientFailsClosed(t *testing.T) {
	store := NewPostgresDashboardStore(nil)
	err := store.RecordReviewContext(context.Background(), CliReviewSummary{
		ID:             "cli-run-fail",
		OrganizationID: uuid.NewString(),
	})
	require.Error(t, err)

	_, err = store.GetCliReviewByID("cli-run-fail", uuid.NewString())
	require.Error(t, err)
}

func TestPostgresSessionStore_PersistsCapturesAndEventsAcrossInstances(t *testing.T) {
	backend := newFakeDBBackend()
	exec := &fakeExecutor{db: backend}
	wsA := uuid.NewString()

	ss1 := NewPostgresSessionStoreWithExecutor(exec)
	require.NoError(t, ss1.SaveCaptureContext(context.Background(), &CliSessionCapture{
		CaptureID:      "sess-1",
		OrganizationID: wsA,
		TeamID:         "team-1",
		Event:          "stop",
		Summary:        "Added rate limiter",
		Status:         "completed",
		CreatedAt:      time.Now().UTC(),
		UpdatedAt:      time.Now().UTC(),
	}))
	require.NoError(t, ss1.AppendEventContext(context.Background(), SessionEvent{
		ID:             "ev-1",
		OrganizationID: wsA,
		TeamID:         "team-1",
		SessionID:      "sess-1",
		EventType:      "turn_end",
		Branch:         "main",
		EventTimestamp: time.Now().UTC(),
		CreatedAt:      time.Now().UTC(),
	}))

	// Reconstruct SessionStore and verify persistence.
	ss2 := NewPostgresSessionStoreWithExecutor(exec)
	capRec, ok := ss2.GetCapture("sess-1")
	require.True(t, ok)
	require.Equal(t, wsA, capRec.OrganizationID)
	require.Equal(t, "Added rate limiter", capRec.Summary)

	events := ss2.GetEventsForOrg(context.Background(), wsA, "sess-1")
	require.Len(t, events, 1)
	require.Equal(t, "ev-1", events[0].ID)

	// Cross-tenant event query must return 0 events.
	otherEvents := ss2.GetEventsForOrg(context.Background(), uuid.NewString(), "sess-1")
	require.Empty(t, otherEvents)
}
