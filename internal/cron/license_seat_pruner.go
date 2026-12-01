package cron

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/scandrix/backend/internal/auth/mailer"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/notifications/templates"
)

// LicenseSeatPruner reclaims license seats from inactive organization members and alerts on expiring licenses.
type LicenseSeatPruner struct {
	repo           *database.Repository
	mailer         mailer.EmailSender
	appBaseURL     string
	interval       time.Duration
	inactivityDays int
}

// NewLicenseSeatPruner creates an inactive seat pruner (default: checks every 24h for members inactive > 30 days).
func NewLicenseSeatPruner(repo *database.Repository, interval time.Duration, inactivityDays int) *LicenseSeatPruner {
	if interval <= 0 {
		interval = 24 * time.Hour
	}
	if inactivityDays <= 0 {
		inactivityDays = 30
	}
	return &LicenseSeatPruner{
		repo:           repo,
		interval:       interval,
		inactivityDays: inactivityDays,
	}
}

// WithMailer configures email notifications for reclaimed seats and expiring workspace licenses.
func (p *LicenseSeatPruner) WithMailer(sender mailer.EmailSender, appBaseURL string) *LicenseSeatPruner {
	if p != nil {
		p.mailer = sender
		p.appBaseURL = strings.TrimRight(strings.TrimSpace(appBaseURL), "/")
	}
	return p
}

func (p *LicenseSeatPruner) Name() string {
	return "LicenseSeatPruner"
}

func (p *LicenseSeatPruner) Interval() time.Duration {
	return p.interval
}

func (p *LicenseSeatPruner) Run(ctx context.Context) error {
	if p.repo == nil {
		return nil
	}

	reclaimed, err := p.repo.PruneInactiveLicenseSeatsWithDetails(ctx, p.inactivityDays)
	if err != nil {
		return fmt.Errorf("license seat pruner failed: %w", err)
	}

	baseURL := p.appBaseURL
	if baseURL == "" {
		baseURL = "https://app.scandrix.dev"
	}

	if len(reclaimed) > 0 {
		slog.Info("Inactive license seats pruned and reclaimed", "pruned_count", len(reclaimed), "inactivity_days", p.inactivityDays)
		if p.mailer != nil {
			notified := make(map[string]bool)
			for _, rec := range reclaimed {
				email := strings.ToLower(strings.TrimSpace(rec.Email))
				if email == "" || notified[email] {
					continue
				}
				notified[email] = true
				if mailErr := p.mailer.SendSeatReclaimedEmail(ctx, rec.Email, templates.SeatReclaimedDetails{
					RecipientName:  rec.DisplayName,
					OrgName:        rec.WorkspaceName,
					InactivityDays: p.inactivityDays,
					SeatsURL:       baseURL + "/settings/subscription",
				}); mailErr != nil {
					slog.Warn("LicenseSeatPruner: failed sending seat reclaimed email",
						"workspace_name", rec.WorkspaceName,
						"recipient", rec.Email,
						"error", mailErr,
					)
				}
			}
		}
	}

	if p.mailer != nil {
		expiring, expErr := p.repo.ListExpiringLicenses(ctx, 7)
		if expErr != nil {
			slog.Warn("LicenseSeatPruner: failed listing expiring licenses", "error", expErr)
		} else {
			for _, notice := range expiring {
				if strings.TrimSpace(notice.OwnerEmail) == "" {
					continue
				}
				if mailErr := p.mailer.SendLicenseExpiringEmail(ctx, notice.OwnerEmail, templates.LicenseExpiringDetails{
					RecipientName: notice.OwnerName,
					OrgName:       notice.WorkspaceName,
					PlanTier:      notice.PlanTier,
					DaysRemaining: notice.DaysRemaining,
					ExpiresAt:     notice.ExpiresAt,
					RenewalURL:    baseURL + "/settings/subscription",
				}); mailErr != nil {
					slog.Warn("LicenseSeatPruner: failed sending license expiring email",
						"workspace_id", notice.WorkspaceID,
						"error", mailErr,
					)
					continue
				}
				if _, markErr := p.repo.MarkLicenseExpiringEmailSent(ctx, notice.WorkspaceID); markErr != nil {
					slog.Warn("LicenseSeatPruner: failed marking expiring email sent",
						"workspace_id", notice.WorkspaceID,
						"error", markErr,
					)
				}
			}
		}
	}
	return nil
}
