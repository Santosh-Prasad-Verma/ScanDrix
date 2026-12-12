package templates

import (
	"fmt"
	"html"
	"strings"
	"time"
)

// LicenseExpiringDetails notifies workspace owners ahead of a license expiration date.
type LicenseExpiringDetails struct {
	RecipientName string
	OrgName       string
	PlanTier      string
	DaysRemaining int
	ExpiresAt     time.Time
	RenewalURL    string
}

// RenderLicenseExpiring renders a renewal reminder email before a workspace license expires.
func RenderLicenseExpiring(d LicenseExpiringDetails) (subject, htmlBody string) {
	safeName := safeDisplayName(d.RecipientName)
	safeOrg := safeOrgName(d.OrgName)
	tier := strings.TrimSpace(d.PlanTier)
	if tier == "" {
		tier = "Enterprise"
	}

	subject = fmt.Sprintf("Action required: %s license expires in %d days", strings.TrimSpace(d.OrgName), d.DaysRemaining)
	if strings.TrimSpace(d.OrgName) == "" {
		subject = fmt.Sprintf("Action required: ScanDrix license expires in %d days", d.DaysRemaining)
	}
	preview := "Renew your workspace license to avoid service interruption."

	rows := []InfoRow{
		{Label: "Workspace", Value: strings.TrimSpace(d.OrgName)},
		{Label: "Plan Tier", Value: tier},
		{Label: "Days Remaining", Value: fmt.Sprintf("%d days", d.DaysRemaining)},
		{Label: "Expires On", Value: safeFormatUTC(d.ExpiresAt)},
	}

	ctaURL := safeActionURL(d.RenewalURL)
	if ctaURL == "" {
		ctaURL = "https://app.scandrix.dev/settings/subscription"
	}

	content := fmt.Sprintf(`
		<p style="margin: 0 0 14px 0;">Hi <strong>%s</strong>,</p>
		<p style="margin: 0 0 14px 0; color: #cbd5e1; line-height: 1.6;">
			Your <strong>%s</strong> workspace license for <strong>%s</strong> expires in <strong>%d days</strong>. Renew ahead of expiration so automated PR reviews, seats, and enterprise policies continue uninterrupted.
		</p>
		%s
	`, safeName, html.EscapeString(tier), safeOrg, d.DaysRemaining, RenderInfoTable(rows))

	htmlBody = RenderBrandLayoutWithOptions(
		preview,
		"Workspace License Renewal Reminder",
		content,
		"Renew License",
		ctaURL,
		"Adjust billing & renewal reminders anytime in workspace notifications.",
		EmailLayoutOptions{
			DrixyImage:      DrixyMascotCuriousLooking,
			DrixyAlt:        "Drixy renewal notice",
			ShowUnsubscribe: true,
			PreferencesURL:  "https://app.scandrix.dev/organization/notifications",
		},
	)
	return subject, htmlBody
}
