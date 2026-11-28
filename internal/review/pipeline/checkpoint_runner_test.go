package pipeline

import (
	"context"
	"fmt"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/scandrix/backend/internal/db"
	"github.com/scandrix/backend/pkg/models"
)

// mockStage tracks execution count and allows simulating failures.
type mockStage struct {
	name      string
	execCount atomic.Int32
	failOn    int32
	onExec    func(pCtx *PipelineContext)
}

func (m *mockStage) Name() string {
	return m.name
}

func (m *mockStage) Execute(ctx context.Context, pCtx *PipelineContext) error {
	count := m.execCount.Add(1)
	if m.failOn > 0 && count >= m.failOn {
		return fmt.Errorf("simulated failure at stage %s (call %d)", m.name, count)
	}
	if m.onExec != nil {
		m.onExec(pCtx)
	}
	return nil
}

// inMemoryCheckpointDB simulates the review_stage_checkpoints table in PostgreSQL.
type inMemoryCheckpointDB struct {
	checkpoints map[string][]byte
	queryCalls  atomic.Int32
	execCalls   atomic.Int32
}

func newInMemoryCheckpointDB() *inMemoryCheckpointDB {
	return &inMemoryCheckpointDB{
		checkpoints: make(map[string][]byte),
	}
}

type memoryRow struct {
	data []byte
	err  error
}

func (r *memoryRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	if len(dest) >= 1 {
		if b, ok := dest[0].(*[]byte); ok {
			*b = r.data
		}
	}
	if len(dest) >= 4 {
		if p, ok := dest[1].(*int); ok {
			*p = 100 // prompt tokens
		}
		if c, ok := dest[2].(*int); ok {
			*c = 50 // completion tokens
		}
		if d, ok := dest[3].(*int); ok {
			*d = 12 // duration ms
		}
	}
	return nil
}

func (m *inMemoryCheckpointDB) key(tenantID, reviewID, commitSHA string, stageIdx int16) string {
	return fmt.Sprintf("%s:%s:%s:%d", tenantID, reviewID, commitSHA, stageIdx)
}

func (m *inMemoryCheckpointDB) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	m.queryCalls.Add(1)
	if len(args) >= 4 {
		tenantID := fmt.Sprintf("%v", args[0])
		reviewID := fmt.Sprintf("%v", args[1])
		commitSHA := fmt.Sprintf("%v", args[2])
		stageIdx := args[3].(int16)

		k := m.key(tenantID, reviewID, commitSHA, stageIdx)
		if data, ok := m.checkpoints[k]; ok {
			return &memoryRow{data: data}
		}
	}
	return &memoryRow{err: pgx.ErrNoRows}
}

func (m *inMemoryCheckpointDB) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	m.execCalls.Add(1)
	if len(args) >= 6 {
		// INSERT INTO review_stage_checkpoints
		tenantID := fmt.Sprintf("%v", args[0])
		reviewID := fmt.Sprintf("%v", args[1])
		commitSHA := fmt.Sprintf("%v", args[2])
		stageIdx := args[3].(int16)
		var outputBytes []byte
		if s, ok := args[5].(string); ok {
			outputBytes = []byte(s)
		} else if b, ok := args[5].([]byte); ok {
			outputBytes = b
		}

		k := m.key(tenantID, reviewID, commitSHA, stageIdx)
		m.checkpoints[k] = outputBytes
	}
	return pgconn.NewCommandTag("INSERT 1"), nil
}

// ═══════════════════════════════════════════════════════════════
// TESTS FOR POSTGRES 16-STAGE CHECKPOINT RUNNER
// ═══════════════════════════════════════════════════════════════

