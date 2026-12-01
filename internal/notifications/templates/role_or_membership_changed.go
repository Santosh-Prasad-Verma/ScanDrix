package templates

import (
	"fmt"
	"html"
	"strings"
)

// RoleOrMembershipChangedDetails holds details about an RBAC role change or membership update.
type RoleOrMembershipChangedDetails struct {
	RecipientName string
	OrgName       string
	Action        string
	PreviousRole  string
	NewRole       string
	ActorEmail    string
	SettingsURL   string
}

// RenderRoleOrMembershipChanged renders a mandatory workspace access-control change email.
func RenderRoleOrMembershipChanged(d RoleOrMembershipChangedDetails) (subject, htmlBody string) {
	safeName := safeDisplayName(d.RecipientName)
	safeOrg := safeOrgName(d.OrgName)
	action := strings.TrimSpace(d.Action)
	if action == "" {
		action = "updated"
	}

	subject = "Workspace permissions update on ScanDrix"
	preview := fmt.Sprintf("Your access permissions in %s were updated.", strings.TrimSpace(d.OrgName))

	rows := []InfoRow{
		{Label: "Workspace", Value: strings.TrimSpace(d.OrgName)},
		{Label: "Action", Value: action},
	}
	if strings.TrimSpace(d.PreviousRole) != "" {
		rows = append(rows, InfoRow{Label: "Previous Role", Value: d.PreviousRole})
	}
	if strings.TrimSpace(d.NewRole) != "" {
		rows = append(rows, InfoRow{Label: "New Role", Value: d.NewRole})
	}
	if strings.TrimSpace(d.ActorEmail) != "" {
		rows = append(rows, InfoRow{Label: "Updated By", Value: d.ActorEmail})
	}

	ctaURL := safeActionURL(d.SettingsURL)
	if ctaURL == "" {
		ctaURL = "https://app.scandrix.dev/organization/general"
	}

	content := fmt.Sprintf(`
		<p style="margin: 0 0 14px 0;">Hi <strong>%s</strong>,</p>
		<p style="margin: 0 0 14px 0; color: #cbd5e1; line-height: 1.6;">
			Your membership or role permissions in <strong>%s</strong> were updated (<strong>%s</strong>).
		</p>
		%s
		<p style="margin: 14px 0 0 0; font-size: 13px; color: #94a3b8; line-height: 1.5;">
			If you believe this permission change was made in error, please reach out to your workspace administrator.
		</p>
	`, safeName, safeOrg, html.EscapeString(action), RenderInfoTable(rows))

	htmlBody = RenderBrandLayoutWithOptions(
		preview,
		"Workspace Access & Role Update",
		content,
		"View Workspace Access",
		ctaURL,
		"Mandatory workspace access notification.",
		EmailLayoutOptions{
			DrixyImage:      DrixyMascotStandingReady,
			DrixyAlt:        "Drixy RBAC",
			ShowUnsubscribe: false,
		},
	)
	return subject, htmlBody
}
