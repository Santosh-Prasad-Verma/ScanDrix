package checkpoint

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type mockPgxRow struct {
	val []byte
	err error
}

func (m *mockPgxRow) Scan(dest ...any) error {
	if m.err != nil {
		return m.err
	}
	if len(dest) > 0 {
		if b, ok := dest[0].(*[]byte); ok {
			*b = m.val
			return nil
		}
	}
	return nil
}

type mockPgxExecutor struct {
	storedJSON []byte
	execCalls  int32
	queryCalls int32
}

func (m *mockPgxExecutor) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	atomic.AddInt32(&m.queryCalls, 1)
	if m.storedJSON == nil {
		return &mockPgxRow{err: pgx.ErrNoRows}
	}
	return &mockPgxRow{val: m.storedJSON}
}

func (m *mockPgxExecutor) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	atomic.AddInt32(&m.execCalls, 1)
	if len(args) >= 6 {
		if s, ok := args[5].(string); ok {
			m.storedJSON = []byte(s)
		} else if b, ok := args[5].([]byte); ok {
			m.storedJSON = b
		}
	}
	return pgconn.NewCommandTag("INSERT 0 1"), nil
}

type sampleStageOutput struct {
	FindingCount int    `json:"finding_count"`
	Verdict      string `json:"verdict"`
}

func TestRunStageIdempotent_FirstRunAndCacheReplay(t *testing.T) {
	mockDB := &mockPgxExecutor{}
	var executions atomic.Int32

	stageFn := func(ctx context.Context) (any, int, int, error) {
		executions.Add(1)
		return sampleStageOutput{
			FindingCount: 3,
			Verdict:      "CHANGES_REQUESTED",
		}, 1200, 450, nil
	}

	tenantID := "11111111-1111-1111-1111-111111111111"
	reviewID := "22222222-2222-2222-2222-222222222222"
	commitSHA := "abc123456"

	// First run: uncached -> executes stage
	res1, err := RunStageIdempotent[sampleStageOutput](
		context.Background(),
		mockDB,
		tenantID, reviewID, commitSHA,
		1, "ast_analysis",
		stageFn,
	)
	if err != nil {
		t.Fatalf("run 1 failed: %v", err)
	}
	if res1.FindingCount != 3 || res1.Verdict != "CHANGES_REQUESTED" {
		t.Errorf("unexpected res1 output: %+v", res1)
	}
	if executions.Load() != 1 {
		t.Errorf("expected 1 execution, got %d", executions.Load())
	}
	if mockDB.execCalls != 1 {
		t.Errorf("expected 1 DB exec (checkpoint insert), got %d", mockDB.execCalls)
	}

	// Second run: cached in mockDB -> zero new executions!
	res2, err := RunStageIdempotent[sampleStageOutput](
		context.Background(),
		mockDB,
		tenantID, reviewID, commitSHA,
		1, "ast_analysis",
		stageFn,
	)
	if err != nil {
		t.Fatalf("run 2 failed: %v", err)
	}
	if res2.FindingCount != 3 || res2.Verdict != "CHANGES_REQUESTED" {
		t.Errorf("unexpected res2 output: %+v", res2)
	}
	if executions.Load() != 1 {
		t.Errorf("expected still 1 execution (cache hit!), got %d", executions.Load())
	}
}

func TestRunStageIdempotent_NilDB_Fallback(t *testing.T) {
	stageFn := func(ctx context.Context) (any, int, int, error) {
		return sampleStageOutput{FindingCount: 0, Verdict: "APPROVED"}, 100, 50, nil
	}

	res, err := RunStageIdempotent[sampleStageOutput](
		context.Background(),
		nil,
		"11111111-1111-1111-1111-111111111111",
		"22222222-2222-2222-2222-222222222222",
		"sha123",
		2, "triage",
		stageFn,
	)
	if err != nil {
		t.Fatalf("nil DB execution failed: %v", err)
	}
	if res.Verdict != "APPROVED" {
		t.Errorf("expected APPROVED, got %s", res.Verdict)
	}
}

func TestRunStageIdempotent_ErrorPropagation(t *testing.T) {
	mockDB := &mockPgxExecutor{}
	stageFn := func(ctx context.Context) (any, int, int, error) {
		return nil, 0, 0, errors.New("upstream LLM timeout")
	}

	_, err := RunStageIdempotent[sampleStageOutput](
		context.Background(),
		mockDB,
		"11111111-1111-1111-1111-111111111111",
		"22222222-2222-2222-2222-222222222222",
		"sha123",
		3, "security_specialist",
		stageFn,
	)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if mockDB.execCalls != 0 {
		t.Errorf("failed stage must NOT be persisted to checkpoints, got %d calls", mockDB.execCalls)
	}
}
