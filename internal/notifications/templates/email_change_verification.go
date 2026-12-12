package templates

import (
	"fmt"
	"html"
	"strings"
)

// EmailChangeVerificationDetails configures verification or old-inbox notice for email updates.
type EmailChangeVerificationDetails struct {
	RecipientName               string
	OldEmail                    string
	NewEmail                    string
	VerifyURL                   string
	IsSecurityNoticeForOldInbox bool
}

// RenderEmailChangeVerification renders either a verification prompt for the new address
// or a mandatory security alert sent to the previous inbox.
func RenderEmailChangeVerification(d EmailChangeVerificationDetails) (subject, htmlBody string) {
	safeName := safeDisplayName(d.RecipientName)
	safeOld := html.EscapeString(strings.TrimSpace(d.OldEmail))
	safeNew := html.EscapeString(strings.TrimSpace(d.NewEmail))

	rows := []InfoRow{
		{Label: "Current Email", Value: strings.TrimSpace(d.OldEmail)},
		{Label: "Requested Email", Value: strings.TrimSpace(d.NewEmail)},
	}

	if d.IsSecurityNoticeForOldInbox {
		subject = "Security notice: email change requested on your ScanDrix account"
		preview := "A request was made to change your ScanDrix sign-in email."
		ctaURL := safeActionURL(d.VerifyURL)
		if ctaURL == "" {
			ctaURL = "https://app.scandrix.dev/settings/profile"
		}
		content := fmt.Sprintf(`
			<p style="margin: 0 0 14px 0;">Hi <strong>%s</strong>,</p>
			<p style="margin: 0 0 14px 0; color: #cbd5e1; line-height: 1.6;">
				Someone requested changing the email on your ScanDrix account from <strong>%s</strong> to <strong>%s</strong>. If this was not you, sign in immediately and revoke active sessions.
			</p>
			%s
		`, safeName, safeOld, safeNew, RenderInfoTable(rows))

		htmlBody = RenderBrandLayoutWithOptions(
			preview,
			"Email Address Change Requested",
			content,
			"Review Account Security",
			ctaURL,
			"Mandatory security notification sent to your current primary inbox.",
			EmailLayoutOptions{
				DrixyImage:      DrixyMascotShockedAlert,
				DrixyAlt:        "Drixy security warning",
				ShowUnsubscribe: false,
			},
		)
		return subject, htmlBody
	}

	subject = "Verify your new ScanDrix email address"
	preview := "Confirm this email change to complete updating your ScanDrix sign-in address."
	ctaURL := safeActionURL(d.VerifyURL)
	if ctaURL == "" {
		ctaURL = "https://app.scandrix.dev/settings/profile"
	}

	content := fmt.Sprintf(`
		<p style="margin: 0 0 14px 0;">Hi <strong>%s</strong>,</p>
		<p style="margin: 0 0 14px 0; color: #cbd5e1; line-height: 1.6;">
			Please verify that you want to update your ScanDrix account email from <strong>%s</strong> to <strong>%s</strong>.
		</p>
		%s
		<p style="margin: 14px 0 0 0; font-size: 13px; color: #94a3b8; line-height: 1.5;">
			This verification link expires in 30 minutes.
		</p>
	`, safeName, safeOld, safeNew, RenderInfoTable(rows))

	htmlBody = RenderBrandLayoutWithOptions(
		preview,
		"Confirm Your New Email Address",
		content,
		"Verify New Email",
		ctaURL,
		"Mandatory verification required to change your login email.",
		EmailLayoutOptions{
			DrixyImage:      DrixyMascotThinking,
			DrixyAlt:        "Drixy email check",
			ShowUnsubscribe: false,
		},
	)
	return subject, htmlBody
}
