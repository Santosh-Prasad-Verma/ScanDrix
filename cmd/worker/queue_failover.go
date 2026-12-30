package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	amqp "github.com/rabbitmq/amqp091-go"
	apiservices "github.com/scandrix/backend/internal/api/services"
	"github.com/scandrix/backend/internal/billing/razorpay"
	"github.com/scandrix/backend/internal/config"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/llm"
	"github.com/scandrix/backend/internal/notifications"
	"github.com/scandrix/backend/internal/notifications/application"
	notifconsumer "github.com/scandrix/backend/internal/notifications/consumer"
	platformgithub "github.com/scandrix/backend/internal/platform/github"
	"github.com/scandrix/backend/internal/queue"
	"github.com/scandrix/backend/internal/queue/consumer"
	"github.com/scandrix/backend/internal/queue/failover"
	"github.com/scandrix/backend/internal/sandbox/contracts"
	"github.com/scandrix/backend/pkg/models"
)

// initWorkerQueueRouter dials primary and fallback AMQP brokers (non-fatally using deferred
// reconnect wrappers when unreachable) and constructs the ordered 5-tier failover Router:
//  1. rabbitmq_primary   (CloudAMQP)
//  2. rabbitmq_fallback  (Self-hosted RabbitMQ in Docker)
//  3. aws_sqs_fifo       (AWS SQS FIFO)
//  4. cloudflare_queues  (Cloudflare Queues REST API)
//  5. upstash_qstash     (Upstash QStash HTTP push)
func initWorkerQueueRouter(cfg *config.Config) (*failover.Router, *queue.Broker, *queue.Broker) {
	var primaryBroker *queue.Broker
	if strings.TrimSpace(cfg.RabbitMQURL) != "" {
		b, err := queue.NewBroker(cfg.RabbitMQURL)
		if err != nil {
			slog.Warn("Primary RabbitMQ unreachable at boot, using deferred reconnect & queue failover", "error", err)
			primaryBroker = queue.NewDeferredBroker(cfg.RabbitMQURL)
		} else {
			primaryBroker = b
		}
	}

	var fallbackBroker *queue.Broker
	if fbURL := strings.TrimSpace(cfg.RabbitMQFallbackURL); fbURL != "" && fbURL != strings.TrimSpace(cfg.RabbitMQURL) {
		b, err := queue.NewBroker(fbURL)
		if err != nil {
			slog.Warn("Fallback Docker RabbitMQ unreachable at boot, keeping deferred reconnect", "error", err)
			fallbackBroker = queue.NewDeferredBroker(fbURL)
		} else {
			fallbackBroker = b
			slog.Info("Fallback self-hosted RabbitMQ connected cleanly")
		}
	}

	router := failover.NewRouter(failover.RouterConfig{
		PrimaryAMQPURL:  cfg.RabbitMQURL,
		PrimaryBroker:   primaryBroker,
		FallbackAMQPURL: cfg.RabbitMQFallbackURL,
		FallbackBroker:  fallbackBroker,
		SQS: failover.SQSConfig{
			QueueURL:        cfg.SQSFallbackQueueURL,
			Endpoint:        cfg.SQSFallbackEndpoint,
			Region:          cfg.SQSRegion,
			AccessKeyID:     cfg.SQSAccessKeyID,
			SecretAccessKey: cfg.SQSSecretAccessKey,
		},
		Cloudflare: failover.CloudflareConfig{
			BaseURL:      cfg.CloudflareQueuesBaseURL,
			AccountID:    cfg.CloudflareAccountID,
			QueueID:      cfg.CloudflareQueueID,
			APIToken:     cfg.CloudflareQueuesToken,
			PollInterval: time.Duration(cfg.CloudflareQueuesPollIntervalSec) * time.Second,
		},
		QStash: failover.QStashConfig{
			URL:               cfg.QStashURL,
			Token:             cfg.QStashToken,
			CallbackURL:       cfg.QStashCallbackURL,
			CurrentSigningKey: cfg.QStashCurrentSigningKey,
			NextSigningKey:    cfg.QStashNextSigningKey,
		},
		Logger: slog.Default(),
	})

	activeBroker := primaryBroker
	if activeBroker == nil || !activeBroker.IsConnected() {
		if fallbackBroker != nil && fallbackBroker.IsConnected() {
			activeBroker = fallbackBroker
		}
	}

	statuses := router.TierStatuses()
	names := make([]string, 0, len(statuses))
	for _, s := range statuses {
		names = append(names, s.Name)
	}
	slog.Info("Ordered queue failover chain configured", "tiers", names)

	return router, primaryBroker, fallbackBroker
}

