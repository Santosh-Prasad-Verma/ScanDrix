package templates

import (
	"fmt"
	"html"
	"strings"
)

// RenderInvoiceReceipt generates an itemized invoice receipt email featuring
// ScanDrix's editorial warm-stone invoice card and attached/portal PDF download CTA.
func RenderInvoiceReceipt(inv InvoiceDetails) (subject, htmlBody string) {
	safeInvoiceNumber := html.EscapeString(inv.InvoiceNumber)
	safeAmount := html.EscapeString(inv.AmountFormatted)
	safeRecipientName := html.EscapeString(inv.RecipientName)
	safeRecipientEmail := html.EscapeString(inv.RecipientEmail)
	safeOrgName := html.EscapeString(inv.OrganizationName)
	if strings.TrimSpace(safeOrgName) == "" {
		safeOrgName = safeRecipientName
	}
	if strings.TrimSpace(safeOrgName) == "" {
		safeOrgName = "Workspace Customer"
	}
	safePaymentID := html.EscapeString(inv.PaymentID)
	safeOrderID := html.EscapeString(inv.OrderID)
	safePlanTier := html.EscapeString(inv.PlanTier)
	if strings.TrimSpace(safePlanTier) == "" {
		safePlanTier = "Workspace Subscription"
	}

	itemDesc := strings.TrimSpace(inv.ItemDescription)
	if itemDesc == "" {
		interval := strings.TrimSpace(inv.BillingInterval)
		if interval == "" {
			interval = "monthly"
		}
		itemDesc = fmt.Sprintf("ScanDrix %s Plan (%s)", strings.TrimSpace(inv.PlanTier), interval)
		if strings.TrimSpace(inv.PlanTier) == "" {
			itemDesc = "ScanDrix AI Workspace Subscription"
		}
	}
	safeItemDesc := html.EscapeString(itemDesc)

	qty := inv.Quantity
	if qty <= 0 {
		qty = 1
	}
	safeUnitPrice := html.EscapeString(strings.TrimSpace(inv.UnitPriceFormatted))
	if safeUnitPrice == "" {
		safeUnitPrice = html.EscapeString(strings.TrimSpace(inv.AmountSubtotal))
		if safeUnitPrice == "" {
			safeUnitPrice = safeAmount
		}
	}
	safeSubtotal := html.EscapeString(strings.TrimSpace(inv.AmountSubtotal))
	if safeSubtotal == "" {
		safeSubtotal = safeAmount
	}
	safeTax := html.EscapeString(strings.TrimSpace(inv.TaxAmount))
	taxRowHTML := ""
	if safeTax != "" || inv.TaxRatePercent > 0 {
		taxLabel := "TAX"
		if inv.TaxRatePercent > 0 {
			taxLabel = fmt.Sprintf("TAX (%.0f%%)", inv.TaxRatePercent)
		}
		if safeTax == "" {
			safeTax = "$0.00"
		}
		taxRowHTML = fmt.Sprintf(`
									<tr>
										<td colspan="2" style="padding: 4px 0 8px 0;"></td>
										<td style="padding: 4px 0 8px 0; font-size: 11px; font-weight: 700; color: #1C1C1A; text-transform: uppercase;">%s</td>
										<td style="padding: 4px 0 8px 0; font-size: 11px; font-weight: 700; color: #1C1C1A; text-align: right; white-space: nowrap;">%s</td>
									</tr>`, taxLabel, safeTax)
	}

	safeProvider := html.EscapeString(strings.TrimSpace(inv.PaymentProvider))
	if safeProvider == "" {
		safeProvider = "Razorpay"
	}
	safeMethod := html.EscapeString(strings.TrimSpace(inv.PaymentMethod))
	if safeMethod == "" {
		safeMethod = "Online Checkout"
	}

	issuedDate := "Issued Today"
	if !inv.BillingDate.IsZero() {
		issuedDate = inv.BillingDate.UTC().Format("January 2, 2006")
	}

	billedSubline := ""
	if safeRecipientName != "" && !strings.EqualFold(safeRecipientName, safeOrgName) {
		billedSubline += safeRecipientName + "<br>"
	}
	if safeRecipientEmail != "" {
		billedSubline += safeRecipientEmail
	}

	periodNote := "Status: PAID"
	if !inv.BillingDate.IsZero() && !inv.NextBillingDate.IsZero() {
		periodNote = fmt.Sprintf("Period: %s - %s", inv.BillingDate.UTC().Format("Jan 2, 2006"), inv.NextBillingDate.UTC().Format("Jan 2, 2006"))
	}

	ribbonLogoURL := html.EscapeString(GetAssetURL("assets/scandrix-ribbon-logo.png"))

	subject = fmt.Sprintf("Your ScanDrix Invoice %s (%s)", safeInvoiceNumber, safeAmount)
	preview := fmt.Sprintf("Thank you for your payment. ScanDrix invoice %s for %s has been processed.", safeInvoiceNumber, safeAmount)

	content := fmt.Sprintf(`
		<p style="margin: 0 0 12px 0;">Hi <strong>%s</strong>,</p>
		<p style="margin: 0 0 20px 0; color: #cbd5e1; line-height: 1.6;">
			Thank you for your payment for <strong>%s</strong> (Status: <strong>PAID</strong>). Your tax invoice receipt is shown below and attached as a printable PDF.
		</p>

		<!-- Editorial Warm-Stone Invoice Sheet -->
		<table role="presentation" width="100%%" cellpadding="0" cellspacing="0" border="0" style="width: 100%%; background-color: #F1F0EA; color: #1C1C1A; border-radius: 4px; border: 1px solid #d6d3c9; margin: 0 0 20px 0; font-family: -apple-system, BlinkMacSystemFont, 'Helvetica Neue', Arial, sans-serif;">
			<tr>
				<td style="padding: 26px 24px;">
					<!-- Header: INVOICE + Arrow -->
					<table role="presentation" width="100%%" cellpadding="0" cellspacing="0" border="0" style="margin-bottom: 22px;">
						<tr>
							<td align="left" valign="bottom" style="font-size: 36px; line-height: 1; font-weight: 400; letter-spacing: -0.02em; color: #1C1C1A;">
								INVOICE
							</td>
							<td align="right" valign="bottom" style="font-size: 36px; line-height: 1; font-weight: 700; color: #1C1C1A;">
								&#8600;
							</td>
						</tr>
					</table>

					<!-- Meta Row: BILLED TO | Customer | INVOICE NO. -->
					<table role="presentation" width="100%%" cellpadding="0" cellspacing="0" border="0" style="margin-bottom: 22px;">
						<tr>
							<td valign="top" width="24%%" style="font-size: 10px; font-weight: 700; letter-spacing: 0.04em; color: #1C1C1A; text-transform: uppercase; padding-right: 8px;">
								BILLED TO:
							</td>
							<td valign="top" width="42%%" style="padding-right: 12px;">
								<div style="font-size: 11px; font-weight: 700; color: #1C1C1A; text-transform: uppercase; line-height: 1.35; margin-bottom: 6px;">%s</div>
								<div style="font-size: 10px; color: #43433E; line-height: 1.45;">%s</div>
							</td>
							<td valign="top" width="34%%">
								<div style="font-size: 10px; font-weight: 700; color: #1C1C1A; text-transform: uppercase; letter-spacing: 0.04em;">INVOICE NO.</div>
								<div style="font-size: 11px; font-weight: 700; color: #1C1C1A; line-height: 1.35; margin-bottom: 8px;">%s</div>
								<div style="font-size: 10px; color: #43433E;">%s</div>
							</td>
						</tr>
					</table>

					<!-- Itemized Table -->
					<table role="presentation" width="100%%" cellpadding="0" cellspacing="0" border="0" style="width: 100%%; border-collapse: collapse; margin-bottom: 22px;">
						<thead>
							<tr>
								<th align="left" style="padding: 8px 6px 10px 0; font-size: 10px; font-weight: 700; color: #1C1C1A; text-transform: uppercase; letter-spacing: 0.04em; border-bottom: 2px solid #1C1C1A;">DESCRIPTION</th>
								<th align="left" style="padding: 8px 6px 10px 6px; font-size: 10px; font-weight: 700; color: #1C1C1A; text-transform: uppercase; letter-spacing: 0.04em; border-bottom: 2px solid #1C1C1A;">QTY</th>
								<th align="right" style="padding: 8px 6px 10px 6px; font-size: 10px; font-weight: 700; color: #1C1C1A; text-transform: uppercase; letter-spacing: 0.04em; border-bottom: 2px solid #1C1C1A;">PRICE</th>
								<th align="right" style="padding: 8px 0 10px 6px; font-size: 10px; font-weight: 700; color: #1C1C1A; text-transform: uppercase; letter-spacing: 0.04em; border-bottom: 2px solid #1C1C1A;">TOTAL</th>
							</tr>
						</thead>
						<tbody>
							<tr>
								<td style="padding: 14px 8px 14px 0; font-size: 11px; color: #43433E; line-height: 1.45; border-bottom: 1px solid #1C1C1A;">%s</td>
								<td style="padding: 14px 6px; font-size: 11px; color: #43433E; vertical-align: top; border-bottom: 1px solid #1C1C1A;">%d</td>
								<td align="right" style="padding: 14px 6px; font-size: 11px; color: #43433E; vertical-align: top; white-space: nowrap; border-bottom: 1px solid #1C1C1A;">%s</td>
								<td align="right" style="padding: 14px 0 14px 6px; font-size: 11px; color: #43433E; vertical-align: top; white-space: nowrap; border-bottom: 1px solid #1C1C1A;">%s</td>
							</tr>
							<tr>
								<td colspan="2" style="padding: 12px 0 4px 0;"></td>
								<td style="padding: 12px 0 4px 0; font-size: 11px; font-weight: 700; color: #1C1C1A; text-transform: uppercase;">SUB TOTAL</td>
								<td align="right" style="padding: 12px 0 4px 0; font-size: 11px; font-weight: 700; color: #1C1C1A; white-space: nowrap;">%s</td>
							</tr>%s
							<tr>
								<td colspan="2" style="border-top: 1px solid #1C1C1A; border-bottom: 1px solid #1C1C1A; padding: 10px 0;"></td>
								<td style="border-top: 1px solid #1C1C1A; border-bottom: 1px solid #1C1C1A; padding: 10px 0; font-size: 11px; font-weight: 700; color: #1C1C1A; text-transform: uppercase;">GRAND TOTAL</td>
								<td align="right" style="border-top: 1px solid #1C1C1A; border-bottom: 1px solid #1C1C1A; padding: 10px 0; font-size: 11px; font-weight: 700; color: #1C1C1A; white-space: nowrap;">%s</td>
							</tr>
						</tbody>
					</table>

					<!-- Bottom Footer: PAYMENT METHOD | NOTES | ScanDrix Logo -->
					<table role="presentation" width="100%%" cellpadding="0" cellspacing="0" border="0">
						<tr>
							<td valign="top" width="38%%" style="padding-right: 12px;">
								<div style="font-size: 10px; font-weight: 700; color: #1C1C1A; text-transform: uppercase; letter-spacing: 0.04em; margin-bottom: 8px;">PAYMENT METHOD</div>
								<div style="font-size: 10px; color: #43433E; line-height: 1.5;">
									ScanDrix AI<br>
									Provider: %s (%s)<br>
									Payment: <code style="font-family: ui-monospace, monospace; color: #1C1C1A;">%s</code><br>
									Order: <code style="font-family: ui-monospace, monospace; color: #1C1C1A;">%s</code>
								</div>
							</td>
							<td valign="top" width="34%%" style="padding-right: 14px;">
								<div style="font-size: 10px; font-weight: 700; color: #1C1C1A; text-transform: uppercase; letter-spacing: 0.04em; margin-bottom: 8px;">NOTES</div>
								<div style="font-size: 9px; color: #43433E; padding-bottom: 3px; border-bottom: 1px solid #1C1C1A; margin-bottom: 7px;">Status: PAID</div>
								<div style="font-size: 9px; color: #43433E; padding-bottom: 3px; border-bottom: 1px solid #1C1C1A; margin-bottom: 7px;">%s</div>
								<div style="height: 11px; border-bottom: 1px solid #1C1C1A;"></div>
							</td>
							<td valign="top" align="right" width="28%%">
								<table role="presentation" cellpadding="0" cellspacing="0" border="0" style="margin-left: auto;">
									<tr>
										<td valign="middle" style="padding-right: 9px;">
											<img src="%s" alt="ScanDrix AI" width="28" height="26" border="0" style="display: block; width: 28px; height: 26px; border: 0;" />
										</td>
										<td valign="middle" align="left" style="white-space: nowrap;">
											<div style="font-size: 13.5px; font-weight: 700; line-height: 1.15; color: #1C1C1A;">ScanDrix AI</div>
											<div style="font-size: 9.5px; font-weight: 400; line-height: 1.25; color: #43433E;">scandrix.dev</div>
										</td>
									</tr>
								</table>
							</td>
						</tr>
					</table>
				</td>
			</tr>
		</table>

		<p style="margin: 0; font-size: 13px; color: #94a3b8; line-height: 1.5;">
			The printable PDF invoice is attached to this email, or you can view and download your receipt anytime from the ScanDrix dashboard.
		</p>
	`,
		safeRecipientName,
		safePlanTier,
		safeOrgName,
		billedSubline,
		safeInvoiceNumber,
		issuedDate,
		safeItemDesc,
		qty,
		safeUnitPrice,
		safeSubtotal,
		safeSubtotal,
		taxRowHTML,
		safeAmount,
		safeProvider,
		safeMethod,
		safePaymentID,
		safeOrderID,
		html.EscapeString(periodNote),
		ribbonLogoURL,
	)

	htmlBody = RenderBrandLayoutWithHero(preview, fmt.Sprintf("Invoice %s", safeInvoiceNumber), content, "Download Invoice PDF", inv.BillingPortalURL, "", DrixyMascotReadingBook, "Drixy Invoice")
	return subject, htmlBody
}
