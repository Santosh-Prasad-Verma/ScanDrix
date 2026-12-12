package controllers

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/queue/relay"
	"github.com/scandrix/backend/internal/sandbox/contracts"
	"github.com/scandrix/backend/internal/webhooks/ingestion"
	"github.com/scandrix/backend/pkg/models"
)

type repoMetaCacheEntry struct {
	workspaceID uuid.UUID
	repoID      uuid.UUID
	expiresAt   time.Time
}

type webhookRepository interface {
	GetIntegrationConnectionByInstallationID(ctx context.Context, installationID int64) (*models.IntegrationConnection, error)
	GetTrackedRepositoryByWorkspaceAndNamespace(ctx context.Context, wsID uuid.UUID, provider models.SCMProvider, namespacePath string) (*models.TrackedRepository, error)
	GetTrackedRepositoryByNamespace(ctx context.Context, provider models.SCMProvider, namespacePath string) (*models.TrackedRepository, error)
	GetWorkspaceIDByRepoNamespace(ctx context.Context, provider, namespacePath string) (uuid.UUID, error)
	TrackRepository(ctx context.Context, wsID uuid.UUID, provider models.SCMProvider, externalID, namespacePath, defaultBranch string) (*models.TrackedRepository, error)
	IngestWebhookEventTx(ctx context.Context, review *models.PullRequestReview, outbox *models.OutboxRecord) error
	InsertOutboxEvent(ctx context.Context, event *models.OutboxRecord) error
}

// WebhookEnqueueService encapsulates normalized event creation, deduplication,
// and transactional outbox persistence across all provider controllers.
type WebhookEnqueueService struct {
	repo          webhookRepository
	outbox        *relay.OutboxStore
	verifier      *ingestion.WebhookVerifier
	parser        *ingestion.WebhookParser
	resolver      ingestion.SecretResolver
	rdb           *redis.Client
	repoMetaCache sync.Map
}

// NewWebhookEnqueueService creates a new shared enqueue service for webhook controllers.
func NewWebhookEnqueueService(
	repo *database.Repository,
	outbox *relay.OutboxStore,
	resolver ingestion.SecretResolver,
) *WebhookEnqueueService {
	var r webhookRepository
	if repo != nil {
		r = repo
	}
	return &WebhookEnqueueService{
		repo:     r,
		outbox:   outbox,
		verifier: ingestion.NewWebhookVerifier(),
		parser:   ingestion.NewWebhookParser(),
		resolver: resolver,
	}
}

// SetRedisClient attaches a Redis connection client for publishing PR cancellation events.
func (s *WebhookEnqueueService) SetRedisClient(rdb *redis.Client) {
	s.rdb = rdb
}

// RedisClient returns the configured Redis client if available.
func (s *WebhookEnqueueService) RedisClient() *redis.Client {
	return s.rdb
}

// Verifier returns the cryptographic verifier.
func (s *WebhookEnqueueService) Verifier() *ingestion.WebhookVerifier {
	return s.verifier
}

// Resolver returns the secret resolver.
func (s *WebhookEnqueueService) Resolver() ingestion.SecretResolver {
	return s.resolver
}

// ReadPayload safely reads the HTTP request body with a 10MB limit.
func ReadPayload(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	r.Body = http.MaxBytesReader(w, r.Body, 10*1024*1024)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	return body, nil
}

// EnqueueOptions carries optional metadata for enqueuing an event.
type EnqueueOptions struct {
	DeliveryID string
	SkipActionFilter bool
}