// buildWorkerQueueHealthCheck evaluates whether the worker can receive or execute jobs cleanly
// (any healthy AMQP broker, configured remote failover tier, or Postgres outbox fallback).
func buildWorkerQueueHealthCheck(router *failover.Router) func() (bool, map[string]any) {
	return func() (bool, map[string]any) {
		if router == nil || !router.HasAnyRemoteTier() {
			return true, map[string]any{
				"mode":            "postgres_outbox_in_process",
				"postgres_outbox": "ready",
			}
		}
		statuses := router.TierStatuses()
		anyHealthy := router.HasAnyAMQPConnected()
		for _, s := range statuses {
			if s.Healthy {
				anyHealthy = true
				break
			}
		}
		return true, map[string]any{
			"amqp_connected":     router.HasAnyAMQPConnected(),
			"any_remote_healthy": anyHealthy,
			"postgres_outbox":    "ready",
			"configured_tiers":   statuses,
		}
	}
}

// buildWorkerEnvelopeHandler creates the shared dispatcher invoked by AWS SQS FIFO polling,
// Cloudflare Queues pull polling, and Upstash QStash HTTP push callbacks.
func buildWorkerEnvelopeHandler(
	repo *database.Repository,
	router *failover.Router,
	workerPool *consumer.WorkerPool,
	reviewConsumer *consumer.ReviewConsumer,
	sandboxLeaseMgr contracts.ISandboxLeaseManager,
	rotator *platformgithub.AppTokenRotator,
	notifEngine *notifications.Engine,
	billingSvc *razorpay.BillingService,
	budgetLimiter *llm.TokenBudgetLimiter,
	asyncReviews bool,
) failover.EnvelopeHandler {
	invConsumer := consumer.NewSandboxInvalidateConsumer(sandboxLeaseMgr)

	return func(ctx context.Context, env failover.Envelope) error {
		topic := strings.TrimSpace(env.Topic)
		exchange := strings.TrimSpace(env.Exchange)

		// 1. Sandbox lease invalidation
		if topic == queue.SandboxInvalidateQueue || strings.HasPrefix(topic, "sandbox.invalidate") {
			if sandboxLeaseMgr == nil {
				return nil
			}
			return invConsumer.ProcessMessage(ctx, env.Payload)
		}

		// 2. Notification events (from notification.exchange or spend_limit/cron topics)
		if strings.HasPrefix(exchange, "notification.") || strings.HasPrefix(topic, "notification.") {
			if notifEngine == nil || notifEngine.Dispatcher == nil {
				return nil
			}
			var notifMsg application.NotificationMessage
			if err := json.Unmarshal(env.Payload, &notifMsg); err == nil && notifMsg.Event != "" {
				if notifMsg.OrganizationID == "" && env.WorkspaceID != "" {
					notifMsg.OrganizationID = env.WorkspaceID
				}
				return notifEngine.Dispatcher.Dispatch(ctx, notifMsg)
			}
			// Fallback translation in case an untranslated outbox event reached this topic
			wsID, _ := uuid.Parse(env.WorkspaceID)
			rec := models.OutboxRecord{
				ID:          uuid.New(),
				WorkspaceID: wsID,
				EventType:   topic,
				Payload:     env.Payload,
			}
			if translated, isNotif, err := notifconsumer.TranslateOutboxNotificationEvent(rec); isNotif && err == nil && translated != nil {
				return notifEngine.Dispatcher.Dispatch(ctx, *translated)
			}
			return nil
		}

		// 3. Billing lifecycle & Razorpay webhooks
		if topic == queue.BillingEventQueue || strings.HasPrefix(topic, "billing.") {
			return handleWorkerBillingMessage(ctx, repo, billingSvc, budgetLimiter, topic, env.Payload)
		}

		// 4. Durable Cloudflare Workflow callbacks (reindex / trial nurturing / watchdog)
		if strings.HasPrefix(topic, "workflow.") {
			return handleWorkerWorkflowEvent(ctx, repo, workerWorkflowReaper.Load(), topic, env.Payload)
		}

		// 5. SCM installation lifecycle
		if topic == queue.LifecycleEventQueue || strings.HasPrefix(topic, "scm.lifecycle.") {
			if repo == nil {
				return nil
			}
			return handleLifecycleEvent(ctx, repo, rotator, env.Payload)
		}

		// 5b. Issue open/edit/label & @scandrix plan non-PR webhook events
		if topic == "scm.pull_request.issue_event" || strings.HasPrefix(topic, "scm.issue.") {
			return handleIssueWebhookEvent(ctx, repo, rotator, env.Payload)
		}

		// 5c. Push events are informational only and must never enter the PR review queue (pr: 0 retries)
		if strings.HasPrefix(topic, "scm.push.") {
			return nil
		}

		// 5. Code Review task (default fallback route for scandrix.reviews.v1 / review.* / scm.pull_request.*)
		if reviewConsumer == nil {
			return fmt.Errorf("review consumer unavailable")
		}
		var task consumer.ReviewTaskPayload
		if err := json.Unmarshal(env.Payload, &task); err != nil {
			// Drop permanently malformed JSON instead of retry-looping forever.
			slog.Error("Dropping malformed review task payload on fallback consumer", "topic", topic, "error", err)
			return nil
		}
		normalizeReviewTaskIDs(&task)

		if asyncReviews && workerPool != nil {
			accepted := workerPool.SubmitJob(consumer.WorkerJob{
				Task: task,
				OnComplete: func(res consumer.TaskExecutionResult) {
					handleReviewTaskCompletion(ctx, router, nil, task, res)
				},
			})
			if !accepted {
				return fmt.Errorf("worker pool busy/shutting down; deferring task %s for retry", task.TaskID)
			}
			return nil
		}

		res := reviewConsumer.ProcessTask(ctx, task)
		switch res.Status {
		case consumer.TaskStatusSuccess, consumer.TaskStatusDuplicate:
			return nil
		case consumer.TaskStatusSkipped:
			slog.Info("Task intentionally skipped by gate or policy", "task_id", task.TaskID, "reason", res.ErrorMsg)
			return nil
		case consumer.TaskStatusDeadLetter:
			publishReviewDLQ(ctx, router, nil, task, res)
			return nil
		case consumer.TaskStatusRetry:
			if publishReviewRetry(ctx, router, nil, task, res) {
				return nil
			}
			return fmt.Errorf("review task %s retryable error: %s", task.TaskID, res.ErrorMsg)
		default:
			return nil
		}
	}
}

