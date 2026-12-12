package persistence

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/scandrix/backend/internal/agentharness/contracts"
	"github.com/scandrix/backend/internal/auth"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type spyPgxRow struct {
	scanErr error
	payload []byte
}

func (r spyPgxRow) Scan(dest ...any) error {
	if r.scanErr != nil {
		return r.scanErr
	}
	if len(dest) > 0 {
		if bp, ok := dest[0].(*[]byte); ok {
			*bp = r.payload
		}
	}
	return nil
}

type spyPgxExec struct {
	queries []string
	args    [][]any
}

func (s *spyPgxExec) Exec(_ context.Context, sql string, arguments ...any) (pgconn.CommandTag, error) {
	s.queries = append(s.queries, sql)
	s.args = append(s.args, arguments)
	return pgconn.CommandTag{}, nil
}

func (s *spyPgxExec) QueryRow(_ context.Context, sql string, arguments ...any) pgx.Row {
	s.queries = append(s.queries, sql)
	s.args = append(s.args, arguments)
	return spyPgxRow{scanErr: pgx.ErrNoRows}
}

func TestPostgresConversationStore_SanitizesTableIdentifier(t *testing.T) {
	t.Setenv("SCANDRIX_AGENT_SESSIONS_TABLE", "scandrix_agent_sessions; DROP TABLE users; --")
	store := NewPostgresConversationStore(nil)
	assert.Equal(t, "scandrix_agent_sessions", store.TableName())

	t.Setenv("SCANDRIX_AGENT_SESSIONS_TABLE", "custom_agent_sessions_v2")
	storeValid := NewPostgresConversationStore(nil)
	assert.Equal(t, "custom_agent_sessions_v2", storeValid.TableName())
}

func TestPostgresConversationStore_EnforcesTenantIsolationOnLoadAndAppend(t *testing.T) {
	execSpy := &spyPgxExec{}
	store := NewPostgresConversationStore(execSpy)

	wsA := uuid.New()
	wsB := uuid.New()

	// 1. Unscoped arbitrary threadID without workspace context must fail closed without querying DB
	_, err := store.Load(context.Background(), "arbitrary-thread-id")
	require.Error(t, err)
	assert.Empty(t, execSpy.queries)

	// 2. Cross-tenant Load where context is wsA and thread belongs to wsB fails closed
	ctxA := auth.WithWorkspaceContext(context.Background(), wsA)
	_, err = store.Load(ctxA, "cmc:"+wsB.String()+":team-1:conv-1")
	require.Error(t, err)
	assert.Empty(t, execSpy.queries)

	// 3. Matching workspace filters SQL explicitly by organization_id = wsA
	msgs, err := store.Load(ctxA, "cmc:"+wsA.String()+":team-1:conv-1")
	require.NoError(t, err)
	assert.Empty(t, msgs)
	require.Len(t, execSpy.queries, 1)
	assert.True(t, strings.Contains(execSpy.queries[0], "WHERE thread_id = $1 AND organization_id = $2"))
	assert.Equal(t, []any{"cmc:" + wsA.String() + ":team-1:conv-1", wsA.String()}, execSpy.args[0])

	// 4. Cross-tenant Append with mismatched meta.OrganizationID fails closed
	err = store.Append(ctxA, "cmc:"+wsA.String()+":team-1:conv-1", []contracts.ConversationMessage{
		{Role: contracts.RoleUser, Content: "hello"},
	}, &contracts.ConversationAppendMeta{OrganizationID: wsB.String()})
	require.Error(t, err)
	require.Len(t, execSpy.queries, 1) // no extra query issued
}
