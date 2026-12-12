package templates

import (
	"fmt"
	"strings"
)

// SeatReclaimedDetails notifies a developer or admin when an inactive license seat is reclaimed.
type SeatReclaimedDetails struct {
	RecipientName  string
	OrgName        string
	InactivityDays int
	SeatsURL       string
}

// RenderSeatReclaimed renders a friendly notice that an idle license seat returned to the pool.
func RenderSeatReclaimed(d SeatReclaimedDetails) (subject, htmlBody string) {
	safeName := safeDisplayName(d.RecipientName)
	safeOrg := safeOrgName(d.OrgName)

	subject = fmt.Sprintf("ScanDrix seat reclaimed in %s", strings.TrimSpace(d.OrgName))
	if strings.TrimSpace(d.OrgName) == "" {
		subject = "ScanDrix developer seat reclaimed"
	}
	preview := "An inactive developer seat was returned to your workspace license pool."

	rows := []InfoRow{
		{Label: "Workspace", Value: strings.TrimSpace(d.OrgName)},
		{Label: "Inactivity Window", Value: fmt.Sprintf("%d days", d.InactivityDays)},
	}

	ctaURL := safeActionURL(d.SeatsURL)
	if ctaURL == "" {
		ctaURL = "https://app.scandrix.dev/settings/subscription"
	}

	content := fmt.Sprintf(`
		<p style="margin: 0 0 14px 0;">Hi <strong>%s</strong>,</p>
		<p style="margin: 0 0 14px 0; color: #cbd5e1; line-height: 1.6;">
			Due to <strong>%d days</strong> of inactivity in <strong>%s</strong>, your assigned developer license seat was automatically returned to the workspace pool.
		</p>
		%s
		<p style="margin: 14px 0 0 0; font-size: 13px; color: #94a3b8; line-height: 1.5;">
			Need your seat back or want auto-retain enabled? A workspace administrator can reassign a seat immediately.
		</p>
	`, safeName, d.InactivityDays, safeOrg, RenderInfoTable(rows))

	htmlBody = RenderBrandLayoutWithOptions(
		preview,
		"Developer License Seat Reclaimed",
		content,
		"Manage License Seats",
		ctaURL,
		"Manage license seat notification settings in your workspace.",
		EmailLayoutOptions{
			DrixyImage:      DrixyMascotCoffeeBreak,
			DrixyAlt:        "Drixy idle seat",
			ShowUnsubscribe: true,
			PreferencesURL:  "https://app.scandrix.dev/organization/notifications",
		},
	)
	return subject, htmlBody
}