func normalizeReviewTaskIDs(task *consumer.ReviewTaskPayload) {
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
}

func publishReviewDLQ(ctx context.Context, router *failover.Router, broker *queue.Broker, task consumer.ReviewTaskPayload, res consumer.TaskExecutionResult) {
	task.AttemptCount = res.AttemptCount
	dlqPayload, err := json.Marshal(task)
	if err != nil {
		return
	}
	dlqCtx, dlqCancel := context.WithTimeout(ctx, 15*time.Second)
	defer dlqCancel()
	if router != nil {
		_, _ = router.PublishWithPriority(dlqCtx, queue.ReviewTaskQueue+".dlq", dlqPayload, 0, task.WorkspaceID.String())
		return
	}
	if broker != nil {
		_ = broker.Publish(dlqCtx, queue.ReviewTaskQueue+".dlq", dlqPayload)
	}
}

func publishReviewRetry(ctx context.Context, router *failover.Router, broker *queue.Broker, task consumer.ReviewTaskPayload, res consumer.TaskExecutionResult) bool {
	task.AttemptCount = res.AttemptCount
	updatedPayload, err := json.Marshal(task)
	if err != nil {
		return false
	}
	delayMs := int64(res.AttemptCount) * 5000
	if delayMs <= 0 {
		delayMs = 5000
	}
	retryCtx, retryCancel := context.WithTimeout(ctx, 15*time.Second)
	defer retryCancel()

	retryQueue := queue.ReviewTaskQueue
	if strings.EqualFold(strings.TrimSpace(task.EventType), "ide.review.requested") {
		retryQueue = queue.FastCommandQueue
	}
	if router != nil {
		if _, err := router.PublishDelayed(retryCtx, retryQueue, updatedPayload, delayMs, task.WorkspaceID.String()); err == nil {
			return true
		}
	}
	if broker != nil {
		if err := broker.PublishDelayed(retryCtx, retryQueue, updatedPayload, delayMs); err == nil {
			return true
		}
	}
	return false
}

