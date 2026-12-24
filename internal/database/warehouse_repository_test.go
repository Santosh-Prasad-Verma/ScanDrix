package database

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/scandrix/backend/pkg/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubPgxTx struct {
	pgx.Tx
	queries []string
	onQuery func(sql string, args ...any) (pgx.Rows, error)
	onExec  func(sql string, args ...any) (pgconn.CommandTag, error)
}

func (s *stubPgxTx) Query(_ context.Context, sql string, args ...any) (pgx.Rows, error) {
	s.queries = append(s.queries, sql)
	if s.onQuery != nil {
		return s.onQuery(sql, args...)
	}
	return &stubPgxRows{}, nil
}

func (s *stubPgxTx) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	s.queries = append(s.queries, sql)
	if s.onExec != nil {
		return s.onExec(sql, args...)
	}
	return pgconn.CommandTag{}, nil
}

type stubPgxRows struct {
	pgx.Rows
	data [][]any
	idx  int
	err  error
}

func (r *stubPgxRows) Next() bool {
	if r.idx >= len(r.data) {
		return false
	}
	r.idx++
	return true
}

func (r *stubPgxRows) Scan(dest ...any) error {
	row := r.data[r.idx-1]
	for i := range dest {
		switch d := dest[i].(type) {
		case *string:
			*d = row[i].(string)
		case *int:
			*d = row[i].(int)
		case *float64:
			*d = row[i].(float64)
		case *time.Time:
			*d = row[i].(time.Time)
		case **time.Time:
			if row[i] != nil {
				v := row[i].(*time.Time)
				*d = v
			}
		case *uuid.UUID:
			*d = row[i].(uuid.UUID)
		default:
			return errors.New("unsupported scan dest in stubPgxRows")
		}
	}
	return nil
}

func (r *stubPgxRows) Err() error { return r.err }
func (r *stubPgxRows) Close()     {}

func TestWarehouseSecretSealingIsTenantBound(t *testing.T) {
	t.Setenv("INTEGRATION_ENCRYPTION_KEY", "test-warehouse-integration-key-32b!!")
	wsA := uuid.New()
	wsB := uuid.New()
	secret := "SuperSecretSnowflakePass!"

	sealed, err := sealWarehouseSecret(context.Background(), wsA, secret)
	require.NoError(t, err)
	assert.NotEqual(t, secret, sealed)
	assert.NotContains(t, sealed, secret)
	assert.True(t, strings.HasPrefix(sealed, warehouseCipherPrefix))

	unsealed, err := unsealWarehouseSecret(context.Background(), wsA, sealed)
	require.NoError(t, err)
	assert.Equal(t, secret, unsealed)

	// Decrypting under a different tenant key must fail closed.
	_, err = unsealWarehouseSecret(context.Background(), wsB, sealed)
	require.Error(t, err)

	// Decrypting corrupt ciphertext must fail closed rather than returning raw ciphertext.
	_, err = unsealWarehouseSecret(context.Background(), wsA, warehouseCipherPrefix+"not-valid-base64")
	require.Error(t, err)
}

