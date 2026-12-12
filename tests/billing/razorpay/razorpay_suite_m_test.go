// Package razorpay_test implements Suite M: Razorpay Payment, Subscription & FinOps Security Tests.
package razorpay_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/api/controllers"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/auth/mailer"
	"github.com/scandrix/backend/internal/billing/razorpay"
	"github.com/scandrix/backend/internal/cron"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/llm"
	"github.com/scandrix/backend/pkg/models"
	"github.com/scandrix/backend/tests/testenv"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ═══════════════════════════════════════════════════════════════
// 1. CRYPTOGRAPHIC SIGNATURE & RAW-BODY INTEGRITY TESTS
// ═══════════════════════════════════════════════════════════════

func TestCryptographicSignatureAndRawBodyIntegrity(t *testing.T) {
	keySecret := testenv.RazorpayKeySecret()
	webhookSecret := testenv.RazorpayWebhookSecret()

	t.Run("ValidHMACSignaturesForCheckoutAndWebhooks", func(t *testing.T) {
		orderID := "order_crypt_test_001"
		paymentID := "pay_crypt_test_001"
		subscriptionID := "sub_crypt_test_001"

		// 1. Order Checkout signature: HMAC-SHA256(order_id + "|" + payment_id, keySecret)
		orderSig := signCheckout(keySecret, orderID, paymentID)
		assert.True(t, razorpay.VerifyPaymentSignature(orderID, paymentID, orderSig, keySecret))

		// 2. Subscription Checkout signature: HMAC-SHA256(payment_id + "|" + subscription_id, keySecret)
		subSig := signSubscriptionCheckout(keySecret, paymentID, subscriptionID)
		assert.True(t, razorpay.VerifySubscriptionSignature(paymentID, subscriptionID, subSig, keySecret))

		// 3. Webhook signature: HMAC-SHA256(raw_body, webhookSecret)
		rawBody := []byte(`{"event":"payment.captured","payload":{"payment":{"entity":{"id":"pay_001"}}}}`)
		whSig := signPayload(webhookSecret, rawBody)
		assert.True(t, razorpay.VerifyWebhookSignature(rawBody, whSig, webhookSecret))
	})

	t.Run("ConstantTimeComparisonSafety_NoPanicsOnMismatchedLengths", func(t *testing.T) {
		orderID := "order_len_test"
		paymentID := "pay_len_test"
		validSig := signCheckout(keySecret, orderID, paymentID)

		// Assert handling mismatched buffer lengths without throwing uncaught RangeError/panic
		mismatchedInputs := []string{
			"",
			"a",
			"short_sig",
			validSig[:32],                    // Truncated (32 bytes instead of 64 hex characters)
			validSig + "extra_bytes",          // Longer than expected
			validSig + validSig,               // Double length
			"zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz", // Non-hex payload
		}

		for _, testSig := range mismatchedInputs {
			assert.NotPanics(t, func() {
				res := razorpay.VerifyPaymentSignature(orderID, paymentID, testSig, keySecret)
				assert.False(t, res, "mismatched signature must return false")
			})
			assert.NotPanics(t, func() {
				res := razorpay.VerifySubscriptionSignature(paymentID, "sub_123", testSig, keySecret)
				assert.False(t, res, "mismatched subscription signature must return false")
			})
			assert.NotPanics(t, func() {
				res := razorpay.VerifyWebhookSignature([]byte("sample_payload"), testSig, webhookSecret)
				assert.False(t, res, "mismatched webhook signature must return false")
			})
		}
	})

	t.Run("RawBodyIntegrity_ExtraWhitespaceDifferential", func(t *testing.T) {
		client, repo := setupTestRepoAndClient(t)
		wsID := createTestWorkspace(t, client, "rawbody")

		orderID := "order_rawbody_" + wsID.String()[:8]
		paymentID := "pay_rawbody_" + wsID.String()[:8]

		// Record transaction so PrepareVerifiedWebhook can resolve tenant
		require.NoError(t, repo.RecordBillingTransaction(context.Background(), &models.BillingTransaction{
			ID:          uuid.New(),
			WorkspaceID: wsID,
			Provider:    "razorpay",
			OrderID:     orderID,
			Amount:      85000,
			Currency:    "INR",
			PlanTier:    "TEAM",
			Status:      "created",
		}))

		// Webhook payload with extra formatting, newlines, and spaces
		formattedJSON := []byte("{\n  \"event\": \"payment.captured\",\n  \"payload\": {\n    \"payment\": {\n      \"entity\": {\n        \"id\": \"" + paymentID + "\",\n        \"order_id\": \"" + orderID + "\",\n        \"amount\": 85000,\n        \"currency\": \"INR\",\n        \"status\": \"captured\"\n      }\n    }\n  }\n}\n")

		validRawSig := signPayload(webhookSecret, formattedJSON)

		// 1. Raw body verification succeeds
		assert.True(t, razorpay.VerifyWebhookSignature(formattedJSON, validRawSig, webhookSecret))

		// 2. Re-serialized JSON removes formatting; verification on re-serialized bytes MUST FAIL
		var parsed map[string]any
		require.NoError(t, json.Unmarshal(formattedJSON, &parsed))
		compactJSON, err := json.Marshal(parsed)
		require.NoError(t, err)
		assert.False(t, razorpay.VerifyWebhookSignature(compactJSON, validRawSig, webhookSecret),
			"verification on re-serialized JSON must fail when signature was computed over raw formatted body")

		// 3. HTTP Ingress verification uses raw request buffer (req.rawBody)
		svc := razorpay.NewBillingService(repo, nil, nil, "", testenv.RazorpayKeyID(), keySecret, webhookSecret)
		ctrl := controllers.NewBillingController(svc, repo, nil, webhookSecret)

		req := httptest.NewRequest(http.MethodPost, "/webhooks/razorpay", bytes.NewReader(formattedJSON))
		req.Header.Set("X-Razorpay-Signature", validRawSig)
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()

		ctrl.WebhookRoutes().ServeHTTP(rr, req)
		assert.Equal(t, http.StatusOK, rr.Code)
		assert.Contains(t, rr.Body.String(), `"accepted"`)
	})

	t.Run("SigningWebhookWithKeySecretInsteadOfWebhookSecretIsRejected", func(t *testing.T) {
		_, repo := setupTestRepoAndClient(t)
		svc := razorpay.NewBillingService(repo, nil, nil, "", testenv.RazorpayKeyID(), keySecret, webhookSecret)
		ctrl := controllers.NewBillingController(svc, repo, nil, webhookSecret)

		payload := []byte(`{"event":"payment.captured","payload":{"payment":{"entity":{"id":"pay_spoofed_01","order_id":"order_spoofed_01"}}}}`)
		// Attacker signs webhook using key_secret instead of webhook_secret
		spoofedSignature := signPayload(keySecret, payload)

		req := httptest.NewRequest(http.MethodPost, "/webhooks/razorpay", bytes.NewReader(payload))
		req.Header.Set("X-Razorpay-Signature", spoofedSignature)
		rr := httptest.NewRecorder()

		ctrl.WebhookRoutes().ServeHTTP(rr, req)
		assert.Equal(t, http.StatusUnauthorized, rr.Code)
		assert.Contains(t, rr.Body.String(), "unauthorized webhook delivery")
	})
}

