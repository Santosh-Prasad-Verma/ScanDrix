package repository

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/scandrix/backend/internal/analytics/pricing"
	"github.com/scandrix/backend/internal/analytics/usage"
	"github.com/scandrix/backend/internal/core/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeTokenTxRunner struct {
	lastTenantID uuid.UUID
	executedSQL  []string
	executedArgs [][]any
	execErr      error
	queryRows    [][]any
	queryErr     error
}

type fakeTokenTx struct {
	pgx.Tx
	runner *fakeTokenTxRunner
}

func (tx *fakeTokenTx) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	tx.runner.executedSQL = append(tx.runner.executedSQL, sql)
	tx.runner.executedArgs = append(tx.runner.executedArgs, args)
	if tx.runner.execErr != nil {
		return pgconn.CommandTag{}, tx.runner.execErr
	}
	return pgconn.NewCommandTag("INSERT 0 1"), nil
}

func (tx *fakeTokenTx) Query(_ context.Context, sql string, args ...any) (pgx.Rows, error) {
	tx.runner.executedSQL = append(tx.runner.executedSQL, sql)
	tx.runner.executedArgs = append(tx.runner.executedArgs, args)
	if tx.runner.queryErr != nil {
		return nil, tx.runner.queryErr
	}
	return &fakeTokenRows{rows: tx.runner.queryRows, idx: -1}, nil
}

type fakeTokenRows struct {
	pgx.Rows
	rows [][]any
	idx  int
}

func (r *fakeTokenRows) Close() {}
func (r *fakeTokenRows) Err() error { return nil }
func (r *fakeTokenRows) Next() bool {
	r.idx++
	return r.idx < len(r.rows)
}
func (r *fakeTokenRows) Scan(dest ...any) error {
	row := r.rows[r.idx]
	for i := range dest {
		switch d := dest[i].(type) {
		case *string:
			*d = row[i].(string)
		case *int64:
			*d = row[i].(int64)
		case *bool:
			*d = row[i].(bool)
		case *time.Time:
			*d = row[i].(time.Time)
		case *int:
			*d = row[i].(int)
		}
	}
	return nil
}

func (f *fakeTokenTxRunner) ExecWithTenant(ctx context.Context, tenantID uuid.UUID, fn func(tx pgx.Tx) error) error {
	f.lastTenantID = tenantID
	return fn(&fakeTokenTx{runner: f})
}

func TestTokenUsageRepository_IngestSpanPersistsToPostgresWithTenantRLS(t *testing.T) {
	cat := pricing.NewTokenPricingCatalog(pricing.WithOnlineFetching(false))
	resolver := pricing.NewPricingResolver(cat)
	runner := &fakeTokenTxRunner{}
	repo := NewTokenUsageRepository(resolver).withTenantRunner(runner)

	wsID := uuid.New()
	reviewID := uuid.New()
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	err := repo.IngestSpan(context.Background(), RawSpanRecord{
		CorrelationID:  reviewID.String(),
		OrganizationID: wsID.String(),
		Timestamp:      now,
		TokenUsage: log.TokenUsageTu{
			Model:  "gpt-4o",
			Input:  1000,
			Output: 500,
			Area:   log.AreaReview,
			IsByok: false,
		},
	})
	require.NoError(t, err)
	assert.Equal(t, wsID, runner.lastTenantID)
	require.Len(t, runner.executedSQL, 1)
	assert.Contains(t, runner.executedSQL[0], "INSERT INTO token_usage_records")
	assert.Empty(t, repo.records, "DB-backed IngestSpan must not duplicate records into RAM slice")

	args := runner.executedArgs[0]
	assert.Equal(t, wsID, args[1])
	assert.Equal(t, "gpt-4o", args[3])
	assert.Equal(t, "review", args[4])
	assert.Equal(t, int64(1000), args[5])
	assert.Equal(t, int64(500), args[6])
	assert.Equal(t, false, args[8])

	// Verify DB query returns persisted rows rather than RAM slice
	runner.queryRows = [][]any{
		{uuid.NewString(), reviewID.String(), "gpt-4o", "review", int64(1000), int64(500), false, now, 12, uuid.NewString(), "alice"},
	}
	summary, err := repo.GetSummary(context.Background(), usage.TokenUsageQueryContract{
		OrganizationID: wsID.String(),
		BYOK:           false,
	})
	require.NoError(t, err)
	assert.Equal(t, int64(1000), summary.Input)
	assert.Equal(t, int64(500), summary.Output)
	assert.Equal(t, int64(1500), summary.Total)
	require.GreaterOrEqual(t, len(runner.executedSQL), 2)
	assert.Contains(t, runner.executedSQL[1], "pr.workspace_id = t.workspace_id")
}

func TestTokenUsageRepository_IngestSpanFailsClosedOnDBErrorAndBadTenant(t *testing.T) {
	runner := &fakeTokenTxRunner{execErr: errors.New("pq: connection terminated")}
	repo := NewTokenUsageRepository(nil).withTenantRunner(runner)

	// Invalid workspace UUID must reject before touching DB
	err := repo.IngestSpan(context.Background(), RawSpanRecord{
		OrganizationID: "not-a-uuid",
		TokenUsage:     log.TokenUsageTu{Model: "gpt-4o", Input: 10, Output: 5},
	})
	require.Error(t, err)
	assert.Contains(t, strings.ToLower(err.Error()), "organization_id")
	assert.Empty(t, runner.executedSQL)

	// DB error must propagate without swallowing or falling back to RAM
	err = repo.IngestSpan(context.Background(), RawSpanRecord{
		OrganizationID: uuid.NewString(),
		TokenUsage:     log.TokenUsageTu{Model: "gpt-4o", Input: 10, Output: 5},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "connection terminated")
	assert.Empty(t, repo.records)
}
