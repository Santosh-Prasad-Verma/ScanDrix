package cron

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/auth/mailer"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/notifications/templates"
)

type billingLifecycleStore interface {
	ExecuteScheduledDowngradesAndDunning(ctx context.Context) (int, error)
	ListExpiringLicenses(ctx context.Context, withinDays int) ([]database.ExpiringLicenseNotice, error)
	MarkLicenseExpiringEmailSent(ctx context.Context, wsID uuid.UUID) (bool, error)
}

type stagedBillingLifecycleStore interface {
	ListExpiringLicensesByStage(ctx context.Context, maxDays int) ([]database.ExpiringLicenseNotice, error)
	MarkLicenseRenewalStageSent(ctx context.Context, wsID uuid.UUID, stage int) (bool, error)
}

// BillingLifecycleCron executes period-end scheduled downgrades, finalizes expired
// dunning grace periods, and dispatches renewal reminders for expiring paid subscriptions.
type BillingLifecycleCron struct {
	repo     billingLifecycleStore
	mailer   mailer.EmailSender
	baseURL  string
	interval time.Duration
}

// NewBillingLifecycleCron constructs a scheduled billing lifecycle cron job.
func NewBillingLifecycleCron(repo billingLifecycleStore, interval time.Duration) *BillingLifecycleCron {
	if interval <= 0 {
		interval = 15 * time.Minute
	}
	return &BillingLifecycleCron{
		repo:     repo,
		interval: interval,
	}
}

// WithMailer attaches SMTP delivery and frontend URL for renewal reminders.
func (c *BillingLifecycleCron) WithMailer(sender mailer.EmailSender, appBaseURL string) *BillingLifecycleCron {
	if c != nil {
		c.mailer = sender
		c.baseURL = strings.TrimRight(strings.TrimSpace(appBaseURL), "/")
	}
	return c
}

func (c *BillingLifecycleCron) Name() string {
	return "BillingLifecycleCron"
}

func (c *BillingLifecycleCron) Interval() time.Duration {
	return c.interval
}

func (c *BillingLifecycleCron) Run(ctx context.Context) error {
	if c.repo == nil {
		return nil
	}

	if processed, err := c.repo.ExecuteScheduledDowngradesAndDunning(ctx); err != nil {
		slog.Warn("BillingLifecycleCron failed processing scheduled downgrades / expired grace windows", "error", err)
	} else if processed > 0 {
		slog.Info("BillingLifecycleCron finalized scheduled downgrades / expired grace windows", "count", processed)
	}

	if c.mailer == nil {
		return nil
	}
	var expiring []database.ExpiringLicenseNotice
	var err error
	stagedStore, useStaged := c.repo.(stagedBillingLifecycleStore)
	if useStaged {
		expiring, err = stagedStore.ListExpiringLicensesByStage(ctx, 7)
	} else {
		expiring, err = c.repo.ListExpiringLicenses(ctx, 3)
	}
	if err != nil {
		slog.Warn("BillingLifecycleCron failed listing expiring paid licenses", "error", err)
		return nil
	}
	billingURL := c.baseURL + "/settings/subscription"
	if c.baseURL == "" {
		billingURL = "https://app.scandrix.dev/settings/subscription"
	}
	for _, n := range expiring {
		if strings.TrimSpace(n.OwnerEmail) == "" {
			continue
		}
		var claimed bool
		var claimErr error
		if useStaged && n.TargetStage > 0 {
			claimed, claimErr = stagedStore.MarkLicenseRenewalStageSent(ctx, n.WorkspaceID, n.TargetStage)
		} else {
			claimed, claimErr = c.repo.MarkLicenseExpiringEmailSent(ctx, n.WorkspaceID)
		}
		if claimErr != nil || !claimed {
			continue
		}
		ownerName := strings.TrimSpace(n.OwnerName)
		if ownerName == "" {
			ownerName = strings.Split(n.OwnerEmail, "@")[0]
		}
		if mailErr := c.mailer.SendLicenseExpiringEmail(
			ctx,
			n.OwnerEmail,
			templates.LicenseExpiringDetails{
				RecipientName: ownerName,
				OrgName:       n.WorkspaceName,
				PlanTier:      n.PlanTier,
				DaysRemaining: n.DaysRemaining,
				ExpiresAt:     n.ExpiresAt,
				RenewalURL:    billingURL,
			},
		); mailErr != nil {
			slog.Warn("billing.email.license_expiring_failed", "workspace_id", n.WorkspaceID, "error", mailErr)
		}
	}
	return nil
}