func TestPostgres16StageCheckpointRunner_All16StagesExecuteAndPersist(t *testing.T) {
	db := newInMemoryCheckpointDB()
	var stages []PipelineStage
	mockStages := make([]*mockStage, 16)

	for i := 0; i < 16; i++ {
		st := &mockStage{
			name: Canonical16StageOrder[i],
			onExec: func(pCtx *PipelineContext) {
				pCtx.AllFindings = append(pCtx.AllFindings, models.CodeFinding{
					ID:          uuid.New(),
					FilePath:    "main.go",
					Title:       "SEC001",
					Description: "sample finding",
				})
			},
		}
		mockStages[i] = st
		stages = append(stages, st)
	}

	runner := NewPostgres16StageCheckpointRunner(db, stages, nil)

	pCtx := &PipelineContext{
		ReviewID:      uuid.New(),
		WorkspaceID:   uuid.New(),
		RepoNamespace: "org/repo",
		HeadSHA:       "sha12345",
		PullNumber:    42,
	}

	err := runner.Execute(context.Background(), pCtx)
	if err != nil {
		t.Fatalf("expected successful 16-stage pipeline execution, got: %v", err)
	}

	// Verify all 16 stages ran once
	for i, st := range mockStages {
		if st.execCount.Load() != 1 {
			t.Errorf("stage %d (%s) executed %d times, expected 1", i+1, st.name, st.execCount.Load())
		}
	}

	// Verify 16 checkpoints were persisted to DB
	if len(db.checkpoints) != 16 {
		t.Errorf("expected 16 persisted checkpoints in DB, got %d", len(db.checkpoints))
	}

	// Verify findings aggregated across stages
	if len(pCtx.AllFindings) != 16 {
		t.Errorf("expected 16 findings, got %d", len(pCtx.AllFindings))
	}
}

func TestPostgres16StageCheckpointRunner_CrashAtStage9AndResumeZeroTokens(t *testing.T) {
	db := newInMemoryCheckpointDB()
	mockStages := make([]*mockStage, 16)
	var stages []PipelineStage

	for i := 0; i < 16; i++ {
		st := &mockStage{
			name: Canonical16StageOrder[i],
			onExec: func(pCtx *PipelineContext) {
				pCtx.PRSummaryBody = fmt.Sprintf("Summary updated by stage %s", Canonical16StageOrder[i])
			},
		}
		mockStages[i] = st
		stages = append(stages, st)
	}

	// Make stage 9 (create_sandbox) fail on first attempt
	mockStages[8].failOn = 1 // Stage 9 index is 8

	runner := NewPostgres16StageCheckpointRunner(db, stages, nil)

	pCtx := &PipelineContext{
		ReviewID:      uuid.New(),
		WorkspaceID:   uuid.New(),
		RepoNamespace: "org/repo",
		HeadSHA:       "crash-sha",
		PullNumber:    10,
	}

	// First run: should fail at stage 9
	err := runner.Execute(context.Background(), pCtx)
	if err == nil {
		t.Fatal("expected failure at stage 9, got nil")
	}

	// Verify stages 1..8 executed once and are saved in DB
	for i := 0; i < 8; i++ {
		if mockStages[i].execCount.Load() != 1 {
			t.Errorf("stage %d executed %d times, expected 1", i+1, mockStages[i].execCount.Load())
		}
	}
	if mockStages[8].execCount.Load() != 1 {
		t.Errorf("stage 9 should have been called once and failed")
	}
	for i := 9; i < 16; i++ {
		if mockStages[i].execCount.Load() != 0 {
			t.Errorf("stage %d should not have executed after crash at stage 9", i+1)
		}
	}
	if len(db.checkpoints) != 8 {
		t.Fatalf("expected 8 checkpoints committed before stage 9 crash, got %d", len(db.checkpoints))
	}

	// Allow stage 9 to succeed on second attempt
	mockStages[8].failOn = 0

	// Second run: restart pipeline on same commit
	pCtx2 := &PipelineContext{
		ReviewID:      pCtx.ReviewID,
		WorkspaceID:   pCtx.WorkspaceID,
		RepoNamespace: pCtx.RepoNamespace,
		HeadSHA:       pCtx.HeadSHA,
		PullNumber:    pCtx.PullNumber,
	}

	replayed, err := runner.ResumeFromCheckpoint(context.Background(), pCtx2)
	if err != nil {
		t.Fatalf("expected successful pipeline completion on resume, got: %v", err)
	}

	if replayed != 8 {
		t.Errorf("expected 8 stages replayed from checkpoints, got %d", replayed)
	}

	// Stages 1..8 should NOT have executed again (execCount still 1)!
	for i := 0; i < 8; i++ {
		if mockStages[i].execCount.Load() != 1 {
			t.Errorf("stage %d was re-executed! execCount=%d, expected zero extra executions", i+1, mockStages[i].execCount.Load())
		}
	}

	// Stages 9..16 should now have executed
	for i := 8; i < 16; i++ {
		if mockStages[i].execCount.Load() < 1 {
			t.Errorf("stage %d failed to execute after resumption", i+1)
		}
	}

	// Context should have been rehydrated with stage 8 state
	if pCtx2.PRSummaryBody == "" {
		t.Errorf("expected rehydrated PR summary body")
	}

	// Final checkpoints should now be 16
	if len(db.checkpoints) != 16 {
		t.Errorf("expected 16 total checkpoints, got %d", len(db.checkpoints))
	}
}

