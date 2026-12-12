package templates_test

import (
	"strings"
	"testing"
	"time"

	"github.com/scandrix/backend/internal/notifications/templates"
)

func TestAllTwelveLifecycleTemplatesRenderSafelyAndEscapeXSS(t *testing.T) {
	xss := `<script>alert("xss")</script>`

	cases := []struct {
		name   string
		render func() (string, string)
	}{
		{
			"password_changed",
			func() (string, string) {
				return templates.RenderPasswordChanged(templates.PasswordChangedDetails{
					RecipientName:  xss,
					IPAddress:      xss,
					Device:         xss,
					ChangedAt:      time.Now().UTC(),
					LockAccountURL: "https://app.scandrix.dev/lock?t=1",
				})
			},
		},
		{
			"sso_status_changed",
			func() (string, string) {
				return templates.RenderSSOStatusChanged(templates.SSOStatusChangedDetails{
					RecipientName: xss,
					OrgName:       xss,
					Protocol:      "SAML " + xss,
					Enabled:       true,
					ActorEmail:    xss,
					Domains:       []string{xss},
					SecurityURL:   "https://app.scandrix.dev/organization/sso",
				})
			},
		},
		{
			"role_or_membership_changed",
			func() (string, string) {
				return templates.RenderRoleOrMembershipChanged(templates.RoleOrMembershipChangedDetails{
					RecipientName: xss,
					OrgName:       xss,
					Action:        xss,
					PreviousRole:  xss,
					NewRole:       xss,
					ActorEmail:    xss,
					SettingsURL:   "https://app.scandrix.dev/organization/general",
				})
			},
		},
		{
			"invitation_accepted",
			func() (string, string) {
				return templates.RenderInvitationAccepted(templates.InvitationAcceptedDetails{
					InviterName:  xss,
					InviteeName:  xss,
					InviteeEmail: xss,
					OrgName:      xss,
					Role:         xss,
					TeamURL:      "https://app.scandrix.dev/organization/general",
				})
			},
		},
		{
			"integration_disconnected",
			func() (string, string) {
				return templates.RenderIntegrationDisconnected(templates.IntegrationDisconnectedDetails{
					RecipientName: xss,
					OrgName:       xss,
					Provider:      xss,
					ActorEmail:    xss,
					Reason:        xss,
					ReconnectURL:  "https://app.scandrix.dev/integrations",
				})
			},
		},
		{
			"subscription_cancelled",
			func() (string, string) {
				return templates.RenderSubscriptionCancelled(templates.SubscriptionCancelledDetails{
					SubscriberName: xss,
					OrgName:        xss,
					PlanTier:       xss,
					EffectiveDate:  time.Now().UTC(),
					Reason:         xss,
					BillingURL:     "https://app.scandrix.dev/billing",
				})
			},
		},
		{
			"refund_issued",
			func() (string, string) {
				return templates.RenderRefundIssued(templates.RefundIssuedDetails{
					SubscriberName:  xss,
					OrgName:         xss,
					AmountFormatted: xss,
					PaymentID:       xss,
					OrderID:         xss,
					Reason:          xss,
					BillingURL:      "https://app.scandrix.dev/billing",
				})
			},
		},
		{
			"license_expiring",
			func() (string, string) {
				return templates.RenderLicenseExpiring(templates.LicenseExpiringDetails{
					RecipientName: xss,
					OrgName:       xss,
					PlanTier:      xss,
					DaysRemaining: 7,
					ExpiresAt:     time.Now().UTC().Add(7 * 24 * time.Hour),
					RenewalURL:    "https://app.scandrix.dev/settings/subscription",
				})
			},
		},
		{
			"seat_reclaimed",
			func() (string, string) {
				return templates.RenderSeatReclaimed(templates.SeatReclaimedDetails{
					RecipientName:  xss,
					OrgName:        xss,
					InactivityDays: 30,
					SeatsURL:       "https://app.scandrix.dev/settings/subscription",
				})
			},
		},
		{
			"email_change_verification",
			func() (string, string) {
				return templates.RenderEmailChangeVerification(templates.EmailChangeVerificationDetails{
					RecipientName:             xss,
					OldEmail:                  xss,
					NewEmail:                  xss,
					VerifyURL:                 "https://app.scandrix.dev/confirm-email?t=1",
					IsSecurityNoticeForOldInbox: false,
				})
			},
		},
		{
			"workspace_deleted",
			func() (string, string) {
				return templates.RenderWorkspaceDeleted(templates.WorkspaceDeletedDetails{
					RecipientName: xss,
					OrgName:       xss,
					ActorEmail:    xss,
					DeletedAt:     time.Now().UTC(),
				})
			},
		},
		{
			"data_export_ready",
			func() (string, string) {
				return templates.RenderDataExportReady(templates.DataExportReadyDetails{
					RecipientName: xss,
					OrgName:       xss,
					ExportType:    xss,
					RecordCount:   42,
					DownloadURL:   "https://app.scandrix.dev/organization/audit-logs",
					ExpiresAt:     time.Now().UTC().Add(24 * time.Hour),
				})
			},
		},
		{
			"trial_started",
			func() (string, string) {
				return templates.RenderTrialStarted(templates.TrialStartedDetails{
					RecipientName:      xss,
					OrgName:            xss,
					PlanTier:           "Team Plan",
					TrialDays:          14,
					TrialEndDate:       time.Now().UTC().Add(14 * 24 * time.Hour),
					IncludedCreditsUSD: 25,
					DashboardURL:       "https://app.scandrix.dev/cockpit",
				})
			},
		},
		{
			"trial_ended",
			func() (string, string) {
				return templates.RenderTrialEnded(templates.TrialEndedDetails{
					RecipientName: xss,
					OrgName:       xss,
					EndedAt:       time.Now().UTC(),
					PRsScanned:    12,
					IssuesBlocked: 3,
					UpgradeURL:    "https://app.scandrix.dev/settings/subscription",
				})
			},
		},
		{
			"credits_purchased",
			func() (string, string) {
				return templates.RenderCreditsPurchased(templates.CreditsPurchasedDetails{
					RecipientName:   xss,
					OrgName:         xss,
					CreditAmountUSD: 25,
					ChargeAmountUSD: 25,
					OrderID:         xss,
					PaymentID:       xss,
					WalletURL:       "https://app.scandrix.dev/byok#scandrix",
				})
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			subj, body := tc.render()
			if strings.TrimSpace(subj) == "" {
				t.Fatalf("%s returned empty subject", tc.name)
			}
			if !strings.Contains(body, "#060812") {
				t.Fatalf("%s missing ScanDrix dark theme background", tc.name)
			}
			if strings.Contains(body, "<script>") {
				t.Fatalf("%s left unescaped <script> tag in HTML body", tc.name)
			}
			if !strings.Contains(body, "&lt;script&gt;") {
				t.Fatalf("%s did not render escaped payload", tc.name)
			}
		})
	}
}
