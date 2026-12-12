package razorpay_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/auth/mailer"
	"github.com/scandrix/backend/internal/billing/razorpay"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/enterprise/license"
	"github.com/scandrix/backend/internal/llm"
)

func TestPaymentSignatureVerification(t *testing.T) {
	secret := "test_secret_key_123456"
	orderID := "order_test_987654"
	paymentID := "pay_test_123456"

	// Compute expected HMAC-SHA256 signature
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(orderID + "|" + paymentID))
	validSig := hex.EncodeToString(mac.Sum(nil))

	// 1. Verify valid signature passes
	if !razorpay.VerifyPaymentSignature(orderID, paymentID, validSig, secret) {
		t.Fatalf("expected valid signature to pass verification")
	}

	// 2. Verify tampered signature fails
	tamperedSig := validSig[:len(validSig)-4] + "0000"
	if razorpay.VerifyPaymentSignature(orderID, paymentID, tamperedSig, secret) {
		t.Fatalf("expected tampered signature to fail verification")
	}

	// 3. Verify wrong secret fails
	if razorpay.VerifyPaymentSignature(orderID, paymentID, validSig, "wrong_secret") {
		t.Fatalf("expected verification with wrong secret to fail")
	}
}

func TestWebhookSignatureVerification(t *testing.T) {
	secret := "webhook_secret_abcdef"
	payload := []byte(`{"event":"order.paid","account_id":"acc_123"}`)

	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(payload)
	validSig := hex.EncodeToString(mac.Sum(nil))

	if !razorpay.VerifyWebhookSignature(payload, validSig, secret) {
		t.Fatalf("expected valid webhook signature to pass")
	}

	if razorpay.VerifyWebhookSignature(payload, "invalid_signature", secret) {
		t.Fatalf("expected invalid webhook signature to fail")
	}
}

func TestBillingServiceOrderCreationAndUpgrade(t *testing.T) {
	ctx := context.Background()
	wsID := uuid.New()
	secret := "sec_key_xyz987"
	limiter := llm.NewTokenBudgetLimiter()

	// Mock Razorpay Orders and Payments API server
	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		if strings.HasPrefix(r.URL.Path, "/payments/") {
			_, _ = w.Write([]byte(`{
				"id": "pay_test_captured_001",
				"entity": "payment",
				"amount": 85000,
				"currency": "INR",
				"status": "captured",
				"order_id": "order_test_rzp_999"
			}`))
			return
		}
		_, _ = w.Write([]byte(`{
			"id": "order_test_rzp_999",
			"entity": "order",
			"amount": 85000,
			"amount_due": 85000,
			"currency": "INR",
			"receipt": "rcpt_test_001",
			"status": "created",
			"attempts": 0,
			"notes": {"plan_tier": "TEAM"},
			"created_at": 1725000000
		}`))
	}))
	defer mockServer.Close()

	client := razorpay.NewRazorpayClient("rzp_test_key", secret)
	client.SetBaseURL(mockServer.URL)

	noopMailer := mailer.NewNoopSender()
	svc := razorpay.NewBillingService(nil, limiter, noopMailer, "https://app.scandrix.dev", "rzp_test_key", secret, "wh_sec_123")
	svc.SetClient(client)

	// 1. Create Order
	orderResp, err := svc.CreateSubscriptionOrder(ctx, wsID, license.TierTeam, "INR", "monthly")
	if err != nil {
		t.Fatalf("failed creating order: %v", err)
	}
	if orderResp.Amount != 85000 {
		t.Fatalf("expected 85000 paise for Teams INR monthly per dev, got %d", orderResp.Amount)
	}
	if orderResp.Currency != "INR" {
		t.Fatalf("expected INR, got %s", orderResp.Currency)
	}

	// 2. Generate valid signature
	paymentID := "pay_test_captured_001"
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(orderResp.OrderID + "|" + paymentID))
	validSig := hex.EncodeToString(mac.Sum(nil))

	// 3. Verify and Upgrade
	lic, err := svc.VerifyAndUpgrade(ctx, wsID, razorpay.VerifyPaymentRequest{
		OrderID:   orderResp.OrderID,
		PaymentID: paymentID,
		Signature: validSig,
		PlanTier:  "TEAM",
	})
	if err != nil {
		t.Fatalf("failed verifying payment and upgrading: %v", err)
	}

	if lic.PlanTier != "TEAM" {
		t.Fatalf("expected upgraded plan TEAM, got %s", lic.PlanTier)
	}
	if lic.TotalSeats != 1 {
		t.Fatalf("expected 1 base seat for single-seat Team purchase, got %d", lic.TotalSeats)
	}

	// 4. Verify token budget limiter initialized cleanly (0 = BYOK / ScanDrix Credits wallet)
	usedMonth, maxMonth, _, maxMin, exists := limiter.GetUsage(wsID)
	if !exists {
		t.Fatalf("expected workspace budget to exist in limiter")
	}
	if maxMonth != 0 {
		t.Fatalf("expected 0 monthly token cap for BYOK/Credits Teams plan, got %d", maxMonth)
	}
	if maxMin != 0 {
		t.Fatalf("expected 0 burst limit, got %d", maxMin)
	}
	if usedMonth != 0 {
		t.Fatalf("expected 0 used tokens initially")
	}

	// 5. Verify automatic email triggers: invoice & welcome email dispatched
	if noopMailer.LastPlanTier != "TEAM" {
		t.Fatalf("expected welcome email for TEAM plan, got %s", noopMailer.LastPlanTier)
	}
	if noopMailer.LastInvoice == nil {
		t.Fatalf("expected invoice email to be dispatched")
	}
	if noopMailer.LastInvoice.OrderID != orderResp.OrderID {
		t.Fatalf("expected invoice OrderID %s, got %s", orderResp.OrderID, noopMailer.LastInvoice.OrderID)
	}
	if noopMailer.LastInvoice.PaymentID != paymentID {
		t.Fatalf("expected invoice PaymentID %s, got %s", paymentID, noopMailer.LastInvoice.PaymentID)
	}
}