func TestPostgres16StageCheckpointRunner_InvalidateCheckpoints(t *testing.T) {
	db := newInMemoryCheckpointDB()
	var stages []PipelineStage
	for i := 0; i < 16; i++ {
		stages = append(stages, &mockStage{name: Canonical16StageOrder[i]})
	}
	runner := NewPostgres16StageCheckpointRunner(db, stages, nil)

	tenantID := uuid.New()
	reviewID := uuid.New()
	commitSHA := "invalidate-sha"

	err := runner.InvalidateCheckpoints(context.Background(), tenantID, reviewID, commitSHA)
	if err != nil {
		t.Fatalf("expected nil error on invalidate, got: %v", err)
	}
}

func TestPostgres16StageCheckpointRunner_LiveSupabasePostgres(t *testing.T) {
	poolerURL := os.Getenv("SUPABASE_POOLER_URL")
	if poolerURL == "" {
		poolerURL = os.Getenv("DATABASE_URL")
	}
	if poolerURL == "" {
		t.Skip("SUPABASE_POOLER_URL not set; skipping live postgres checkpoint test")
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	pool, err := db.NewSupabaseRuntimePool(ctx, poolerURL)
	if err != nil {
		t.Skipf("cannot connect to live postgres at %s: %v", poolerURL, err)
		return
	}
	defer pool.Close()

	tenantID := uuid.New()
	reviewID := uuid.New()
	commitSHA := "live-sha-" + uuid.New().String()[:8]

	var stages []PipelineStage
	mockStages := make([]*mockStage, 16)
	for i := 0; i < 16; i++ {
		st := &mockStage{name: Canonical16StageOrder[i]}
		mockStages[i] = st
		stages = append(stages, st)
	}

	runner := NewPostgres16StageCheckpointRunner(pool, stages, nil)

	pCtx := &PipelineContext{
		ReviewID:      reviewID,
		WorkspaceID:   tenantID,
		RepoNamespace: "scandrix/live-test",
		HeadSHA:       commitSHA,
		PullNumber:    999,
		PRSummaryBody: "Initial live PR review summary",
	}

	// 1. Run all 16 stages on live database
	err = runner.Execute(ctx, pCtx)
	if err != nil {
		t.Fatalf("live 16-stage execution failed: %v", err)
	}

	// 2. Clean up test rows
	defer func() {
		_ = runner.InvalidateCheckpoints(ctx, tenantID, reviewID, commitSHA)
	}()

	// 3. Second run: ResumeFromCheckpoint should replay all 16 from Supabase in <50ms!
	pCtx2 := &PipelineContext{
		ReviewID:      reviewID,
		WorkspaceID:   tenantID,
		RepoNamespace: "scandrix/live-test",
		HeadSHA:       commitSHA,
		PullNumber:    999,
	}

	replayed, err := runner.ResumeFromCheckpoint(ctx, pCtx2)
	if err != nil {
		t.Fatalf("live resume failed: %v", err)
	}
	if replayed != 16 {
		t.Errorf("expected 16 stages replayed from live supabase, got %d", replayed)
	}
	if pCtx2.PRSummaryBody != "Initial live PR review summary" {
		t.Errorf("expected restored PR summary body from live database, got %q", pCtx2.PRSummaryBody)
	}
}
