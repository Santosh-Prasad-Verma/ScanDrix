package persistence

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestPostgresConversationStore_SanitizesTableIdentifier(t *testing.T) {
	t.Setenv("SCANDRIX_AGENT_SESSIONS_TABLE", "scandrix_agent_sessions; DROP TABLE users; --")
	store := NewPostgresConversationStore(nil)
	assert.Equal(t, "scandrix_agent_sessions", store.TableName())

	t.Setenv("SCANDRIX_AGENT_SESSIONS_TABLE", "custom_agent_sessions_v2")
	storeValid := NewPostgresConversationStore(nil)
	assert.Equal(t, "custom_agent_sessions_v2", storeValid.TableName())
}
