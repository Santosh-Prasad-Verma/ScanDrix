package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/google/uuid"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/scandrix/backend/internal/billing/razorpay"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/enterprise/retention"
	"github.com/scandrix/backend/internal/llm"
	"github.com/scandrix/backend/internal/platform"
	platformgithub "github.com/scandrix/backend/internal/platform/github"
	"github.com/scandrix/backend/internal/queue"
	"github.com/scandrix/backend/internal/queue/consumer"
	"github.com/scandrix/backend/internal/queue/failover"
	"github.com/scandrix/backend/internal/review"
	"github.com/scandrix/backend/internal/sandbox/contracts"
	"github.com/scandrix/backend/internal/webhooks/ingestion"
	"github.com/scandrix/backend/pkg/models"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
)

// ═══════════════════════════════════════════════════════════════
// 8. RABBITMQ CONSUMER LOOP (Worker pool dispatch & error handling)
// ═══════════════════════════════════════════════════════════════
func runConsumer(ctx context.Context, broker *queue.Broker, router *failover.Router, pool *consumer.WorkerPool, rConsumer *consumer.ReviewConsumer) {
	runQueueConsumer(ctx, queue.ReviewTaskQueue, broker, router, pool, rConsumer)
}

func runQueueConsumer(ctx context.Context, queueName string, broker *queue.Broker, router *failover.Router, pool *consumer.WorkerPool, rConsumer *consumer.ReviewConsumer) {
	if broker == nil || pool == nil || rConsumer == nil {
		return
	}
	backoff := time.Second
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}

		deliveries, err := broker.Consume(queueName, 16)
		if err != nil {
			slog.Error("Failed to start queue consumer, retrying...", "queue", queueName, "error", err, "retry_in", backoff)
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
				if backoff < 30*time.Second {
					backoff *= 2
				}
				continue
			}
		}
		backoff = time.Second // Reset backoff on successful channel establishment

		slog.Info("RabbitMQ review task consumer active with worker pool")
		channelClosed := false
		for !channelClosed {
			select {
			case <-ctx.Done():
				return
			case msg, ok := <-deliveries:
				if !ok {
					slog.Warn("Consumer delivery channel closed, reconnecting consumer...")
					channelClosed = true
					time.Sleep(1 * time.Second)
					break
				}

				var task consumer.ReviewTaskPayload
				if err := json.Unmarshal(msg.Body, &task); err != nil {
					slog.Error("Malformed task payload, routing to dead letter", "error", err)
					_ = msg.Nack(false, false)
					continue
				}

				// Ensure TaskID and EventID are never nil if any identifier was present
				if task.TaskID == uuid.Nil {
					if task.EventID != uuid.Nil {
						task.TaskID = task.EventID
					} else if task.ID != uuid.Nil {
						task.TaskID = task.ID
					}
				}
				if task.EventID == uuid.Nil {
					task.EventID = task.TaskID
				}

				delivery := msg
				accepted := pool.SubmitJob(consumer.WorkerJob{
					Task: task,
					OnComplete: func(res consumer.TaskExecutionResult) {
						completeAMQPReviewDelivery(ctx, router, broker, delivery, task, res)
					},
				})
				if !accepted {
					slog.Warn("Worker pool shutting down, requeuing delivery", "task_id", task.TaskID)
					_ = delivery.Nack(false, true)
				}
			}
		}
	}
}

type outboxVisibilityExtender interface {
	ExtendOutboxVisibility(ctx context.Context, ids []uuid.UUID, leaseDuration time.Duration) error
}

func runWithOutboxVisibilityHeartbeat(
	ctx context.Context,
	extender outboxVisibilityExtender,
	eventID uuid.UUID,
	leaseDuration time.Duration,
	interval time.Duration,
	fn func() error,
) error {
	if fn == nil {
		return nil
	}
	if extender == nil || eventID == uuid.Nil || interval <= 0 {
		return fn()
	}
	hbCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-hbCtx.Done():
				return
			case <-ticker.C:
				if err := extender.ExtendOutboxVisibility(hbCtx, []uuid.UUID{eventID}, leaseDuration); err != nil && !errors.Is(err, context.Canceled) {
					slog.Warn("Outbox in-process visibility heartbeat failed", "event_id", eventID, "error", err)
				}
			}
		}
	}()
	err := fn()
	cancel()
	<-done
	return err
}

