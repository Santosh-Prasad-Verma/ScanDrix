package templates

import (
	"fmt"
	"strings"
)

// CreditsPurchasedDetails models prepaid AI review credit wallet top-up confirmation emails.
type CreditsPurchasedDetails struct {
	RecipientName   string
	OrgName         string
	CreditAmountUSD float64
	ChargeAmountUSD float64
	OrderID         string
	PaymentID       string
	IsAutoTopUp     bool
	WalletURL       string
}

// RenderCreditsPurchased renders a clean receipt when AI wallet credits are purchased or auto-topped up.
func RenderCreditsPurchased(d CreditsPurchasedDetails) (subject, htmlBody string) {
	safeName := safeDisplayName(d.RecipientName)
	safeOrg := safeOrgName(d.OrgName)

	title := "AI Review Credits Added"
	subject = fmt.Sprintf("$%.2f AI Review Credits added to %s", d.CreditAmountUSD, strings.TrimSpace(d.OrgName))
	if d.IsAutoTopUp {
		title = "Auto Top-Up Completed"
		subject = fmt.Sprintf("Auto Top-Up: $%.2f AI Review Credits added", d.CreditAmountUSD)
	}
	if strings.TrimSpace(d.OrgName) == "" && !d.IsAutoTopUp {
		subject = fmt.Sprintf("$%.2f AI Review Credits added to ScanDrix", d.CreditAmountUSD)
	}
	preview := fmt.Sprintf("$%.2f in prepaid AI credits is now available for %s.", d.CreditAmountUSD, strings.TrimSpace(d.OrgName))

	chargeUSD := d.ChargeAmountUSD
	if chargeUSD <= 0 {
		chargeUSD = d.CreditAmountUSD
	}
	rows := []InfoRow{
		{Label: "Workspace", Value: strings.TrimSpace(d.OrgName)},
		{Label: "Credits Added", Value: fmt.Sprintf("$%.2f USD", d.CreditAmountUSD)},
		{Label: "Total Charged", Value: fmt.Sprintf("$%.2f USD", chargeUSD)},
	}
	if strings.TrimSpace(d.OrderID) != "" {
		rows = append(rows, InfoRow{Label: "Order ID", Value: strings.TrimSpace(d.OrderID)})
	}
	if strings.TrimSpace(d.PaymentID) != "" {
		rows = append(rows, InfoRow{Label: "Payment Reference", Value: strings.TrimSpace(d.PaymentID)})
	}

	ctaURL := safeActionURL(d.WalletURL)
	if ctaURL == "" {
		ctaURL = "https://app.scandrix.dev/byok#scandrix"
	}

	content := fmt.Sprintf(`
		<p style="margin: 0 0 14px 0;">Hi <strong>%s</strong>,</p>
		<p style="margin: 0 0 14px 0; color: #cbd5e1; line-height: 1.6;">
			We added <strong>$%.2f USD</strong> of prepaid AI review credits to workspace <strong>%s</strong>.
		</p>
		%s
	`, safeName, d.CreditAmountUSD, safeOrg, RenderInfoTable(rows))

	htmlBody = RenderBrandLayoutWithHero(
		preview,
		title,
		content,
		"Open Credits Wallet",
		ctaURL,
		"View charges and auto top-up settings anytime in BYOK & Credits.",
		DrixyMascotReadingBook,
		"Drixy Credits Receipt",
	)
	return subject, htmlBody
}
