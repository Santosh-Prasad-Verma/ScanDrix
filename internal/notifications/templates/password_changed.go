package templates

import (
	"fmt"
	"html"
	"strings"
	"time"
)

// PasswordChangedDetails carries metadata for a password-changed security confirmation email.
type PasswordChangedDetails struct {
	RecipientName  string
	IPAddress      string
	Device         string
	ChangedAt      time.Time
	LockAccountURL string
}

// RenderPasswordChanged renders a mandatory security alert confirming a password update.
func RenderPasswordChanged(d PasswordChangedDetails) (subject, htmlBody string) {
	safeName := safeDisplayName(d.RecipientName)
	subject = "Security notice: your ScanDrix password was changed"
	preview := "Your ScanDrix account password was recently updated."

	rows := []InfoRow{
		{Label: "Changed At", Value: safeFormatUTC(d.ChangedAt)},
	}
	if strings.TrimSpace(d.Device) != "" {
		rows = append(rows, InfoRow{Label: "Device / Client", Value: d.Device})
	}
	if strings.TrimSpace(d.IPAddress) != "" {
		rows = append(rows, InfoRow{Label: "IP Address", Value: d.IPAddress})
	}

	ctaURL := safeActionURL(d.LockAccountURL)
	ctaText := ""
	if ctaURL != "" {
		ctaText = "Secure My Account"
	}

	content := fmt.Sprintf(`
		<p style="margin: 0 0 14px 0;">Hi <strong>%s</strong>,</p>
		<p style="margin: 0 0 14px 0; color: #cbd5e1; line-height: 1.6;">
			Your ScanDrix account password was just changed and all existing refresh sessions were revoked for your protection.
		</p>
		%s
		<p style="margin: 14px 0 0 0; font-size: 13px; color: #94a3b8; line-height: 1.5;">
			If you made this change, no further action is needed. If you did not authorize this update, secure your account immediately or contact security@scandrix.dev.
		</p>
	`, safeName, RenderInfoTable(rows))

	if ctaURL == "" {
		ctaURL = "https://app.scandrix.dev/settings/profile"
		ctaText = "Review Account Settings"
	}

	htmlBody = RenderBrandLayoutWithOptions(
		preview,
		"Your ScanDrix password was updated",
		content,
		ctaText,
		ctaURL,
		fmt.Sprintf("Security confirmation for %s.", html.EscapeString(strings.TrimSpace(d.IPAddress))),
		EmailLayoutOptions{
			DrixyImage:      DrixyMascotShockedAlert,
			DrixyAlt:        "Drixy security alert",
			ShowUnsubscribe: false,
		},
	)
	return subject, htmlBody
}
