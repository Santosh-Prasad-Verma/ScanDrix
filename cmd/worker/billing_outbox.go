package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"sync/atomic"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/billing/razorpay"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/llm"
	"github.com/scandrix/backend/internal/notifications"
	"github.com/scandrix/backend/internal/notifications/application"
	"github.com/scandrix/backend/internal/notifications/domain/catalog"
)

var workerBillingNotifEngine atomic.Pointer[notifications.Engine]

// SetWorkerBillingNotificationEngine attaches the notification engine used to dispatch
// delinquency and trial expiration alerts across Email/Slack/Webhook channels.
func SetWorkerBillingNotificationEngine(engine *notifications.Engine) {
	workerBillingNotifEngine.Store(engine)
}

type billingOutboxExecutor interface {
	ProcessVerifiedWebhook(ctx context.Context, payload []byte) error
}

// handleWorkerBillingMessage processes both raw Razorpay webhooks queued in RabbitMQ/outbox
// and internal billing lifecycle outbox events so brokerless workers never drop billing transitions.
func handleWorkerBillingMessage(
	ctx context.Context,
	repo *database.Repository,
	billingSvc billingOutboxExecutor,
	budgetLimiter *llm.TokenBudgetLimiter,
	eventType string,
	payload []byte,
) error {
	var envelopeProbe struct {
		Event         string `json:"event"`
		WorkspaceID   string `json:"workspace_id"`
		FailureReason string `json:"failureReason"`
		NewPlan       string `json:"new_plan"`
		Amount        int64  `json:"amount"`
		Currency      string `json:"currency"`
		DaysRemaining int    `json:"daysRemaining"`
	}
	_ = json.Unmarshal(payload, &envelopeProbe)

	// External Razorpay webhook payload (delivered either via BillingController HTTP handler or queue)
	if eventType == "billing.razorpay.webhook" || strings.TrimSpace(envelopeProbe.Event) != "" {
		if billingSvc == nil {
			return nil
		}
		return billingSvc.ProcessVerifiedWebhook(ctx, payload)
	}

	wsID, _ := uuid.Parse(strings.TrimSpace(envelopeProbe.WorkspaceID))
	notifEngine := workerBillingNotifEngine.Load()
	switch {
	case eventType == "billing.payment_failed" || envelopeProbe.FailureReason != "":
		if repo != nil && wsID != uuid.Nil {
			if _, _, err := repo.RecordWorkspacePaymentFailureDunning(ctx, wsID, 7); err != nil {
				slog.Warn("Failed persisting dunning state from outbox billing.payment_failed", "workspace_id", wsID, "error", err)
			}
			repo.InvalidateWorkspaceCache(ctx, wsID, "license", "plan_details", "capabilities", "checklist")
		}
		if notifEngine != nil && notifEngine.Dispatcher != nil && wsID != uuid.Nil {
			if err := notifEngine.Dispatcher.Dispatch(ctx, application.NotificationMessage{
				Event:          catalog.EventBillingPaymentFailed,
				OrganizationID: wsID.String(),
				Payload: map[string]any{
					"amount":        envelopeProbe.Amount,
					"currency":      envelopeProbe.Currency,
					"failureReason": envelopeProbe.FailureReason,
				},
				CorrelationID: "billing-failed-" + wsID.String(),
			}); err != nil {
				slog.Warn("Billing payment_failed notification dispatch warning", "workspace_id", wsID, "error", err)
			}
		}
	case eventType == "billing.plan_changed" || eventType == "billing.plan_downgraded" || eventType == "billing.plan_downgrade_scheduled" || envelopeProbe.NewPlan != "":
		if repo != nil && wsID != uuid.Nil {
			if planDetails, err := repo.GetWorkspacePlanDetails(ctx, wsID); err == nil && planDetails != nil && budgetLimiter != nil {
				budgetLimiter.SetBudget(llm.WorkspaceTokenBudget{
					WorkspaceID:       wsID,
					MonthlyTokenLimit: planDetails.MonthlyTokenLimit,
					BurstLimitPerMin:  planDetails.BurstLimitPerMin,
					UsedThisMonth:     planDetails.MonthlyTokensUsed,
				})
			}
			repo.InvalidateWorkspaceCache(ctx, wsID, "license", "plan_details", "capabilities", "checklist")
		}
	case eventType == "billing.trial_expiring":
		slog.Info("Processed billing.trial_expiring outbox event", "workspace_id", wsID)
		if notifEngine != nil && notifEngine.Dispatcher != nil && wsID != uuid.Nil {
			if err := notifEngine.Dispatcher.Dispatch(ctx, application.NotificationMessage{
				Event:          catalog.EventBillingTrialExpiring,
				OrganizationID: wsID.String(),
				Payload: map[string]any{
					"daysRemaining": envelopeProbe.DaysRemaining,
				},
				CorrelationID: "billing-trial-" + wsID.String(),
			}); err != nil {
				slog.Warn("Billing trial_expiring notification dispatch warning", "workspace_id", wsID, "error", err)
			}
		}
	}

	return nil
}

// Keep razorpay.BillingService directly convertible to billingOutboxExecutor.
var _ billingOutboxExecutor = (*razorpay.BillingService)(nil)