// ═══════════════════════════════════════════════════════════════
// 2. PRICE, CURRENCY & CROSS-TENANT ORDER BINDING TESTS
// ═══════════════════════════════════════════════════════════════

func TestPriceCurrencyAndCrossTenantOrderBinding(t *testing.T) {
	client, repo := setupTestRepoAndClient(t)
	keySecret := testenv.RazorpayKeySecret()
	webhookSecret := testenv.RazorpayWebhookSecret()

	t.Run("ServerIgnoresClientPricesAndCalculatesStrictlyFromServerPlanDefinitions", func(t *testing.T) {
		wsID := createTestWorkspace(t, client, "price-bind")

		// Mock Razorpay Orders API server
		mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var ordReq razorpay.OrderRequest
			_ = json.NewDecoder(r.Body).Decode(&ordReq)
			// Order amount must be 85000 (Team plan price), not client-provided 100
			assert.Equal(t, int64(85000), ordReq.Amount)
			assert.Equal(t, "INR", ordReq.Currency)

			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(razorpay.OrderResponse{
				ID:        "order_server_priced_001",
				Amount:    ordReq.Amount,
				Currency:  ordReq.Currency,
				Status:    "created",
				CreatedAt: time.Now().Unix(),
			})
		}))
		defer mockServer.Close()

		rzpClient := razorpay.NewRazorpayClient(testenv.RazorpayKeyID(), keySecret)
		rzpClient.SetBaseURL(mockServer.URL)

		svc := razorpay.NewBillingService(repo, nil, nil, "", testenv.RazorpayKeyID(), keySecret, webhookSecret)
		svc.SetClient(rzpClient)

		ctrl := controllers.NewBillingController(svc, repo, nil, webhookSecret)

		// Client attempts to pass amount: 100 (₹1) and price: 100 for TEAM plan (₹850)
		tamperedPayload := []byte(`{
			"plan": "TEAM",
			"currency": "INR",
			"billing_interval": "monthly",
			"amount": 100,
			"price": 100
		}`)

		req := httptest.NewRequest(http.MethodPost, "/billing/order", bytes.NewReader(tamperedPayload))
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(auth.WithWorkspaceContext(req.Context(), wsID))
		rr := httptest.NewRecorder()

		ctrl.ProtectedRoutes().ServeHTTP(rr, req)
		require.Equal(t, http.StatusOK, rr.Code)

		var resp razorpay.CreateOrderResponse
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
		assert.Equal(t, int64(85000), resp.Amount, "server must ignore client amount and enforce server-defined price (85000)")

		// Verify database stored the genuine server-side amount
		stored, err := repo.GetBillingTransaction(context.Background(), wsID, resp.OrderID)
		require.NoError(t, err)
		require.NotNil(t, stored)
		assert.Equal(t, int64(85000), stored.Amount)
	})

	t.Run("CrossTenantOrderSwapRejectedWith403And0StateChanges", func(t *testing.T) {
		wsTenantA := createTestWorkspace(t, client, "tenant-a")
		wsTenantB := createTestWorkspace(t, client, "tenant-b")

		orderA := "order_swap_tenant_a_" + wsTenantA.String()[:8]
		payA := "pay_swap_tenant_a_" + wsTenantA.String()[:8]

		// Record order under Tenant_A
		require.NoError(t, repo.RecordBillingTransaction(context.Background(), &models.BillingTransaction{
			ID:          uuid.New(),
			WorkspaceID: wsTenantA,
			Provider:    "razorpay",
			OrderID:     orderA,
			Amount:      85000,
			Currency:    "INR",
			PlanTier:    "TEAM",
			Status:      "created",
		}))

		validSig := signCheckout(keySecret, orderA, payA)

		// Mock Razorpay API server returning captured payment
		mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(razorpay.PaymentResponse{
				ID:       payA,
				OrderID:  orderA,
				Amount:   85000,
				Currency: "INR",
				Status:   "captured",
			})
		}))
		defer mockServer.Close()

		rzpClient := razorpay.NewRazorpayClient(testenv.RazorpayKeyID(), keySecret)
		rzpClient.SetBaseURL(mockServer.URL)

		svc := razorpay.NewBillingService(repo, nil, nil, "", testenv.RazorpayKeyID(), keySecret, webhookSecret)
		svc.SetClient(rzpClient)
		ctrl := controllers.NewBillingController(svc, repo, nil, webhookSecret)

		// Tenant_B attempts to claim Tenant_A's valid order and payment signature
		verifyPayload := []byte(fmt.Sprintf(`{
			"razorpay_order_id": "%s",
			"razorpay_payment_id": "%s",
			"razorpay_signature": "%s",
			"plan_tier": "TEAM"
		}`, orderA, payA, validSig))

		req := httptest.NewRequest(http.MethodPost, "/billing/verify", bytes.NewReader(verifyPayload))
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(auth.WithWorkspaceContext(req.Context(), wsTenantB)) // Authenticated as Tenant_B
		rr := httptest.NewRecorder()

		ctrl.ProtectedRoutes().ServeHTTP(rr, req)

		// Assert 403 Forbidden with cross-tenant detection message
		assert.Equal(t, http.StatusForbidden, rr.Code)
		assert.Contains(t, rr.Body.String(), "cross-tenant order swap detected")

		// Assert 0 state changes for Tenant_B: Tenant_B does NOT receive license or seats
		licB, err := repo.GetActiveLicense(context.Background(), wsTenantB)
		require.NoError(t, err)
		assert.Nil(t, licB, "Tenant B must NOT receive an active license from swapped order")

		// Assert Tenant_A's order remains uncaptured by Tenant_B
		storedA, err := repo.GetBillingTransaction(context.Background(), wsTenantA, orderA)
		require.NoError(t, err)
		assert.Equal(t, "created", storedA.Status, "Tenant A transaction must remain in created status")
	})

	t.Run("CurrencyDowngradeTamperingBlockedAndFlagged", func(t *testing.T) {
		wsID := createTestWorkspace(t, client, "curr-tamper")
		orderID := "order_usd_tampered_" + wsID.String()[:8]
		payID := "pay_usd_tampered_" + wsID.String()[:8]

		// Order created with currency: USD and amount: 9900 ($99.00)
		require.NoError(t, repo.RecordBillingTransaction(context.Background(), &models.BillingTransaction{
			ID:          uuid.New(),
			WorkspaceID: wsID,
			Provider:    "razorpay",
			OrderID:     orderID,
			Amount:      9900,
			Currency:    "USD",
			PlanTier:    "TEAM",
			Status:      "created",
		}))

		// Attacker sends payment.captured claiming currency: "INR" with amount: 9900 (₹99.00 instead of $99.00)
		mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(razorpay.PaymentResponse{
				ID:       payID,
				OrderID:  orderID,
				Amount:   9900,
				Currency: "INR",
				Status:   "captured",
			})
		}))
		defer mockServer.Close()

		rzpClient := razorpay.NewRazorpayClient(testenv.RazorpayKeyID(), keySecret)
		rzpClient.SetBaseURL(mockServer.URL)

		svc := razorpay.NewBillingService(repo, nil, nil, "", testenv.RazorpayKeyID(), keySecret, webhookSecret)
		svc.SetClient(rzpClient)

		webhookPayload := []byte(fmt.Sprintf(`{
			"event": "payment.captured",
			"payload": {
				"payment": {
					"entity": {
						"id": "%s",
						"order_id": "%s",
						"amount": 9900,
						"currency": "INR",
						"status": "captured"
					}
				}
			}
		}`, payID, orderID))

		err := svc.ProcessVerifiedWebhook(context.Background(), webhookPayload)
		require.Error(t, err, "currency mismatch must be rejected")
		assert.Contains(t, err.Error(), "currency mismatch")

		// Assert transaction is flagged as currency_mismatch_fraud in database
		stored, err := repo.GetBillingTransaction(context.Background(), wsID, orderID)
		require.NoError(t, err)
		assert.Equal(t, "currency_mismatch_fraud", stored.Status)

		// Assert 0 credits or licenses unlocked
		lic, err := repo.GetActiveLicense(context.Background(), wsID)
		require.NoError(t, err)
		assert.Nil(t, lic, "tampered transaction must never unlock paid license")
	})
}