func completeAMQPReviewDelivery(
	ctx context.Context,
	router *failover.Router,
	broker *queue.Broker,
	delivery amqp.Delivery,
	task consumer.ReviewTaskPayload,
	res consumer.TaskExecutionResult,
) {
	switch res.Status {
	case consumer.TaskStatusSuccess, consumer.TaskStatusDuplicate:
		_ = delivery.Ack(false)
	case consumer.TaskStatusSkipped:
		slog.Info("Task intentionally skipped by gate or policy; acknowledging delivery", "task_id", task.TaskID, "reason", res.ErrorMsg)
		_ = delivery.Ack(false)
	case consumer.TaskStatusDeadLetter:
		slog.Error("Task exceeded max retries, moved to DLQ", "task_id", task.TaskID, "attempts", res.AttemptCount, "error", res.ErrorMsg)
		publishReviewDLQ(ctx, router, broker, task, res)
		_ = delivery.Ack(false)
	case consumer.TaskStatusRetry:
		slog.Warn("Task execution temporary error, republishing with retry state", "task_id", task.TaskID, "attempt", res.AttemptCount, "error", res.ErrorMsg)
		if publishReviewRetry(ctx, router, broker, task, res) {
			_ = delivery.Ack(false)
		} else {
			_ = delivery.Nack(false, true)
		}
	default:
		slog.Warn("Unexpected task completion status; acknowledging delivery to prevent prefetch leak", "task_id", task.TaskID, "status", res.Status, "reason", res.ErrorMsg)
		_ = delivery.Ack(false)
	}
}

// ═══════════════════════════════════════════════════════════════
// 9. BILLING OUTBOX CONSUMER LOOP (Asynchronous payment webhooks)
// ═══════════════════════════════════════════════════════════════
func runBillingConsumer(ctx context.Context, broker *queue.Broker, repo *database.Repository, billingSvc *razorpay.BillingService, budgetLimiter *llm.TokenBudgetLimiter) {
	if billingSvc == nil && repo == nil {
		return
	}
	backoff := time.Second
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}

		deliveries, err := broker.Consume(queue.BillingEventQueue, 8)
		if err != nil {
			slog.Error("Failed to start billing queue consumer, retrying...", "error", err, "retry_in", backoff)
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
				if backoff < 30*time.Second {
					backoff *= 2
				}
				continue
			}
		}
		backoff = time.Second

		slog.Info("RabbitMQ billing event consumer active")
		channelClosed := false
		for !channelClosed {
			select {
			case <-ctx.Done():
				return
			case msg, ok := <-deliveries:
				if !ok {
					slog.Warn("Billing consumer delivery channel closed, reconnecting consumer...")
					channelClosed = true
					time.Sleep(1 * time.Second)
					break
				}

				processCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
				err := handleWorkerBillingMessage(processCtx, repo, billingSvc, budgetLimiter, "", msg.Body)
				cancel()

				if err != nil {
					slog.Error("Failed to process billing event from queue", "error", err)
					_ = msg.Nack(false, false)
				} else {
					_ = msg.Ack(false)
				}
			}
		}
	}
}

// ═══════════════════════════════════════════════════════════════
// 10. SANDBOX INVALIDATION CONSUMER LOOP (Distributed multi-pod invalidation)
// ═══════════════════════════════════════════════════════════════
func runSandboxInvalidateConsumer(ctx context.Context, broker *queue.Broker, leaseMgr contracts.ISandboxLeaseManager) {
	if leaseMgr == nil || broker == nil {
		return
	}
	invConsumer := consumer.NewSandboxInvalidateConsumer(leaseMgr)
	backoff := time.Second
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}

		deliveries, err := broker.Consume(queue.SandboxInvalidateQueue, 4)
		if err != nil {
			slog.Error("Failed to start sandbox invalidate queue consumer, retrying...", "error", err, "retry_in", backoff)
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
				if backoff < 30*time.Second {
					backoff *= 2
				}
				continue
			}
		}
		backoff = time.Second

		slog.Info("RabbitMQ sandbox invalidate consumer active")
		channelClosed := false
		for !channelClosed {
			select {
			case <-ctx.Done():
				return
			case msg, ok := <-deliveries:
				if !ok {
					slog.Warn("Sandbox invalidate consumer delivery channel closed, reconnecting consumer...")
					channelClosed = true
					time.Sleep(1 * time.Second)
					break
				}

				processCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
				err := invConsumer.ProcessMessage(processCtx, msg.Body)
				cancel()

				if err != nil {
					slog.Error("Failed to process sandbox invalidation event", "error", err)
					_ = msg.Nack(false, false)
				} else {
					_ = msg.Ack(false)
				}
			}
		}
	}
}

