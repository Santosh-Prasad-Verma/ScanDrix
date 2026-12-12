package database

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeSpendEvalRunner struct {
	queries    []string
	pages      [][]any
	pageCalls  int
	usageRows  [][]any
	limitRows  [][]any
	ownerRows  [][]any
}

type fakeSpendEvalTx struct {
	pgx.Tx
	runner *fakeSpendEvalRunner
}

type spendEvalRows struct {
	pgx.Rows
	data [][]any
	idx  int
}

func (r *spendEvalRows) Close() {}
func (r *spendEvalRows) Err() error { return nil }
func (r *spendEvalRows) Next() bool {
	r.idx++
	return r.idx < len(r.data)
}
func (r *spendEvalRows) Scan(dest ...any) error {
	row := r.data[r.idx]
	for i := range dest {
		switch d := dest[i].(type) {
		case *uuid.UUID:
			*d = row[i].(uuid.UUID)
		case *string:
			*d = row[i].(string)
		case *float64:
			*d = row[i].(float64)
		case *int64:
			*d = row[i].(int64)
		}
	}
	return nil
}

func (tx *fakeSpendEvalTx) Query(_ context.Context, sql string, args ...any) (pgx.Rows, error) {
	tx.runner.queries = append(tx.runner.queries, sql)
	switch {
	case strings.Contains(sql, "FROM workspaces"):
		limit := args[1].(int)
		curPtr := args[0].(*uuid.UUID)
		start := 0
		if curPtr != nil {
			for i, row := range tx.runner.pages {
				if row[0].(uuid.UUID) == *curPtr {
					start = i + 1
					break
				}
			}
		}
		end := start + limit
		if end > len(tx.runner.pages) {
			end = len(tx.runner.pages)
		}
		var slice [][]any
		if start < len(tx.runner.pages) {
			slice = tx.runner.pages[start:end]
		}
		tx.runner.pageCalls++
		return &spendEvalRows{data: slice, idx: -1}, nil
	case strings.Contains(sql, "FROM token_usage_records"):
		return &spendEvalRows{data: filterByWsIDs(tx.runner.usageRows, args[0]), idx: -1}, nil
	case strings.Contains(sql, "FROM workspace_spend_limits"):
		return &spendEvalRows{data: filterByWsIDs(tx.runner.limitRows, args[0]), idx: -1}, nil
	case strings.Contains(sql, "FROM account_profiles"):
		return &spendEvalRows{data: filterByWsIDs(tx.runner.ownerRows, args[0]), idx: -1}, nil
	default:
		return &spendEvalRows{idx: -1}, nil
	}
}

func filterByWsIDs(rows [][]any, rawIDs any) [][]any {
	allowed := make(map[uuid.UUID]bool)
	switch ids := rawIDs.(type) {
	case []uuid.UUID:
		for _, id := range ids {
			allowed[id] = true
		}
	case []string:
		for _, s := range ids {
			if id, err := uuid.Parse(s); err == nil {
				allowed[id] = true
			}
		}
	}
	var out [][]any
	for _, r := range rows {
		if allowed[r[0].(uuid.UUID)] {
			out = append(out, r)
		}
	}
	return out
}

func (f *fakeSpendEvalRunner) ExecAsSystem(ctx context.Context, fn func(tx pgx.Tx) error) error {
	return fn(&fakeSpendEvalTx{runner: f})
}

func TestGetWorkspacesSpendEvaluation_CursorPaginationAndBatchFiltering(t *testing.T) {
	ws1 := uuid.MustParse("00000000-0000-0000-0000-000000000001")
	ws2 := uuid.MustParse("00000000-0000-0000-0000-000000000002")
	ws3 := uuid.MustParse("00000000-0000-0000-0000-000000000003")

	runner := &fakeSpendEvalRunner{
		pages: [][]any{
			{ws1, "Alpha"},
			{ws2, "Beta"},
			{ws3, "Gamma"},
		},
		usageRows: [][]any{
			{ws1, 25.0, int64(5000)},
			{ws3, 40.0, int64(9000)},
		},
		limitRows: [][]any{
			{ws1, 100.0},
			{ws3, 80.0},
		},
		ownerRows: [][]any{
			{ws1, "owner1@alpha.io"},
			{ws2, "owner2@beta.io"},
		},
	}

	// Page size 2 across 3 workspaces -> 2 cursor pages fetched
	evals, err := getWorkspacesSpendEvaluationPaged(context.Background(), runner, 2)
	require.NoError(t, err)
	require.Len(t, evals, 3)
	assert.Equal(t, 2, runner.pageCalls)

	assert.Equal(t, ws1, evals[0].WorkspaceID)
	assert.InDelta(t, 25.0, evals[0].UsagePercentage, 0.001)
	assert.Equal(t, "owner1@alpha.io", evals[0].OwnerEmail)

	assert.Equal(t, ws2, evals[1].WorkspaceID)
	assert.Equal(t, 50.0, evals[1].MonthlySpendLimit, "default limit 50.0 when no workspace_spend_limits row exists")
	assert.Zero(t, evals[1].CurrentSpendUSD)

	assert.Equal(t, ws3, evals[2].WorkspaceID)
	assert.InDelta(t, 50.0, evals[2].UsagePercentage, 0.001)
	assert.Equal(t, int64(9000), evals[2].TotalTokensUsed)
}
