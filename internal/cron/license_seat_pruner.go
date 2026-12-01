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
			for _, rec := range reclaimed {
				if strings.TrimSpace(rec.Email) == "" {
					continue
				}
				_ = p.mailer.SendSeatReclaimedEmail(ctx, rec.Email, templates.SeatReclaimedDetails{
					RecipientName:  rec.DisplayName,
					OrgName:        rec.WorkspaceName,
					InactivityDays: p.inactivityDays,
					SeatsURL:       baseURL + "/settings/subscription",
				})
			}
		}
	}

	if p.mailer != nil {
		if expiring, expErr := p.repo.ListExpiringLicenses(ctx, 7); expErr == nil {
			for _, notice := range expiring {
				if strings.TrimSpace(notice.OwnerEmail) == "" {
					continue
				}
				_ = p.mailer.SendLicenseExpiringEmail(ctx, notice.OwnerEmail, templates.LicenseExpiringDetails{
					RecipientName: notice.OwnerName,
					OrgName:       notice.WorkspaceName,
					PlanTier:      notice.PlanTier,
					DaysRemaining: notice.DaysRemaining,
					ExpiresAt:     notice.ExpiresAt,
					RenewalURL:    baseURL + "/settings/subscription",
				})
			}
		}
	}
	return nil
}