// ═══════════════════════════════════════════════════════════════
// 3. CONCURRENCY & RACE CONDITION TESTS (/verify vs. Webhook Collision)
// ═══════════════════════════════════════════════════════════════

func TestConcurrencyAndRaceCondition_VerifyVsWebhookCollision(t *testing.T) {
	client, repo := setupTestRepoAndClient(t)
	keySecret := testenv.RazorpayKeySecret()
	webhookSecret := testenv.RazorpayWebhookSecret()
	wsID := createTestWorkspace(t, client, "race-cond")

	orderID := "order_collision_" + wsID.String()[:8]
	payID := "pay_collision_" + wsID.String()[:8]

	require.NoError(t, repo.RecordBillingTransaction(context.Background(), &models.BillingTransaction{
		ID:              uuid.New(),
		WorkspaceID:     wsID,
		Provider:        "razorpay",
		OrderID:         orderID,
		Amount:          85000,
		Currency:        "INR",
		PlanTier:        "TEAM",
		BillingInterval: "monthly",
		Status:          "created",
	}))

	// Mock server returns captured payment
	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(razorpay.PaymentResponse{
			ID:       payID,
			OrderID:  orderID,
			Amount:   85000,
			Currency: "INR",
			Status:   "captured",
		})
	}))
	defer mockServer.Close()

	rzpClient := razorpay.NewRazorpayClient(testenv.RazorpayKeyID(), keySecret)
	rzpClient.SetBaseURL(mockServer.URL)

	limiter := llm.NewTokenBudgetLimiter()
	svc := razorpay.NewBillingService(repo, limiter, nil, "", testenv.RazorpayKeyID(), keySecret, webhookSecret)
	svc.SetClient(rzpClient)
	ctrl := controllers.NewBillingController(svc, repo, limiter, webhookSecret)

	verifySig := signCheckout(keySecret, orderID, payID)
	verifyBody := []byte(fmt.Sprintf(`{"razorpay_order_id":"%s","razorpay_payment_id":"%s","razorpay_signature":"%s","plan_tier":"TEAM"}`, orderID, payID, verifySig))

	whPayload := []byte(fmt.Sprintf(`{"event":"payment.captured","payload":{"payment":{"entity":{"id":"%s","order_id":"%s","amount":85000,"currency":"INR","status":"captured"}}}}`, payID, orderID))
	whSig := signPayload(webhookSecret, whPayload)

	const totalRequests = 20
	var wg sync.WaitGroup
	errs := make(chan error, totalRequests)

	// Fire 10 concurrent requests to /verify and 10 to /webhooks/razorpay
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodPost, "/billing/verify", bytes.NewReader(verifyBody))
			req.Header.Set("Content-Type", "application/json")
			req = req.WithContext(auth.WithWorkspaceContext(req.Context(), wsID))
			rr := httptest.NewRecorder()
			ctrl.ProtectedRoutes().ServeHTTP(rr, req)
			if rr.Code != http.StatusOK {
				errs <- fmt.Errorf("verify failed with status %d: %s", rr.Code, rr.Body.String())
			}
		}()
	}

	for i := 0; i < 10; i++ {
		wg.Add(1)
		eventIdx := i
		go func() {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodPost, "/webhooks/razorpay", bytes.NewReader(whPayload))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Razorpay-Signature", whSig)
			// Half with identical event ID, half with distinct event IDs
			if eventIdx < 5 {
				req.Header.Set("X-Razorpay-Event-Id", "evt_shared_idempotent_race")
			} else {
				req.Header.Set("X-Razorpay-Event-Id", fmt.Sprintf("evt_distinct_race_%d", eventIdx))
			}
			rr := httptest.NewRecorder()
			ctrl.WebhookRoutes().ServeHTTP(rr, req)
			if rr.Code != http.StatusOK {
				errs <- fmt.Errorf("webhook failed with status %d: %s", rr.Code, rr.Body.String())
			}
		}()
	}

	wg.Wait()
	close(errs)

	for err := range errs {
		require.NoError(t, err)
	}

	// Database Inspection: Assert exactly once execution
	ctx := context.Background()
	require.NoError(t, client.ExecWithTenant(ctx, wsID, func(pgTx pgx.Tx) error {
		var creditCount int
		err := pgTx.QueryRow(ctx, `SELECT COUNT(*) FROM org_credit_ledger WHERE workspace_id = $1 AND payment_id = $2`, wsID, payID).Scan(&creditCount)
		require.NoError(t, err)
		assert.Equal(t, 1, creditCount, "credit ledger must be incremented exactly once without duplicates")

		var licCount int
		err = pgTx.QueryRow(ctx, `SELECT COUNT(*) FROM organization_licenses WHERE workspace_id = $1`, wsID).Scan(&licCount)
		require.NoError(t, err)
		assert.Equal(t, 1, licCount, "organization license must be provisioned exactly once")

		var seatCount int
		err = pgTx.QueryRow(ctx, `SELECT COUNT(*) FROM organization_billing_seats WHERE workspace_id = $1`, wsID).Scan(&seatCount)
		require.NoError(t, err)
		assert.Equal(t, 1, seatCount, "organization billing seats must have exactly one row")

		var auditCount int
		err = pgTx.QueryRow(ctx, `SELECT COUNT(*) FROM audit_logs WHERE workspace_id = $1 AND action = 'workspace.plan_upgrade'`, wsID).Scan(&auditCount)
		require.NoError(t, err)
		assert.Equal(t, 1, auditCount, "plan upgrade audit log must be recorded exactly once")

		return nil
	}))
}