type workerGitHubTokenProvider struct {
	rotator       *platformgithub.AppTokenRotator
	fallbackToken string
}

func (p *workerGitHubTokenProvider) GetInstallationToken(ctx context.Context, installationID int64) (string, error) {
	if installationID > 0 && p.rotator != nil {
		return p.rotator.GetInstallationToken(ctx, installationID)
	}
	if p.fallbackToken != "" {
		return p.fallbackToken, nil
	}
	return "", fmt.Errorf("github installation_id %d unavailable and no fallback token configured", installationID)
}

// ═══════════════════════════════════════════════════════════════
// 11. SCM LIFECYCLE CONSUMER LOOP (GitHub App installation events)
// ═══════════════════════════════════════════════════════════════
func runLifecycleConsumer(ctx context.Context, broker *queue.Broker, repo *database.Repository, rotator *platformgithub.AppTokenRotator) {
	if repo == nil || broker == nil {
		return
	}
	backoff := time.Second
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}

		deliveries, err := broker.Consume(queue.LifecycleEventQueue, 4)
		if err != nil {
			slog.Error("Failed to start lifecycle queue consumer, retrying...", "error", err, "retry_in", backoff)
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
				if backoff < 30*time.Second {
					backoff *= 2
				}
				continue
			}
		}
		backoff = time.Second

		slog.Info("RabbitMQ SCM lifecycle consumer active")
		channelClosed := false
		for !channelClosed {
			select {
			case <-ctx.Done():
				return
			case msg, ok := <-deliveries:
				if !ok {
					slog.Warn("Lifecycle consumer delivery channel closed, reconnecting consumer...")
					channelClosed = true
					time.Sleep(1 * time.Second)
					break
				}

				processCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
				err := handleLifecycleEvent(processCtx, repo, rotator, msg.Body)
				cancel()

				if err != nil {
					slog.Error("Failed processing SCM lifecycle event", "error", err)
					_ = msg.Nack(false, false)
				} else {
					_ = msg.Ack(false)
				}
			}
		}
	}
}

type lifecycleCleanupDeps struct {
	artifactStore retention.RetentionArtifactDeleter
	leaseMgr      contracts.ISandboxLeaseManager
}

var workerLifecycleCleanup atomic.Pointer[lifecycleCleanupDeps]

func setWorkerLifecycleCleanupDeps(store retention.RetentionArtifactDeleter, leaseMgr contracts.ISandboxLeaseManager) {
	workerLifecycleCleanup.Store(&lifecycleCleanupDeps{
		artifactStore: store,
		leaseMgr:      leaseMgr,
	})
}

func executeLifecyclePurgeEffects(
	ctx context.Context,
	purgeRes *database.RepositoryPurgeResult,
	artifactStore retention.RetentionArtifactDeleter,
	leaseMgr contracts.ISandboxLeaseManager,
) {
	if purgeRes == nil {
		return
	}
	if artifactStore != nil {
		for _, key := range purgeRes.ArtifactKeys {
			if err := artifactStore.DeleteArtifact(ctx, "review-artifacts", key); err != nil {
				slog.Warn("Lifecycle purge failed deleting storage artifact",
					"workspace_id", purgeRes.WorkspaceID, "key", key, "error", err)
			}
		}
	}
	if leaseMgr != nil {
		for _, prKey := range purgeRes.SandboxLeaseKeys {
			if err := leaseMgr.Invalidate(ctx, prKey); err != nil {
				slog.Warn("Lifecycle purge failed invalidating sandbox lease",
					"workspace_id", purgeRes.WorkspaceID, "pr_key", prKey, "error", err)
			}
		}
	}
}

