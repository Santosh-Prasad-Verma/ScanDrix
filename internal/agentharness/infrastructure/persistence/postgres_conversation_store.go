// ═══════════════════════════════════════════════════════════════
// ScanDrix AI - Enterprise Agent Harness Architecture
// Copyright (c) 2026 ScanDrix AI.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).
// ═══════════════════════════════════════════════════════════════

package persistence

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/scandrix/backend/internal/agentharness/contracts"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/database"
)

const (
	defaultTableName = "scandrix_agent_sessions"
	defaultTenant    = "scandrix-agent-conversation"
)

var validConversationTableRe = regexp.MustCompile(`^[a-z_][a-z0-9_]*$`)

// SanitizeConversationTableName validates a SQL table identifier against strict snake_case rules.
func SanitizeConversationTableName(name string) string {
	if validConversationTableRe.MatchString(name) {
		return name
	}
	return defaultTableName
}

// PgxExecutor defines the minimal query interface satisfied by *pgxpool.Pool and pgx.Tx.
type PgxExecutor interface {
	Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error)
	QueryRow(ctx context.Context, sql string, arguments ...any) pgx.Row
}

// PostgresConversationStore persists conversation turns into PostgreSQL.
// Provides sliding window history capping and tenant-indexed session persistence.
type PostgresConversationStore struct {
	client      *database.Client
	pool        PgxExecutor
	tableName   string
	maxMessages int
	tenantID    string
}

// PersistedTurn represents the JSONB schema for an individual conversation message.
type PersistedTurn struct {
	Role      contracts.AgentRole `json:"role"`
	Content   string              `json:"content"`
	Timestamp int64               `json:"ts"`
}

func resolveConversationStoreConfig() (tableName string, maxMsgs int, tenant string) {
	tableName = defaultTableName
	if envTable := os.Getenv("SCANDRIX_AGENT_SESSIONS_TABLE"); envTable != "" {
		sanitized := SanitizeConversationTableName(envTable)
		if sanitized != envTable {
			slog.Warn("Ignoring invalid SCANDRIX_AGENT_SESSIONS_TABLE identifier; using default", "configured", envTable)
		}
		tableName = sanitized
	}

	maxMsgs = defaultMaxMessages
	if envMax := os.Getenv("SCANDRIX_AGENT_MAX_HISTORY"); envMax != "" {
		if parsed, err := strconv.Atoi(envMax); err == nil && parsed > 0 {
			maxMsgs = parsed
		}
	}

	tenant = defaultTenant
	if envTenant := os.Getenv("SCANDRIX_AGENT_DEFAULT_TENANT"); envTenant != "" {
		tenant = envTenant
	}
	return tableName, maxMsgs, tenant
}

// NewPostgresConversationStore initializes the PostgreSQL conversation store.
// Automatically reads SCANDRIX_AGENT_SESSIONS_TABLE and SCANDRIX_AGENT_MAX_HISTORY.
func NewPostgresConversationStore(pool PgxExecutor) *PostgresConversationStore {
	tableName, maxMsgs, tenant := resolveConversationStoreConfig()
	return &PostgresConversationStore{
		pool:        pool,
		tableName:   tableName,
		maxMessages: maxMsgs,
		tenantID:    tenant,
	}
}

// NewPostgresConversationStoreWithClient initializes a tenant-RLS-aware conversation store.
func NewPostgresConversationStoreWithClient(client *database.Client) *PostgresConversationStore {
	tableName, maxMsgs, tenant := resolveConversationStoreConfig()
	var pool PgxExecutor
	if client != nil && client.Pool != nil {
		pool = client.Pool
	}
	return &PostgresConversationStore{
		client:      client,
		pool:        pool,
		tableName:   tableName,
		maxMessages: maxMsgs,
		tenantID:    tenant,
	}
}

// TableName returns the validated SQL table name in use.
func (p *PostgresConversationStore) TableName() string {
	return p.tableName
}

func (p *PostgresConversationStore) execSystem(ctx context.Context, fn func(ex PgxExecutor) error) error {
	if p.client != nil {
		return p.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
			return fn(tx)
		})
	}
	if p.pool == nil {
		return fmt.Errorf("postgres pool executor is nil")
	}
	return fn(p.pool)
}

func parseThreadOrgPrefix(threadID string) (string, bool) {
	if !strings.HasPrefix(threadID, "cmc:") {
		return "", false
	}
	rest := strings.TrimPrefix(threadID, "cmc:")
	parts := strings.SplitN(rest, ":", 2)
	if len(parts) == 0 || strings.TrimSpace(parts[0]) == "" {
		return "", false
	}
	return strings.TrimSpace(parts[0]), true
}

