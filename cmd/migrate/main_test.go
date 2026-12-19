package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIsNonTransactionalMigration(t *testing.T) {
	assert.True(t, isNonTransactionalMigration("117_indexes.notx.sql", "CREATE INDEX CONCURRENTLY idx ON t(a);"))
	assert.True(t, isNonTransactionalMigration("117_indexes.sql", "-- scandrix:no-tx\nCREATE INDEX CONCURRENTLY idx ON t(a);"))
	assert.True(t, isNonTransactionalMigration("117_indexes.sql", "-- --no-tx\nCREATE INDEX CONCURRENTLY idx ON t(a);"))
	assert.False(t, isNonTransactionalMigration("116_regular.sql", "BEGIN; ALTER TABLE t ADD COLUMN x INT; COMMIT;"))
}

func TestSplitTopLevelSQLStatements(t *testing.T) {
	sql := `
-- comment; with semicolon
CREATE INDEX CONCURRENTLY idx_a ON public.a (x) WHERE y <> ';not_a_split;';
/* block; comment */
DO $tag$
BEGIN
    EXECUTE 'SELECT 1; SELECT 2';
END
$tag$;
-- trailing comment only
`
	stmts := splitTopLevelSQLStatements(sql)
	assert.Len(t, stmts, 2)
	assert.Contains(t, stmts[0], "CREATE INDEX CONCURRENTLY idx_a")
	assert.Contains(t, stmts[1], "$tag$")
}

func TestWaitForAdvisoryLock(t *testing.T) {
	t.Run("retries until lock is acquired", func(t *testing.T) {
		attempts := 0
		err := waitForAdvisoryLock(context.Background(), func(context.Context) (bool, error) {
			attempts++
			return attempts >= 3, nil
		}, 200*time.Millisecond, 5*time.Millisecond)
		require.NoError(t, err)
		assert.Equal(t, 3, attempts)
	})

	t.Run("times out when lock stays held", func(t *testing.T) {
		err := waitForAdvisoryLock(context.Background(), func(context.Context) (bool, error) {
			return false, nil
		}, 25*time.Millisecond, 5*time.Millisecond)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "timed out")
	})

	t.Run("returns query error immediately", func(t *testing.T) {
		want := errors.New("connection lost")
		err := waitForAdvisoryLock(context.Background(), func(context.Context) (bool, error) {
			return false, want
		}, 100*time.Millisecond, 5*time.Millisecond)
		assert.ErrorIs(t, err, want)
	})

	t.Run("respects context cancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		err := waitForAdvisoryLock(ctx, func(context.Context) (bool, error) {
			return false, nil
		}, time.Second, 50*time.Millisecond)
		assert.ErrorIs(t, err, context.Canceled)
	})
}
