package database

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/pkg/models"
)

func TestBuildPullRequestExecutionWhere_AuthorAliasesSQLPushdown(t *testing.T) {
	wsID := uuid.New()
	where, args := buildPullRequestExecutionWhere(wsID, models.PullRequestExecutionFilter{
		AuthorAliases: []string{"Alice@acme.dev", "alice", "  "},
	})
	if !strings.Contains(where, "LOWER(COALESCE(r.author_username, '')) = ANY($2::text[])") {
		t.Fatalf("expected SQL pushdown ANY() predicate on author_username, got: %s", where)
	}
	if len(args) != 2 {
		t.Fatalf("expected 2 SQL args, got %d", len(args))
	}
	aliases, ok := args[1].([]string)
	if !ok || len(aliases) != 2 || aliases[0] != "alice@acme.dev" || aliases[1] != "alice" {
		t.Fatalf("expected normalized lowercase aliases [alice@acme.dev alice], got %#v", args[1])
	}
}
