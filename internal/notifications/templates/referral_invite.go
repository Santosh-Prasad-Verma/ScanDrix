package templates

import (
	"fmt"
	"html"
)

// RenderReferralInvite generates a branded invitation email sent when a user refers a colleague.
func RenderReferralInvite(referrerName, referrerEmail, referralURL string) (subject, htmlBody string) {
	display := referrerName
	if display == "" {
		display = referrerEmail
	}
	if display == "" {
		display = "A colleague"
	}
	safeSender := html.EscapeString(display)
	safeEmail := html.EscapeString(referrerEmail)

	subject = fmt.Sprintf("%s invited you to try ScanDrix AI code reviews", safeSender)
	preview := fmt.Sprintf("%s thinks your engineering team will love ScanDrix.", safeSender)

	emailNote := ""
	if safeEmail != "" && safeEmail != safeSender {
		emailNote = fmt.Sprintf(" (%s)", safeEmail)
	}

	content := fmt.Sprintf(`
		<p style="margin: 0 0 14px 0;">Hi there,</p>
		<p style="margin: 0 0 16px 0; color: #cbd5e1; line-height: 1.6;">
			<strong>%s</strong>%s invited you to try <strong>ScanDrix</strong> — deterministic AST rules, taint analysis, and context-aware AI pull request reviews built for engineering teams.
		</p>
		<p style="margin: 0 0 16px 0; color: #94a3b8; line-height: 1.6;">
			Use the link below to create your workspace and connect your GitHub, GitLab, Bitbucket, or Azure Repos repositories in under two minutes.
		</p>
	`, safeSender, emailNote)

	htmlBody = RenderBrandLayoutWithOptions(preview, "Try ScanDrix AI Code Review", content, "Accept Referral Invite", referralURL, "", EmailLayoutOptions{
		DrixyImage:      DrixyMascotWavingHello,
		DrixyAlt:        "Drixy",
		ShowUnsubscribe: true,
	})
	return subject, htmlBody
}
