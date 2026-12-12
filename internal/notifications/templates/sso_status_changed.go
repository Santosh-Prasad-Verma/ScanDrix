package templates

import (
	"fmt"
	"html"
	"strings"
)

// SSOStatusChangedDetails captures SAML/OIDC status changes for workspace administrators.
type SSOStatusChangedDetails struct {
	RecipientName string
	OrgName       string
	Protocol      string
	Enabled       bool
	ActorEmail    string
	Domains       []string
	SecurityURL   string
}

// RenderSSOStatusChanged renders a mandatory security alert when enterprise SSO configuration changes.
func RenderSSOStatusChanged(d SSOStatusChangedDetails) (subject, htmlBody string) {
	safeName := safeDisplayName(d.RecipientName)
	safeOrg := safeOrgName(d.OrgName)

	stateVerb := "disabled"
	if d.Enabled {
		stateVerb = "enabled"
	}

	protocol := strings.TrimSpace(d.Protocol)
	if protocol == "" {
		protocol = "SSO"
	}

	subject = fmt.Sprintf("Security alert: %s %s for %s", protocol, stateVerb, strings.TrimSpace(d.OrgName))
	if strings.TrimSpace(d.OrgName) == "" {
		subject = fmt.Sprintf("Security alert: %s %s", protocol, stateVerb)
	}
	preview := fmt.Sprintf("Single Sign-On settings were %s in your workspace.", stateVerb)

	escapedDomains := make([]string, 0, len(d.Domains))
	for _, dom := range d.Domains {
		if trimmed := strings.TrimSpace(dom); trimmed != "" {
			escapedDomains = append(escapedDomains, trimmed)
		}
	}

	rows := []InfoRow{
		{Label: "Workspace", Value: strings.TrimSpace(d.OrgName)},
		{Label: "Protocol", Value: protocol},
		{Label: "Status", Value: strings.ToUpper(stateVerb)},
	}
	if strings.TrimSpace(d.ActorEmail) != "" {
		rows = append(rows, InfoRow{Label: "Changed By", Value: d.ActorEmail})
	}
	if len(escapedDomains) > 0 {
		rows = append(rows, InfoRow{Label: "Verified Domains", Value: strings.Join(escapedDomains, ", ")})
	}

	ctaURL := safeActionURL(d.SecurityURL)
	if ctaURL == "" {
		ctaURL = "https://app.scandrix.dev/organization/sso"
	}

	content := fmt.Sprintf(`
		<p style="margin: 0 0 14px 0;">Hi <strong>%s</strong>,</p>
		<p style="margin: 0 0 14px 0; color: #cbd5e1; line-height: 1.6;">
			Single Sign-On (<strong>%s</strong>) was <strong>%s</strong> for <strong>%s</strong>.
		</p>
		%s
		<p style="margin: 14px 0 0 0; font-size: 13px; color: #94a3b8; line-height: 1.5;">
			Review your identity provider metadata, attribute mappings, and fallback owner credentials right away if this change was unexpected.
		</p>
	`, safeName, html.EscapeString(protocol), html.EscapeString(stateVerb), safeOrg, RenderInfoTable(rows))

	htmlBody = RenderBrandLayoutWithOptions(
		preview,
		"Workspace SSO Configuration Updated",
		content,
		"Review SSO Settings",
		ctaURL,
		"Mandatory workspace security notification.",
		EmailLayoutOptions{
			DrixyImage:      DrixyMascotStandingReady,
			DrixyAlt:        "Drixy security",
			ShowUnsubscribe: false,
		},
	)
	return subject, htmlBody
}