// ═══════════════════════════════════════════════════════════════
// 4. OUT-OF-ORDER WEBHOOK & MONOTONIC STATE MACHINE TESTS
// ═══════════════════════════════════════════════════════════════

func TestOutOfOrderWebhookAndMonotonicStateMachine(t *testing.T) {
	client, repo := setupTestRepoAndClient(t)
	keySecret := testenv.RazorpayKeySecret()
	webhookSecret := testenv.RazorpayWebhookSecret()

	t.Run("CapturedBeforeFailed_OrderRemainsCapturedAndPlanNotRevoked", func(t *testing.T) {
		wsID := createTestWorkspace(t, client, "ooo-fail")
		orderID := "order_ooo_retry_" + wsID.String()[:8]
		paySuccess := "pay_success_attempt2"
		payFail := "pay_failed_attempt1"

		require.NoError(t, repo.RecordBillingTransaction(context.Background(), &models.BillingTransaction{
			ID:          uuid.New(),
			WorkspaceID: wsID,
			Provider:    "razorpay",
			OrderID:     orderID,
			Amount:      85000,
			Currency:    "INR",
			PlanTier:    "TEAM",
			Status:      "created",
		}))

		mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(razorpay.PaymentResponse{
				ID:       paySuccess,
				OrderID:  orderID,
				Amount:   85000,
				Currency: "INR",
				Status:   "captured",
			})
		}))
		defer mockServer.Close()

		rzpClient := razorpay.NewRazorpayClient(testenv.RazorpayKeyID(), keySecret)
		rzpClient.SetBaseURL(mockServer.URL)
		svc := razorpay.NewBillingService(repo, nil, nil, "", testenv.RazorpayKeyID(), keySecret, webhookSecret)
		svc.SetClient(rzpClient)

		// 1. Deliver payment.captured (Attempt #2) FIRST
		capPayload := []byte(fmt.Sprintf(`{"event":"payment.captured","payload":{"payment":{"entity":{"id":"%s","order_id":"%s","amount":85000,"currency":"INR","status":"captured"}}}}`, paySuccess, orderID))
		require.NoError(t, svc.ProcessVerifiedWebhook(context.Background(), capPayload))

		stored, err := repo.GetBillingTransaction(context.Background(), wsID, orderID)
		require.NoError(t, err)
		assert.Equal(t, "captured", stored.Status)

		// 2. Deliver payment.failed (Attempt #1) SECOND
		failPayload := []byte(fmt.Sprintf(`{"event":"payment.failed","payload":{"payment":{"entity":{"id":"%s","order_id":"%s"}}}}`, payFail, orderID))
		require.NoError(t, svc.ProcessVerifiedWebhook(context.Background(), failPayload))

		// Monotonic state check: order remains CAPTURED and license is NOT revoked
		storedAfter, err := repo.GetBillingTransaction(context.Background(), wsID, orderID)
		require.NoError(t, err)
		assert.Equal(t, "captured", storedAfter.Status, "out-of-order failure must not override captured state")

		lic, err := repo.GetActiveLicense(context.Background(), wsID)
		require.NoError(t, err)
		require.NotNil(t, lic)
		assert.Equal(t, "TEAM", lic.PlanTier, "team plan must remain active")
	})

	t.Run("AuthorizedWithoutCaptured_UnlocksZeroCreditsOrSeats", func(t *testing.T) {
		wsID := createTestWorkspace(t, client, "auth-trap")
		orderID := "order_auth_trap_" + wsID.String()[:8]
		payID := "pay_auth_trap_" + wsID.String()[:8]

		require.NoError(t, repo.RecordBillingTransaction(context.Background(), &models.BillingTransaction{
			ID:          uuid.New(),
			WorkspaceID: wsID,
			Provider:    "razorpay",
			OrderID:     orderID,
			Amount:      85000,
			Currency:    "INR",
			PlanTier:    "TEAM",
			Status:      "created",
		}))

		svc := razorpay.NewBillingService(repo, nil, nil, "", testenv.RazorpayKeyID(), keySecret, webhookSecret)

		// Deliver payment.authorized without payment.captured
		authPayload := []byte(fmt.Sprintf(`{"event":"payment.authorized","payload":{"payment":{"entity":{"id":"%s","order_id":"%s"}}}}`, payID, orderID))
		require.NoError(t, svc.ProcessVerifiedWebhook(context.Background(), authPayload))

		stored, err := repo.GetBillingTransaction(context.Background(), wsID, orderID)
		require.NoError(t, err)
		assert.Equal(t, "authorized", stored.Status)

		// Assert 0 credits or paid licenses unlocked
		entries, err := repo.GetCreditLedgerEntries(context.Background(), wsID)
		require.NoError(t, err)
		assert.Empty(t, entries, "authorized payment must NOT credit the ledger")

		lic, err := repo.GetActiveLicense(context.Background(), wsID)
		require.NoError(t, err)
		assert.Nil(t, lic, "authorized payment must NOT grant a paid license")
	})

	t.Run("SubscriptionCharged200msBeforeSubscriptionActivatedReconcilesCleanly", func(t *testing.T) {
		wsID := createTestWorkspace(t, client, "sub-recon")
		subID := "sub_recon_" + wsID.String()[:8]

		svc := razorpay.NewBillingService(repo, nil, nil, "", testenv.RazorpayKeyID(), keySecret, webhookSecret)

		// Unregistered subscription webhook must fail closed (anti-spoofing guard)
		unknownPayload := []byte(fmt.Sprintf(`{"event":"subscription.activated","payload":{"subscription":{"entity":{"id":"sub_unknown_forged","quantity":10,"notes":{"workspace_id":"%s"}}}}}`, wsID.String()))
		require.Error(t, svc.ProcessVerifiedWebhook(context.Background(), unknownPayload))

		require.NoError(t, repo.UpsertBillingSubscription(context.Background(), &database.BillingSubscriptionRecord{
			WorkspaceID:     wsID,
			SubscriptionID:  subID,
			PlanTier:        "TEAM",
			BillingInterval: "monthly",
			SeatCount:       10,
			Status:          "created",
		}))

		// 1. subscription.charged arrives FIRST
		chargedPayload := []byte(fmt.Sprintf(`{
			"event": "subscription.charged",
			"payload": {
				"subscription": {
					"entity": {
						"id": "%s",
						"quantity": 10,
						"notes": {"workspace_id": "%s"}
					}
				},
				"payment": {
					"entity": {"id": "pay_sub_charge_01"}
				}
			}
		}`, subID, wsID.String()))
		require.NoError(t, svc.ProcessVerifiedWebhook(context.Background(), chargedPayload))

		// 2. Simulate 200ms network delay before subscription.activated
		time.Sleep(200 * time.Millisecond)

		// 3. subscription.activated arrives SECOND
		activatedPayload := []byte(fmt.Sprintf(`{
			"event": "subscription.activated",
			"payload": {
				"subscription": {
					"entity": {
						"id": "%s",
						"quantity": 10,
						"notes": {"workspace_id": "%s"}
					}
				}
			}
		}`, subID, wsID.String()))
		require.NoError(t, svc.ProcessVerifiedWebhook(context.Background(), activatedPayload))

		// Assert clean reconciliation into ACTIVE subscription
		lic, err := repo.GetActiveLicense(context.Background(), wsID)
		require.NoError(t, err)
		require.NotNil(t, lic)
		assert.Equal(t, "TEAM", lic.PlanTier)
		assert.Equal(t, 10, lic.TotalSeats)
	})
}