func handleReviewTaskCompletion(ctx context.Context, router *failover.Router, broker *queue.Broker, task consumer.ReviewTaskPayload, res consumer.TaskExecutionResult) {
	switch res.Status {
	case consumer.TaskStatusSuccess, consumer.TaskStatusDuplicate:
		return
	case consumer.TaskStatusSkipped:
		slog.Info("Task intentionally skipped by gate or policy", "task_id", task.TaskID, "reason", res.ErrorMsg)
		return
	case consumer.TaskStatusDeadLetter:
		slog.Error("Task exceeded max retries, moved to DLQ", "task_id", task.TaskID, "attempts", res.AttemptCount, "error", res.ErrorMsg)
		publishReviewDLQ(ctx, router, broker, task, res)
	case consumer.TaskStatusRetry:
		slog.Warn("Task execution temporary error, republishing with retry state", "task_id", task.TaskID, "attempt", res.AttemptCount, "error", res.ErrorMsg)
		_ = publishReviewRetry(ctx, router, broker, task, res)
	default:
		slog.Warn("Unexpected task completion status", "task_id", task.TaskID, "status", res.Status, "reason", res.ErrorMsg)
	}
}

// startAMQPConsumerSet starts all RabbitMQ queue consumers + dynamic NotificationConsumer
// watcher on a single broker (primary CloudAMQP or fallback Docker RabbitMQ).
func startAMQPConsumerSet(
	ctx context.Context,
	tierLabel string,
	broker *queue.Broker,
	router *failover.Router,
	workerPool *consumer.WorkerPool,
	reviewConsumer *consumer.ReviewConsumer,
	repo *database.Repository,
	billingSvc *razorpay.BillingService,
	budgetLimiter *llm.TokenBudgetLimiter,
	sandboxLeaseMgr contracts.ISandboxLeaseManager,
	rotator *platformgithub.AppTokenRotator,
	notifEngine *notifications.Engine,
) {
	if broker == nil {
		return
	}
	go runConsumer(ctx, broker, router, workerPool, reviewConsumer)
	go runBillingConsumer(ctx, broker, repo, billingSvc, budgetLimiter)
	go runSandboxInvalidateConsumer(ctx, broker, sandboxLeaseMgr)
	go runLifecycleConsumer(ctx, broker, repo, rotator)

	if notifEngine != nil && notifEngine.Dispatcher != nil {
		startWorkerNotificationConsumer(ctx, tierLabel, broker, notifEngine)
	}
}

