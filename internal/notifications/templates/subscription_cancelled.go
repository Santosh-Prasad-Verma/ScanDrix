package templates

import (
	"fmt"
	"html"
	"strings"
	"time"
)

// SubscriptionCancelledDetails describes cancellation or halt of a paid workspace subscription.
type SubscriptionCancelledDetails struct {
	SubscriberName string
	OrgName        string
	PlanTier       string
	EffectiveDate  time.Time
	Reason         string
	BillingURL     string
}

// RenderSubscriptionCancelled renders a mandatory billing confirmation when a subscription ends.
func RenderSubscriptionCancelled(d SubscriptionCancelledDetails) (subject, htmlBody string) {
	safeName := safeDisplayName(d.SubscriberName)
	safeOrg := safeOrgName(d.OrgName)
	tier := strings.TrimSpace(d.PlanTier)
	if tier == "" {
		tier = "Paid Plan"
	}

	subject = fmt.Sprintf("ScanDrix subscription cancelled (%s)", tier)
	preview := "Confirmation of your workspace subscription cancellation."

	rows := []InfoRow{
		{Label: "Workspace", Value: strings.TrimSpace(d.OrgName)},
		{Label: "Plan Tier", Value: tier},
		{Label: "Effective Date", Value: safeFormatUTC(d.EffectiveDate)},
	}
	if strings.TrimSpace(d.Reason) != "" {
		rows = append(rows, InfoRow{Label: "Reason", Value: d.Reason})
	}

	ctaURL := safeActionURL(d.BillingURL)
	if ctaURL == "" {
		ctaURL = "https://app.scandrix.dev/settings/billing"
	}

	content := fmt.Sprintf(`
		<p style="margin: 0 0 14px 0;">Hi <strong>%s</strong>,</p>
		<p style="margin: 0 0 14px 0; color: #cbd5e1; line-height: 1.6;">
			The <strong>%s</strong> subscription for <strong>%s</strong> has been cancelled or halted. Paid seat allocations and enterprise gates will adjust once the current period closes.
		</p>
		%s
		<p style="margin: 14px 0 0 0; font-size: 13px; color: #94a3b8; line-height: 1.5;">
			Your repositories and historical audit records remain intact. You can reactivate your subscription anytime from Billing.
		</p>
	`, safeName, html.EscapeString(tier), safeOrg, RenderInfoTable(rows))

	htmlBody = RenderBrandLayoutWithOptions(
		preview,
		"Workspace Subscription Cancelled",
		content,
		"View Billing & Plans",
		ctaURL,
		"Mandatory workspace billing confirmation.",
		EmailLayoutOptions{
			DrixyImage:      DrixyMascotHuggingKnees,
			DrixyAlt:        "Drixy waiting",
			ShowUnsubscribe: false,
		},
	)
	return subject, htmlBody
}
