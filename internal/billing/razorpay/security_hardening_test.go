package razorpay_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/api/controllers"
	"github.com/scandrix/backend/internal/billing/razorpay"
	"github.com/scandrix/backend/internal/enterprise/license"
	"github.com/scandrix/backend/internal/llm"
	"github.com/stretchr/testify/require"
)

func TestProductionRejectsRazorpayTestKeys(t *testing.T) {
	t.Setenv("APP_ENV", "production")
	t.Setenv("SCANDRIX_ALLOW_TEST_BILLING", "")

	client := razorpay.NewRazorpayClient("rzp_test_prod_block", "secret_123")
	svc := razorpay.NewBillingService(nil, llm.NewTokenBudgetLimiter(), nil, "https://app.scandrix.dev", "rzp_test_prod_block", "secret_123", "wh_sec_123")
	svc.SetClient(client)

	ctx := context.Background()
	wsID := uuid.New()

	_, err := svc.CreateSubscriptionOrder(ctx, wsID, license.TierTeam, "USD", "monthly", 1)
	require.Error(t, err)
	require.Contains(t, err.Error(), "rzp_test_*")

	_, err = svc.CreateCreditCheckout(ctx, wsID, 25, "owner@acme.test")
	require.Error(t, err)
	require.Contains(t, err.Error(), "rzp_test_*")

	_, err = svc.CreateCreditPaymentMethodCheckout(ctx, wsID, "owner@acme.test")
	require.Error(t, err)
	require.Contains(t, err.Error(), "rzp_test_*")

	_, err = svc.VerifyAndUpgrade(ctx, wsID, razorpay.VerifyPaymentRequest{
		OrderID: "order_1", PaymentID: "pay_1", Signature: "sig_1",
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "rzp_test_*")

	_, err = svc.VerifyCreditPayment(ctx, wsID, "order_1", "pay_1", "sig_1")
	require.Error(t, err)
	require.Contains(t, err.Error(), "rzp_test_*")

	require.False(t, svc.VerifyWebhookSignature([]byte(`{}`), "any"))
}

func TestCreditCheckoutRoundingConsistency(t *testing.T) {
	var capturedAmount int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req razorpay.PaymentLinkRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		capturedAmount = req.Amount
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(razorpay.PaymentLinkResponse{
			ID:       "plink_round_1",
			OrderID:  "order_round_1",
			ShortURL: "https://rzp.io/i/round1",
		})
	}))
	defer srv.Close()

	client := razorpay.NewRazorpayClient("rzp_test_round", "sec_round")
	client.SetBaseURL(srv.URL)
	svc := razorpay.NewBillingService(nil, nil, nil, "https://app.scandrix.dev", "rzp_test_round", "sec_round", "wh_sec_round")
	svc.SetClient(client)

	res, err := svc.CreateCreditCheckout(context.Background(), uuid.New(), 25.559, "buyer@acme.test")
	require.NoError(t, err)
	require.Equal(t, int64(2556), capturedAmount)
	require.Equal(t, 25.56, res.CreditUsd)
	require.Equal(t, 25.56, res.ChargeUsd)
}

func TestWebhookRejectsUnrecognizedOrderInsteadOfNotesFallback(t *testing.T) {
	repo, attackerWS := billingTestRepository(t)

	const secret = "wh_sec_no_notes_fallback"
	svc := razorpay.NewBillingService(repo, llm.NewTokenBudgetLimiter(), nil, "https://app.scandrix.dev", "rzp_test_1", "sec_1", secret)
	ctrl := controllers.NewBillingController(svc, repo, nil)
	router := ctrl.WebhookRoutes()

	forgedOrder := "order_forged_" + uuid.NewString()[:8]
	payload := []byte(fmt.Sprintf(
		`{"event":"payment.captured","payload":{"payment":{"entity":{"id":"pay_forged_1","order_id":"%s","status":"captured","notes":{"workspace_id":"%s","kind":"credit_topup"}}}}}`,
		forgedOrder, attackerWS.String(),
	))
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(payload)
	sig := hex.EncodeToString(mac.Sum(nil))

	req := httptest.NewRequest(http.MethodPost, "/razorpay", bytes.NewReader(payload))
	req.Header.Set("X-Razorpay-Signature", sig)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	require.Equal(t, http.StatusUnprocessableEntity, rec.Code, "unrecognized order with notes workspace_id must fail closed")
}

func TestTrialPaymentFingerprintDeduplicationAcrossWorkspaces(t *testing.T) {
	repo, ws1 := billingTestRepository(t)
	_, ws2 := billingTestRepository(t)
	ctx := context.Background()

	// Ensure 079 migration table exists when running inside postgres_test isolated schema.
	_, err := sharedAdmin.Exec(ctx, fmt.Sprintf(`
		CREATE TABLE IF NOT EXISTS %s.trial_payment_fingerprints (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			provider TEXT NOT NULL DEFAULT 'razorpay',
			fingerprint_hash VARCHAR(64) NOT NULL,
			workspace_id UUID NOT NULL REFERENCES %s.workspaces(id) ON DELETE CASCADE,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			CONSTRAINT uq_trial_payment_fp UNIQUE (provider, fingerprint_hash)
		);
		GRANT SELECT, INSERT, UPDATE, DELETE ON TABLE %s.trial_payment_fingerprints TO %s;`, sharedSchema, sharedSchema, sharedSchema, sharedRole))
	require.NoError(t, err)

	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(razorpay.PaymentResponse{
			ID:      "pay_card_1",
			OrderID: "order_card_1",
			Status:  "captured",
			Method:  "card",
			CardID:  "card_shared_123",
			Card: &razorpay.PaymentCardMetadata{
				ID:          "card_shared_123",
				Fingerprint: "fp_same_physical_card_999",
			},
		})
	}))
	defer srv.Close()

	client := razorpay.NewRazorpayClient("rzp_test_fp", "sec_fp")
	client.SetBaseURL(srv.URL)
	svc := razorpay.NewBillingService(repo, nil, nil, "https://app.scandrix.dev", "rzp_test_fp", "sec_fp", "wh_fp")
	svc.SetClient(client)

	allowed1, err := repo.ClaimTrialPaymentFingerprint(ctx, ws1, "razorpay", "card_fp:fp_same_physical_card_999")
	require.NoError(t, err)
	require.True(t, allowed1)

	// Re-verifying the same card for ws1 is permitted.
	allowedSameWS, err := repo.ClaimTrialPaymentFingerprint(ctx, ws1, "razorpay", "card_fp:fp_same_physical_card_999")
	require.NoError(t, err)
	require.True(t, allowedSameWS)

	// Reusing the same card fingerprint on ws2 via ProcessVerifiedWebhook must fail closed.
	require.NoError(t, repo.CreateCreditCheckoutOrder(ctx, ws2, "order_card_ws2", 0, 1.0, 0, "USD", "plink_ws2", "https://rzp.io/i/ws2"))
	webhookPayload := []byte(`{"event":"payment_link.paid","payload":{"payment":{"entity":{"id":"pay_card_1","method":"card"}},"payment_link":{"entity":{"id":"plink_ws2","reference_id":"order_card_ws2","order_id":"order_card_ws2"}}}}`)
	err = svc.ProcessVerifiedWebhook(ctx, webhookPayload)
	require.Error(t, err)
	require.Contains(t, err.Error(), "already used by another workspace")
	require.GreaterOrEqual(t, atomic.LoadInt32(&hits), int32(1))
}
