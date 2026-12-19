package repositories_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	suggestionembedded "github.com/scandrix/backend/internal/finetuning/domain/suggestion_embedded"
	"github.com/scandrix/backend/internal/finetuning/infrastructure/repositories"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeVecRow struct {
	id         string
	rawContent string
}

type fakeSuggestionTxRunner struct {
	lastTenantID uuid.UUID
	store        map[string]fakeVecRow // key: wsID|contentHash
	execErr      error
	queryErr     error
	queries      []string
}

type fakeSuggestionTx struct {
	pgx.Tx
	runner *fakeSuggestionTxRunner
	wsID   uuid.UUID
}

type singleValRow struct {
	vals []any
	err  error
}

func (r *singleValRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	for i := range dest {
		*dest[i].(*string) = r.vals[i].(string)
	}
	return nil
}

type memSuggestionRows struct {
	pgx.Rows
	rows []fakeVecRow
	idx  int
}

func (r *memSuggestionRows) Close() {}
func (r *memSuggestionRows) Err() error { return nil }
func (r *memSuggestionRows) Next() bool {
	r.idx++
	return r.idx < len(r.rows)
}
func (r *memSuggestionRows) Scan(dest ...any) error {
	row := r.rows[r.idx]
	*dest[0].(*string) = row.id
	*dest[1].(*string) = row.rawContent
	return nil
}

func (tx *fakeSuggestionTx) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	tx.runner.queries = append(tx.runner.queries, sql)
	if tx.runner.execErr != nil {
		return pgconn.CommandTag{}, tx.runner.execErr
	}
	if strings.Contains(sql, "UPDATE drixy_embedding_vectors") {
		wsID := args[0].(uuid.UUID).String()
		contentHash := args[5].(string)
		key := wsID + "|" + contentHash
		if existing, ok := tx.runner.store[key]; ok {
			existing.rawContent = args[3].(string)
			tx.runner.store[key] = existing
			return pgconn.NewCommandTag("UPDATE 1"), nil
		}
		return pgconn.NewCommandTag("UPDATE 0"), nil
	}
	if strings.Contains(sql, "INSERT INTO drixy_embedding_vectors") {
		rowID := args[0].(uuid.UUID).String()
		wsID := args[1].(uuid.UUID).String()
		contentHash := args[5].(string)
		rawContent := args[6].(string)
		tx.runner.store[wsID+"|"+contentHash] = fakeVecRow{id: rowID, rawContent: rawContent}
		return pgconn.NewCommandTag("INSERT 0 1"), nil
	}
	if strings.Contains(sql, "DELETE FROM drixy_embedding_vectors") {
		wsID := args[0].(uuid.UUID).String()
		contentHash := args[2].(string)
		key := wsID + "|" + contentHash
		if _, ok := tx.runner.store[key]; ok {
			delete(tx.runner.store, key)
			return pgconn.NewCommandTag("DELETE 1"), nil
		}
		return pgconn.NewCommandTag("DELETE 0"), nil
	}
	return pgconn.NewCommandTag("OK"), nil
}

func (tx *fakeSuggestionTx) Query(_ context.Context, sql string, args ...any) (pgx.Rows, error) {
	tx.runner.queries = append(tx.runner.queries, sql)
	if tx.runner.queryErr != nil {
		return nil, tx.runner.queryErr
	}
	wsPrefix := args[0].(uuid.UUID).String() + "|"
	var out []fakeVecRow
	for k, v := range tx.runner.store {
		if strings.HasPrefix(k, wsPrefix) {
			out = append(out, v)
		}
	}
	return &memSuggestionRows{rows: out, idx: -1}, nil
}

func (tx *fakeSuggestionTx) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	tx.runner.queries = append(tx.runner.queries, sql)
	if tx.runner.queryErr != nil {
		return &singleValRow{err: tx.runner.queryErr}
	}
	wsID := args[0].(uuid.UUID).String()
	if strings.Contains(sql, "AND content_hash = $3") {
		key := wsID + "|" + args[2].(string)
		row, ok := tx.runner.store[key]
		if !ok {
			return &singleValRow{err: pgx.ErrNoRows}
		}
		if strings.Contains(sql, "SELECT id::text, raw_content") {
			return &singleValRow{vals: []any{row.id, row.rawContent}}
		}
		return &singleValRow{vals: []any{row.id}}
	}
	if strings.Contains(sql, "AND id = $2") {
		targetID := args[1].(uuid.UUID).String()
		for k, row := range tx.runner.store {
			if strings.HasPrefix(k, wsID+"|") && row.id == targetID {
				return &singleValRow{vals: []any{row.rawContent}}
			}
		}
		return &singleValRow{err: pgx.ErrNoRows}
	}
	return &singleValRow{err: pgx.ErrNoRows}
}

