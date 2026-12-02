package mailer_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/scandrix/backend/internal/auth/mailer"
	"github.com/scandrix/backend/internal/notifications/templates"
)

// TestUnconfiguredSenderFailsEveryPath pins AUDIT_REMEDIATION.md F-04.
//
// With SMTP_HOST unset, NewSender used to return a NoopSender whose methods all
// returned nil. Every email therefore reported success while being discarded:
// a user requesting a password reset saw "check your email" and was locked out
// permanently, and declined-payment and quota alerts vanished with no signal.
//
// Every method must now return ErrSMTPNotConfigured.
func TestUnconfiguredSenderFailsEveryPath(t *testing.T) {
	t.Setenv("RESEND_API_KEY", "")
	ctx := context.Background()
	s := mailer.NewSender(mailer.SMTPConfig{}) // no host or Resend key

	cases := map[string]func() error{
		"password reset": func() error {
			return s.SendPasswordResetEmail(ctx, "u@example.test", "https://x/reset?t=1")
		},
		"password reset details": func() error {
			return s.SendPasswordResetWithDetailsEmail(ctx, "u@example.test", templates.PasswordResetDetails{ResetURL: "https://x/reset?t=1"})
		},
		"email confirmation": func() error {
			return s.SendEmailConfirmation(ctx, "u@example.test", "https://x/confirm?t=1")
		},
		"new user welcome": func() error {
			return s.SendNewUserWelcomeEmail(ctx, "u@example.test", "Alice", "https://x/dash")
		},
		"subscription welcome": func() error {
			return s.SendSubscriptionWelcomeEmail(ctx, "u@example.test", "U", "Org", "pro", 1000, nil, "https://x")
		},
		"payment invoice": func() error {
			return s.SendPaymentInvoiceEmail(ctx, "u@example.test", templates.InvoiceDetails{})
		},
		"payment failed": func() error {
			return s.SendPaymentFailedEmail(ctx, "u@example.test", "U", "Org", "pro", "order-1", "card declined", "https://x/retry")
		},
		"spend limit alert": func() error {
			return s.SendSpendLimitAlertEmail(ctx, "u@example.test", "U", "Org", 90, 900, 1000, "https://x/upgrade")
		},
		"team invite": func() error {
			return s.SendTeamInviteEmail(ctx, "u@example.test", "Inviter", "Org", "member", "https://x/invite")
		},
		"referral invite": func() error {
			return s.SendReferralInviteEmail(ctx, "u@example.test", "Ref", "r@example.test", "https://x/ref")
		},
		"password changed": func() error {
			return s.SendPasswordChangedEmail(ctx, "u@example.test", templates.PasswordChangedDetails{RecipientName: "U", ChangedAt: time.Now()})
		},
		"sso status changed": func() error {
			return s.SendSSOStatusChangedEmail(ctx, "u@example.test", templates.SSOStatusChangedDetails{RecipientName: "U", OrgName: "Org"})
		},
		"role changed": func() error {
			return s.SendRoleOrMembershipChangedEmail(ctx, "u@example.test", templates.RoleOrMembershipChangedDetails{RecipientName: "U", OrgName: "Org"})
		},
		"invitation accepted": func() error {
			return s.SendInvitationAcceptedEmail(ctx, "u@example.test", templates.InvitationAcceptedDetails{InviterName: "U", OrgName: "Org"})
		},
		"integration disconnected": func() error {
			return s.SendIntegrationDisconnectedEmail(ctx, "u@example.test", templates.IntegrationDisconnectedDetails{RecipientName: "U", OrgName: "Org", Provider: "github"})
		},
		"subscription cancelled": func() error {
			return s.SendSubscriptionCancelledEmail(ctx, "u@example.test", templates.SubscriptionCancelledDetails{SubscriberName: "U", OrgName: "Org"})
		},
		"refund issued": func() error {
			return s.SendRefundIssuedEmail(ctx, "u@example.test", templates.RefundIssuedDetails{SubscriberName: "U", OrgName: "Org"})
		},
		"license expiring": func() error {
			return s.SendLicenseExpiringEmail(ctx, "u@example.test", templates.LicenseExpiringDetails{RecipientName: "U", OrgName: "Org", DaysRemaining: 7})
		},
		"seat reclaimed": func() error {
			return s.SendSeatReclaimedEmail(ctx, "u@example.test", templates.SeatReclaimedDetails{RecipientName: "U", OrgName: "Org", InactivityDays: 30})
		},
		"email change verification": func() error {
			return s.SendEmailChangeVerificationEmail(ctx, "u@example.test", templates.EmailChangeVerificationDetails{RecipientName: "U", OldEmail: "a@b.c", NewEmail: "d@b.c"})
		},
		"workspace deleted": func() error {
			return s.SendWorkspaceDeletedEmail(ctx, "u@example.test", templates.WorkspaceDeletedDetails{RecipientName: "U", OrgName: "Org"})
		},
		"data export ready": func() error {
			return s.SendDataExportReadyEmail(ctx, "u@example.test", templates.DataExportReadyDetails{RecipientName: "U", OrgName: "Org", ExportType: "Audit"})
		},
		"trial started": func() error {
			return s.SendTrialStartedEmail(ctx, "u@example.test", templates.TrialStartedDetails{RecipientName: "U", OrgName: "Org", TrialDays: 14})
		},
		"trial expiring": func() error {
			return s.SendTrialExpiringEmail(ctx, "u@example.test", templates.TrialExpiringDetails{RecipientName: "U", OrgName: "Org", DaysRemaining: 3})
		},
		"trial ended": func() error {
			return s.SendTrialEndedEmail(ctx, "u@example.test", templates.TrialEndedDetails{RecipientName: "U", OrgName: "Org"})
		},
		"credits purchased": func() error {
			return s.SendCreditsPurchasedEmail(ctx, "u@example.test", templates.CreditsPurchasedDetails{RecipientName: "U", OrgName: "Org", CreditAmountUSD: 25})
		},
		"checkout cancelled": func() error {
			return s.SendCheckoutCancelledEmail(ctx, "u@example.test", templates.CheckoutCancelledDetails{RecipientName: "U", OrgName: "Org", PlanTier: "Teams Plan"})
		},
	}

	for name, send := range cases {
		t.Run(name, func(t *testing.T) {
			err := send()
			if err == nil {
				t.Fatalf("%s reported success with no SMTP configured", name)
			}
			if !errors.Is(err, mailer.ErrSMTPNotConfigured) {
				t.Fatalf("%s: expected ErrSMTPNotConfigured, got %v", name, err)
			}
		})
	}
}

// TestNewSenderIsNeverTheRecordingSender asserts the factory can never return a
// sender that swallows messages in a live deployment.
func TestNewSenderIsNeverTheRecordingSender(t *testing.T) {
	t.Setenv("RESEND_API_KEY", "")
	s := mailer.NewSender(mailer.SMTPConfig{})
	if _, isNoop := s.(*mailer.NoopSender); isNoop {
		t.Fatalf("NewSender returned a recording sender for an unconfigured host; " +
			"that silently discards transactional email (AUDIT F-04)")
	}

	configured := mailer.NewSender(mailer.SMTPConfig{Host: "smtp.example.test", Port: 587, From: "a@b.test"})
	if _, isNoop := configured.(*mailer.NoopSender); isNoop {
		t.Fatalf("NewSender returned a recording sender even with a host configured")
	}
}
