package database

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/issues"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReviewAnalyticsSQL_AvoidsSelectStar(t *testing.T) {
	assert.NotContains(t, strings.ToUpper(scopedReviewsSQL), "SELECT *",
		"scopedReviewsSQL must use explicit column projection instead of SELECT *")
}

func TestNormalizeIssuePaginationAndNilListTrackedIssues(t *testing.T) {
	limit, offset := NormalizeIssuePagination(0, -5)
	assert.Equal(t, 50, limit)
	assert.Equal(t, 0, offset)

	limit, offset = NormalizeIssuePagination(999, 25)
	assert.Equal(t, 200, limit)
	assert.Equal(t, 25, offset)

	var repo *Repository
	items, total, err := repo.ListTrackedIssues(context.Background(), uuid.New(), issues.IssueStatus(""), 25, 10)
	require.NoError(t, err)
	assert.Empty(t, items)
	assert.Equal(t, 0, total)
}
