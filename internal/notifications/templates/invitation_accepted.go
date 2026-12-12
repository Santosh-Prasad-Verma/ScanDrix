package templates

import (
	"fmt"
	"html"
	"strings"
)

// InvitationAcceptedDetails notifies a workspace inviter when a teammate accepts their invite.
type InvitationAcceptedDetails struct {
	InviterName  string
	InviteeName  string
	InviteeEmail string
	OrgName      string
	Role         string
	TeamURL      string
}

// RenderInvitationAccepted renders an operational notification when a colleague joins the workspace.
func RenderInvitationAccepted(d InvitationAcceptedDetails) (subject, htmlBody string) {
	safeInviter := safeDisplayName(d.InviterName)
	inviteeDisplay := strings.TrimSpace(d.InviteeName)
	if inviteeDisplay == "" {
		inviteeDisplay = strings.TrimSpace(d.InviteeEmail)
	}
	if inviteeDisplay == "" {
		inviteeDisplay = "Your teammate"
	}

	safeOrg := safeOrgName(d.OrgName)
	subject = fmt.Sprintf("%s joined %s on ScanDrix", inviteeDisplay, strings.TrimSpace(d.OrgName))
	if strings.TrimSpace(d.OrgName) == "" {
		subject = fmt.Sprintf("%s accepted your ScanDrix invitation", inviteeDisplay)
	}
	preview := "A teammate accepted your workspace invitation."

	rows := []InfoRow{
		{Label: "Workspace", Value: strings.TrimSpace(d.OrgName)},
		{Label: "Teammate", Value: inviteeDisplay},
	}
	if strings.TrimSpace(d.InviteeEmail) != "" {
		rows = append(rows, InfoRow{Label: "Email", Value: d.InviteeEmail})
	}
	if strings.TrimSpace(d.Role) != "" {
		rows = append(rows, InfoRow{Label: "Assigned Role", Value: d.Role})
	}

	ctaURL := safeActionURL(d.TeamURL)
	if ctaURL == "" {
		ctaURL = "https://app.scandrix.dev/organization/general"
	}

	content := fmt.Sprintf(`
		<p style="margin: 0 0 14px 0;">Hi <strong>%s</strong>,</p>
		<p style="margin: 0 0 14px 0; color: #cbd5e1; line-height: 1.6;">
			<strong>%s</strong> accepted your invitation and is now active in <strong>%s</strong>.
		</p>
		%s
	`, safeInviter, html.EscapeString(inviteeDisplay), safeOrg, RenderInfoTable(rows))

	htmlBody = RenderBrandLayoutWithOptions(
		preview,
		"Team Invitation Accepted",
		content,
		"Open Team Roster",
		ctaURL,
		"Manage team invitations and notification preferences anytime in workspace settings.",
		EmailLayoutOptions{
			DrixyImage:      DrixyMascotHappyCelebrating,
			DrixyAlt:        "Drixy celebrating",
			ShowUnsubscribe: true,
			PreferencesURL:  "https://app.scandrix.dev/organization/notifications",
		},
	)
	return subject, htmlBody
}
