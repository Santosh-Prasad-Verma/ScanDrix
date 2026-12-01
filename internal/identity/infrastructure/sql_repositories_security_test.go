package infrastructure

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestSQLUserRepository_ColumnAllowlistRejectsArbitraryOrPrivilegedColumns(t *testing.T) {
	repo := NewSQLUserRepository(nil)
	ctx := context.Background()
	userID := uuid.New()

	for _, badCol := range []string{
		"is_admin",
		"organization_id",
		"id",
		"role",
		"password",
		"name = 'pwned', is_admin",
		"name; DROP TABLE users;--",
	} {
		_, err := repo.Update(ctx, userID, map[string]any{badCol: "hacked"})
		require.Error(t, err, "Update must reject disallowed column %q", badCol)
		require.Contains(t, err.Error(), "disallowed user update column")
	}

	for _, badFilter := range []string{
		"password",
		"1=1 OR id",
		"email; DROP TABLE users;--",
	} {
		_, findErr := repo.Find(ctx, map[string]any{badFilter: "x"})
		require.Error(t, findErr, "Find must reject disallowed filter column %q", badFilter)
		require.Contains(t, findErr.Error(), "disallowed user filter column")

		_, countErr := repo.Count(ctx, map[string]any{badFilter: "x"})
		require.Error(t, countErr, "Count must reject disallowed filter column %q", badFilter)
		require.Contains(t, countErr.Error(), "disallowed user filter column")
	}
}
