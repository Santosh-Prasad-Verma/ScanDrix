package templates

import (
	"fmt"
	"html"
	"strings"
)

// RefundIssuedDetails captures Razorpay refund details for a customer receipt.
type RefundIssuedDetails struct {
	SubscriberName  string
	OrgName         string
	AmountFormatted string
	PaymentID       string
	OrderID         string
	Reason          string
	BillingURL      string
}

// RenderRefundIssued renders a mandatory billing receipt when a refund is processed.
func RenderRefundIssued(d RefundIssuedDetails) (subject, htmlBody string) {
	safeName := safeDisplayName(d.SubscriberName)
	safeOrg := safeOrgName(d.OrgName)
	amt := strings.TrimSpace(d.AmountFormatted)
	if amt == "" {
		amt = "Full payment refund"
	}

	subject = fmt.Sprintf("Refund issued: %s for %s", amt, strings.TrimSpace(d.OrgName))
	if strings.TrimSpace(d.OrgName) == "" {
		subject = fmt.Sprintf("Refund issued: %s", amt)
	}
	preview := "Your payment refund has been processed by ScanDrix."

	rows := []InfoRow{
		{Label: "Workspace", Value: strings.TrimSpace(d.OrgName)},
		{Label: "Refund Amount", Value: amt},
	}
	if strings.TrimSpace(d.PaymentID) != "" {
		rows = append(rows, InfoRow{Label: "Payment Reference", Value: d.PaymentID})
	}
	if strings.TrimSpace(d.OrderID) != "" {
		rows = append(rows, InfoRow{Label: "Order Reference", Value: d.OrderID})
	}
	if strings.TrimSpace(d.Reason) != "" {
		rows = append(rows, InfoRow{Label: "Reason", Value: d.Reason})
	}

	ctaURL := safeActionURL(d.BillingURL)
	if ctaURL == "" {
		ctaURL = "https://app.scandrix.dev/settings/billing"
	}

	content := fmt.Sprintf(`
		<p style="margin: 0 0 14px 0;">Hi <strong>%s</strong>,</p>
		<p style="margin: 0 0 14px 0; color: #cbd5e1; line-height: 1.6;">
			A refund of <strong>%s</strong> has been processed for <strong>%s</strong>. Funds typically reflect back on your original payment method within 5–7 business days.
		</p>
		%s
	`, safeName, html.EscapeString(amt), safeOrg, RenderInfoTable(rows))

	htmlBody = RenderBrandLayoutWithOptions(
		preview,
		"Payment Refund Processed",
		content,
		"View Billing History",
		ctaURL,
		"Mandatory transaction receipt from ScanDrix Billing.",
		EmailLayoutOptions{
			DrixyImage:      DrixyMascotCoolThumbsUp,
			DrixyAlt:        "Drixy billing receipt",
			ShowUnsubscribe: false,
		},
	)
	return subject, htmlBody
}
