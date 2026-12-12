package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/scandrix/backend/internal/cache"
	"github.com/scandrix/backend/internal/config"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/notifications"
	"github.com/scandrix/backend/internal/notifications/application"
	"github.com/scandrix/backend/internal/notifications/infrastructure/adapters/email_providers"
	"github.com/scandrix/backend/internal/queue"
	"github.com/scandrix/backend/internal/queue/failover"
	"github.com/scandrix/backend/pkg/models"
)

type workerOutboxPublisher struct {
	broker *queue.Broker
	router *failover.Router
	repo   *database.Repository
}

func (p *workerOutboxPublisher) PublishOutbox(ctx context.Context, exchange, routingKey string, payload []byte) error {
	var msg application.NotificationMessage
	var wsID uuid.UUID
	var wsIDStr string
	if json.Unmarshal(payload, &msg) == nil && msg.OrganizationID != "" {
		wsIDStr = msg.OrganizationID
		wsID, _ = uuid.Parse(msg.OrganizationID)
	}
	var pubErr error
	if p.router != nil {
		if _, err := p.router.PublishExchange(ctx, exchange, routingKey, payload, wsIDStr); err == nil {
			return nil
		} else {
			pubErr = err
		}
	} else if p.broker != nil {
		if err := p.broker.PublishExchange(ctx, exchange, routingKey, payload); err == nil {
			return nil
		} else {
			pubErr = err
		}
	}
	if p.repo == nil {
		if pubErr != nil {
			return fmt.Errorf("notification queue publish failed and outbox repo is nil: %w", pubErr)
		}
		return errors.New("notification outbox repository is nil")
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
	provider, _ := notifications.BuildTransactionalAuthEmailProvider(cfg)
	return provider
}

func buildWorkerNotificationEngine(repo *database.Repository, cacheClient *cache.Client, broker *queue.Broker, router *failover.Router, cfg *config.Config) *notifications.Engine {
	var dbClient *database.Client
	if repo != nil {
		dbClient = repo.Client()
	}
	var rdb *redis.Client
	if cacheClient != nil {
		rdb = cacheClient.Raw()
	}
	var wsReader application.WorkspaceChannelReader
	if repo != nil {
		wsReader = repo
	}
	return notifications.BuildConfiguredEngineWithClient(
		cfg,
		dbClient,
		rdb,
		notifications.NewRepoUserLookup(repo),
		&workerOutboxPublisher{broker: broker, router: router, repo: repo},
		wsReader,
	)
}
