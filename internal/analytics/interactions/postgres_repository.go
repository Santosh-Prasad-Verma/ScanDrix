package interactions

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/database"
)

type interactionTxExecutor interface {
	ExecWithTenant(ctx context.Context, tenantID uuid.UUID, fn func(pgx.Tx) error) error
}

// PostgresInteractionRepository persists AI/UI interaction telemetry under PostgreSQL RLS.
type PostgresInteractionRepository struct {
	exec interactionTxExecutor
}

// NewPostgresInteractionRepository constructs a PostgreSQL-backed interaction repository.
func NewPostgresInteractionRepository(client *database.Client) *PostgresInteractionRepository {
	if client == nil || client.Pool == nil {
		return &PostgresInteractionRepository{}
	}
	return &PostgresInteractionRepository{exec: client}
}

// NewPostgresInteractionRepositoryWithExecutor constructs a PostgresInteractionRepository with a custom transaction runner (for tests).
func NewPostgresInteractionRepositoryWithExecutor(exec interactionTxExecutor) *PostgresInteractionRepository {
	return &PostgresInteractionRepository{exec: exec}
}

// Save stores a workspace-scoped interaction execution row using RLS tenant isolation.
func (r *PostgresInteractionRepository) Save(ctx context.Context, item InteractionExecution) error {
	if r == nil || r.exec == nil {
		return ErrInteractionRepositoryRequired
	}
	wsID, err := uuid.Parse(strings.TrimSpace(item.OrganizationID))
	if err != nil || wsID == uuid.Nil {
		return fmt.Errorf("interactions: valid organization UUID is required, got %q", item.OrganizationID)
	}
	id := uuid.New()
	if parsed, err := uuid.Parse(strings.TrimSpace(item.UUID)); err == nil && parsed != uuid.Nil {
		id = parsed
	}
	when := item.InteractionDate
	if when.IsZero() {
		when = time.Now().UTC()
	}

	return r.exec.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		_, execErr := tx.Exec(ctx, `
			INSERT INTO interaction_executions (
				id, workspace_id, team_id, platform_user_id, interaction_type,
				interaction_command, button_label, interaction_date
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		`,
			id, wsID, item.TeamID, item.PlatformUserID, item.InteractionType,
			item.InteractionCommand, item.ButtonLabel, when,
		)
		return execErr
	})
}

// FindByOrg queries workspace-scoped interaction executions within [start, end].
func (r *PostgresInteractionRepository) FindByOrg(ctx context.Context, orgID string, start, end time.Time) ([]InteractionExecution, error) {
	if r == nil || r.exec == nil {
		return nil, ErrInteractionRepositoryRequired
	}
	wsID, err := uuid.Parse(strings.TrimSpace(orgID))
	if err != nil || wsID == uuid.Nil {
		return nil, fmt.Errorf("interactions: valid organization UUID is required, got %q", orgID)
	}

	out := make([]InteractionExecution, 0)
	err = r.exec.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		var rows pgx.Rows
		var qErr error
		switch {
		case !start.IsZero() && !end.IsZero():
			rows, qErr = tx.Query(ctx, `
				SELECT id::text, workspace_id::text, team_id, platform_user_id,
				       interaction_type, interaction_command, button_label, interaction_date
				FROM interaction_executions
				WHERE workspace_id = $1 AND interaction_date >= $2 AND interaction_date <= $3
				ORDER BY interaction_date DESC
			`, wsID, start, end)
		case !start.IsZero():
			rows, qErr = tx.Query(ctx, `
				SELECT id::text, workspace_id::text, team_id, platform_user_id,
				       interaction_type, interaction_command, button_label, interaction_date
				FROM interaction_executions
				WHERE workspace_id = $1 AND interaction_date >= $2
				ORDER BY interaction_date DESC
			`, wsID, start)
		case !end.IsZero():
			rows, qErr = tx.Query(ctx, `
				SELECT id::text, workspace_id::text, team_id, platform_user_id,
				       interaction_type, interaction_command, button_label, interaction_date
				FROM interaction_executions
				WHERE workspace_id = $1 AND interaction_date <= $2
				ORDER BY interaction_date DESC
			`, wsID, end)
		default:
			rows, qErr = tx.Query(ctx, `
				SELECT id::text, workspace_id::text, team_id, platform_user_id,
				       interaction_type, interaction_command, button_label, interaction_date
				FROM interaction_executions
				WHERE workspace_id = $1
				ORDER BY interaction_date DESC
			`, wsID)
		}
		if qErr != nil {
			return qErr
		}
		defer rows.Close()

		for rows.Next() {
			var it InteractionExecution
			if scanErr := rows.Scan(
				&it.UUID, &it.OrganizationID, &it.TeamID, &it.PlatformUserID,
				&it.InteractionType, &it.InteractionCommand, &it.ButtonLabel, &it.InteractionDate,
			); scanErr != nil {
				return scanErr
			}
			out = append(out, it)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
