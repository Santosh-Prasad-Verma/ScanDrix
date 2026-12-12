package templates

import (
	"fmt"
	"strings"
	"time"
)

// WorkspaceDeletedDetails captures confirmation details after permanent workspace deletion.
type WorkspaceDeletedDetails struct {
	RecipientName string
	OrgName       string
	ActorEmail    string
	DeletedAt     time.Time
}

// RenderWorkspaceDeleted renders a mandatory security confirmation when a workspace is permanently deleted.
func RenderWorkspaceDeleted(d WorkspaceDeletedDetails) (subject, htmlBody string) {
	safeName := safeDisplayName(d.RecipientName)
	safeOrg := safeOrgName(d.OrgName)

	subject = fmt.Sprintf("Workspace deleted: %s", strings.TrimSpace(d.OrgName))
	if strings.TrimSpace(d.OrgName) == "" {
		subject = "Your ScanDrix workspace was deleted"
	}
	preview := "Confirmation of permanent workspace removal, revoked tokens, and cleanup."

	rows := []InfoRow{
		{Label: "Deleted Workspace", Value: strings.TrimSpace(d.OrgName)},
		{Label: "Deleted At", Value: safeFormatUTC(d.DeletedAt)},
	}
	if strings.TrimSpace(d.ActorEmail) != "" {
		rows = append(rows, InfoRow{Label: "Initiated By", Value: d.ActorEmail})
	}

	content := fmt.Sprintf(`
		<p style="margin: 0 0 14px 0;">Hi <strong>%s</strong>,</p>
		<p style="margin: 0 0 14px 0; color: #cbd5e1; line-height: 1.6;">
			Your ScanDrix workspace <strong>%s</strong> has been permanently deleted. Connected repositories, workspace API keys, webhooks, and review telemetry for this tenant have been deactivated.
		</p>
		%s
		<p style="margin: 14px 0 0 0; font-size: 13px; color: #94a3b8; line-height: 1.5;">
			If this deletion was unauthorized, contact support@scandrix.dev immediately with your audit timestamp.
		</p>
	`, safeName, safeOrg, RenderInfoTable(rows))

	htmlBody = RenderBrandLayoutWithOptions(
		preview,
		"Workspace Permanently Deleted",
		content,
		"Contact Support",
		"https://www.scandrix.dev",
		"Mandatory workspace audit notice.",
		EmailLayoutOptions{
			DrixyImage:      DrixyMascotStandingReady,
			DrixyAlt:        "Drixy audit record",
			ShowUnsubscribe: false,
		},
	)
	return subject, htmlBody
}
