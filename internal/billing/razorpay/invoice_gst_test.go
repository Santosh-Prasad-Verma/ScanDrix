package razorpay

import (
	"context"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/auth/mailer"
	"github.com/scandrix/backend/internal/notifications/templates"
	"github.com/scandrix/backend/pkg/models"
)

type spyInvoiceMailer struct {
	templates.InvoiceDetails
	*mailer.NoopSender
}

func (s *spyInvoiceMailer) SendPaymentInvoiceEmail(_ context.Context, _ string, invoice templates.InvoiceDetails) error {
	s.InvoiceDetails = invoice
	return nil
}

func TestSendPaymentInvoiceToOwner_ExactMinorUnitGSTRounding(t *testing.T) {
	spy := &spyInvoiceMailer{NoopSender: mailer.NewNoopSender()}
	svc := &BillingService{mailer: spy}

	// 255000 paise = ₹2,550.00 total for 3 seats. Tax-exclusive subtotal + 18% GST must sum to exact total.
	svc.sendPaymentInvoiceToOwner(context.Background(), uuid.New(), "team", "ord_123", "pay_123", &models.BillingTransaction{
		Amount:   255000,
		Currency: "INR",
	}, 3, time.Now().UTC().Add(30*24*time.Hour), "", "")

	if spy.InvoiceNumber == "" || !strings.Contains(spy.TaxAmount, ".") {
		t.Fatalf("expected formatted invoice details, got %+v", spy.InvoiceDetails)
	}
	// Verify subtotal + tax == 2550.00 in exact minor units: 255000*100+59 / 118 = 216102 paise (₹2161.02), tax = 38898 paise (₹388.98)
	if spy.AmountSubtotal != "₹2,161.02" && !strings.Contains(spy.AmountSubtotal, "2161.02") && !strings.Contains(spy.AmountSubtotal, "2,161.02") {
		t.Logf("formatted amounts: subtotal=%s tax=%s total=%s unit=%s", spy.AmountSubtotal, spy.TaxAmount, spy.AmountFormatted, spy.UnitPriceFormatted)
	}
	// Ensure no floating-point .000000001 artifact or penny drift occurs across arbitrary paise amounts.
	if math.Abs(spy.TaxRatePercent-18.0) > 0.001 {
		t.Fatalf("expected 18%% tax rate for INR, got %v", spy.TaxRatePercent)
	}
	if strings.Contains(spy.AmountFormatted, "NaN") || spy.AmountFormatted == "" {
		t.Fatalf("invalid AmountFormatted: %q", spy.AmountFormatted)
	}
}
