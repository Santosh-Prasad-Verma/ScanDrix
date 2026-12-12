package templates

import (
	"fmt"
	"html"
	"time"
)

// TrialExpiringDetails contains metrics and trial expiration information.
type TrialExpiringDetails struct {
	RecipientName string
	OrgName       string
	DaysRemaining int       // e.g. 3
	TrialEndDate  time.Time
	PRsScanned    int       // e.g. 64
	IssuesBlocked int       // e.g. 9
	HoursSaved    float64   // e.g. 14.2
	UpgradeURL    string
}

// RenderTrialExpiring renders a clean reminder when a workspace free trial is expiring soon.
func RenderTrialExpiring(d TrialExpiringDetails) (subject, htmlBody string) {
	name := d.RecipientName
	if name == "" {
		name = "there"
	}
	safeName := html.EscapeString(name)
	safeOrg := html.EscapeString(d.OrgName)

	days := d.DaysRemaining
	if days <= 0 {
		days = 3
	}

	dayWord := "Days"
	dayLower := "days"
	if days == 1 {
		dayWord = "Day"
		dayLower = "day"
	}

	subject = fmt.Sprintf("%d %s Remaining: Keep your ScanDrix security gates active", days, dayWord)
	preview := fmt.Sprintf("Your ScanDrix Teams trial for %s expires in %d %s.", safeOrg, days, dayLower)

	endDateStr := fmt.Sprintf("in %d %s", days, dayLower)
	if !d.TrialEndDate.IsZero() {
		endDateStr = d.TrialEndDate.UTC().Format("Jan 02, 2006")
	}

	statsParagraph := ""
	if d.PRsScanned > 0 || d.IssuesBlocked > 0 || d.HoursSaved > 0 {
		statsParagraph = fmt.Sprintf(
			`<p style="margin: 0 0 14px 0; color: #cbd5e1; line-height: 1.6;">During your trial, Drixy reviewed <strong>%d Pull Requests Scanned</strong> and caught <strong>%d security issues</strong>, saving your team approximately <strong>%.1f hrs</strong> of review time.</p>`,
			d.PRsScanned, d.IssuesBlocked, d.HoursSaved,
		)
	}

	content := fmt.Sprintf(`
		<p style="margin: 0 0 14px 0;">Hi <strong>%s</strong>,</p>
		<p style="margin: 0 0 14px 0; color: #cbd5e1; line-height: 1.6;">Your free trial of the ScanDrix Teams Plan for <strong>%s</strong> ends on <strong>%s</strong> (%d %s remaining).</p>
		%s
		<p style="margin: 0; font-size: 13px; color: #94a3b8; line-height: 1.5;">Upgrade to ScanDrix Teams ($10/dev/month, or $8 billed annually) to keep Custom Agents, Heavy Mode, Ultra Review, and Cockpit active.</p>
	`, safeName, safeOrg, html.EscapeString(endDateStr), days, dayLower, statsParagraph)

	htmlBody = RenderBrandLayoutWithOptions(preview, "Your ScanDrix trial is ending soon", content, "Upgrade to ScanDrix Teams", d.UpgradeURL, "", EmailLayoutOptions{
		DrixyImage:      DrixyMascotHuggingKnees,
		DrixyAlt:        "Drixy Trial Notice",
		ShowUnsubscribe: true,
	})
	return subject, htmlBody
}
