package invoicepdf

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

func TestRenderEditorialInvoicePDF(t *testing.T) {
	pdfBytes, err := Render(Data{
		InvoiceNumber:   "INV-2026-998877",
		IssuedAt:        time.Date(2026, 12, 1, 10, 30, 0, 0, time.UTC),
		BilledToName:    "Acme Aerospace Corp",
		BilledToDetails: []string{"billing@acme-aero.dev", "Attn: Korina Villanueva"},
		Items: []LineItem{
			{
				Description: "ScanDrix Team Plan (Monthly Subscription)",
				Qty:         "1",
				UnitPrice:   FormatAmount(1270.34, "INR"),
				Total:       FormatAmount(1270.34, "INR"),
			},
			{
				Description: "AI Review Credits Top-up Pack",
				Qty:         "2",
				UnitPrice:   FormatAmount(450.00, "INR"),
				Total:       FormatAmount(900.00, "INR"),
			},
		},
		Subtotal:          FormatAmount(2117.80, "INR"),
		TaxLabel:          "TAX (18% GST)",
		TaxAmount:         FormatAmount(381.20, "INR"),
		GrandTotal:        FormatAmount(2499.00, "INR"),
		PaymentProvider:   "Razorpay",
		PaymentMethod:     "UPI / Cards",
		PaymentID:         "pay_67890",
		OrderID:           "order_12345",
		Status:            "paid",
		BillingPeriodText: "Period: Dec 1, 2026 - Jan 1, 2027",
	})
	if err != nil {
		t.Fatalf("Render returned error: %v", err)
	}

	if !bytes.HasPrefix(pdfBytes, []byte("%PDF-1.4\n")) {
		t.Fatalf("expected PDF-1.4 header, got %q", pdfBytes[:min(len(pdfBytes), 16)])
	}

	content := string(pdfBytes)
	for _, needle := range []string{
		"(INVOICE)",
		"(BILLED TO:)",
		"(ACME AEROSPACE CORP)",
		"(INV-2026-998877)",
		"(December 1, 2026)",
		"(DESCRIPTION)",
		"(GRAND TOTAL)",
		"(PAYMENT METHOD)",
		"(NOTES)",
		"(ScanDrix AI)",
		"(scandrix.dev)",
		"pay_67890",
		"order_12345",
		"/Subtype /Image",
		"/Im1 Do",
		"%%EOF",
	} {
		if !strings.Contains(content, needle) {
			t.Errorf("generated PDF missing expected token %q", needle)
		}
	}
}

func TestFormatAmountAndSanitizeWinAnsi(t *testing.T) {
	if got := FormatAmount(2499.00, "INR"); got != "INR 2,499.00" {
		t.Fatalf("unexpected INR formatting: %q", got)
	}
	if got := FormatAmount(29.00, "USD"); got != "$29.00" {
		t.Fatalf("unexpected USD formatting: %q", got)
	}
	if got := SanitizeWinAnsi("₹2,499.00 — Paid"); got != "INR 2,499.00 - Paid" {
		t.Fatalf("unexpected sanitized string: %q", got)
	}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
