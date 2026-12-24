package main

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/google/uuid"
	apiservices "github.com/scandrix/backend/internal/api/services"
	"github.com/scandrix/backend/internal/billing/razorpay"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/llm"
	"github.com/scandrix/backend/internal/notifications"
	notifconsumer "github.com/scandrix/backend/internal/notifications/consumer"
	platformgithub "github.com/scandrix/backend/internal/platform/github"
	"github.com/scandrix/backend/internal/queue"
	"github.com/scandrix/backend/internal/queue/consumer"
	"github.com/scandrix/backend/internal/queue/failover"
	"github.com/scandrix/backend/internal/sandbox/contracts"
	"github.com/scandrix/backend/internal/telemetry"
	"github.com/scandrix/backend/pkg/models"
	"log/slog"
	"strings"
	"time"
)

// ═══════════════════════════════════════════════════════════════
// 7. OUTBOX RELAY PUBLISHER (PostgreSQL outbox events to RabbitMQ)
// ═══════════════════════════════════════════════════════════════
func runOutboxRelay(ctx context.Context, repo *database.Repository, broker *queue.Broker, queueRouter *failover.Router, reviewConsumer *consumer.ReviewConsumer, sandboxLeaseMgr contracts.ISandboxLeaseManager, rotator *platformgithub.AppTokenRotator, notifEngine *notifications.Engine, billingSvc *razorpay.BillingService, budgetLimiter *llm.TokenBudgetLimiter) {
	const (
		minPollDelay  = 250 * time.Millisecond
		basePollDelay = 2 * time.Second
		maxIdleDelay  = 10 * time.Second
	)
	pollDelay := basePollDelay
	timer := time.NewTimer(basePollDelay)
	defer timer.Stop()

	var lastBrokerWarn time.Time
	hasRemoteQueue := queueRouter != nil && queueRouter.HasAnyRemoteTier()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			var (
				events []models.OutboxRecord
				err    error
			)
			if !hasRemoteQueue && broker == nil {
				if time.Since(lastBrokerWarn) > 30*time.Second {
					slog.Warn("Outbox relay running in-process fallback only (lifecycle + sandbox invalidation + notifications): no remote queue broker configured")
					lastBrokerWarn = time.Now()
				}
				events, err = repo.FetchPendingInProcessOutboxEvents(ctx, 50)
			} else {
				events, err = repo.FetchPendingOutboxEvents(ctx, 50)
			}
			if err != nil {
				pollDelay = min(pollDelay*2, maxIdleDelay)
				timer.Reset(pollDelay)
				continue
			}
			if len(events) == 0 {
				telemetry.GetMetrics().RecordOutboxRelayStats(0, 0, 0, 0)
				pollDelay = min(pollDelay*2, maxIdleDelay)
				timer.Reset(pollDelay)
				continue
			}
			if len(events) >= 50 {
				pollDelay = minPollDelay
			} else {
				pollDelay = basePollDelay
			}

			oldestCreatedAt := events[0].CreatedAt
			for _, evt := range events[1:] {
				if evt.CreatedAt.Before(oldestCreatedAt) {
					oldestCreatedAt = evt.CreatedAt
				}
			}
			batchPublished := 0
			batchFailed := 0
			batchPlanTiers := make(map[uuid.UUID]string)

			for _, evt := range events {
				wsIDStr := ""
				if evt.WorkspaceID != uuid.Nil {
					wsIDStr = evt.WorkspaceID.String()
				}

				// Sandbox invalidation is consumed in-process via transactional outbox relay
				if evt.EventType == contracts.RoutingKeySandboxInvalidate {
					var invalPayload contracts.SandboxInvalidatePayload
					if err := json.Unmarshal(evt.Payload, &invalPayload); err == nil && invalPayload.PrKey != "" {
						if sandboxLeaseMgr != nil {
							if err := sandboxLeaseMgr.Invalidate(ctx, invalPayload.PrKey); err != nil {
								slog.Warn("Failed in-process sandbox invalidation", "pr_key", invalPayload.PrKey, "error", err)
							} else {
								slog.Info("[SANDBOX-RELAY] Sandbox invalidated via outbox in-process", "pr_key", invalPayload.PrKey, "reason", invalPayload.Reason)
							}
						}
					}
					if queueRouter != nil && hasRemoteQueue {
						_, _ = queueRouter.PublishWithPriority(ctx, queue.SandboxInvalidateQueue, evt.Payload, 0, wsIDStr)
					} else if broker != nil {
						_ = broker.Publish(ctx, queue.SandboxInvalidateQueue, evt.Payload)
					}
					_ = repo.MarkOutboxEventPublished(ctx, evt.ID)
					continue
				}

				if evt.EventType == "verify.run.requested" {
					if vErr := handleVerifyOutboxEvent(ctx, repo, getWorkerVerifyMediaStorage(), evt.Payload); vErr != nil {
						_ = repo.MarkOutboxEventFailed(ctx, evt.ID, vErr.Error())
						batchFailed++
					} else {
						_ = repo.MarkOutboxEventPublished(ctx, evt.ID)
						batchPublished++
					}
					continue
				}

				if evt.EventType == apiservices.EventTypeDeepScanRequested {
					if dsErr := handleDeepScanOutboxEvent(ctx, repo, evt.Payload); dsErr != nil {
						_ = repo.MarkOutboxEventFailed(ctx, evt.ID, dsErr.Error())
						batchFailed++
					} else {
						_ = repo.MarkOutboxEventPublished(ctx, evt.ID)
						batchPublished++
					}
					continue
				}

				// Route notification, spend limit alert, and cron digest outbox events through NotificationEngine
				if notifMsg, isNotif, tErr := notifconsumer.TranslateOutboxNotificationEvent(evt); isNotif {
					if tErr != nil {
						_ = repo.MarkOutboxEventFailed(ctx, evt.ID, tErr.Error())
						continue
					}
					published := false
					if msgBytes, mErr := json.Marshal(notifMsg); mErr == nil {
						if queueRouter != nil && hasRemoteQueue {
							if _, pubErr := queueRouter.PublishExchange(ctx, "notification.exchange", "notification."+string(notifMsg.Event), msgBytes, wsIDStr); pubErr == nil {
								published = true
							}
						} else if broker != nil {
							if pubErr := broker.PublishExchange(ctx, "notification.exchange", "notification."+string(notifMsg.Event), msgBytes); pubErr == nil {
								published = true
							}
						}
					}
					if published {
						_ = repo.MarkOutboxEventPublished(ctx, evt.ID)
						batchPublished++
						continue
					}
					// All remote queue tiers unavailable: fall back safely to in-process NotificationEngine dispatch.
					if notifEngine != nil && notifEngine.Dispatcher != nil {
						if dErr := notifEngine.Dispatcher.Dispatch(ctx, *notifMsg); dErr != nil {
							_ = repo.MarkOutboxEventFailed(ctx, evt.ID, dErr.Error())
							batchFailed++
						} else {
							_ = repo.MarkOutboxEventPublished(ctx, evt.ID)
							batchPublished++
						}
					} else {
						_ = repo.MarkOutboxEventFailed(ctx, evt.ID, "notification dispatcher unavailable")
						batchFailed++
					}
					continue
				}

				targetQueue, shouldPublish := resolveOutboxTargetQueue(evt.EventType)
				if !shouldPublish {
					slog.Debug("Skipping non-executable outbox event without queue fan-out",
						"event_id", evt.ID, "event_type", evt.EventType)
					_ = repo.MarkOutboxEventPublished(ctx, evt.ID)
					continue
				}

				var priority uint8 = 1 // Default Community tier priority
				if evt.WorkspaceID != uuid.Nil && repo != nil {
					planTier, cached := batchPlanTiers[evt.WorkspaceID]
					if !cached {
						if planDetails, err := repo.GetWorkspacePlanDetails(ctx, evt.WorkspaceID); err == nil && planDetails != nil {
							planTier = strings.ToUpper(strings.TrimSpace(planDetails.PlanTier))
							batchPlanTiers[evt.WorkspaceID] = planTier
						}
					}
					switch planTier {
					case "ENTERPRISE", "CUSTOM", "ENT":
						priority = 9 // Urgent Enterprise SLA
					case "TEAM", "PLUS", "PRO", "TEAMS", "STARTER":
						priority = 5 // Standard Team SLA
					default:
						priority = 1 // Free Community SLA
					}
				}

				var pubErr error
				if queueRouter != nil && hasRemoteQueue {
					_, pubErr = queueRouter.PublishWithPriority(ctx, targetQueue, evt.Payload, priority, wsIDStr)
				} else if broker != nil {
					pubErr = broker.PublishWithPriority(ctx, targetQueue, evt.Payload, priority)
				} else {
					pubErr = failover.ErrAllProvidersFailed
				}

				if pubErr == nil {
					if markErr := repo.MarkOutboxEventPublished(ctx, evt.ID); markErr != nil {
						slog.Error("Outbox event published but not marked",
							"event_id", evt.ID, "event_type", evt.EventType,
							"queue", targetQueue, "error", markErr)
						batchFailed++
					} else {
						batchPublished++
					}
					continue
				}

				// If every remote tier failed (or none configured), execute safely in-process
				// while heartbeating visibility_timeout so long reviews are not reclaimed mid-run.
				if errors.Is(pubErr, failover.ErrAllProvidersFailed) || queueRouter == nil || !hasRemoteQueue {
					var hb outboxVisibilityExtender
					if repo != nil {
						hb = repo
					}
					inProcErr := runWithOutboxVisibilityHeartbeat(ctx, hb, evt.ID, 60*time.Second, 20*time.Second, func() error {
						return dispatchOutboxEventInProcess(ctx, evt, repo, reviewConsumer, rotator, billingSvc, budgetLimiter)
					})
					if inProcErr != nil {
						batchFailed++
						if markErr := repo.MarkOutboxEventFailed(ctx, evt.ID, inProcErr.Error()); markErr != nil {
							slog.Error("Outbox in-process fallback failed and failure could not be recorded",
								"event_id", evt.ID, "event_type", evt.EventType,
								"dispatch_error", inProcErr, "mark_error", markErr)
						}
					} else {
						_ = repo.MarkOutboxEventPublished(ctx, evt.ID)
						batchPublished++
					}
					continue
				}

				batchFailed++
				if markErr := repo.MarkOutboxEventFailed(ctx, evt.ID, pubErr.Error()); markErr != nil {
					slog.Error("Outbox publish failed and failure could not be recorded",
						"event_id", evt.ID, "event_type", evt.EventType,
						"queue", targetQueue, "publish_error", pubErr, "mark_error", markErr)
				}
			}
			telemetry.GetMetrics().RecordOutboxRelayStats(len(events), time.Since(oldestCreatedAt), batchPublished, batchFailed)
			timer.Reset(pollDelay)
		}
	}
}