func handleLifecycleEvent(ctx context.Context, repo *database.Repository, rotator *platformgithub.AppTokenRotator, body []byte) error {
	var store retention.RetentionArtifactDeleter
	var leaseMgr contracts.ISandboxLeaseManager
	if deps := workerLifecycleCleanup.Load(); deps != nil {
		store = deps.artifactStore
		leaseMgr = deps.leaseMgr
	}
	return handleLifecycleEventWithDeps(ctx, repo, rotator, store, leaseMgr, body)
}

func handleLifecycleEventWithDeps(
	ctx context.Context,
	repo *database.Repository,
	rotator *platformgithub.AppTokenRotator,
	artifactStore retention.RetentionArtifactDeleter,
	leaseMgr contracts.ISandboxLeaseManager,
	body []byte,
) error {
	var wfProbe struct {
		Event string `json:"event"`
	}
	if json.Unmarshal(body, &wfProbe) == nil && strings.HasPrefix(strings.TrimSpace(wfProbe.Event), "workflow.") {
		return handleWorkerWorkflowEvent(ctx, repo, workerWorkflowReaper.Load(), wfProbe.Event, body)
	}

	var evt ingestion.NormalizedWebhookEvent
	if err := json.Unmarshal(body, &evt); err != nil {
		return fmt.Errorf("invalid lifecycle payload: %w", err)
	}
	if evt.InstallationID <= 0 {
		return nil
	}

	switch evt.Action {
	case ingestion.ActionInstallationDeleted:
		wsID := evt.WorkspaceID
		var repoIDs []uuid.UUID
		var namespaces []string
		if repo != nil {
			resolvedWS, ids, nss, resErr := repo.ResolveInstallationRepositories(ctx, evt.InstallationID)
			if resErr != nil {
				return resErr
			}
			if wsID == uuid.Nil {
				wsID = resolvedWS
			}
			repoIDs = ids
			namespaces = nss
			if err := repo.SetGitHubInstallationActiveStatus(ctx, evt.InstallationID, false); err != nil {
				return err
			}
			if wsID != uuid.Nil {
				purgeRes, purgeErr := repo.PurgeRepositoriesCascade(ctx, wsID, models.ProviderGitHub, repoIDs, namespaces, true)
				if purgeErr != nil {
					return purgeErr
				}
				executeLifecyclePurgeEffects(ctx, purgeRes, artifactStore, leaseMgr)
			}
		}
		return nil

	case ingestion.ActionInstallationCreated:
		wsID := evt.WorkspaceID
		if wsID == uuid.Nil {
			if conn, err := repo.GetIntegrationConnectionByInstallationID(ctx, evt.InstallationID); err == nil && conn != nil {
				wsID = conn.WorkspaceID
			}
		}
		if wsID != uuid.Nil {
			repoCount := fetchInstallationRepoCount(ctx, rotator, evt.InstallationID, len(evt.Repositories))
			if err := repo.UpsertGitHubAppInstallation(ctx, wsID, evt.RepoNamespace, evt.InstallationID, repoCount); err != nil {
				return err
			}
			for _, repoFullName := range evt.Repositories {
				if strings.TrimSpace(repoFullName) != "" {
					_, _ = repo.TrackRepository(ctx, wsID, models.ProviderGitHub, repoFullName, repoFullName, "main")
				}
			}
		}
		return repo.SetGitHubInstallationActiveStatus(ctx, evt.InstallationID, true)

	case ingestion.ActionReposRemoved:
		wsID := evt.WorkspaceID
		if wsID == uuid.Nil {
			if conn, err := repo.GetIntegrationConnectionByInstallationID(ctx, evt.InstallationID); err == nil && conn != nil {
				wsID = conn.WorkspaceID
			}
		}
		if wsID != uuid.Nil && len(evt.Repositories) > 0 && repo != nil {
			purgeRes, purgeErr := repo.PurgeRepositoriesCascade(ctx, wsID, models.ProviderGitHub, nil, evt.Repositories, false)
			if purgeErr != nil {
				return purgeErr
			}
			executeLifecyclePurgeEffects(ctx, purgeRes, artifactStore, leaseMgr)
			if count := fetchInstallationRepoCount(ctx, rotator, evt.InstallationID, -1); count >= 0 {
				_ = repo.UpdateIntegrationRepoCount(ctx, wsID, count)
			}
		}
		return nil

	case ingestion.ActionReposAdded:
		wsID := evt.WorkspaceID
		if wsID == uuid.Nil {
			if conn, err := repo.GetIntegrationConnectionByInstallationID(ctx, evt.InstallationID); err == nil && conn != nil {
				wsID = conn.WorkspaceID
			}
		}
		if wsID != uuid.Nil {
			for _, repoFullName := range evt.Repositories {
				if strings.TrimSpace(repoFullName) != "" {
					_, _ = repo.TrackRepository(ctx, wsID, models.ProviderGitHub, repoFullName, repoFullName, "main")
				}
			}
			if count := fetchInstallationRepoCount(ctx, rotator, evt.InstallationID, -1); count >= 0 {
				_ = repo.UpdateIntegrationRepoCount(ctx, wsID, count)
			}
		}
		return repo.SetGitHubInstallationActiveStatus(ctx, evt.InstallationID, true)
	}

	return nil
}

