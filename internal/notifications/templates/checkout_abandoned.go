package templates

import (
	"fmt"
	"html"
	"strings"
)

// CheckoutCancelledDetails models a reminder sent when a user exits or cancels
// checkout before completing payment.
type CheckoutCancelledDetails struct {
	RecipientName   string
	OrgName         string
	PlanTier        string
	BillingInterval string
	Quantity        int
	AmountFormatted string
	OrderID         string
	Reason          string
	ResumeURL       string
}

// RenderCheckoutCancelled renders a professional reminder when a Razorpay
// checkout is cancelled or exited before payment completion.
func RenderCheckoutCancelled(d CheckoutCancelledDetails) (subject, htmlBody string) {
	safeName := safeDisplayName(d.RecipientName)
	safeOrg := safeOrgName(d.OrgName)
	rawOrg := strings.TrimSpace(d.OrgName)

	planLabel := strings.TrimSpace(d.PlanTier)
	if planLabel == "" {
		planLabel = "ScanDrix Teams"
	}

	intervalLabel := "Monthly"
	if strings.EqualFold(strings.TrimSpace(d.BillingInterval), "annual") {
		intervalLabel = "Annual"
	}

	if rawOrg != "" {
		subject = fmt.Sprintf("Complete your %s checkout for %s", planLabel, rawOrg)
	} else {
		subject = fmt.Sprintf("Complete your %s checkout on ScanDrix", planLabel)
	}
	preview := "Your ScanDrix checkout was not completed and no payment was charged."

	rows := make([]InfoRow, 0, 6)
	if rawOrg != "" {
		rows = append(rows, InfoRow{Label: "Workspace", Value: rawOrg})
	}
	rows = append(rows, InfoRow{Label: "Selected Plan", Value: planLabel})
	rows = append(rows, InfoRow{Label: "Billing Cycle", Value: intervalLabel})
	if d.Quantity > 0 {
		seatWord := "seat"
		if d.Quantity != 1 {
			seatWord = "seats"
		}
		rows = append(rows, InfoRow{Label: "License Seats", Value: fmt.Sprintf("%d developer %s", d.Quantity, seatWord)})
	}
	if amt := strings.TrimSpace(d.AmountFormatted); amt != "" {
		rows = append(rows, InfoRow{Label: "Order Total", Value: amt})
	}
	if oid := strings.TrimSpace(d.OrderID); oid != "" {
		rows = append(rows, InfoRow{Label: "Order Reference", Value: oid})
	}

	ctaURL := safeActionURL(d.ResumeURL)
	if ctaURL == "" {
		ctaURL = "https://app.scandrix.dev/choose-plan"
	}

	content := fmt.Sprintf(`
		<p style="margin: 0 0 14px 0;">Hi <strong>%s</strong>,</p>
		<p style="margin: 0 0 14px 0; color: #cbd5e1; line-height: 1.6;">
			It looks like your upgrade checkout for workspace <strong>%s</strong> (<strong>%s</strong>) was closed before payment was completed.
			<strong>No charge was made</strong> to your payment method.
		</p>
		%s
		<p style="margin: 14px 0 0 0; font-size: 13px; color: #94a3b8; line-height: 1.55;">
			Whenever you're ready to enable automated PR reviews, custom rules, and Cockpit analytics for your team, you can resume checkout in one click below.
		</p>
	`, safeName, safeOrg, html.EscapeString(planLabel), RenderInfoTable(rows))

	prefsURL := "https://app.scandrix.dev/organization/notifications"
	if parsedBase := strings.TrimSuffix(ctaURL, "/choose-plan"); parsedBase != ctaURL && strings.HasPrefix(parsedBase, "http") {
		prefsURL = parsedBase + "/organization/notifications"
	}

	htmlBody = RenderBrandLayoutWithOptions(
		preview,
		"Complete Your ScanDrix Checkout",
		content,
		"Complete Payment",
		ctaURL,
		"Need help with card authorization, UPI, or an invoice/PO? Reply to this email or contact support@scandrix.dev.",
		EmailLayoutOptions{
			DrixyImage:      DrixyMascotPointingGuide,
			DrixyAlt:        "Drixy checkout reminder",
			ShowUnsubscribe: true,
			PreferencesURL:  prefsURL,
		},
	)
	return subject, htmlBody
}
