package channels_test

import (
	"strings"
	"testing"

	"github.com/scandrix/backend/internal/notifications/domain/catalog"
	"github.com/scandrix/backend/internal/notifications/infrastructure/adapters/channels"
)

func TestEmailTemplateRegistryResolvesAllLifecycleEventsSafely(t *testing.T) {
	reg := channels.NewEmailTemplateRegistry("https://app.scandrix.dev")
	xss := `<script>alert("xss")</script>`

	events := []catalog.Event{
		catalog.EventAuthPasswordChanged,
		catalog.EventAuthEmailChangeRequested,
		catalog.EventSSOStatusChanged,
		catalog.EventTeamInvitationAccepted,
		catalog.EventIntegrationDisconnected,
		catalog.EventBillingSubscriptionCancelled,
		catalog.EventBillingRefundIssued,
		catalog.EventBillingLicenseExpiring,
		catalog.EventBillingSeatReclaimed,
		catalog.EventOrgWorkspaceDeleted,
		catalog.EventComplianceDataExportReady,
		catalog.EventOrgMemberRemoved,
		catalog.EventOrgRoleChanged,
	}

	payload := map[string]interface{}{
		"recipientName":    xss,
		"inviterName":      xss,
		"inviteeName":      xss,
		"inviteeEmail":     xss,
		"organizationName": xss,
		"actorEmail":       xss,
		"provider":         xss,
		"planTier":         xss,
		"amountFormatted":  xss,
		"exportType":       xss,
		"oldEmail":         xss,
		"newEmail":         xss,
		"previousRole":     xss,
		"newRole":          xss,
	}

	for _, ev := range events {
		t.Run(string(ev), func(t *testing.T) {
			res := reg.ResolveEmail(ev, payload)
			if res == nil {
				t.Fatalf("expected resolved email for %s", ev)
			}
			if strings.TrimSpace(res.Subject) == "" || strings.TrimSpace(res.HTML) == "" {
				t.Fatalf("empty subject or HTML for %s", ev)
			}
			if strings.Contains(res.HTML, "<script>") {
				t.Fatalf("unescaped script tag in %s HTML", ev)
			}
			if !strings.Contains(res.HTML, "&lt;script&gt;") {
				t.Fatalf("expected escaped XSS payload in %s HTML", ev)
			}
		})
	}
}