// EnqueueEvent processes, normalizes, and writes an inbound webhook event to the transactional outbox.
func (s *WebhookEnqueueService) EnqueueEvent(
	ctx context.Context,
	provider models.SCMProvider,
	eventType string,
	body []byte,
	opts ...EnqueueOptions,
) (*ingestion.NormalizedWebhookEvent, error) {
	event, err := s.parser.Parse(provider, eventType, body)
	if err != nil {
		return nil, fmt.Errorf("failed to parse %s webhook: %w", provider, err)
	}
	if event.Action == ingestion.ActionIgnored {
		return event, nil
	}
	if event.Action == ingestion.ActionCommentCreated {
		event.Manual = true
	}

	var opt EnqueueOptions
	if len(opts) > 0 {
		opt = opts[0]
	}

	// Delivery / Dedup ID
	if opt.DeliveryID != "" {
		if parsedUUID, err := uuid.Parse(opt.DeliveryID); err == nil {
			event.ID = parsedUUID
		} else {
			event.ID = uuid.NewSHA1(uuid.NameSpaceOID, []byte(string(provider)+":"+opt.DeliveryID))
		}
	} else if event.ID == uuid.Nil {
		event.ID = uuid.New()
	}

	event.TaskID = event.ID
	event.EventID = event.ID

	// Resolve workspace from GitHub App installation_id FIRST when present so a
	// repository previously tracked in another workspace cannot hijack webhooks
	// away from the newly installed workspace.
	if s.repo != nil && event.WorkspaceID == uuid.Nil && event.InstallationID > 0 && provider == models.ProviderGitHub {
		instKey := fmt.Sprintf("inst:%s:%d", provider, event.InstallationID)
		now := time.Now()
		var instCached bool
		if val, ok := s.repoMetaCache.Load(instKey); ok {
			if entry, ok := val.(repoMetaCacheEntry); ok && now.Before(entry.expiresAt) && entry.workspaceID != uuid.Nil {
				event.WorkspaceID = entry.workspaceID
				instCached = true
			}
		}
		if !instCached {
			instCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			if conn, err := s.repo.GetIntegrationConnectionByInstallationID(instCtx, event.InstallationID); err == nil && conn != nil && conn.WorkspaceID != uuid.Nil {
				event.WorkspaceID = conn.WorkspaceID
				s.repoMetaCache.Store(instKey, repoMetaCacheEntry{
					workspaceID: conn.WorkspaceID,
					repoID:      uuid.Nil,
					expiresAt:   now.Add(60 * time.Second),
				})
			}
			cancel()
		}
	}

	// Resolve workspace ID (if still unset) and tracked repository ID scoped cleanly.
	var repoID uuid.UUID
	if s.repo != nil && event.RepoNamespace != "" {
		cacheScope := "global"
		if event.WorkspaceID != uuid.Nil {
			cacheScope = event.WorkspaceID.String()
		}
		cacheKey := string(provider) + ":" + cacheScope + ":" + event.RepoNamespace
		now := time.Now()
		var found bool
		if val, ok := s.repoMetaCache.Load(cacheKey); ok {
			if entry, ok := val.(repoMetaCacheEntry); ok && now.Before(entry.expiresAt) {
				if event.WorkspaceID == uuid.Nil {
					event.WorkspaceID = entry.workspaceID
				}
				repoID = entry.repoID
				found = true
			}
		}

		if !found {
			metaCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			if event.WorkspaceID != uuid.Nil {
				if tr, err := s.repo.GetTrackedRepositoryByWorkspaceAndNamespace(metaCtx, event.WorkspaceID, provider, event.RepoNamespace); err == nil && tr != nil {
					repoID = tr.ID
					s.repoMetaCache.Store(cacheKey, repoMetaCacheEntry{
						workspaceID: event.WorkspaceID,
						repoID:      repoID,
						expiresAt:   now.Add(60 * time.Second),
					})
				}
			} else if tr, err := s.repo.GetTrackedRepositoryByNamespace(metaCtx, provider, event.RepoNamespace); err == nil && tr != nil {
				event.WorkspaceID = tr.WorkspaceID
				repoID = tr.ID
				s.repoMetaCache.Store(cacheKey, repoMetaCacheEntry{
					workspaceID: event.WorkspaceID,
					repoID:      repoID,
					expiresAt:   now.Add(60 * time.Second),
				})
			} else if wsID, err := s.repo.GetWorkspaceIDByRepoNamespace(metaCtx, string(provider), event.RepoNamespace); err == nil && wsID != uuid.Nil {
				event.WorkspaceID = wsID
				s.repoMetaCache.Store(cacheKey, repoMetaCacheEntry{
					workspaceID: wsID,
					repoID:      uuid.Nil,
					expiresAt:   now.Add(60 * time.Second),
				})
			} else {
				s.repoMetaCache.Store(cacheKey, repoMetaCacheEntry{
					workspaceID: uuid.Nil,
					repoID:      uuid.Nil,
					expiresAt:   now.Add(15 * time.Second),
				})
			}
			cancel()
		}
	}

	isReviewTrigger := event.Action == ingestion.ActionOpened ||
		event.Action == ingestion.ActionSynchronize ||
		event.Action == ingestion.ActionReopened ||
		event.Action == ingestion.ActionCommentCreated
	if s.repo != nil && repoID == uuid.Nil && event.WorkspaceID != uuid.Nil && event.RepoNamespace != "" && isReviewTrigger {
		trackCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		if tracked, err := s.repo.TrackRepository(trackCtx, event.WorkspaceID, provider, event.RepoNamespace, event.RepoNamespace, "main"); err == nil && tracked != nil {
			repoID = tracked.ID
			s.repoMetaCache.Store(string(provider)+":"+event.WorkspaceID.String()+":"+event.RepoNamespace, repoMetaCacheEntry{
				workspaceID: event.WorkspaceID,
				repoID:      repoID,
				expiresAt:   time.Now().Add(60 * time.Second),
			})
		}
		cancel()
	}

	// Write to Transactional Outbox
	eventBytes, _ := json.Marshal(event)
	if s.repo != nil {
		eventTypePrefix := "scm.pull_request."
		if strings.HasPrefix(string(event.Action), "INSTALLATION_") || strings.HasPrefix(string(event.Action), "REPOS_") {
			eventTypePrefix = "scm.lifecycle."
		}
		actionSuffix := strings.ToLower(string(event.Action))
		if event.Action == ingestion.ActionCommentCreated {
			actionSuffix = "comment_trigger"
		}
		outboxEvent := &models.OutboxRecord{
			ID:          event.ID,
			WorkspaceID: event.WorkspaceID,
			EventType:   eventTypePrefix + actionSuffix,
			Payload:     eventBytes,
			Status:      models.OutboxPending,
			CreatedAt:   time.Now().UTC(),
		}

		var initialReview *models.PullRequestReview
		// Only create initialReview if repository is tracked in tracked_repositories and workspace is resolved
		// to satisfy foreign key constraints:
		// pull_request_reviews.workspace_id REFERENCES workspaces(id) ON DELETE CASCADE
		// pull_request_reviews.repository_id REFERENCES tracked_repositories(id) ON DELETE CASCADE
		if event.PullRequestNumber > 0 && repoID != uuid.Nil && event.WorkspaceID != uuid.Nil && isReviewTrigger {
			prTitle := strings.TrimSpace(event.Title)
			if prTitle == "" {
				prTitle = fmt.Sprintf("PR #%d: %s", event.PullRequestNumber, event.RepoNamespace)
			}
			initialReview = &models.PullRequestReview{
				ID:             event.ID,
				WorkspaceID:    event.WorkspaceID,
				RepositoryID:   repoID,
				PullNumber:     event.PullRequestNumber,
				Title:          prTitle,
				HeadSHA:        event.HeadSHA,
				BaseSHA:        event.BaseSHA,
				AuthorUsername: event.Sender,
				State:          models.ReviewStateQueued,
				FindingsCount:  0,
				CreatedAt:      time.Now().UTC(),
			}
		}

		if err := s.repo.IngestWebhookEventTx(ctx, initialReview, outboxEvent); err != nil {
			slog.Error("Failed inserting transactional webhook outbox event", "event_id", event.ID, "error", err)
			return nil, err
		}

		if event.PullRequestNumber > 0 && repoID != uuid.Nil && event.WorkspaceID != uuid.Nil &&
			(isReviewTrigger || event.Action == ingestion.ActionClosed) {
			if prWriter, ok := s.repo.(interface {
				UpsertPlatformPullRequestAndEvent(ctx context.Context, in database.PlatformPRTelemetryInput) error
			}); ok {
				prStatus := "OPEN"
				reviewStatus := ""
				if event.Action == ingestion.ActionClosed {
					if event.Merged {
						prStatus = "MERGED"
						reviewStatus = "MERGED"
					} else {
						prStatus = "CLOSED"
						reviewStatus = "CLOSED"
					}
				}
				_ = prWriter.UpsertPlatformPullRequestAndEvent(ctx, database.PlatformPRTelemetryInput{
					WorkspaceID:    event.WorkspaceID,
					RepositoryID:   repoID,
					RepoNamespace:  event.RepoNamespace,
					PRNumber:       event.PullRequestNumber,
					Title:          event.Title,
					Provider:       string(provider),
					Status:         prStatus,
					Merged:         event.Merged,
					IsDraft:        event.IsDraft,
					URL:            event.PRURL,
					BaseBranchRef:  event.BaseBranch,
					HeadBranchRef:  event.HeadBranch,
					AuthorUsername: event.Sender,
					Additions:      event.Additions,
					Deletions:      event.Deletions,
					ChangedFiles:   event.ChangedFiles,
					ReviewStatus:   reviewStatus,
					OpenedAt:       event.OpenedAt,
					ClosedAt:       event.ClosedAt,
					MergedAt:       event.MergedAt,
				})
			}
		}

		// Emit sandbox.invalidate event if PR closed or force-pushed/synchronized
		if event.PullRequestNumber > 0 && (event.Action == ingestion.ActionClosed || event.Action == ingestion.ActionSynchronize) {
			reason := contracts.ReasonPRClosed
			if event.Action == ingestion.ActionSynchronize {
				reason = contracts.ReasonForcePushed
			}
			orgID := event.WorkspaceID.String()
			if event.WorkspaceID != uuid.Nil {
				if prKey, err := contracts.BuildPrKey(orgID, event.RepoNamespace, event.PullRequestNumber); err == nil {
					invalPayload, _ := json.Marshal(contracts.SandboxInvalidatePayload{
						PrKey:  prKey,
						Reason: reason,
					})
					_ = s.repo.InsertOutboxEvent(ctx, &models.OutboxRecord{
						ID:          uuid.New(),
						WorkspaceID: event.WorkspaceID,
						EventType:   contracts.RoutingKeySandboxInvalidate,
						Payload:     invalPayload,
						Status:      models.OutboxPending,
					})
					slog.Info("Emitted sandbox invalidation event", "pr_key", prKey, "reason", reason)
				}
			}
		}
	} else if s.outbox != nil {

		_ = s.outbox.Insert(ctx, relay.OutboxMessage{
			ID:          event.ID,
			WorkspaceID: event.WorkspaceID,
			Topic:       "scandrix.webhooks.received",
			Payload:     eventBytes,
			CreatedAt:   time.Now().UTC(),
		})
	}

	return event, nil
}

// EnqueueRawEvent implements ingestion.EventEnqueuer for asynchronous consumers such as SQS FIFO.
func (s *WebhookEnqueueService) EnqueueRawEvent(ctx context.Context, provider models.SCMProvider, eventType string, body []byte, deliveryID string) error {
	_, err := s.EnqueueEvent(ctx, provider, eventType, body, EnqueueOptions{
		DeliveryID: deliveryID,
	})
	return err
}