// lazyQStashExtraRoutes binds /webhooks/qstash and /qstash/dispatch on the worker's HTTP probe
// immediately at boot while delegating to the handler published once worker dependencies initialize.
func lazyQStashExtraRoutes(handlerPtr *atomic.Pointer[http.HandlerFunc]) func(mux *http.ServeMux) {
	wrapper := func(w http.ResponseWriter, r *http.Request) {
		if handlerPtr != nil {
			if fn := handlerPtr.Load(); fn != nil && *fn != nil {
				(*fn)(w, r)
				return
			}
		}
		http.Error(w, `{"error":"worker qstash dispatcher not ready"}`, http.StatusServiceUnavailable)
	}
	return func(mux *http.ServeMux) {
		mux.HandleFunc("/webhooks/qstash", wrapper)
		mux.HandleFunc("/qstash/dispatch", wrapper)
	}
}

// startWorkerNotificationConsumer attaches and supervises NotificationConsumer across AMQP reconnects.
func startWorkerNotificationConsumer(ctx context.Context, tierLabel string, broker *queue.Broker, notifEngine *notifications.Engine) {
	if broker == nil || notifEngine == nil || notifEngine.Dispatcher == nil {
		return
	}
	go func() {
		var lastConn *amqp.Connection
		var activeConsumer *notifconsumer.NotificationConsumer
		defer func() {
			if activeConsumer != nil {
				activeConsumer.Stop()
			}
		}()

		ticker := time.NewTicker(3 * time.Second)
		defer ticker.Stop()

		tryAttach := func() {
			conn := broker.AMQPConnection()
			if conn == nil || conn.IsClosed() {
				if activeConsumer != nil {
					activeConsumer.Stop()
					activeConsumer = nil
					lastConn = nil
				}
				return
			}
			if conn == lastConn && activeConsumer != nil {
				return
			}
			if activeConsumer != nil {
				activeConsumer.Stop()
				activeConsumer = nil
			}
			nc := notifconsumer.NewNotificationConsumer(conn, notifEngine.Dispatcher, "")
			if err := nc.Start(ctx); err != nil {
				slog.Warn("Deferred RabbitMQ notification consumer attach", "tier", tierLabel, "error", err)
				return
			}
			activeConsumer = nc
			lastConn = conn
			slog.Info("RabbitMQ notification consumer active", "tier", tierLabel)
		}

		tryAttach()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				tryAttach()
			}
		}
	}()
}

// startFallbackPollers starts SQS FIFO + Cloudflare Queues pull consumers and returns a cleanup func
// plus an optional QStash signed HTTP handler.
func startFallbackPollers(
	ctx context.Context,
	cfg *config.Config,
	router *failover.Router,
	syncHandler failover.EnvelopeHandler,
	qstashAsyncHandler failover.EnvelopeHandler,
) (stopFn func(), qstashHandler http.HandlerFunc) {
	var sqsPoller *failover.SQSPoller
	if sqsProv := router.SQSProvider(); sqsProv != nil {
		sqsPoller = failover.NewSQSPoller(sqsProv.Client(), sqsProv.QueueURL(), queue.ReviewTaskQueue, syncHandler, slog.Default())
		sqsPoller.Start(ctx)
	}

	var cfPoller *failover.CloudflarePoller
	if cfProv := router.Cloudflare(); cfProv != nil {
		interval := time.Duration(cfg.CloudflareQueuesPollIntervalSec) * time.Second
		if interval > 0 {
			cfPoller = failover.NewCloudflarePoller(cfProv.Client(), queue.ReviewTaskQueue, interval, cfProv.WakeChannel(), syncHandler, slog.Default())
			cfPoller.Start(ctx)
		} else {
			slog.Info("Cloudflare Queues pull polling disabled (interval <= 0); operating in publish/push mode")
		}
	}

	qstashVerifier := failover.NewQStashVerifier(cfg.QStashCurrentSigningKey, cfg.QStashNextSigningKey, cfg.QStashCallbackURL)
	if qstashVerifier.Configured() || (strings.TrimSpace(cfg.QStashToken) != "" && strings.TrimSpace(cfg.QStashCallbackURL) != "") {
		qstashHandler = failover.NewQStashHTTPHandler(qstashVerifier, qstashAsyncHandler, slog.Default())
		slog.Info("Registered QStash signed callback routes on worker HTTP server", "paths", []string{"/webhooks/qstash", "/qstash/dispatch"})
	}

	stopFn = func() {
		if cfPoller != nil {
			cfPoller.Stop()
		}
		if sqsPoller != nil {
			sqsPoller.Stop()
		}
	}
	return stopFn, qstashHandler
}