func TestExtractWarehouseBatchTx_UsesRealColumnsAndPropagatesErrors(t *testing.T) {
	wsID := uuid.New()
	repoID := uuid.New().String()
	reviewID := uuid.New().String()
	findingID := uuid.New().String()
	now := time.Now().UTC()
	completed := now.Add(3 * time.Minute)

	tx := &stubPgxTx{
		onQuery: func(sql string, args ...any) (pgx.Rows, error) {
			switch {
			case strings.Contains(sql, "FROM warehouse_configs"):
				require.Len(t, args, 1)
				assert.Equal(t, wsID, args[0])
				return &stubPgxRows{}, nil
			case strings.Contains(sql, "FROM pull_request_reviews"):
				require.Len(t, args, 2)
				assert.Equal(t, wsID, args[0])
				assert.Contains(t, sql, "repository_id")
				assert.Contains(t, sql, "pull_number")
				assert.NotContains(t, sql, "repo_id")
				assert.NotContains(t, sql, "pr_number")
				assert.Contains(t, sql, "ORDER BY created_at ASC, id ASC")
				return &stubPgxRows{
					data: [][]any{{
						reviewID, wsID.String(), repoID, 42,
						"fix: harden warehouse auth", "alice", "COMPLETED",
						now, &completed,
					}},
				}, nil
			case strings.Contains(sql, "FROM code_findings"):
				require.Len(t, args, 2)
				assert.Equal(t, wsID, args[0])
				assert.Contains(t, sql, "fingerprint")
				assert.Contains(t, sql, "start_line")
				return &stubPgxRows{
					data: [][]any{{
						findingID, reviewID, wsID.String(), "SEC-001", "SECURITY",
						"HIGH", "internal/auth/auth.go", 19, "OPEN", now,
					}},
				}, nil
			case strings.Contains(sql, "FROM materialized_dora_daily_rollups"):
				return &stubPgxRows{}, nil
			case strings.Contains(sql, "FROM token_usage_records"):
				assert.Contains(t, sql, "area")
				return &stubPgxRows{
					data: [][]any{{
						wsID.String(), "chat", 120, 80, 0.04, now,
					}},
				}, nil
			default:
				return &stubPgxRows{}, nil
			}
		},
	}

	batch, err := extractWarehouseBatchTx(context.Background(), tx, wsID)
	require.NoError(t, err)
	require.Len(t, batch.PRs, 1)
	assert.Equal(t, repoID, batch.PRs[0].RepoID)
	assert.Equal(t, 42, batch.PRs[0].PRNumber)
	assert.Equal(t, "alice", batch.PRs[0].Author)
	require.Len(t, batch.Findings, 1)
	assert.Equal(t, "SEC-001", batch.Findings[0].RuleID)
	assert.Equal(t, 19, batch.Findings[0].LineNumber)
	// Empty DORA table must remain empty (no synthetic baseline injection).
	assert.Empty(t, batch.DORAMetrics)
	require.Len(t, batch.TokenUsage, 1)
	assert.Equal(t, "chat", batch.TokenUsage[0].Task)
	assert.Equal(t, 200, batch.TokenUsage[0].TotalTokens)

	// Incremental watermark applies a 5-minute lookback window across all queries.
	wm := now.Add(-1 * time.Hour)
	wmTx := &stubPgxTx{
		onQuery: func(sql string, args ...any) (pgx.Rows, error) {
			if strings.Contains(sql, "FROM warehouse_configs") {
				return &stubPgxRows{data: [][]any{{&wm}}}, nil
			}
			require.Len(t, args, 3)
			assert.Equal(t, wsID, args[0])
			gotWM, ok := args[1].(time.Time)
			require.True(t, ok)
			assert.True(t, gotWM.Equal(wm.Add(-warehouseWatermarkLookback)))
			return &stubPgxRows{}, nil
		},
	}
	wmBatch, err := extractWarehouseBatchTx(context.Background(), wmTx, wsID)
	require.NoError(t, err)
	assert.NotNil(t, wmBatch)

	// SQL failure must propagate immediately instead of being swallowed.
	failingTx := &stubPgxTx{
		onQuery: func(sql string, _ ...any) (pgx.Rows, error) {
			if strings.Contains(sql, "FROM pull_request_reviews") {
				return nil, errors.New("db failure")
			}
			return &stubPgxRows{}, nil
		},
	}
	failedBatch, err := extractWarehouseBatchTx(context.Background(), failingTx, wsID)
	require.Error(t, err)
	assert.Nil(t, failedBatch)
}

func TestWarehouseRepositoryNilClientGuards(t *testing.T) {
	ctx := context.Background()
	wsID := uuid.New()
	repo := NewRepository(nil)

	_, err := repo.GetWarehouseConfig(ctx, wsID)
	assert.ErrorIs(t, err, ErrWarehouseDBUnavailable)
	_, err = repo.UpsertWarehouseConfig(ctx, &models.WarehouseConfig{WorkspaceID: wsID})
	assert.ErrorIs(t, err, ErrWarehouseDBUnavailable)
	_, err = repo.ExtractWarehouseBatch(ctx, wsID)
	assert.ErrorIs(t, err, ErrWarehouseDBUnavailable)
	_, err = repo.ListWarehouseIngestionRuns(ctx, wsID, 10)
	assert.ErrorIs(t, err, ErrWarehouseDBUnavailable)
}

func TestWarehouseMigration061HasRLSAndGrants(t *testing.T) {
	root := repoRoot(t)
	raw, err := os.ReadFile(filepath.Join(root, "migrations", "061_warehouse_persistence.sql"))
	require.NoError(t, err)
	sql := string(raw)

	for _, required := range []string{
		"CREATE TABLE IF NOT EXISTS warehouse_configs",
		"CREATE TABLE IF NOT EXISTS warehouse_ingestion_runs",
		"ALTER TABLE warehouse_configs ENABLE ROW LEVEL SECURITY",
		"ALTER TABLE warehouse_configs FORCE ROW LEVEL SECURITY",
		"ALTER TABLE warehouse_ingestion_runs ENABLE ROW LEVEL SECURITY",
		"ALTER TABLE warehouse_ingestion_runs FORCE ROW LEVEL SECURITY",
		"GRANT SELECT, INSERT, UPDATE, DELETE ON warehouse_configs TO scandrix_app",
		"GRANT SELECT, INSERT, UPDATE, DELETE ON warehouse_ingestion_runs TO scandrix_app",
	} {
		assert.Contains(t, sql, required)
	}
}