// ═══════════════════════════════════════════════════════════════
// 5. SUBSCRIPTION LIFECYCLE, UPI AUTOPAY & SEAT ENFORCEMENT TESTS
// ═══════════════════════════════════════════════════════════════

func TestSubscriptionLifecycleAndSeatEnforcement(t *testing.T) {
	client, repo := setupTestRepoAndClient(t)
	keySecret := testenv.RazorpayKeySecret()
	webhookSecret := testenv.RazorpayWebhookSecret()

	t.Run("FullSubscriptionLifecycle_FromMandateToGracePeriodAndDowngrade", func(t *testing.T) {
		wsID := createTestWorkspace(t, client, "sub-life")
		subID := "sub_lifecycle_" + wsID.String()[:8]
		noopMailer := mailer.NewNoopSender()
		svc := razorpay.NewBillingService(repo, nil, noopMailer, "https://app.scandrix.dev", testenv.RazorpayKeyID(), keySecret, webhookSecret)

		require.NoError(t, repo.UpsertBillingSubscription(context.Background(), &database.BillingSubscriptionRecord{
			WorkspaceID:     wsID,
			SubscriptionID:  subID,
			PlanTier:        "TEAM",
			BillingInterval: "monthly",
			SeatCount:       10,
			Status:          "created",
		}))

		// Step 1: subscription.authenticated (mandate registered)
		authEvt := []byte(fmt.Sprintf(`{"event":"subscription.authenticated","payload":{"subscription":{"entity":{"id":"%s","notes":{"workspace_id":"%s"}}}}}`, subID, wsID))
		require.NoError(t, svc.ProcessVerifiedWebhook(context.Background(), authEvt))

		// Step 2: subscription.activated
		actEvt := []byte(fmt.Sprintf(`{"event":"subscription.activated","payload":{"subscription":{"entity":{"id":"%s","quantity":10,"notes":{"workspace_id":"%s"}}}}}`, subID, wsID))
		require.NoError(t, svc.ProcessVerifiedWebhook(context.Background(), actEvt))
		lic, err := repo.GetActiveLicense(context.Background(), wsID)
		require.NoError(t, err)
		require.NotNil(t, lic)
		assert.Equal(t, "TEAM", lic.PlanTier)

		// Step 3: subscription.charged (Month 2 auto-debit)
		noopMailer.LastInvoice = nil
		chargeEvt := []byte(fmt.Sprintf(`{"event":"subscription.charged","payload":{"subscription":{"entity":{"id":"%s","quantity":10,"notes":{"workspace_id":"%s"}}},"payment":{"entity":{"id":"pay_charge_m2","amount":850000,"currency":"INR"}}}}`, subID, wsID))
		require.NoError(t, svc.ProcessVerifiedWebhook(context.Background(), chargeEvt))
		require.NotNil(t, noopMailer.LastInvoice, "subscription.charged must dispatch itemized renewal invoice receipt email")
		assert.Equal(t, "pay_charge_m2", noopMailer.LastInvoice.PaymentID)
		assert.Equal(t, 10, noopMailer.LastInvoice.Quantity)

		// Step 4: subscription.pending (RBI pre-debit window / retry): grants grace period without revoking reviews
		pendingEvt := []byte(fmt.Sprintf(`{"event":"subscription.pending","payload":{"subscription":{"entity":{"id":"%s","notes":{"workspace_id":"%s"}}}}}`, subID, wsID))
		require.NoError(t, svc.ProcessVerifiedWebhook(context.Background(), pendingEvt))
		licGrace, err := repo.GetActiveLicense(context.Background(), wsID)
		require.NoError(t, err)
		require.NotNil(t, licGrace)
		assert.Equal(t, "TEAM", licGrace.PlanTier, "license tier must not be revoked during grace period")
		assert.True(t, licGrace.ExpiresAt.After(time.Now().UTC().Add(48*time.Hour)), "expires_at must be extended for 3-day grace period")

		// Step 5: subscription.halted (retries exhausted): clean downgrade to COMMUNITY
		haltedEvt := []byte(fmt.Sprintf(`{"event":"subscription.halted","payload":{"subscription":{"entity":{"id":"%s","notes":{"workspace_id":"%s"}}}}}`, subID, wsID))
		require.NoError(t, svc.ProcessVerifiedWebhook(context.Background(), haltedEvt))
		licHalted, err := repo.GetActiveLicense(context.Background(), wsID)
		require.NoError(t, err)
		require.NotNil(t, licHalted)
		assert.Equal(t, "COMMUNITY", licHalted.PlanTier, "halted subscription must downgrade cleanly to COMMUNITY")
		assert.Equal(t, 0, licHalted.TotalSeats)

		// Step 6: subscription.cancelled
		cancelEvt := []byte(fmt.Sprintf(`{"event":"subscription.cancelled","payload":{"subscription":{"entity":{"id":"%s","notes":{"workspace_id":"%s"}}}}}`, subID, wsID))
		require.NoError(t, svc.ProcessVerifiedWebhook(context.Background(), cancelEvt))
	})

	t.Run("MidCycleSeatQuantityUpgradesAndDowngradeGating", func(t *testing.T) {
		wsID := createTestWorkspace(t, client, "seats-gate")
		subID := "sub_seats_" + wsID.String()[:8]
		svc := razorpay.NewBillingService(repo, nil, nil, "", testenv.RazorpayKeyID(), keySecret, webhookSecret)

		require.NoError(t, repo.UpsertBillingSubscription(context.Background(), &database.BillingSubscriptionRecord{
			WorkspaceID:     wsID,
			SubscriptionID:  subID,
			PlanTier:        "TEAM",
			BillingInterval: "monthly",
			SeatCount:       10,
			Status:          "created",
		}))

		// Initialize with 10 seats
		actEvt := []byte(fmt.Sprintf(`{"event":"subscription.activated","payload":{"subscription":{"entity":{"id":"%s","quantity":10,"notes":{"workspace_id":"%s"}}}}}`, subID, wsID))
		require.NoError(t, svc.ProcessVerifiedWebhook(context.Background(), actEvt))

		// Simulate 4 active committers currently allocated in workspace
		require.NoError(t, client.ExecWithTenant(context.Background(), wsID, func(pgTx pgx.Tx) error {
			_, err := pgTx.Exec(context.Background(), `UPDATE organization_billing_seats SET allocated_seats = 4 WHERE workspace_id = $1`, wsID)
			return err
		}))

		// 1. Upgrade seats to 20
		upgradeEvt := []byte(fmt.Sprintf(`{"event":"subscription.updated","payload":{"subscription":{"entity":{"id":"%s","quantity":20,"notes":{"workspace_id":"%s"}}}}}`, subID, wsID))
		require.NoError(t, svc.ProcessVerifiedWebhook(context.Background(), upgradeEvt))

		lic, err := repo.GetActiveLicense(context.Background(), wsID)
		require.NoError(t, err)
		assert.Equal(t, 20, lic.TotalSeats)

		// 2. Attempt downgrade to 2 seats (which is LESS than the 4 active allocated committers) -> must be gated and rejected
		downgradeEvt := []byte(fmt.Sprintf(`{"event":"subscription.updated","payload":{"subscription":{"entity":{"id":"%s","quantity":2,"notes":{"workspace_id":"%s"}}}}}`, subID, wsID))
		err = svc.ProcessVerifiedWebhook(context.Background(), downgradeEvt)
		require.Error(t, err, "downgrade below active committer count must be rejected")
		assert.Contains(t, err.Error(), "active committers are currently allocated")

		// Assert total seats remain 20
		licAfter, err := repo.GetActiveLicense(context.Background(), wsID)
		require.NoError(t, err)
		assert.Equal(t, 20, licAfter.TotalSeats)
	})
}

