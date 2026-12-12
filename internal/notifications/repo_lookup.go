package notifications

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/notifications/application"
	"github.com/scandrix/backend/pkg/models"
)

// RepoUserLookup implements application.UserLookupService backed by PostgreSQL account_profiles.
type RepoUserLookup struct {
	repo *database.Repository
}

// NewRepoUserLookup constructs a tenant-safe user lookup adapter for the notification engine.
func NewRepoUserLookup(repo *database.Repository) *RepoUserLookup {
	return &RepoUserLookup{repo: repo}
}

func (u *RepoUserLookup) FindUserByEmail(ctx context.Context, email string, orgID string) (*application.UserProfileRef, error) {
	if u == nil || u.repo == nil || u.repo.Client() == nil {
		return nil, nil
	}
	wsID, err := uuid.Parse(strings.TrimSpace(orgID))
	if err != nil || wsID == uuid.Nil {
		return nil, nil
	}
	var ref application.UserProfileRef
	qErr := u.repo.Client().ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT id::text, email, LOWER(role)
			FROM account_profiles
			WHERE workspace_id = $1 AND LOWER(email) = LOWER($2)
			LIMIT 1
		`, wsID, strings.TrimSpace(email)).Scan(&ref.UserID, &ref.Email, &ref.Role)
	})
	if qErr != nil {
		if errors.Is(qErr, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, qErr
	}
	return &ref, nil
}

func (u *RepoUserLookup) FindUserByID(ctx context.Context, userID string) (*application.UserProfileRef, error) {
	if u == nil || u.repo == nil || u.repo.Client() == nil {
		return nil, nil
	}
	uid, err := uuid.Parse(strings.TrimSpace(userID))
	if err != nil || uid == uuid.Nil {
		return nil, nil
	}
	var ref application.UserProfileRef
	qErr := u.repo.Client().ExecAsSystem(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT id::text, email, LOWER(role)
			FROM account_profiles
			WHERE id = $1
			LIMIT 1
		`, uid).Scan(&ref.UserID, &ref.Email, &ref.Role)
	})
	if qErr != nil {
		if errors.Is(qErr, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, qErr
	}
	return &ref, nil
}

func (u *RepoUserLookup) FindUsersByRole(ctx context.Context, orgID string, role string) ([]*application.UserProfileRef, error) {
	if u == nil || u.repo == nil || u.repo.Client() == nil {
		return nil, nil
	}
	wsID, err := uuid.Parse(strings.TrimSpace(orgID))
	if err != nil || wsID == uuid.Nil {
		return nil, nil
	}
	var refs []*application.UserProfileRef
	qErr := u.repo.Client().ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id::text, email, LOWER(role)
			FROM account_profiles
			WHERE workspace_id = $1 AND LOWER(role) = LOWER($2)
			ORDER BY created_at ASC
		`, wsID, strings.TrimSpace(role))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var r application.UserProfileRef
			if scanErr := rows.Scan(&r.UserID, &r.Email, &r.Role); scanErr != nil {
				return scanErr
			}
			refs = append(refs, &r)
		}
		return rows.Err()
	})
	if qErr != nil {
		return nil, qErr
	}
	return refs, nil
}

func (u *RepoUserLookup) FindAllOrgMembers(ctx context.Context, orgID string) ([]*application.UserProfileRef, error) {
	if u == nil || u.repo == nil || u.repo.Client() == nil {
		return nil, nil
	}
	wsID, err := uuid.Parse(strings.TrimSpace(orgID))
	if err != nil || wsID == uuid.Nil {
		return nil, nil
	}
	var refs []*application.UserProfileRef
	qErr := u.repo.Client().ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id::text, email, LOWER(role)
			FROM account_profiles
			WHERE workspace_id = $1
			ORDER BY created_at ASC
		`, wsID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var r application.UserProfileRef
			if scanErr := rows.Scan(&r.UserID, &r.Email, &r.Role); scanErr != nil {
				return scanErr
			}
			refs = append(refs, &r)
		}
		return rows.Err()
	})
	if qErr != nil {
		return nil, qErr
	}
	return refs, nil
}

// RepoOutboxPublisher persists notification messages to the PostgreSQL outbox when no live broker is passed.
type RepoOutboxPublisher struct {
	repo *database.Repository
}

// NewRepoOutboxPublisher creates an outbox-backed publisher for API/server processes.
func NewRepoOutboxPublisher(repo *database.Repository) *RepoOutboxPublisher {
	return &RepoOutboxPublisher{repo: repo}
}

func (p *RepoOutboxPublisher) PublishOutbox(ctx context.Context, _ string, routingKey string, payload []byte) error {
	if p == nil || p.repo == nil {
		return nil
	}
	var msg application.NotificationMessage
	var wsID uuid.UUID
	if json.Unmarshal(payload, &msg) == nil && msg.OrganizationID != "" {
		wsID, _ = uuid.Parse(msg.OrganizationID)
	}
	return p.repo.InsertOutboxEvent(ctx, &models.OutboxRecord{
		ID:          uuid.New(),
		WorkspaceID: wsID,
		EventType:   routingKey,
		Payload:     payload,
		Status:      models.OutboxPending,
	})
}
