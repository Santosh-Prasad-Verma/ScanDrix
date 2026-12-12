package templates

import (
	"fmt"
	"strings"
	"time"
)

// TrialEndedDetails contains metadata for the notification sent when a workspace trial ends.
type TrialEndedDetails struct {
	RecipientName string
	OrgName       string
	EndedAt       time.Time
	PRsScanned    int
	IssuesBlocked int
	UpgradeURL    string
}

// RenderTrialEnded renders the confirmation email sent when a workspace's free trial has ended.
func RenderTrialEnded(d TrialEndedDetails) (subject, htmlBody string) {
	safeName := safeDisplayName(d.RecipientName)
	safeOrg := safeOrgName(d.OrgName)

	subject = fmt.Sprintf("Your ScanDrix Free Trial for %s has ended", strings.TrimSpace(d.OrgName))
	if strings.TrimSpace(d.OrgName) == "" {
		subject = "Your ScanDrix Free Trial has ended"
	}
	preview := "Your free trial has concluded. Upgrade to Teams Plan anytime to restore paid features."

	endedStr := safeFormatUTC(d.EndedAt)
	rows := []InfoRow{
		{Label: "Workspace", Value: strings.TrimSpace(d.OrgName)},
		{Label: "Ended On", Value: endedStr},
		{Label: "Current Plan", Value: "Trial Ended (Cloud — Upgrade or Self-Host)"},
	}
	if d.PRsScanned > 0 || d.IssuesBlocked > 0 {
		rows = append(rows, InfoRow{
			Label: "Trial Activity",
			Value: fmt.Sprintf("%d PRs reviewed · %d issues caught", d.PRsScanned, d.IssuesBlocked),
		})
	}

	ctaURL := safeActionURL(d.UpgradeURL)
	if ctaURL == "" {
		ctaURL = "https://app.scandrix.dev/settings/subscription"
	}

	content := fmt.Sprintf(`
		<p style="margin: 0 0 14px 0;">Hi <strong>%s</strong>,</p>
		<p style="margin: 0 0 14px 0; color: #cbd5e1; line-height: 1.6;">
			Your ScanDrix Cloud trial for <strong>%s</strong> has ended. Automated pull request reviews on ScanDrix Cloud are paused until you upgrade to <strong>Teams</strong> or <strong>Enterprise</strong>. All existing workspaces, rules, and historical findings remain intact.
		</p>
		%s
		<p style="margin: 14px 0 0 0; font-size: 13px; color: #94a3b8; line-height: 1.5;">
			Want to continue on ScanDrix Cloud? Upgrade to the Teams Plan ($10/dev/mo, or $8 billed annually). Prefer running for free on your own servers with your own AI API key? Deploy <strong>ScanDrix Community Edition (Self-Hosted, BYOK)</strong> anytime via Docker Compose or Kubernetes.
		</p>
	`, safeName, safeOrg, RenderInfoTable(rows))

	htmlBody = RenderBrandLayoutWithOptions(
		preview,
		"Your ScanDrix Free Trial Has Ended",
		content,
		"Upgrade to Teams Plan",
		ctaURL,
		"Manage billing emails anytime in workspace notification settings.",
		EmailLayoutOptions{
			DrixyImage:      DrixyMascotCuriousLooking,
			DrixyAlt:        "Drixy Trial Ended",
			ShowUnsubscribe: true,
			PreferencesURL:  "https://app.scandrix.dev/organization/notifications",
		},
	)
	return subject, htmlBody
}