func fetchInstallationRepoCount(ctx context.Context, rotator *platformgithub.AppTokenRotator, installationID int64, fallback int) int {
	if rotator == nil || installationID <= 0 {
		return fallback
	}
	tok, err := rotator.GetInstallationToken(ctx, installationID)
	if err != nil || tok == "" {
		return fallback
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.github.com/installation/repositories?per_page=1", nil)
	if err != nil {
		return fallback
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "ScanDrix-Worker")

	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return fallback
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fallback
	}
	var body struct {
		TotalCount int `json:"total_count"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return fallback
	}
	return body.TotalCount
}

// resolveOutboxTargetQueue maps an outbox event type to its target RabbitMQ queue.
// Non-reviewable informational events (such as ignored/closed PR markers) return shouldPublish=false
// so the relay marks them published without enqueueing dead review jobs.
func resolveOutboxTargetQueue(eventType string) (targetQueue string, shouldPublish bool) {
	trimmed := strings.TrimSpace(eventType)
	switch trimmed {
	case "scm.pull_request.ignored", "scm.pull_request.closed":
		return "", false
	}
	if strings.HasPrefix(trimmed, "scm.push.") {
		return "", false
	}
	if strings.HasPrefix(trimmed, "billing.") {
		return queue.BillingEventQueue, true
	}
	if strings.HasPrefix(trimmed, "scm.lifecycle.") || strings.HasPrefix(trimmed, "workflow.") {
		return queue.LifecycleEventQueue, true
	}
	if q, lane := ResolveExecutionLane(trimmed, ""); lane == LaneFast {
		return q, true
	}
	return queue.ReviewTaskQueue, true
}

// buildReviewExecutionTask converts a queue consumer payload and resolved SCM context into
// an orchestrator ExecutionTask while preserving pre-fetched diffs and manual trigger flags.
func buildReviewExecutionTask(
	task consumer.ReviewTaskPayload,
	rawDiff string,
	activeInstallationID int64,
	provider models.SCMProvider,
	activeAdapter platform.SCMAdapter,
) review.ExecutionTask {
	if rawDiff == "" {
		rawDiff = task.RawDiff
	}
	return review.ExecutionTask{
		ReviewID:       task.TaskID,
		WorkspaceID:    task.WorkspaceID,
		RepositoryID:   task.RepositoryID,
		RepoNamespace:  task.RepoNamespace,
		PullNumber:     task.PullRequestNumber,
		Title:          task.Title,
		BaseBranch:     task.BaseBranch,
		SourceBranch:   task.SourceBranch,
		IsFork:         task.IsFork,
		InstallationID: activeInstallationID,
		HeadSHA:        task.HeadSHA,
		BaseSHA:        task.BaseSHA,
		Author:         task.Sender,
		RawDiff:        rawDiff,
		CustomRules:    task.CustomRules,
		CheckRunID:     task.CheckRunID,
		Manual:         task.Manual,
		Provider:       provider,
		SCMAdapter:     activeAdapter,
	}
}
