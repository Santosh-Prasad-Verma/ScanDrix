package stripe

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"
)

func TestStripeClient_CheckoutAndAnnualPOInvoice(t *testing.T) {
	var paths []string
	var lastForm url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, _, ok := r.BasicAuth()
		if !ok || user != "sk_test_fake_unit" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		lastForm, _ = url.ParseQuery(string(raw))
		paths = append(paths, r.URL.Path)

		switch r.URL.Path {
		case "/checkout/sessions":
			_, _ = w.Write([]byte(`{"id":"cs_test_1","url":"https://checkout.stripe.com/pay/cs_test_1","status":"open"}`))
		case "/invoiceitems":
			_, _ = w.Write([]byte(`{"id":"ii_test_1"}`))
		case "/invoices":
			if lastForm.Get("custom_fields[0][value]") != "PO-2026-99" {
				t.Fatalf("missing PO number in invoice form: %v", lastForm)
			}
			_, _ = w.Write([]byte(`{"id":"in_test_1","status":"draft","currency":"eur","amount_due":120000}`))
		case "/invoices/in_test_1/send":
			_, _ = w.Write([]byte(`{"id":"in_test_1","status":"open","currency":"eur","amount_due":120000,"hosted_invoice_url":"https://invoice.stripe.com/i/test"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := NewClient("sk_test_fake_unit")
	client.SetBaseURL(srv.URL)

	cs, err := client.CreateCheckoutSession(context.Background(), CheckoutSessionRequest{
		WorkspaceID: "ws-123",
		PriceID:     "price_team_usd",
		Currency:    "usd",
		Quantity:    5,
		Credits:     5000,
		SuccessURL:  "https://app.scandrix.dev/billing/success",
		CancelURL:   "https://app.scandrix.dev/billing/cancel",
	})
	if err != nil {
		t.Fatalf("CreateCheckoutSession failed: %v", err)
	}
	if cs.ID != "cs_test_1" {
		t.Fatalf("unexpected checkout session: %+v", cs)
	}
	if lastForm.Get("metadata[credits]") != "5000" || lastForm.Get("metadata[price_id]") != "price_team_usd" {
		t.Fatalf("expected server-computed credits metadata on checkout session, got %v", lastForm)
	}

	inv, err := client.CreateAnnualPOInvoice(context.Background(), AnnualInvoiceRequest{
		CustomerID:          "cus_enterprise_1",
		WorkspaceID:         "ws-123",
		Currency:            "eur",
		AmountCents:         120000,
		DaysUntilDue:        30,
		PurchaseOrderNumber: "PO-2026-99",
		Description:         "ScanDrix Enterprise Annual (100 seats)",
	})
	if err != nil {
		t.Fatalf("CreateAnnualPOInvoice failed: %v", err)
	}
	if inv.Status != "open" || inv.HostedInvoiceURL == "" {
		t.Fatalf("unexpected finalized invoice: %+v", inv)
	}
}

func TestStripeVerifyWebhookSignature(t *testing.T) {
	now := time.Unix(1760000000, 0)
	secret := "whsec_unit_test_secret"
	body := []byte(`{"id":"evt_1","type":"invoice.paid"}`)

	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(fmt.Sprintf("%d.", now.Unix())))
	mac.Write(body)
	sig := hex.EncodeToString(mac.Sum(nil))
	header := fmt.Sprintf("t=%d,v1=%s", now.Unix(), sig)

	if !VerifyWebhookSignature(body, header, secret, 5*time.Minute, now.Add(30*time.Second)) {
		t.Fatal("expected valid Stripe signature within replay window")
	}
	if VerifyWebhookSignature(body, header, secret, 5*time.Minute, now.Add(10*time.Minute)) {
		t.Fatal("expected stale Stripe webhook outside tolerance to be rejected")
	}
	if VerifyWebhookSignature([]byte(`{"id":"evt_2"}`), header, secret, 5*time.Minute, now) {
		t.Fatal("expected tampered body to fail verification")
	}
}

func TestStripeClient_ValidateKeyEnvironment(t *testing.T) {
	t.Setenv("ENVIRONMENT", "")
	t.Setenv("SCANDRIX_ENV", "")
	t.Setenv("GO_ENV", "")

	// Empty key allowed (unconfigured/disabled) in any environment.
	t.Setenv("APP_ENV", "production")
	empty := NewClient("")
	if err := empty.ValidateKeyEnvironment(); err != nil {
		t.Fatalf("empty stripe key must not fail env check: %v", err)
	}
	if empty.Configured() {
		t.Fatal("empty stripe key must report Configured() == false")
	}

	// Test key rejected in production.
	testInProd := NewClient("sk_test_blocked")
	if err := testInProd.ValidateKeyEnvironment(); err == nil {
		t.Fatal("expected sk_test_ rejected in production")
	}
	if testInProd.Configured() {
		t.Fatal("expected Configured() == false for sk_test_ in production")
	}

	// Live key rejected in dev/staging/preview.
	for _, env := range []string{"development", "staging", "preview"} {
		t.Setenv("APP_ENV", env)
		liveInNonProd := NewClient("sk_live_blocked")
		if err := liveInNonProd.ValidateKeyEnvironment(); err == nil {
			t.Fatalf("expected sk_live_ rejected in %s", env)
		}
		if liveInNonProd.Configured() {
			t.Fatalf("expected Configured() == false for sk_live_ in %s", env)
		}
	}
}