func TestProcessWebhookRefundEvents(t *testing.T) {
	ctx := context.Background()
	whSecret := "wh_sec_refund_test_999"
	limiter := llm.NewTokenBudgetLimiter()
	svc := razorpay.NewBillingService(nil, limiter, nil, "https://app.scandrix.dev", "rzp_test", "rzp_sec", whSecret)

	wsID := uuid.New()
	refundPayload := []byte(`{
		"event": "refund.processed",
		"payload": {
			"payment": {
				"entity": {
					"id": "pay_test_refund_111",
					"order_id": "order_test_refund_222",
					"notes": {
						"workspace_id": "` + wsID.String() + `"
					}
				}
			}
		}
	}`)

	mac := hmac.New(sha256.New, []byte(whSecret))
	mac.Write(refundPayload)
	validSig := hex.EncodeToString(mac.Sum(nil))

	// 1. Process valid refund webhook
	if err := svc.ProcessWebhook(ctx, refundPayload, validSig); err != nil {
		t.Fatalf("expected refund.processed to succeed, got error: %v", err)
	}

	// 2. Process with bad signature fails
	if err := svc.ProcessWebhook(ctx, refundPayload, "bad_sig"); err == nil {
		t.Fatalf("expected ProcessWebhook with invalid signature to fail")
	}
}