func (r *fakeSuggestionTxRunner) ExecWithTenant(ctx context.Context, tenantID uuid.UUID, fn func(tx pgx.Tx) error) error {
	r.lastTenantID = tenantID
	return fn(&fakeSuggestionTx{runner: r, wsID: tenantID})
}

func TestPostgresSuggestionEmbeddedRepository_CRUDDeleteAndFailClosed(t *testing.T) {
	runner := &fakeSuggestionTxRunner{store: make(map[string]fakeVecRow)}
	repo := repositories.NewPostgresSuggestionEmbeddedRepository(runner)

	wsID := uuid.New()
	ctx := repositories.WithTenantContext(context.Background(), wsID)

	created, err := repo.Create(ctx, suggestionembedded.SuggestionEmbedded{
		SuggestionID:      "sugg-pg-1",
		SuggestionEmbed:   []float64{0.2, 0.4, 0.6},
		RepositoryID:      "repo-1",
		Language:          "go",
		FeedbackType:      "positive",
		SuggestionContent: "Use parameterized SQL",
		Organization:      &suggestionembedded.OrganizationRef{UUID: wsID.String()},
	})
	require.NoError(t, err)
	require.NotNil(t, created)
	assert.Equal(t, wsID, runner.lastTenantID)

	// FindOne
	foundOne, err := repo.FindOne(ctx, "sugg-pg-1")
	require.NoError(t, err)
	require.NotNil(t, foundOne)
	assert.Equal(t, created.UUID(), foundOne.UUID())

	// FindByID
	foundByID, err := repo.FindByID(ctx, created.UUID())
	require.NoError(t, err)
	require.NotNil(t, foundByID)
	assert.Equal(t, "sugg-pg-1", foundByID.SuggestionID())

	// Find filtered
	list, err := repo.Find(ctx, suggestionembedded.SuggestionFilter{
		OrganizationID: wsID.String(),
		Language:       "go",
	})
	require.NoError(t, err)
	require.Len(t, list, 1)

	// Update
	updated, err := repo.Update(ctx, "sugg-pg-1", suggestionembedded.SuggestionEmbedded{
		FeedbackType: "implemented",
		Organization: &suggestionembedded.OrganizationRef{UUID: wsID.String()},
	})
	require.NoError(t, err)
	assert.Equal(t, "implemented", updated.FeedbackType())

	// Cross-tenant isolation check: another workspace must not see wsID rows
	otherCtx := repositories.WithTenantContext(context.Background(), uuid.New())
	otherFound, err := repo.FindOne(otherCtx, "sugg-pg-1")
	require.NoError(t, err)
	assert.Nil(t, otherFound)

	// Delete
	require.NoError(t, repo.Delete(ctx, "sugg-pg-1"))
	afterDelete, err := repo.FindOne(ctx, "sugg-pg-1")
	require.NoError(t, err)
	assert.Nil(t, afterDelete)
	assert.ErrorIs(t, repo.Delete(ctx, "sugg-pg-1"), repositories.ErrSuggestionNotFound)

	// Fail closed on missing tenant context and on DB errors
	_, err = repo.Find(context.Background(), suggestionembedded.SuggestionFilter{})
	assert.ErrorIs(t, err, repositories.ErrTenantContextRequired)

	runner.execErr = errors.New("pq: disk full")
	_, err = repo.Create(ctx, suggestionembedded.SuggestionEmbedded{
		SuggestionID: "sugg-pg-fail",
		Organization: &suggestionembedded.OrganizationRef{UUID: wsID.String()},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "disk full")

	// DB-006: Find must push filter criteria and LIMIT/OFFSET into SQL rather than fetching unbounded rows.
	runner.queries = nil
	_, err = repo.Find(ctx, suggestionembedded.SuggestionFilter{
		OrganizationID:     wsID.String(),
		RepositoryID:       "repo-1",
		RepositoryFullName: "org/repo",
		Language:           "go",
		FeedbackType:       "positive",
		Limit:              25,
		Offset:             10,
	})
	require.NoError(t, err)
	require.NotEmpty(t, runner.queries)
	lastSQL := runner.queries[len(runner.queries)-1]
	assert.Contains(t, lastSQL, "->> 'repository_id'")
	assert.Contains(t, lastSQL, "->> 'repository_full_name'")
	assert.Contains(t, lastSQL, "->> 'language'")
	assert.Contains(t, lastSQL, "->> 'feedback_type'")
	assert.Contains(t, lastSQL, "LIMIT $7 OFFSET $8")

	// Nil DB runner constructed with Postgres constructor fails closed (never silently uses RAM)
	unwired := repositories.NewPostgresSuggestionEmbeddedRepository(nil)
	_, err = unwired.Create(ctx, suggestionembedded.SuggestionEmbedded{
		SuggestionID: "sugg-no-db",
		Organization: &suggestionembedded.OrganizationRef{UUID: wsID.String()},
	})
	assert.ErrorIs(t, err, repositories.ErrSuggestionDBUnavailable)
}