// dispatchOutboxEventInProcess executes an outbox record synchronously on the worker process
// when all remote brokers are unavailable or unconfigured (Postgres Tier 5 ultimate fallback).
func dispatchOutboxEventInProcess(
	ctx context.Context,
	evt models.OutboxRecord,
	repo *database.Repository,
	reviewConsumer *consumer.ReviewConsumer,
	rotator *platformgithub.AppTokenRotator,
	billingSvc *razorpay.BillingService,
	budgetLimiter *llm.TokenBudgetLimiter,
) error {
	switch {
	case evt.EventType == "verify.run.requested":
		return handleVerifyOutboxEvent(ctx, repo, getWorkerVerifyMediaStorage(), evt.Payload)

	case evt.EventType == apiservices.EventTypeDeepScanRequested:
		return handleDeepScanOutboxEvent(ctx, repo, evt.Payload)

	case evt.EventType == "scm.pull_request.issue_event" || strings.HasPrefix(evt.EventType, "scm.issue."):
		return handleIssueWebhookEvent(ctx, repo, rotator, evt.Payload)

	case strings.HasPrefix(evt.EventType, "scm.push."):
		return nil

	case strings.HasPrefix(evt.EventType, "scm.pull_request.") ||
		strings.HasPrefix(evt.EventType, "github.pull_request.") ||
		evt.EventType == "review.triggered" ||
		evt.EventType == "ide.review.requested" ||
		evt.EventType == queue.ReviewTaskQueue:
		var task consumer.ReviewTaskPayload
		if err := json.Unmarshal(evt.Payload, &task); err != nil {
			return fmt.Errorf("invalid outbox review payload: %w", err)
		}
		normalizeReviewTaskIDs(&task)
		if evt.WorkspaceID != uuid.Nil && task.WorkspaceID == uuid.Nil {
			task.WorkspaceID = evt.WorkspaceID
		}
		if task.TaskID == uuid.Nil {
			task.TaskID = evt.ID
			task.EventID = evt.ID
		}
		res := reviewConsumer.ProcessTask(ctx, task)
		if res.Status == consumer.TaskStatusRetry {
			if res.ErrorMsg != "" {
				return errors.New(res.ErrorMsg)
			}
			return fmt.Errorf("review task %s requested retry", task.TaskID)
		}
		return nil

	case strings.HasPrefix(evt.EventType, "workflow."):
		return handleWorkerWorkflowEvent(ctx, repo, workerWorkflowReaper.Load(), evt.EventType, evt.Payload)

	case strings.HasPrefix(evt.EventType, "scm.lifecycle.") || evt.EventType == queue.LifecycleEventQueue:
		return handleLifecycleEvent(ctx, repo, rotator, evt.Payload)

	case strings.HasPrefix(evt.EventType, "billing.") || evt.EventType == queue.BillingEventQueue:
		return handleWorkerBillingMessage(ctx, repo, billingSvc, budgetLimiter, evt.EventType, evt.Payload)

	default:
		return nil
	}
}