func resolveConversationWorkspace(ctx context.Context, threadID, explicitOrgID string) (uuid.UUID, error) {
	var ctxWS uuid.UUID
	if ctx != nil {
		if wsID, err := auth.WorkspaceFromContext(ctx); err == nil && wsID != uuid.Nil {
			ctxWS = wsID
		}
	}

	var explicitWS uuid.UUID
	if tr := strings.TrimSpace(explicitOrgID); tr != "" {
		parsed, err := uuid.Parse(tr)
		if err != nil || parsed == uuid.Nil {
			return uuid.Nil, fmt.Errorf("invalid organizationId %q", explicitOrgID)
		}
		if ctxWS != uuid.Nil && parsed != ctxWS {
			return uuid.Nil, fmt.Errorf("forbidden: organizationId mismatch against workspace context")
		}
		explicitWS = parsed
	}

	targetWS := ctxWS
	if targetWS == uuid.Nil {
		targetWS = explicitWS
	}

	if prefixOrg, hasPrefix := parseThreadOrgPrefix(threadID); hasPrefix {
		prefixWS, err := uuid.Parse(prefixOrg)
		if err != nil || prefixWS == uuid.Nil {
			return uuid.Nil, fmt.Errorf("invalid workspace UUID in thread_id %q", threadID)
		}
		if targetWS != uuid.Nil && prefixWS != targetWS {
			return uuid.Nil, fmt.Errorf("forbidden: thread_id belongs to another workspace")
		}
		targetWS = prefixWS
	}

	if targetWS == uuid.Nil {
		return uuid.Nil, fmt.Errorf("workspace context required for conversation persistence")
	}
	return targetWS, nil
}

func (p *PostgresConversationStore) execWithTenantOnly(ctx context.Context, wsID uuid.UUID, fn func(ex PgxExecutor) error) error {
	if wsID == uuid.Nil {
		return fmt.Errorf("workspace UUID required for tenant-scoped query")
	}
	if p.client != nil {
		return p.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
			return fn(tx)
		})
	}
	if p.pool == nil {
		return fmt.Errorf("postgres pool executor is nil")
	}
	return fn(p.pool)
}

// AutoMigrate ensures the agent sessions table and indexes exist.
func (p *PostgresConversationStore) AutoMigrate(ctx context.Context) error {
	if p.pool == nil && p.client == nil {
		return fmt.Errorf("postgres pool executor is nil")
	}

	query := fmt.Sprintf(`
CREATE TABLE IF NOT EXISTS %s (
    thread_id VARCHAR(255) PRIMARY KEY,
    session_id VARCHAR(255) NOT NULL,
    tenant_id VARCHAR(255) NOT NULL,
    organization_id VARCHAR(255),
    team_id VARCHAR(255),
    repository_id VARCHAR(255),
    channel VARCHAR(255),
    status VARCHAR(50) NOT NULL DEFAULT 'active',
    messages JSONB NOT NULL DEFAULT '[]'::jsonb,
    correlation_id_history JSONB NOT NULL DEFAULT '[]'::jsonb,
    last_correlation_id VARCHAR(255),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    last_activity_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_%s_org_team ON %s(organization_id, team_id);
`, p.tableName, p.tableName, p.tableName)

	return p.execSystem(ctx, func(ex PgxExecutor) error {
		_, err := ex.Exec(ctx, query)
		return err
	})
}

// Load retrieves prior turns for a given thread, oldest first, strictly scoped to the
// authenticated workspace (or verified `cmc:<wsUUID>:` thread prefix).
func (p *PostgresConversationStore) Load(ctx context.Context, threadID string) ([]contracts.ConversationMessage, error) {
	if threadID == "" || (p.pool == nil && p.client == nil) {
		return []contracts.ConversationMessage{}, nil
	}
	wsID, err := resolveConversationWorkspace(ctx, threadID, "")
	if err != nil {
		slog.Warn("PostgresConversationStore.Load blocked cross-tenant/unscoped access",
			"thread_id", threadID,
			"error", err,
		)
		return nil, err
	}
	return p.LoadForWorkspace(ctx, wsID, threadID)
}

// LoadForWorkspace retrieves prior turns strictly within wsID, failing closed if the thread
// does not belong to wsID.
func (p *PostgresConversationStore) LoadForWorkspace(ctx context.Context, wsID uuid.UUID, threadID string) ([]contracts.ConversationMessage, error) {
	if threadID == "" || (p.pool == nil && p.client == nil) {
		return []contracts.ConversationMessage{}, nil
	}
	verifiedWS, err := resolveConversationWorkspace(ctx, threadID, wsID.String())
	if err != nil {
		return nil, err
	}

	query := fmt.Sprintf(`SELECT messages FROM %s WHERE thread_id = $1 AND organization_id = $2`, p.tableName)
	var rawJSON []byte
	err = p.execWithTenantOnly(ctx, verifiedWS, func(ex PgxExecutor) error {
		return ex.QueryRow(ctx, query, threadID, verifiedWS.String()).Scan(&rawJSON)
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return []contracts.ConversationMessage{}, nil
		}
		slog.Error("PostgresConversationStore.Load failed",
			"thread_id", threadID,
			"workspace_id", verifiedWS.String(),
			"error", err,
		)
		return nil, fmt.Errorf("load conversation thread %s: %w", threadID, err)
	}

	if len(rawJSON) == 0 {
		return []contracts.ConversationMessage{}, nil
	}

	var stored []PersistedTurn
	if err := json.Unmarshal(rawJSON, &stored); err != nil {
		slog.Error("PostgresConversationStore.Load JSON decode failed", "thread_id", threadID, "error", err)
		return nil, fmt.Errorf("decode conversation thread %s: %w", threadID, err)
	}

	messages := make([]contracts.ConversationMessage, len(stored))
	for i, turn := range stored {
		messages[i] = contracts.ConversationMessage{
			Role:    turn.Role,
			Content: turn.Content,
		}
	}
	return messages, nil
}

