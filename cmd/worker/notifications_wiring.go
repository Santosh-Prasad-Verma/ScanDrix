package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"github.com/scandrix/backend/internal/cache"
	"github.com/scandrix/backend/internal/config"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/notifications"
	"github.com/scandrix/backend/internal/notifications/application"
	"github.com/scandrix/backend/internal/notifications/infrastructure/adapters/email_providers"
	"github.com/scandrix/backend/internal/queue"
	"github.com/scandrix/backend/pkg/models"
)

type workerUserLookup struct {
	repo *database.Repository
}

func (u *workerUserLookup) FindUserByEmail(ctx context.Context, email string, orgID string) (*application.UserProfileRef, error) {
	if u.repo == nil || u.repo.Client() == nil {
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

func (u *workerUserLookup) FindUserByID(ctx context.Context, userID string) (*application.UserProfileRef, error) {
	if u.repo == nil || u.repo.Client() == nil {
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

func (u *workerUserLookup) FindUsersByRole(ctx context.Context, orgID string, role string) ([]*application.UserProfileRef, error) {
	if u.repo == nil || u.repo.Client() == nil {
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

func (u *workerUserLookup) FindAllOrgMembers(ctx context.Context, orgID string) ([]*application.UserProfileRef, error) {
	if u.repo == nil || u.repo.Client() == nil {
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

type workerOutboxPublisher struct {
	broker *queue.Broker
	repo   *database.Repository
}

func (p *workerOutboxPublisher) PublishOutbox(ctx context.Context, exchange, routingKey string, payload []byte) error {
	if p.broker != nil {
		if err := p.broker.PublishExchange(ctx, exchange, routingKey, payload); err == nil {
			return nil
		}
	}
	if p.repo == nil {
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

func buildWorkerEmailProvider(cfg *config.Config) email_providers.EmailProvider {
	resendKey := strings.TrimSpace(os.Getenv("RESEND_API_KEY"))
	if resendKey == "" && cfg != nil && strings.HasPrefix(strings.TrimSpace(cfg.SMTPPassword), "re_") {
		resendKey = strings.TrimSpace(cfg.SMTPPassword)
	}
	var primary email_providers.EmailProvider
	var fallback email_providers.EmailProvider
	if resendKey != "" {
		primary = email_providers.NewResendEmailProvider(resendKey)
	}
	if cfg != nil && strings.TrimSpace(cfg.SMTPHost) != "" && !strings.EqualFold(strings.TrimSpace(cfg.SMTPHost), "smtp.resend.com") {
		smtpProv := email_providers.NewSmtpEmailProvider(email_providers.SmtpConfig{
			Host:     cfg.SMTPHost,
			Port:     cfg.SMTPPort,
			Username: cfg.SMTPUsername,
			Password: cfg.SMTPPassword,
		})
		if primary == nil {
			primary = smtpProv
		} else {
			fallback = smtpProv
		}
	}
	if primary == nil && fallback == nil {
		return nil
	}
	return email_providers.NewDualRailEmailProvider(primary, fallback)
}

func buildWorkerNotificationEngine(repo *database.Repository, cacheClient *cache.Client, broker *queue.Broker, cfg *config.Config) *notifications.Engine {
	var pool *pgxpool.Pool
	if repo != nil && repo.Client() != nil {
		pool = repo.Client().Pool
	}
	var rdb *redis.Client
	if cacheClient != nil {
		rdb = cacheClient.Raw()
	}
	emailProvider := buildWorkerEmailProvider(cfg)
	if emailProvider == nil {
		slog.Warn("Notification engine initialized without external EmailProvider (no RESEND_API_KEY or SMTP_HOST configured)")
	}
	appBaseURL := "https://app.scandrix.dev"
	if cfg != nil && strings.TrimSpace(cfg.AppBaseURL) != "" {
		appBaseURL = cfg.AppBaseURL
	}
	return notifications.NewEngine(
		pool,
		rdb,
		emailProvider,
		&workerUserLookup{repo: repo},
		&workerOutboxPublisher{broker: broker, repo: repo},
		notifications.Config{
			WebURL: appBaseURL,
		},
	)
}
