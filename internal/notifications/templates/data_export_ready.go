package templates

import (
	"fmt"
	"html"
	"strings"
	"time"
)

// DataExportReadyDetails captures compliance archive / fine-tuning export completion details.
type DataExportReadyDetails struct {
	RecipientName string
	OrgName       string
	ExportType    string
	RecordCount   int
	DownloadURL   string
	ExpiresAt     time.Time
}

// RenderDataExportReady renders an operational notice when an audit log or training dataset export finishes.
func RenderDataExportReady(d DataExportReadyDetails) (subject, htmlBody string) {
	safeName := safeDisplayName(d.RecipientName)
	safeOrg := safeOrgName(d.OrgName)
	exportType := strings.TrimSpace(d.ExportType)
	if exportType == "" {
		exportType = "Workspace Export"
	}

	subject = fmt.Sprintf("Your %s export for %s is ready", exportType, strings.TrimSpace(d.OrgName))
	if strings.TrimSpace(d.OrgName) == "" {
		subject = fmt.Sprintf("Your %s export is ready", exportType)
	}
	preview := "Your requested workspace export is ready for download."

	rows := []InfoRow{
		{Label: "Workspace", Value: strings.TrimSpace(d.OrgName)},
		{Label: "Export Type", Value: exportType},
		{Label: "Record Count", Value: fmt.Sprintf("%d", d.RecordCount)},
		{Label: "Available Until", Value: safeFormatUTC(d.ExpiresAt)},
	}

	ctaURL := safeActionURL(d.DownloadURL)
	if ctaURL == "" {
		ctaURL = "https://app.scandrix.dev/organization/audit-logs"
	}

	content := fmt.Sprintf(`
		<p style="margin: 0 0 14px 0;">Hi <strong>%s</strong>,</p>
		<p style="margin: 0 0 14px 0; color: #cbd5e1; line-height: 1.6;">
			Your <strong>%s</strong> export for <strong>%s</strong> has finished generating (%d records) and is ready to review.
		</p>
		%s
	`, safeName, html.EscapeString(exportType), safeOrg, d.RecordCount, RenderInfoTable(rows))

	htmlBody = RenderBrandLayoutWithOptions(
		preview,
		"Workspace Data Export Ready",
		content,
		"Download Export",
		ctaURL,
		"Manage workspace export and notification preferences in Settings.",
		EmailLayoutOptions{
			DrixyImage:      DrixyMascotInBoxUnboxing,
			DrixyAlt:        "Drixy export ready",
			ShowUnsubscribe: true,
			PreferencesURL:  "https://app.scandrix.dev/organization/notifications",
		},
	)
	return subject, htmlBody
}