func TestBillingServiceMultiSeatAndSelfServeGuards(t *testing.T) {
	ctx := context.Background()
	wsID := uuid.New()
	secret := "test_rzp_secret_dev"
	limiter := llm.NewTokenBudgetLimiter()

	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		if strings.HasPrefix(r.URL.Path, "/payments/") {
			_, _ = w.Write([]byte(`{
				"id": "pay_test_captured_team5",
				"entity": "payment",
				"amount": 5000,
				"currency": "USD",
				"status": "captured",
				"order_id": "order_test_rzp_team5"
			}`))
			return
		}
		_, _ = w.Write([]byte(`{
			"id": "order_test_rzp_team5",
			"entity": "order",
			"amount": 5000,
			"amount_due": 5000,
			"currency": "USD",
			"receipt": "rcpt_test_team5",
			"status": "created",
			"attempts": 0,
			"notes": {"plan_tier": "TEAM", "quantity": "5"},
			"created_at": 1725000000
		}`))
	}))
	defer mockServer.Close()

	client := razorpay.NewRazorpayClient("rzp_test_key", secret)
	client.SetBaseURL(mockServer.URL)

	noopMailer := mailer.NewNoopSender()
	svc := razorpay.NewBillingService(nil, limiter, noopMailer, "https://app.scandrix.dev", "rzp_test_key", secret, "wh_sec_123")
	svc.SetClient(client)

	// Community and Enterprise must be rejected from self-serve checkout
	if _, err := svc.CreateSubscriptionOrder(ctx, wsID, license.TierCommunity, "USD", "monthly"); err == nil {
		t.Fatalf("expected free community plan checkout to fail")
	}
	if _, err := svc.CreateSubscriptionOrder(ctx, wsID, license.TierEnterprise, "USD", "monthly"); err == nil {
		t.Fatalf("expected enterprise quote-only checkout to fail")
	}

	// Legacy DEVELOPER alias normalizes onto TEAM ($10/dev/mo * 5 seats = $50.00 = 5000 cents)
	orderResp, err := svc.CreateSubscriptionOrder(ctx, wsID, license.TierDeveloper, "USD", "monthly", 5)
	if err != nil {
		t.Fatalf("failed creating multi-seat order: %v", err)
	}
	if orderResp.PlanTier != string(license.TierTeam) {
		t.Fatalf("expected normalized plan TEAM, got %s", orderResp.PlanTier)
	}
	if orderResp.UnitAmount != 1000 || orderResp.Quantity != 5 || orderResp.Amount != 5000 {
		t.Fatalf("expected 5 * 1000 = 5000 cents USD, got qty=%d unit=%d amount=%d", orderResp.Quantity, orderResp.UnitAmount, orderResp.Amount)
	}

	paymentID := "pay_test_captured_team5"
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(orderResp.OrderID + "|" + paymentID))
	validSig := hex.EncodeToString(mac.Sum(nil))

	lic, err := svc.VerifyAndUpgrade(ctx, wsID, razorpay.VerifyPaymentRequest{
		OrderID:   orderResp.OrderID,
		PaymentID: paymentID,
		Signature: validSig,
		PlanTier:  "TEAM",
		Quantity:  5,
	})
	if err != nil {
		t.Fatalf("failed verifying payment and upgrading: %v", err)
	}

	if lic.PlanTier != "TEAM" {
		t.Fatalf("expected upgraded plan TEAM, got %s", lic.PlanTier)
	}
}

type mockCouponStore struct {
	discount int64
	coupon   *database.BillingCoupon
	err      error
	redeemed []string
}

func (m *mockCouponStore) ValidateAndComputeCouponDiscount(_ context.Context, _ uuid.UUID, _, _, _ string, _ int64) (int64, *database.BillingCoupon, error) {
	if m.err != nil {
		return 0, nil, m.err
	}
	return m.discount, m.coupon, nil
}

func (m *mockCouponStore) RedeemCoupon(_ context.Context, _ uuid.UUID, code, orderID string, _ int64, _ string) error {
	m.redeemed = append(m.redeemed, code+":"+orderID)
	return nil
}

func TestBillingServiceCouponDiscountAndValidation(t *testing.T) {
	ctx := context.Background()
	wsID := uuid.New()
	limiter := llm.NewTokenBudgetLimiter()

	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"order_coupon_1","entity":"order","amount":4000,"currency":"USD","status":"created"}`))
	}))
	defer mockServer.Close()

	client := razorpay.NewRazorpayClient("rzp_test_key", "sec_key")
	client.SetBaseURL(mockServer.URL)

	svc := razorpay.NewBillingService(nil, limiter, nil, "https://app.scandrix.dev", "rzp_test_key", "sec_key", "wh")
	svc.SetClient(client)
	store := &mockCouponStore{
		discount: 1000,
		coupon:   &database.BillingCoupon{Code: "SAVE20", DiscountType: "percent", DiscountValue: 20},
	}
	svc.SetCouponStore(store)

	// 5 seats * $10 = 5000 cents - 1000 cents coupon = 4000 cents
	orderResp, err := svc.CreateSubscriptionOrderWithCoupon(ctx, wsID, license.TierTeam, "USD", "monthly", 5, "SAVE20")
	if err != nil {
		t.Fatalf("expected coupon order to succeed: %v", err)
	}
	if orderResp.OriginalAmount != 5000 || orderResp.DiscountAmount != 1000 || orderResp.Amount != 4000 || orderResp.CouponCode != "SAVE20" {
		t.Fatalf("unexpected coupon breakdown: %+v", orderResp)
	}
	if len(store.redeemed) != 1 || store.redeemed[0] != "SAVE20:order_coupon_1" {
		t.Fatalf("expected redemption recorded for order_coupon_1, got %+v", store.redeemed)
	}

	// Excessively discounted order leaving < $1.00 must be rejected cleanly
	store.discount = 4950
	if _, err := svc.CreateSubscriptionOrderWithCoupon(ctx, wsID, license.TierTeam, "USD", "monthly", 5, "SAVE20"); err == nil {
		t.Fatal("expected coupon leaving < 100 minor units to be rejected")
	}
}