// Append persists new conversation turns alongside metadata with upsert semantics.
// Bounded to maxMessages sliding window and strictly tenant-scoped.
func (p *PostgresConversationStore) Append(
	ctx context.Context,
	threadID string,
	turns []contracts.ConversationMessage,
	meta *contracts.ConversationAppendMeta,
) error {
	if threadID == "" || len(turns) == 0 || (p.pool == nil && p.client == nil) {
		return nil
	}

	tenantID := p.tenantID
	var orgID, teamID, repoID, channel, correlationID string
	if meta != nil {
		if meta.TenantID != "" {
			tenantID = meta.TenantID
		}
		orgID = meta.OrganizationID
		teamID = meta.TeamID
		repoID = meta.RepositoryID
		channel = meta.Channel
		correlationID = meta.CorrelationID
	}

	verifiedWS, wsErr := resolveConversationWorkspace(ctx, threadID, orgID)
	if wsErr != nil {
		return wsErr
	}
	orgID = verifiedWS.String()

	now := time.Now()
	nowUnix := now.UnixMilli()

	// Load existing within the same verified workspace before sliding window
	existing, err := p.LoadForWorkspace(ctx, verifiedWS, threadID)
	if err != nil {
		return err
	}
	allTurns := append(existing, turns...)

	if len(allTurns) > p.maxMessages {
		allTurns = allTurns[len(allTurns)-p.maxMessages:]
	}

	persisted := make([]PersistedTurn, len(allTurns))
	for i, t := range allTurns {
		persisted[i] = PersistedTurn{
			Role:      t.Role,
			Content:   t.Content,
			Timestamp: nowUnix,
		}
	}

	messagesJSON, err := json.Marshal(persisted)
	if err != nil {
		slog.Warn("PostgresConversationStore.Append failed to marshal turns", "error", err)
		return nil
	}

	sessionID := uuid.New().String()

	query := fmt.Sprintf(`
INSERT INTO %s (
    thread_id,
    session_id,
    tenant_id,
    organization_id,
    team_id,
    repository_id,
    channel,
    status,
    messages,
    correlation_id_history,
    last_correlation_id,
    created_at,
    last_activity_at
) VALUES (
    $1, $2, $3, $4, $5, $6, $7, 'active', $8, jsonb_build_array($9::text), $9, $10, $10
)
ON CONFLICT (thread_id) DO UPDATE SET
    messages = EXCLUDED.messages,
    team_id = COALESCE(NULLIF(EXCLUDED.team_id, ''), %s.team_id),
    repository_id = COALESCE(NULLIF(EXCLUDED.repository_id, ''), %s.repository_id),
    channel = COALESCE(NULLIF(EXCLUDED.channel, ''), %s.channel),
    last_correlation_id = COALESCE(NULLIF(EXCLUDED.last_correlation_id, ''), %s.last_correlation_id),
    correlation_id_history = CASE 
        WHEN EXCLUDED.last_correlation_id IS NOT NULL AND EXCLUDED.last_correlation_id <> '' 
        THEN %s.correlation_id_history || jsonb_build_array(EXCLUDED.last_correlation_id)
        ELSE %s.correlation_id_history
    END,
    last_activity_at = EXCLUDED.last_activity_at
WHERE %s.organization_id = EXCLUDED.organization_id;
`, p.tableName, p.tableName, p.tableName, p.tableName, p.tableName, p.tableName, p.tableName, p.tableName)

	execErr := p.execWithTenantOnly(ctx, verifiedWS, func(ex PgxExecutor) error {
		_, err := ex.Exec(
			ctx,
			query,
			threadID,
			sessionID,
			tenantID,
			orgID,
			teamID,
			repoID,
			channel,
			messagesJSON,
			correlationID,
			now,
		)
		return err
	})

	if execErr != nil {
		slog.Warn("PostgresConversationStore.Append upsert failed",
			"thread_id", threadID,
			"workspace_id", orgID,
			"error", execErr,
		)
		return execErr
	}

	return nil
}
