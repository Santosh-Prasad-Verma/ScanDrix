package billing

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestMultiProviderRouter_Resolve(t *testing.T) {
	razorpay := NewRazorpayProvider("rzp_test_123", "secret", "whsec_rzp")
	stripe := NewStripeProvider("sk_test_123", "whsec_stripe")

	router := NewMultiProviderRouter(razorpay, stripe)

	// INR -> Razorpay
	p1, err := router.ResolveProvider("INR", "IN")
	if err != nil || p1.Name() != ProviderRazorpay {
		t.Errorf("expected Razorpay for INR, got %v (%v)", p1, err)
	}

	// USD -> Stripe
	p2, err := router.ResolveProvider("USD", "US")
	if err != nil || p2.Name() != ProviderStripe {
		t.Errorf("expected Stripe for USD, got %v (%v)", p2, err)
	}

	// EUR -> Stripe
	p3, err := router.ResolveProvider("EUR", "DE")
	if err != nil || p3.Name() != ProviderStripe {
		t.Errorf("expected Stripe for EUR, got %v (%v)", p3, err)
	}
}

func TestRazorpay_RBIMandateThreshold(t *testing.T) {
	var endpointCalled string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		endpointCalled = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id": "plink_123", "short_url": "https://rzp.io/i/plink_123"}`))
	}))
	defer server.Close()

	provider := NewRazorpayProvider("rzp_key", "rzp_sec", "rzp_wh")
	provider.SetBaseURL(server.URL)

	// 1. Amount > ₹15,000 (e.g. ₹25,000 = 2,500,000 paise) -> Must hit /payment_links for RBI AFA compliance!
	planHigh := SubscriptionPlan{
		PlanID:      "pro_tier",
		Seats:       10,
		AmountCents: 2_500_000, // 25,000 INR
		Interval:    "monthly",
	}

	id, url, err := provider.CreateSubscription(context.Background(), "cust_123", planHigh)
	if err != nil {
		t.Fatalf("expected success, got %v", err)
	}
	if id != "plink_123" || url != "https://rzp.io/i/plink_123" {
		t.Errorf("unexpected subscription response: %s, %s", id, url)
	}
	if endpointCalled != "/payment_links" {
		t.Errorf("expected RBI e-mandate amount > 15k to call /payment_links, got %s", endpointCalled)
	}
}

func TestStripe_WebhookSignatureVerification(t *testing.T) {
	secret := "whsec_test_secret_123"
	provider := NewStripeProvider("sk_test", secret)

	payload := []byte(`{"id":"evt_123","type":"customer.subscription.created"}`)
	timestamp := fmt.Sprintf("%d", time.Now().Unix())

	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(fmt.Sprintf("%s.%s", timestamp, string(payload))))
	sigHex := hex.EncodeToString(mac.Sum(nil))

	sigHeader := fmt.Sprintf("t=%s,v1=%s", timestamp, sigHex)

	if !provider.VerifyWebhookSignature(payload, sigHeader) {
		t.Errorf("expected valid signature to verify successfully")
	}

	if provider.VerifyWebhookSignature(payload, "t=12345,v1=bad_signature") {
		t.Errorf("expected invalid signature to fail")
	}
}
