package cron

import (
	"context"
	"log/slog"
	"math"
	"reflect"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/auth/mailer"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/notifications/templates"
)

// TrialLifecycleStore abstracts DB operations required for trial expiration and notifications.
type TrialLifecycleStore interface {
	ListExpiringWorkspaceTrials(ctx context.Context, withinDays int) ([]database.WorkspaceTrialNotificationTarget, error)
	MarkWorkspaceTrialExpiringEmailSent(ctx context.Context, wsID uuid.UUID) error
	ListAndExpireEndedWorkspaceTrials(ctx context.Context) ([]database.WorkspaceTrialNotificationTarget, error)
	MarkWorkspaceTrialEndedEmailSent(ctx context.Context, wsID uuid.UUID) error
}

type stagedTrialLifecycleStore interface {
	ListExpiringWorkspaceTrialsByStage(ctx context.Context, maxDays int) ([]database.WorkspaceTrialNotificationTarget, error)
	MarkWorkspaceTrialReminderStageSent(ctx context.Context, wsID uuid.UUID, stage int) (bool, error)
}

// TrialLifecycleCron monitors workspace free trials, dispatches expiring reminders (7d / 3d / 1d),
// transitions expired trials cleanly, and dispatches trial-ended emails.
type TrialLifecycleCron struct {
	store      TrialLifecycleStore
	mailer     mailer.EmailSender
	appBaseURL string
	interval   time.Duration
}

// NewTrialLifecycleCron constructs the trial lifecycle background job (defaults to 1 hour interval).
func NewTrialLifecycleCron(store TrialLifecycleStore, interval time.Duration) *TrialLifecycleCron {
	if store == nil || (reflect.ValueOf(store).Kind() == reflect.Ptr && reflect.ValueOf(store).IsNil()) {
		store = nil
	}
	if interval <= 0 {
		interval = 1 * time.Hour
	}
	return &TrialLifecycleCron{
		store:    store,
		interval: interval,
	}
}

// WithMailer configures email delivery for trial ending and trial ended notifications.
func (c *TrialLifecycleCron) WithMailer(sender mailer.EmailSender, appBaseURL string) *TrialLifecycleCron {
	if c != nil {
		c.mailer = sender
		c.appBaseURL = strings.TrimRight(strings.TrimSpace(appBaseURL), "/")
	}
	return c
}

func (c *TrialLifecycleCron) Name() string {
	return "TrialLifecycleCron"
}

func (c *TrialLifecycleCron) Interval() time.Duration {
	return c.interval
}

func (c *TrialLifecycleCron) Run(ctx context.Context) error {
	if c.store == nil {
		return nil
	}
	baseURL := c.appBaseURL
	if baseURL == "" {
		baseURL = "https://app.scandrix.dev"
	}
	upgradeURL := baseURL + "/settings/subscription"

	// 1. Send "Trial Ending Soon" reminder once per milestone (7d / 3d / 1d).
	var expiring []database.WorkspaceTrialNotificationTarget
	var err error
	stagedStore, useStaged := c.store.(stagedTrialLifecycleStore)
	if useStaged {
		expiring, err = stagedStore.ListExpiringWorkspaceTrialsByStage(ctx, 7)
	} else {
		expiring, err = c.store.ListExpiringWorkspaceTrials(ctx, 3)
	}
	if err != nil {
		slog.Warn("TrialLifecycleCron: failed querying expiring workspace trials", "error", err)
	} else if c.mailer != nil {
		for _, tr := range expiring {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			email := strings.TrimSpace(tr.OwnerEmail)
			if email == "" {
				continue
			}
			days := tr.DaysRemaining
			if days <= 0 {
				days = 1
			}
			// Claim before send so concurrent cron runs or mid-run crashes never send duplicate reminders.
			if useStaged && tr.TargetStage > 0 {
				claimed, claimErr := stagedStore.MarkWorkspaceTrialReminderStageSent(ctx, tr.WorkspaceID, tr.TargetStage)
				if claimErr != nil {
					slog.Warn("TrialLifecycleCron: failed claiming reminder stage before send", "workspace_id", tr.WorkspaceID, "stage", tr.TargetStage, "error", claimErr)
					continue
				}
				if !claimed {
					continue
				}
			} else if claimErr := c.store.MarkWorkspaceTrialExpiringEmailSent(ctx, tr.WorkspaceID); claimErr != nil {
				slog.Warn("TrialLifecycleCron: failed claiming trial expiring reminder before send", "workspace_id", tr.WorkspaceID, "error", claimErr)
				continue
			}

			hoursSaved := math.Round(float64(tr.PRsScanned)*0.22*10) / 10
			if mailErr := c.mailer.SendTrialExpiringEmail(ctx, email, templates.TrialExpiringDetails{
				RecipientName: tr.OwnerName,
				OrgName:       tr.OrgName,
				DaysRemaining: days,
				TrialEndDate:  tr.EndsAt,
				PRsScanned:    tr.PRsScanned,
				IssuesBlocked: tr.IssuesBlocked,
				HoursSaved:    hoursSaved,
				UpgradeURL:    upgradeURL,
			}); mailErr != nil {
				slog.Warn("TrialLifecycleCron: failed sending trial expiring email", "workspace_id", tr.WorkspaceID, "error", mailErr)
				continue
			}
		}
	}

	// 2. Expire elapsed unpaid trials and send "Trial Ended" notification once.
	ended, endErr := c.store.ListAndExpireEndedWorkspaceTrials(ctx)
	if endErr != nil {
		slog.Warn("TrialLifecycleCron: failed expiring elapsed workspace trials", "error", endErr)
		return endErr
	}
	if c.mailer != nil {
		for _, tr := range ended {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			email := strings.TrimSpace(tr.OwnerEmail)
			if email == "" {
				continue
			}
			if mailErr := c.mailer.SendTrialEndedEmail(ctx, email, templates.TrialEndedDetails{
				RecipientName: tr.OwnerName,
				OrgName:       tr.OrgName,
				EndedAt:       tr.EndsAt,
				PRsScanned:    tr.PRsScanned,
				IssuesBlocked: tr.IssuesBlocked,
				UpgradeURL:    upgradeURL,
			}); mailErr != nil {
				slog.Warn("TrialLifecycleCron: failed sending trial ended email", "workspace_id", tr.WorkspaceID, "error", mailErr)
				continue
			}
			_ = c.store.MarkWorkspaceTrialEndedEmailSent(ctx, tr.WorkspaceID)
		}
	}

	return nil
}
