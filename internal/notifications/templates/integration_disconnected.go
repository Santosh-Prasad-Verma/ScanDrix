package templates

import (
	"fmt"
	"html"
	"strings"
)

// IntegrationDisconnectedDetails describes when an SCM or PM integration loses connection or is removed.
type IntegrationDisconnectedDetails struct {
	RecipientName string
	OrgName       string
	Provider      string
	ActorEmail    string
	Reason        string
	ReconnectURL  string
}

// RenderIntegrationDisconnected renders an alert when a workspace integration is disconnected.
func RenderIntegrationDisconnected(d IntegrationDisconnectedDetails) (subject, htmlBody string) {
	safeName := safeDisplayName(d.RecipientName)
	safeOrg := safeOrgName(d.OrgName)
	provider := strings.TrimSpace(d.Provider)
	if provider == "" {
		provider = "SCM"
	}

	subject = fmt.Sprintf("Alert: %s integration disconnected in %s", provider, strings.TrimSpace(d.OrgName))
	if strings.TrimSpace(d.OrgName) == "" {
		subject = fmt.Sprintf("Alert: %s integration disconnected", provider)
	}
	preview := "Automated code reviews may pause until the integration is reconnected."

	rows := []InfoRow{
		{Label: "Workspace", Value: strings.TrimSpace(d.OrgName)},
		{Label: "Provider", Value: provider},
	}
	if strings.TrimSpace(d.ActorEmail) != "" {
		rows = append(rows, InfoRow{Label: "Disconnected By", Value: d.ActorEmail})
	}
	if strings.TrimSpace(d.Reason) != "" {
		rows = append(rows, InfoRow{Label: "Details", Value: d.Reason})
	}

	ctaURL := safeActionURL(d.ReconnectURL)
	if ctaURL == "" {
		ctaURL = "https://app.scandrix.dev/integrations"
	}

	content := fmt.Sprintf(`
		<p style="margin: 0 0 14px 0;">Hi <strong>%s</strong>,</p>
		<p style="margin: 0 0 14px 0; color: #cbd5e1; line-height: 1.6;">
			Your <strong>%s</strong> integration for <strong>%s</strong> has been disconnected. Pull request reviews and repository syncs for linked repos will not run until reconnected.
		</p>
		%s
	`, safeName, html.EscapeString(provider), safeOrg, RenderInfoTable(rows))

	htmlBody = RenderBrandLayoutWithOptions(
		preview,
		"Integration Disconnected",
		content,
		"Reconnect Integration",
		ctaURL,
		"Mandatory operational connectivity notice.",
		EmailLayoutOptions{
			DrixyImage:      DrixyMascotShockedAlert,
			DrixyAlt:        "Drixy integration alert",
			ShowUnsubscribe: false,
		},
	)
	return subject, htmlBody
}