// ═══════════════════════════════════════════════════════════════
// 6. REFUNDS, DISPUTES & CHARGEBACK KILL-SWITCH TESTS
// ═══════════════════════════════════════════════════════════════

func TestRefundsDisputesAndChargebackKillSwitch(t *testing.T) {
	client, repo := setupTestRepoAndClient(t)
	keySecret := testenv.RazorpayKeySecret()
	webhookSecret := testenv.RazorpayWebhookSecret()

	t.Run("RefundProcessed_PartialAndFullClawbackInDoubleEntryLedger", func(t *testing.T) {
		wsID := createTestWorkspace(t, client, "refund")
		orderID := "order_refund_" + wsID.String()[:8]
		payID := "pay_refund_" + wsID.String()[:8]

		// Seed captured order with 1000 credits in ledger
		require.NoError(t, repo.RecordBillingTransaction(context.Background(), &models.BillingTransaction{
			ID:          uuid.New(),
			WorkspaceID: wsID,
			Provider:    "razorpay",
			OrderID:     orderID,
			PaymentID:   payID,
			Amount:      85000,
			Currency:    "INR",
			PlanTier:    "TEAM",
			Status:      "captured",
		}))
		require.NoError(t, repo.UpgradeWorkspacePlan(context.Background(), wsID, "TEAM", 10, time.Now().AddDate(0, 1, 0), []string{"automated_reviews"}))
		_, err := repo.RecordCreditLedgerEntry(context.Background(), wsID, orderID, payID, "INITIAL_PURCHASE", 1000)
		require.NoError(t, err)

		svc := razorpay.NewBillingService(repo, nil, nil, "", testenv.RazorpayKeyID(), keySecret, webhookSecret)

		// 1. Partial refund of ₹500
		partialRefundPayload := []byte(fmt.Sprintf(`{
			"event": "refund.processed",
			"payload": {
				"payment": {"entity": {"id": "%s", "order_id": "%s"}},
				"refund": {"entity": {"id": "rfnd_part_01", "payment_id": "%s", "amount": 50000}}
			}
		}`, payID, orderID, payID))
		require.NoError(t, svc.ProcessVerifiedWebhook(context.Background(), partialRefundPayload))

		// Check ledger has negative entry
		entries, err := repo.GetCreditLedgerEntries(context.Background(), wsID)
		require.NoError(t, err)
		var hasClawback bool
		for _, e := range entries {
			if e.DeltaCredits < 0 && e.Reason == "PARTIAL_REFUND" {
				hasClawback = true
				break
			}
		}
		assert.True(t, hasClawback, "double-entry ledger must record partial refund clawback")

		// 2. Full refund of ₹850 -> downgrades plan to COMMUNITY
		fullRefundPayload := []byte(fmt.Sprintf(`{
			"event": "refund.processed",
			"payload": {
				"payment": {"entity": {"id": "%s", "order_id": "%s"}},
				"refund": {"entity": {"id": "rfnd_full_01", "payment_id": "%s", "amount": 85000}}
			}
		}`, payID, orderID, payID))
		require.NoError(t, svc.ProcessVerifiedWebhook(context.Background(), fullRefundPayload))

		lic, err := repo.GetActiveLicense(context.Background(), wsID)
		require.NoError(t, err)
		assert.Equal(t, "COMMUNITY", lic.PlanTier, "full refund must downgrade tenant to COMMUNITY tier")
	})

	t.Run("DisputeCreated_ChargebackKillSwitchHaltsRunawayLLMReviewJobs", func(t *testing.T) {
		wsID := createTestWorkspace(t, client, "dispute")
		orderID := "order_dispute_" + wsID.String()[:8]
		payID := "pay_dispute_" + wsID.String()[:8]

		require.NoError(t, repo.RecordBillingTransaction(context.Background(), &models.BillingTransaction{
			ID:          uuid.New(),
			WorkspaceID: wsID,
			Provider:    "razorpay",
			OrderID:     orderID,
			PaymentID:   payID,
			Amount:      85000,
			Currency:    "INR",
			PlanTier:    "TEAM",
			Status:      "captured",
		}))
		require.NoError(t, repo.UpgradeWorkspacePlan(context.Background(), wsID, "TEAM", 10, time.Now().AddDate(0, 1, 0), []string{"automated_reviews"}))

		// Configure active LLM budget limiter with 500,000 token limit
		limiter := llm.NewTokenBudgetLimiter()
		limiter.SetBudget(llm.WorkspaceTokenBudget{
			WorkspaceID:       wsID,
			MonthlyTokenLimit: 500000,
			BurstLimitPerMin:  25000,
			LastMonthWindow:   time.Now().UTC(),
			LastMinuteWindow:  time.Now().UTC(),
		})

		svc := razorpay.NewBillingService(repo, limiter, nil, "", testenv.RazorpayKeyID(), keySecret, webhookSecret)

		// Dispatch payment.dispute.created webhook
		disputePayload := []byte(fmt.Sprintf(`{
			"event": "payment.dispute.created",
			"payload": {
				"dispute": {
					"entity": {
						"id": "disp_001",
						"payment_id": "%s",
						"amount": 85000,
						"reason_code": "fraudulent"
					}
				},
				"payment": {"entity": {"id": "%s", "order_id": "%s"}}
			}
		}`, payID, payID, orderID))

		require.NoError(t, svc.ProcessVerifiedWebhook(context.Background(), disputePayload))

		// Assert credits revoked in double-entry ledger
		entries, err := repo.GetCreditLedgerEntries(context.Background(), wsID)
		require.NoError(t, err)
		var disputeClawback bool
		for _, e := range entries {
			if e.DeltaCredits < 0 && e.Reason == "DISPUTE_CHARGEBACK" {
				disputeClawback = true
				break
			}
		}
		assert.True(t, disputeClawback, "dispute chargeback must be recorded in ledger")

		// Assert license downgraded to COMMUNITY
		lic, err := repo.GetActiveLicense(context.Background(), wsID)
		require.NoError(t, err)
		assert.Equal(t, "COMMUNITY", lic.PlanTier)

		// FinOps Kill-Switch Assertion: active token budget must be frozen to 0 immediately
		_, monthlyLimit, _, burstLimit, exists := limiter.GetUsage(wsID)
		assert.True(t, exists)
		assert.Equal(t, int64(0), monthlyLimit, "FinOps kill-switch must freeze monthly token limit to 0")
		assert.Equal(t, int64(0), burstLimit, "FinOps kill-switch must freeze burst token limit to 0")
	})
}

