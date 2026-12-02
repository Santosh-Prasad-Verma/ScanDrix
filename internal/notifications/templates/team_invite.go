package templates

import (
	"fmt"
	"html"
	"strings"
)

func sanitizeSubjectHeader(raw string) string {
	var b strings.Builder
	b.Grow(len(raw))
	for _, r := range raw {
		if r < 0x20 || r == 0x7f || (r >= 0x200B && r <= 0x200F) || (r >= 0x202A && r <= 0x202E) || (r >= 0x2066 && r <= 0x2069) || r == 0xFEFF {
			b.WriteByte(' ')
			continue
		}
		b.WriteRune(r)
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

// RenderTeamInvite generates the email inviting a teammate to join a ScanDrix workspace.
func RenderTeamInvite(inviterName, recipientEmail, orgName, role, inviteURL string) (subject, htmlBody string) {
	safeSubjectInviter := sanitizeSubjectHeader(inviterName)
	safeSubjectOrg := sanitizeSubjectHeader(orgName)
	safeInviter := html.EscapeString(safeSubjectInviter)
	safeOrg := html.EscapeString(safeSubjectOrg)
	safeRole := html.EscapeString(sanitizeSubjectHeader(role))

	subject = fmt.Sprintf("%s invited you to join %s on ScanDrix", safeSubjectInviter, safeSubjectOrg)
	preview := fmt.Sprintf("You have been invited to join %s on ScanDrix.", safeSubjectOrg)

	content := fmt.Sprintf(`
		<p style="margin: 0 0 14px 0;">Hi,</p>
		<p style="margin: 0 0 16px 0; color: #cbd5e1; line-height: 1.6;"><strong>%s</strong> has invited you to join <strong>%s</strong> on ScanDrix as a <strong>%s</strong>.</p>
	`, safeInviter, safeOrg, safeRole)

	htmlBody = RenderBrandLayoutWithHero(preview, fmt.Sprintf("Join %s on ScanDrix", safeOrg), content, "Accept Invitation", inviteURL, "", DrixyMascotFloatingWaving, "Drixy")
	return subject, htmlBody
}
