package templates

import (
	"fmt"
	"html"
	"strings"
	"time"
)

// TrialStartedDetails contains metadata for the free trial started onboarding email.
type TrialStartedDetails struct {
	RecipientName      string
	OrgName            string
	PlanTier           string
	TrialDays          int
	TrialEndDate       time.Time
	IncludedCreditsUSD float64
	BYOK               bool
	DashboardURL       string
}

// RenderTrialStarted renders the welcome email sent when a workspace free trial starts.
func RenderTrialStarted(d TrialStartedDetails) (subject, htmlBody string) {
	safeName := safeDisplayName(d.RecipientName)
	safeOrg := safeOrgName(d.OrgName)

	days := d.TrialDays
	if days <= 0 {
		days = 14
	}
	planTitle := strings.TrimSpace(d.PlanTier)
	if planTitle == "" || strings.EqualFold(planTitle, "teams_managed") || strings.EqualFold(planTitle, "TEAM") || strings.EqualFold(planTitle, "Team Plan") {
		planTitle = "Teams Plan"
	}

	subject = fmt.Sprintf("Your %d-day ScanDrix %s free trial has started", days, planTitle)
	preview := fmt.Sprintf("Welcome aboard! Your %d-day %s trial for %s is active.", days, planTitle, strings.TrimSpace(d.OrgName))

	endDateStr := fmt.Sprintf("In %d days", days)
	if !d.TrialEndDate.IsZero() {
		endDateStr = d.TrialEndDate.UTC().Format("Jan 2, 2006")
	}

	reviewCount := int(d.IncludedCreditsUSD)
	if reviewCount <= 0 {
		reviewCount = 5
	}
	creditsLabel := fmt.Sprintf("%d complimentary PR reviews (unlock up to 35 via milestones)", reviewCount)
	if d.BYOK {
		creditsLabel = "Unlimited BYOK Reviews (bring your own keys)"
	}

	rows := []InfoRow{
		{Label: "Workspace", Value: strings.TrimSpace(d.OrgName)},
		{Label: "Trial Plan", Value: planTitle},
		{Label: "Duration", Value: fmt.Sprintf("%d days", days)},
		{Label: "Included Usage", Value: creditsLabel},
		{Label: "Trial Ends On", Value: endDateStr},
	}

	ctaURL := safeActionURL(d.DashboardURL)
	if ctaURL == "" {
		ctaURL = "https://app.scandrix.dev/cockpit"
	}

	content := fmt.Sprintf(`
		<p style="margin: 0 0 14px 0;">Hi <strong>%s</strong>,</p>
		<p style="margin: 0 0 14px 0; color: #cbd5e1; line-height: 1.6;">
			Your <strong>%d-day free trial</strong> of the ScanDrix <strong>%s</strong> for <strong>%s</strong> is now active. Custom Agents, Business Logic validation, Heavy Mode, Ultra Review, Cockpit analytics, and SAML SSO preview are unlocked.
		</p>
		%s
	`, safeName, days, html.EscapeString(planTitle), safeOrg, RenderInfoTable(rows))

	htmlBody = RenderBrandLayoutWithBanner(
		preview,
		fmt.Sprintf("Your %d-Day Free Trial is Active", days),
		content,
		"Open ScanDrix Dashboard",
		ctaURL,
		"No card required during your trial. Upgrade anytime in Workspace Billing.",
		DrixyMascotHappyCelebrating,
		"Drixy Trial Started",
		BannerWelcome,
	)
	return subject, htmlBody
}