// ═══════════════════════════════════════════════════════════════
// 7. RECONCILIATION WORKER TEST (Missed Webhook Recovery)
// ═══════════════════════════════════════════════════════════════

func TestReconciliationWorker_MissedWebhookRecovery(t *testing.T) {
	client, repo := setupTestRepoAndClient(t)
	keySecret := testenv.RazorpayKeySecret()
	wsID := createTestWorkspace(t, client, "recon")

	orderID := "order_recon_missed_" + wsID.String()[:8]
	payID := "pay_recon_recovered_" + wsID.String()[:8]
	creditOrderID := "order_credit_missed_" + wsID.String()[:8]
	creditPayID := "pay_credit_recovered_" + wsID.String()[:8]

	// 1. Seed a stale 5-seat subscription order and a genuine credit top-up checkout order older than 20 minutes
	staleCreatedAt := time.Now().UTC().Add(-25 * time.Minute)
	require.NoError(t, client.ExecWithTenant(context.Background(), wsID, func(pgTx pgx.Tx) error {
		_, err := pgTx.Exec(context.Background(), `
			INSERT INTO billing_transactions (
				id, workspace_id, provider, order_id, payment_id, amount, currency,
				plan_tier, billing_interval, quantity, status, receipt, created_at, updated_at
			) VALUES
				($1, $2, 'razorpay', $3, '', 85000, 'INR', 'TEAM', 'monthly', 5, 'created', 'rcpt_recon_01', $5, $5),
				($6, $2, 'razorpay', $4, '', 2500, 'USD', 'TEAM', 'monthly', 1, 'created', 'rcpt_recon_credit_01', $5, $5);
		`, uuid.New(), wsID, orderID, creditOrderID, staleCreatedAt, uuid.New())
		if err != nil {
			return err
		}
		_, err = pgTx.Exec(context.Background(), `
			INSERT INTO billing_credit_checkout_orders (order_id, workspace_id, credit_usd, charge_usd, currency, status, created_at)
			VALUES ($1, $2, 25.00, 25.00, 'USD', 'created', $3);
		`, creditOrderID, wsID, staleCreatedAt)
		return err
	}))

	// Verify before cron: status is created, no license exists
	beforeTx, err := repo.GetBillingTransaction(context.Background(), wsID, orderID)
	require.NoError(t, err)
	assert.Equal(t, "created", beforeTx.Status)

	beforeLic, err := repo.GetActiveLicense(context.Background(), wsID)
	require.NoError(t, err)
	assert.Nil(t, beforeLic)

	// 2. Mock Razorpay API server:
	// GET /v1/orders/:id/payments returning a captured payment collection
	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/orders/" + orderID + "/payments":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"entity": "collection",
				"count":  1,
				"items": []razorpay.PaymentResponse{{
					ID: payID, OrderID: orderID, Amount: 85000, Currency: "INR", Status: "captured",
				}},
			})
		case "/orders/" + creditOrderID + "/payments":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"entity": "collection",
				"count":  1,
				"items": []razorpay.PaymentResponse{{
					ID: creditPayID, OrderID: creditOrderID, Amount: 2500, Currency: "USD", Status: "captured",
				}},
			})
		case "/orders/" + orderID:
			_ = json.NewEncoder(w).Encode(razorpay.OrderResponse{ID: orderID, Status: "paid", Amount: 85000})
		case "/orders/" + creditOrderID:
			_ = json.NewEncoder(w).Encode(razorpay.OrderResponse{ID: creditOrderID, Status: "paid", Amount: 2500})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mockServer.Close()

	rzpClient := razorpay.NewRazorpayClient(testenv.RazorpayKeyID(), keySecret)
	rzpClient.SetBaseURL(mockServer.URL)

	// 3. Instantiate and run reconciliation cron worker configured with 20m stale threshold
	reconCron := cron.NewPaymentReconciliationCron(repo, rzpClient, 15*time.Minute)
	reconCron.SetStaleAge(20 * time.Minute)

	require.NoError(t, reconCron.Run(context.Background()))

	// 4. Assert order self-healed to CAPTURED and provisioned the user's plan with exact 5 seats
	afterTx, err := repo.GetBillingTransaction(context.Background(), wsID, orderID)
	require.NoError(t, err)
	assert.Equal(t, "captured", afterTx.Status, "reconciliation worker must self-heal transaction status to captured")
	assert.Equal(t, payID, afterTx.PaymentID)

	afterLic, err := repo.GetActiveLicense(context.Background(), wsID)
	require.NoError(t, err)
	require.NotNil(t, afterLic, "reconciliation worker must provision active organization license")
	assert.Equal(t, "TEAM", afterLic.PlanTier)
	assert.Equal(t, 5, afterLic.TotalSeats)

	// Assert double-entry credit ledger was credited ONLY for the genuine credit checkout order
	entries, err := repo.GetCreditLedgerEntries(context.Background(), wsID)
	require.NoError(t, err)
	var reconCreditFound, spuriousSubCredit bool
	for _, e := range entries {
		if e.PaymentID == creditPayID && e.DeltaCredits == 2500 {
			reconCreditFound = true
		}
		if e.PaymentID == payID && e.DeltaCredits > 0 {
			spuriousSubCredit = true
		}
	}
	assert.False(t, spuriousSubCredit, "subscription reconciliation must not fabricate synthetic credit bonuses")
	assert.True(t, reconCreditFound, "double-entry credit ledger must be credited upon genuine credit checkout reconciliation")
}
