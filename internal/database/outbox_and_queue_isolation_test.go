package database

import (
	"context"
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

type singleRowPgxTx struct {
	pgx.Tx
	capturedSQL  []string
	capturedArg  [][]any
	row          pgx.Row
	rowsAffected int64
}

type stubPgxRow struct {
	scanFn func(dest ...any) error
}

func (r *stubPgxRow) Scan(dest ...any) error {
	return r.scanFn(dest...)
}

func (s *singleRowPgxTx) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	s.capturedSQL = append(s.capturedSQL, sql)
	s.capturedArg = append(s.capturedArg, args)
	return pgconn.NewCommandTag("UPDATE " + string(rune('0'+s.rowsAffected))), nil
}

func (s *singleRowPgxTx) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	s.capturedSQL = append(s.capturedSQL, sql)
	s.capturedArg = append(s.capturedArg, args)
	if s.row != nil {
		return s.row
	}
	return &stubPgxRow{scanFn: func(dest ...any) error { return pgx.ErrNoRows }}
}

func TestOutboxAndQueueQueriesAreTenantScoped(t *testing.T) {
	wsID := uuid.New()
	jobID := uuid.New()
	ctx := context.Background()

	t.Run("retryDeadLetterOutboxEventsTx binds workspace_id predicate", func(t *testing.T) {
		tx := &singleRowPgxTx{}
		_, err := retryDeadLetterOutboxEventsTx(ctx, tx, wsID, 50)
		require.NoError(t, err)
		require.Len(t, tx.capturedSQL, 1)
		assert.Contains(t, strings.ToLower(tx.capturedSQL[0]), "workspace_id = $1")
		require.Equal(t, []any{wsID, 50}, tx.capturedArg[0])
	})

	t.Run("getReviewJobTx scopes by id and workspace_id", func(t *testing.T) {
		tx := &singleRowPgxTx{
			row: &stubPgxRow{scanFn: func(dest ...any) error {
				*(dest[0].(*models.ReviewState)) = models.ReviewStateCompleted
				*(dest[1].(*time.Time)) = time.Now().UTC()
				return nil
			}},
		}
		job, err := getReviewJobTx(ctx, tx, wsID, jobID)
		require.NoError(t, err)
		require.NotNil(t, job)
		assert.Contains(t, strings.ToLower(tx.capturedSQL[0]), "id = $1 and workspace_id = $2")
		assert.Equal(t, []any{jobID, wsID}, tx.capturedArg[0])
	})

	t.Run("getQueueMetricsTx filters pull_request_reviews by workspace_id", func(t *testing.T) {
		tx := &singleRowPgxTx{
			row: &stubPgxRow{scanFn: func(dest ...any) error {
				for _, d := range dest {
					*(d.(*int)) = 0
				}
				return nil
			}},
		}
		_, err := getQueueMetricsTx(ctx, tx, wsID)
		require.NoError(t, err)
		assert.Contains(t, strings.ToLower(tx.capturedSQL[0]), "where workspace_id = $1")
		assert.Equal(t, []any{wsID}, tx.capturedArg[0])
	})
}
