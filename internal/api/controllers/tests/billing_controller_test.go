package controllers_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/api/controllers"
	"github.com/scandrix/backend/internal/api/dtos"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/auth/mailer"
	"github.com/scandrix/backend/internal/billing/razorpay"
	"github.com/scandrix/backend/internal/llm"
	"github.com/scandrix/backend/pkg/models"
)

func TestBillingControllerRequiresDB(t *testing.T) {
	wsID := uuid.New()
	limiter := llm.NewTokenBudgetLimiter()
	billingSvc := razorpay.NewBillingService(nil, limiter, nil, "https://app.scandrix.dev", "", "test_secret", "test_wh")
	ctrl := controllers.NewBillingController(billingSvc, nil, limiter)

	router := ctrl.ProtectedRoutes()

	req := httptest.NewRequest(http.MethodGet, "/plan", nil)
	ctx := context.WithValue(req.Context(), auth.WorkspaceContextKey, wsID)
	req = req.WithContext(ctx)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected status 503 (no DB connected), got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestBillingControllerOrderAndVerifyFlow(t *testing.T) {
	wsID := uuid.New()
	keyID := "rzp_test_123"
	keySecret := "sec_checkout_123"
	limiter := llm.NewTokenBudgetLimiter()

	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		if strings.HasPrefix(r.URL.Path, "/payments/") {
			_, _ = w.Write([]byte(`{
				"id": "pay_test_999888",
				"entity": "payment",
				"amount": 85000,
				"currency": "INR",
				"status": "captured",
				"order_id": "order_test_ctrl_999"
			}`))
			return
		}
		_, _ = w.Write([]byte(`{
			"id": "order_test_ctrl_999",
			"entity": "order",
			"amount": 85000,
			"amount_due": 85000,
			"currency": "INR",
			"receipt": "rcpt_test_ctrl",
			"status": "created"
		}`))
	}))
	defer mockServer.Close()

	client := razorpay.NewRazorpayClient(keyID, keySecret)
	client.SetBaseURL(mockServer.URL)

	billingSvc := razorpay.NewBillingService(nil, limiter, nil, "https://app.scandrix.dev", keyID, keySecret, "wh_sec_123")
	billingSvc.SetClient(client)

	ctrl := controllers.NewBillingController(billingSvc, nil, limiter)
	router := ctrl.ProtectedRoutes()

	// 1. Create order
	orderBody, _ := json.Marshal(dtos.CreateOrderDTO{
		Plan:     "PRO",
		Currency: "INR",
	})
	orderReq := httptest.NewRequest(http.MethodPost, "/razorpay/order", bytes.NewReader(orderBody))
	orderReq = orderReq.WithContext(context.WithValue(orderReq.Context(), auth.WorkspaceContextKey, wsID))

	orderRec := httptest.NewRecorder()
	router.ServeHTTP(orderRec, orderReq)

	if orderRec.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d: %s", orderRec.Code, orderRec.Body.String())
	}

	var orderResp razorpay.CreateOrderResponse
	if err := json.NewDecoder(orderRec.Body).Decode(&orderResp); err != nil {
		t.Fatalf("failed decoding order response: %v", err)
	}

	if orderResp.Amount != 85000 {
		t.Fatalf("expected 85000 paise, got %d", orderResp.Amount)
	}

	// 2. Generate valid signature
	paymentID := "pay_test_999888"
	mac := hmac.New(sha256.New, []byte(keySecret))
	mac.Write([]byte(orderResp.OrderID + "|" + paymentID))
	validSig := hex.EncodeToString(mac.Sum(nil))

	// 3. Verify payment
	verifyBody, _ := json.Marshal(dtos.VerifyPaymentDTO{
		OrderID:   orderResp.OrderID,
		PaymentID: paymentID,
		Signature: validSig,
		PlanTier:  "TEAM",
	})
	verifyReq := httptest.NewRequest(http.MethodPost, "/razorpay/verify", bytes.NewReader(verifyBody))
	verifyReq = verifyReq.WithContext(context.WithValue(verifyReq.Context(), auth.WorkspaceContextKey, wsID))

	verifyRec := httptest.NewRecorder()
	router.ServeHTTP(verifyRec, verifyReq)

	if verifyRec.Code != http.StatusOK {
		t.Fatalf("expected status 200 for verify, got %d: %s", verifyRec.Code, verifyRec.Body.String())
	}

	var verifyResp map[string]interface{}
	_ = json.NewDecoder(verifyRec.Body).Decode(&verifyResp)
	if verifyResp["plan_tier"] != "TEAM" {
		t.Fatalf("expected upgraded plan TEAM, got %v", verifyResp["plan_tier"])
	}

	// 4. Verify invalid signature fails
	invalidBody, _ := json.Marshal(dtos.VerifyPaymentDTO{
		OrderID:   orderResp.OrderID,
		PaymentID: paymentID,
		Signature: "bad_signature",
		PlanTier:  "TEAM",
	})
	invalidReq := httptest.NewRequest(http.MethodPost, "/razorpay/verify", bytes.NewReader(invalidBody))
	invalidReq = invalidReq.WithContext(context.WithValue(invalidReq.Context(), auth.WorkspaceContextKey, wsID))

	invalidRec := httptest.NewRecorder()
	router.ServeHTTP(invalidRec, invalidReq)

	if invalidRec.Code != http.StatusBadRequest {
		t.Fatalf("expected status 400 for bad signature, got %d", invalidRec.Code)
	}
}

func TestBillingWebhookPayloadLimit(t *testing.T) {
	limiter := llm.NewTokenBudgetLimiter()
	billingSvc := razorpay.NewBillingService(nil, limiter, nil, "https://app.scandrix.dev", "key", "secret", "wh_secret")
	ctrl := controllers.NewBillingController(billingSvc, nil, limiter)
	router := ctrl.WebhookRoutes()

	// 1. Send an oversized payload > 1MB (e.g. 1.5MB) -> MaxBytesReader should reject
	oversizedData := make([]byte, 1500*1024)
	req := httptest.NewRequest(http.MethodPost, "/razorpay", bytes.NewReader(oversizedData))
	req.Header.Set("X-Razorpay-Signature", "any_sig")
	rec := httptest.NewRecorder()

	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected status 400 for oversized webhook payload, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestBillingWebhookInvalidSignature(t *testing.T) {
	limiter := llm.NewTokenBudgetLimiter()
	billingSvc := razorpay.NewBillingService(nil, limiter, nil, "https://app.scandrix.dev", "key", "secret", "wh_secret_expected")
	ctrl := controllers.NewBillingController(billingSvc, nil, limiter)
	router := ctrl.WebhookRoutes()

	body := []byte(`{"event":"payment.captured"}`)
	req := httptest.NewRequest(http.MethodPost, "/razorpay", bytes.NewReader(body))
	req.Header.Set("X-Razorpay-Signature", "invalid_forged_signature")
	rec := httptest.NewRecorder()

	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected status 401 Unauthorized for invalid signature, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestBillingWebhookDecoupledAccepted(t *testing.T) {
	secret := "wh_secret_expected"
	limiter := llm.NewTokenBudgetLimiter()
	billingSvc := razorpay.NewBillingService(nil, limiter, nil, "https://app.scandrix.dev", "key", "secret", secret)
	ctrl := controllers.NewBillingController(billingSvc, nil, limiter)
	router := ctrl.WebhookRoutes()

	body := []byte(`{"event":"payment.captured","payload":{"payment":{"entity":{"id":"pay_123","order_id":"order_123","status":"captured"}}}}`)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	validSig := hex.EncodeToString(mac.Sum(nil))

	req := httptest.NewRequest(http.MethodPost, "/razorpay", bytes.NewReader(body))
	req.Header.Set("X-Razorpay-Signature", validSig)
	rec := httptest.NewRecorder()

	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected status 200 OK for valid signature, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp map[string]string
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("failed decoding json response: %v", err)
	}
	if resp["status"] != "accepted" {
		t.Fatalf("expected status 'accepted', got %q", resp["status"])
	}
}

type scheduledDowngradeCall struct {
	WorkspaceID uuid.UUID
	TargetTier  string
	EffectiveAt time.Time
}

type creditLedgerCall struct {
	WorkspaceID uuid.UUID
	OrderID     string
	PaymentID   string
	DeltaUSD    int
	Reason      string
}

type mockBillingRepo struct {
	planDetails         *models.WorkspacePlanDetails
	paidTx              *models.BillingTransaction
	hasClawback         bool
	outboxEvents        []*models.OutboxRecord
	outboxErr           error
	syncRulesCalls      []syncRulesCall
	upgradePlanCalls    []upgradePlanCall
	scheduledDowngrades []scheduledDowngradeCall
	creditLedgerEntries []creditLedgerCall
}

type syncRulesCall struct {
	WorkspaceID     uuid.UUID
	MaxAllowedRules int
}

type upgradePlanCall struct {
	WorkspaceID uuid.UUID
	PlanTier    string
	MaxSeats    int
	ExpiresAt   time.Time
	Features    []string
}

func (m *mockBillingRepo) GetWorkspacePlanDetails(ctx context.Context, wsID uuid.UUID) (*models.WorkspacePlanDetails, error) {
	if m.planDetails != nil {
		return m.planDetails, nil
	}
	return nil, nil
}

func (m *mockBillingRepo) GetLatestCapturedSubscriptionTransaction(ctx context.Context, wsID uuid.UUID) (*models.BillingTransaction, bool, error) {
	return m.paidTx, m.hasClawback, nil
}

func (m *mockBillingRepo) InsertOutboxEvent(ctx context.Context, event *models.OutboxRecord) error {
	if m.outboxErr != nil {
		return m.outboxErr
	}
	m.outboxEvents = append(m.outboxEvents, event)
	return nil
}

func (m *mockBillingRepo) RecordWebhookEvent(ctx context.Context, eventID, paymentID, eventType string) (bool, error) {
	return true, nil
}

func (m *mockBillingRepo) SyncRulesWithPlanLimit(ctx context.Context, workspaceID uuid.UUID, maxAllowedRules int) (int, error) {
	m.syncRulesCalls = append(m.syncRulesCalls, syncRulesCall{WorkspaceID: workspaceID, MaxAllowedRules: maxAllowedRules})
	return 2, nil
}

func (m *mockBillingRepo) UpgradeWorkspacePlan(ctx context.Context, wsID uuid.UUID, planTier string, maxSeats int, expiresAt time.Time, features []string) error {
	m.upgradePlanCalls = append(m.upgradePlanCalls, upgradePlanCall{
		WorkspaceID: wsID,
		PlanTier:    planTier,
		MaxSeats:    maxSeats,
		ExpiresAt:   expiresAt,
		Features:    features,
	})
	return nil
}

func (m *mockBillingRepo) ScheduleWorkspaceDowngrade(ctx context.Context, wsID uuid.UUID, targetTier string, effectiveAt time.Time) error {
	m.scheduledDowngrades = append(m.scheduledDowngrades, scheduledDowngradeCall{
		WorkspaceID: wsID,
		TargetTier:  targetTier,
		EffectiveAt: effectiveAt,
	})
	return nil
}

func (m *mockBillingRepo) DowngradeWorkspacePlanWithCredit(ctx context.Context, wsID uuid.UUID, planTier string, maxSeats int, expiresAt time.Time, features []string, orderID, paymentID string, deltaCreditsUSD int, reason string) error {
	m.upgradePlanCalls = append(m.upgradePlanCalls, upgradePlanCall{
		WorkspaceID: wsID,
		PlanTier:    planTier,
		MaxSeats:    maxSeats,
		ExpiresAt:   expiresAt,
		Features:    features,
	})
	m.creditLedgerEntries = append(m.creditLedgerEntries, creditLedgerCall{
		WorkspaceID: wsID,
		OrderID:     orderID,
		PaymentID:   paymentID,
		DeltaUSD:    deltaCreditsUSD,
		Reason:      reason,
	})
	return nil
}

func (m *mockBillingRepo) ListPlanConfigurations(ctx context.Context) ([]models.PlanConfiguration, error) {
	annualINR := int64(816000)
	annualUSD := int64(9600)
	return []models.PlanConfiguration{
		{
			Tier:        "COMMUNITY",
			DisplayName: "Free",
			AmountINR:   0,
			AmountUSD:   0,
			SortOrder:   10,
			SelfServe:   true,
		},
		{
			Tier:            "TEAM",
			DisplayName:     "Teams",
			AmountINR:       85000,
			AmountUSD:       1000,
			AnnualAmountINR: &annualINR,
			AnnualAmountUSD: &annualUSD,
			MaxSeats:        1,
			SortOrder:       20,
			SelfServe:       true,
		},
		{
			Tier:        "ENTERPRISE",
			DisplayName: "Enterprise",
			AmountINR:   0,
			AmountUSD:   0,
			SortOrder:   30,
			SelfServe:   false,
		},
	}, nil
}

func signPayload(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}

func TestBillingLifecycleWebhooksPaymentFailed(t *testing.T) {
	secret := "test_billing_secret_xyz"
	limiter := llm.NewTokenBudgetLimiter()
	repo := &mockBillingRepo{}
	ctrl := controllers.NewBillingController(nil, repo, limiter, secret)
	router := ctrl.WebhookRoutes()

	wsID := uuid.New()
	payload := controllers.PaymentFailedWebhookPayload{
		OrganizationID: wsID.String(),
		WorkspaceID:    wsID.String(),
		Amount:         4900,
		Currency:       "USD",
		FailureReason:  "card_declined",
	}
	body, _ := json.Marshal(payload)

	// 1. Invalid signature -> 401
	reqInvalid := httptest.NewRequest(http.MethodPost, "/payment-failed", bytes.NewReader(body))
	reqInvalid.Header.Set("X-Scandrix-Signature", "wrong_sig")
	recInvalid := httptest.NewRecorder()
	router.ServeHTTP(recInvalid, reqInvalid)
	if recInvalid.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for bad signature, got %d", recInvalid.Code)
	}

	// 2. Valid signature using X-Scandrix-Signature -> 200
	sig := signPayload(secret, body)
	reqValid := httptest.NewRequest(http.MethodPost, "/payment-failed", bytes.NewReader(body))
	reqValid.Header.Set("X-Scandrix-Signature", sig)
	recValid := httptest.NewRecorder()
	router.ServeHTTP(recValid, reqValid)
	if recValid.Code != http.StatusOK {
		t.Fatalf("expected 200 for valid signature, got %d: %s", recValid.Code, recValid.Body.String())
	}

	// 3. X-Razorpay-Signature must be rejected on internal billing webhooks -> 401
	reqRazorpay := httptest.NewRequest(http.MethodPost, "/payment-failed", bytes.NewReader(body))
	reqRazorpay.Header.Set("X-Razorpay-Signature", sig)
	recRazorpay := httptest.NewRecorder()
	router.ServeHTTP(recRazorpay, reqRazorpay)
	if recRazorpay.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for Razorpay signature on internal webhook, got %d: %s", recRazorpay.Code, recRazorpay.Body.String())
	}
}

func TestBillingLifecycleWebhooksTrialExpiring(t *testing.T) {
	secret := "test_billing_secret_xyz"
	limiter := llm.NewTokenBudgetLimiter()
	repo := &mockBillingRepo{}
	ctrl := controllers.NewBillingController(nil, repo, limiter, secret)
	router := ctrl.WebhookRoutes()

	wsID := uuid.New()
	payload := controllers.TrialExpiringWebhookPayload{
		OrganizationID: wsID.String(),
		WorkspaceID:    wsID.String(),
		TrialEndsAt:    time.Now().Add(48 * time.Hour).Format(time.RFC3339),
		DaysRemaining:  2,
		UpgradeURL:     "https://app.scandrix.dev/billing/upgrade",
	}
	body, _ := json.Marshal(payload)
	sig := signPayload(secret, body)

	// Valid signature -> 200
	req := httptest.NewRequest(http.MethodPost, "/trial-expiring", bytes.NewReader(body))
	req.Header.Set("X-Scandrix-Signature", sig)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestBillingLifecycleWebhooksPlanChangedAndRuleQuotaSync(t *testing.T) {
	secret := "test_billing_secret_xyz"
	limiter := llm.NewTokenBudgetLimiter()
	repo := &mockBillingRepo{}
	ctrl := controllers.NewBillingController(nil, repo, limiter, secret)
	router := ctrl.WebhookRoutes()

	wsID := uuid.New()
	payload := controllers.PlanChangedWebhookPayload{
		OrganizationID:     wsID.String(),
		WorkspaceID:        wsID.String(),
		PlanType:           "PRO",
		SubscriptionStatus: "active",
	}
	body, _ := json.Marshal(payload)
	sig := signPayload(secret, body)

	req := httptest.NewRequest(http.MethodPost, "/plan-changed", bytes.NewReader(body))
	req.Header.Set("X-Scandrix-Signature", sig)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp map[string]any
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("failed decoding json: %v", err)
	}

	if resp["rules_synced"] != true {
		t.Fatalf("expected rules_synced=true, got %v", resp["rules_synced"])
	}

	// Verify repo upgrade plan was called
	if len(repo.upgradePlanCalls) != 1 {
		t.Fatalf("expected 1 upgradePlanCall, got %d", len(repo.upgradePlanCalls))
	}
	if repo.upgradePlanCalls[0].PlanTier != "PRO" {
		t.Fatalf("expected plan tier PRO, got %s", repo.upgradePlanCalls[0].PlanTier)
	}

	// Verify SyncRulesWithPlanLimit was called with unlimited (0) for PRO/TEAM
	if len(repo.syncRulesCalls) != 1 {
		t.Fatalf("expected 1 syncRulesCall, got %d", len(repo.syncRulesCalls))
	}
	if repo.syncRulesCalls[0].MaxAllowedRules != 0 {
		t.Fatalf("expected max 0 (unlimited) allowed rules for TEAM/PRO, got %d", repo.syncRulesCalls[0].MaxAllowedRules)
	}
}

func TestBillingControllerListPlans(t *testing.T) {
	limiter := llm.NewTokenBudgetLimiter()
	repo := &mockBillingRepo{}
	ctrl := controllers.NewBillingController(nil, repo, limiter)
	router := ctrl.Routes()

	req := httptest.NewRequest(http.MethodGet, "/plans", nil)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp struct {
		Success bool                       `json:"success"`
		Plans   []models.PlanConfiguration `json:"plans"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("failed decoding json: %v", err)
	}

	if !resp.Success {
		t.Fatalf("expected success=true")
	}

	if len(resp.Plans) != 3 {
		t.Fatalf("expected 3 canonical plans, got %d", len(resp.Plans))
	}

	var foundTeam bool
	for _, p := range resp.Plans {
		if p.Tier == "TEAM" {
			foundTeam = true
			if p.AmountINR != 85000 {
				t.Fatalf("expected TEAM AmountINR=85000, got %d", p.AmountINR)
			}
			if p.AmountUSD != 1000 {
				t.Fatalf("expected TEAM AmountUSD=1000, got %d", p.AmountUSD)
			}
			if p.AnnualAmountUSD == nil || *p.AnnualAmountUSD != 9600 {
				t.Fatalf("expected TEAM AnnualAmountUSD=9600, got %v", p.AnnualAmountUSD)
			}
		}
		if p.Tier == "ENTERPRISE" && p.SelfServe {
			t.Fatalf("ENTERPRISE must not be marked self_serve")
		}
	}
	if !foundTeam {
		t.Fatalf("TEAM plan not found in ListPlans response")
	}
}

func TestBillingControllerDowngradeFlow(t *testing.T) {
	wsID := uuid.New()
	limiter := llm.NewTokenBudgetLimiter()
	repo := &mockBillingRepo{
		planDetails: &models.WorkspacePlanDetails{
			WorkspaceID: wsID,
			PlanTier:    "TEAM",
			TotalSeats:  25,
			ExpiresAt:   time.Now().UTC().AddDate(0, 0, 15),
		},
		paidTx: &models.BillingTransaction{
			ID:              uuid.New(),
			WorkspaceID:     wsID,
			OrderID:         "order_paid_team_1",
			PaymentID:       "pay_paid_team_1",
			Amount:          85000,
			Currency:        "INR",
			PlanTier:        "TEAM",
			BillingInterval: "monthly",
			Quantity:        1,
			Status:          "captured",
		},
	}
	ctrl := controllers.NewBillingController(nil, repo, limiter)
	router := ctrl.ProtectedRoutes()

	// 1. Calculate downgrade proration
	calcBody, _ := json.Marshal(dtos.CalculateDowngradeDTO{
		TargetPlan: "COMMUNITY",
		Currency:   "INR",
	})
	req := httptest.NewRequest(http.MethodPost, "/downgrade/calculate", bytes.NewReader(calcBody))
	ctx := context.WithValue(req.Context(), auth.WorkspaceContextKey, wsID)
	req = req.WithContext(ctx)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK for calculate downgrade, got %d: %s", rec.Code, rec.Body.String())
	}

	var proration dtos.ProrationResultDTO
	if err := json.NewDecoder(rec.Body).Decode(&proration); err != nil {
		t.Fatalf("failed decoding proration result: %v", err)
	}

	if proration.TargetPlan != "COMMUNITY" {
		t.Fatalf("expected target plan COMMUNITY, got %s", proration.TargetPlan)
	}

	// 2. Confirm downgrade
	confirmBody, _ := json.Marshal(dtos.ConfirmDowngradeDTO{
		TargetPlan:      "COMMUNITY",
		ImmediateEffect: true,
		Reason:          "Downsizing engineering team",
	})
	req2 := httptest.NewRequest(http.MethodPost, "/downgrade/confirm", bytes.NewReader(confirmBody))
	req2 = req2.WithContext(ctx)

	rec2 := httptest.NewRecorder()
	router.ServeHTTP(rec2, req2)

	if rec2.Code != http.StatusOK {
		t.Fatalf("expected 200 OK for confirm downgrade, got %d: %s", rec2.Code, rec2.Body.String())
	}

	var confirmResp dtos.ConfirmDowngradeResponse
	if err := json.NewDecoder(rec2.Body).Decode(&confirmResp); err != nil {
		t.Fatalf("failed decoding confirm response: %v", err)
	}

	if !confirmResp.Success || confirmResp.NewPlanTier != "COMMUNITY" {
		t.Fatalf("expected successful downgrade to COMMUNITY, got: %+v", confirmResp)
	}
}

func TestBillingControllerPerSeatOrderAndTrialTermsDefaults(t *testing.T) {
	wsID := uuid.New()
	keyID := "rzp_test_seat_123"
	keySecret := "sec_checkout_seat_123"
	limiter := llm.NewTokenBudgetLimiter()

	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"order_test_seat_3","entity":"order","amount":2400,"amount_due":2400,"currency":"USD","receipt":"rcpt_seat_3","status":"created"}`))
	}))
	defer mockServer.Close()

	client := razorpay.NewRazorpayClient(keyID, keySecret)
	client.SetBaseURL(mockServer.URL)
	billingSvc := razorpay.NewBillingService(nil, limiter, nil, "https://app.scandrix.dev", keyID, keySecret, "wh_sec_123")
	billingSvc.SetClient(client)
	ctrl := controllers.NewBillingController(billingSvc, nil, limiter)
	router := ctrl.ProtectedRoutes()

	// 1. Check default trial terms (14 days, 5 complimentary PR reviews)
	tReq := httptest.NewRequest(http.MethodGet, "/trial/terms", nil)
	tReq = tReq.WithContext(context.WithValue(tReq.Context(), auth.WorkspaceContextKey, wsID))
	tRec := httptest.NewRecorder()
	router.ServeHTTP(tRec, tReq)
	if tRec.Code != http.StatusOK {
		t.Fatalf("expected 200 for trial/terms, got %d", tRec.Code)
	}
	var terms map[string]any
	_ = json.Unmarshal(tRec.Body.Bytes(), &terms)
	if terms["trialDays"] != float64(14) || terms["trialReviewCreditsIncluded"] != float64(5) {
		t.Fatalf("expected 14 days / 5 complimentary PR reviews, got %v", terms)
	}

	// 2. Annual 3-seat order on TEAM USD -> 3 * $96/yr = $288.00 (28800 cents)
	orderBody, _ := json.Marshal(dtos.CreateOrderDTO{
		Plan:            "TEAM",
		Currency:        "USD",
		BillingInterval: "annual",
		Quantity:        3,
	})
	oReq := httptest.NewRequest(http.MethodPost, "/razorpay/order", bytes.NewReader(orderBody))
	oReq = oReq.WithContext(context.WithValue(oReq.Context(), auth.WorkspaceContextKey, wsID))
	oRec := httptest.NewRecorder()
	router.ServeHTTP(oRec, oReq)
	if oRec.Code != http.StatusOK {
		t.Fatalf("expected 200 for multi-seat order, got %d: %s", oRec.Code, oRec.Body.String())
	}
	var orderResp razorpay.CreateOrderResponse
	_ = json.NewDecoder(oRec.Body).Decode(&orderResp)
	if orderResp.Quantity != 3 || orderResp.UnitAmount != 9600 || orderResp.Amount != 28800 {
		t.Fatalf("expected qty=3 unit=9600 amount=28800, got %+v", orderResp)
	}

	// 3. Enterprise quote-only tier must reject checkout with 400
	entBody, _ := json.Marshal(dtos.CreateOrderDTO{Plan: "ENTERPRISE", Currency: "USD", Quantity: 1})
	eReq := httptest.NewRequest(http.MethodPost, "/razorpay/order", bytes.NewReader(entBody))
	eReq = eReq.WithContext(context.WithValue(eReq.Context(), auth.WorkspaceContextKey, wsID))
	eRec := httptest.NewRecorder()
	router.ServeHTTP(eRec, eReq)
	if eRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for Enterprise self-serve order attempt, got %d", eRec.Code)
	}
}

func TestBillingControllerDowngradeGuardAndLedger(t *testing.T) {
	wsID := uuid.New()
	limiter := llm.NewTokenBudgetLimiter()

	// Helper to post JSON to downgrade endpoints
	callDowngrade := func(repo *mockBillingRepo, endpoint string, payload any) *httptest.ResponseRecorder {
		ctrl := controllers.NewBillingController(nil, repo, limiter)
		router := ctrl.ProtectedRoutes()
		body, _ := json.Marshal(payload)
		req := httptest.NewRequest(http.MethodPost, endpoint, bytes.NewReader(body))
		req = req.WithContext(context.WithValue(req.Context(), auth.WorkspaceContextKey, wsID))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	futureExpiry := time.Now().UTC().Add(15 * 24 * time.Hour).Truncate(time.Second)

	// 1. COMMUNITY cannot downgrade to TEAM (or COMMUNITY)
	repoComm := &mockBillingRepo{
		planDetails: &models.WorkspacePlanDetails{
			WorkspaceID: wsID,
			PlanTier:    "COMMUNITY",
			ExpiresAt:   futureExpiry,
		},
	}
	if rec := callDowngrade(repoComm, "/downgrade/confirm", dtos.ConfirmDowngradeDTO{TargetPlan: "TEAM", ImmediateEffect: true}); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when COMMUNITY tries downgrading to TEAM, got %d: %s", rec.Code, rec.Body.String())
	}

	// 2. TEAM cannot downgrade to ENTERPRISE (upgrade disguise) or TEAM (same rank) or bogus plan
	repoTeam := &mockBillingRepo{
		planDetails: &models.WorkspacePlanDetails{
			WorkspaceID: wsID,
			PlanTier:    "TEAM",
			TotalSeats:  10,
			ExpiresAt:   futureExpiry,
		},
	}
	for _, badTarget := range []string{"ENTERPRISE", "TEAM", "ULTRA_TIER"} {
		if rec := callDowngrade(repoTeam, "/downgrade/calculate", dtos.CalculateDowngradeDTO{TargetPlan: badTarget}); rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for invalid/non-lower target %q, got %d: %s", badTarget, rec.Code, rec.Body.String())
		}
		if rec := callDowngrade(repoTeam, "/downgrade/confirm", dtos.ConfirmDowngradeDTO{TargetPlan: badTarget, ImmediateEffect: true}); rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 on confirm for target %q, got %d: %s", badTarget, rec.Code, rec.Body.String())
		}
	}

	// 3. Expired TEAM subscription cannot downgrade for fake cycle extension or proration credit
	repoExpired := &mockBillingRepo{
		planDetails: &models.WorkspacePlanDetails{
			WorkspaceID:        wsID,
			PlanTier:           "TEAM",
			TotalSeats:         10,
			ExpiresAt:          time.Now().UTC().Add(-2 * time.Hour),
			IsExpired:          true,
			SubscriptionStatus: "EXPIRED",
		},
	}
	if rec := callDowngrade(repoExpired, "/downgrade/confirm", dtos.ConfirmDowngradeDTO{TargetPlan: "COMMUNITY", ImmediateEffect: true}); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for expired workspace downgrade, got %d: %s", rec.Code, rec.Body.String())
	}

	// 4. Valid immediate downgrade TEAM -> COMMUNITY records proration credits into org_credit_ledger and preserves real ExpiresAt
	repoImmediate := &mockBillingRepo{
		planDetails: &models.WorkspacePlanDetails{
			WorkspaceID: wsID,
			PlanTier:    "TEAM",
			TotalSeats:  10,
			ExpiresAt:   futureExpiry,
		},
		paidTx: &models.BillingTransaction{
			ID:              uuid.New(),
			WorkspaceID:     wsID,
			OrderID:         "order_paid_imm_1",
			PaymentID:       "pay_paid_imm_1",
			Amount:          10000,
			Currency:        "USD",
			PlanTier:        "TEAM",
			BillingInterval: "monthly",
			Quantity:        10,
			Status:          "captured",
		},
	}
	recImm := callDowngrade(repoImmediate, "/downgrade/confirm", dtos.ConfirmDowngradeDTO{
		TargetPlan:      "COMMUNITY",
		ImmediateEffect: true,
		Reason:          "Switching to BYOK free tier",
	})
	if recImm.Code != http.StatusOK {
		t.Fatalf("expected 200 on valid immediate downgrade, got %d: %s", recImm.Code, recImm.Body.String())
	}
	var immResp dtos.ConfirmDowngradeResponse
	if err := json.NewDecoder(recImm.Body).Decode(&immResp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if !immResp.Success || immResp.NewPlanTier != "COMMUNITY" || immResp.CreditBalanceAdded <= 0 {
		t.Fatalf("expected positive prorated credit on immediate downgrade, got %+v", immResp)
	}
	if !immResp.NextBillingDate.Equal(futureExpiry) {
		t.Fatalf("expected preserved expiry %v, got %v", futureExpiry, immResp.NextBillingDate)
	}
	if len(repoImmediate.creditLedgerEntries) != 1 || repoImmediate.creditLedgerEntries[0].DeltaUSD <= 0 {
		t.Fatalf("expected positive USD cents ledger entry, got %+v", repoImmediate.creditLedgerEntries)
	}

	// 4b. Missing, zero-amount, refunded, or clawback transactions must reject proration credits with 400
	badPaidCases := []struct {
		name        string
		tx          *models.BillingTransaction
		hasClawback bool
	}{
		{"missing_tx", nil, false},
		{"zero_amount_trial_or_comp", &models.BillingTransaction{Amount: 0, Currency: "USD", Status: "captured"}, false},
		{"refunded_tx", &models.BillingTransaction{Amount: 10000, Currency: "USD", Status: "refunded"}, false},
		{"clawback_tx", &models.BillingTransaction{Amount: 10000, Currency: "USD", Status: "captured"}, true},
	}
	for _, tc := range badPaidCases {
		badRepo := &mockBillingRepo{
			planDetails: &models.WorkspacePlanDetails{
				WorkspaceID: wsID,
				PlanTier:    "TEAM",
				TotalSeats:  10,
				ExpiresAt:   futureExpiry,
			},
			paidTx:      tc.tx,
			hasClawback: tc.hasClawback,
		}
		if rec := callDowngrade(badRepo, "/downgrade/calculate", dtos.CalculateDowngradeDTO{TargetPlan: "COMMUNITY"}); rec.Code != http.StatusBadRequest {
			t.Fatalf("case %s calculate: expected 400, got %d: %s", tc.name, rec.Code, rec.Body.String())
		}
		if rec := callDowngrade(badRepo, "/downgrade/confirm", dtos.ConfirmDowngradeDTO{TargetPlan: "COMMUNITY", ImmediateEffect: true}); rec.Code != http.StatusBadRequest {
			t.Fatalf("case %s confirm: expected 400, got %d: %s", tc.name, rec.Code, rec.Body.String())
		}
	}

	// 5. Scheduled downgrade (ImmediateEffect=false) schedules at period end without altering active seats or issuing proration credit
	repoSched := &mockBillingRepo{
		planDetails: &models.WorkspacePlanDetails{
			WorkspaceID: wsID,
			PlanTier:    "TEAM",
			TotalSeats:  10,
			ExpiresAt:   futureExpiry,
		},
	}
	recSched := callDowngrade(repoSched, "/downgrade/confirm", dtos.ConfirmDowngradeDTO{
		TargetPlan:      "COMMUNITY",
		ImmediateEffect: false,
		Reason:          "Downgrade next cycle",
	})
	if recSched.Code != http.StatusOK {
		t.Fatalf("expected 200 on scheduled downgrade, got %d: %s", recSched.Code, recSched.Body.String())
	}
	var schedResp dtos.ConfirmDowngradeResponse
	_ = json.NewDecoder(recSched.Body).Decode(&schedResp)
	if schedResp.CreditBalanceAdded != 0 || schedResp.NewTotalSeats != 10 || !schedResp.EffectiveAt.Equal(futureExpiry) {
		t.Fatalf("expected zero credit and period-end schedule, got %+v", schedResp)
	}
	if len(repoSched.scheduledDowngrades) != 1 || repoSched.scheduledDowngrades[0].TargetTier != "COMMUNITY" {
		t.Fatalf("expected scheduledDowngrades record, got %+v", repoSched.scheduledDowngrades)
	}
	if len(repoSched.upgradePlanCalls) != 0 {
		t.Fatalf("scheduled downgrade must not immediately mutate organization_licenses tier, got %d calls", len(repoSched.upgradePlanCalls))
	}

	// 6. Outbox failure during scheduled or immediate downgrade must return 500 loudly rather than swallowing the error
	repoOutboxFail := &mockBillingRepo{
		planDetails: &models.WorkspacePlanDetails{
			WorkspaceID: wsID,
			PlanTier:    "TEAM",
			TotalSeats:  10,
			ExpiresAt:   futureExpiry,
		},
		paidTx: &models.BillingTransaction{
			ID:              uuid.New(),
			WorkspaceID:     wsID,
			OrderID:         "order_paid_outbox_1",
			PaymentID:       "pay_paid_outbox_1",
			Amount:          10000,
			Currency:        "USD",
			PlanTier:        "TEAM",
			BillingInterval: "monthly",
			Quantity:        10,
			Status:          "captured",
		},
		outboxErr: errors.New("outbox table write failure"),
	}
	if rec := callDowngrade(repoOutboxFail, "/downgrade/confirm", dtos.ConfirmDowngradeDTO{
		TargetPlan:      "COMMUNITY",
		ImmediateEffect: false,
		Reason:          "Outbox failure scheduled",
	}); rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 when scheduled downgrade outbox insert fails, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := callDowngrade(repoOutboxFail, "/downgrade/confirm", dtos.ConfirmDowngradeDTO{
		TargetPlan:      "COMMUNITY",
		ImmediateEffect: true,
		Reason:          "Outbox failure immediate",
	}); rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 when immediate downgrade outbox insert fails, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestBillingControllerCancelCheckout(t *testing.T) {
	wsID := uuid.New()
	limiter := llm.NewTokenBudgetLimiter()
	noopMail := mailer.NewNoopSender()
	billingSvc := razorpay.NewBillingService(nil, limiter, noopMail, "https://app.scandrix.dev", "rzp_test_123", "sec_123", "wh_123")
	ctrl := controllers.NewBillingController(billingSvc, nil, limiter)
	router := ctrl.ProtectedRoutes()

	t.Run("rejects empty razorpay_order_id", func(t *testing.T) {
		body, _ := json.Marshal(dtos.CancelCheckoutDTO{OrderID: "  "})
		req := httptest.NewRequest(http.MethodPost, "/razorpay/cancel", bytes.NewReader(body))
		req = req.WithContext(context.WithValue(req.Context(), auth.WorkspaceContextKey, wsID))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for empty order id, got %d: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("dispatches checkout reminder to authenticated actor", func(t *testing.T) {
		body, _ := json.Marshal(dtos.CancelCheckoutDTO{
			OrderID:         "order_ctrl_exit_1",
			Reason:          "modal_dismissed",
			PlanTier:        "TEAM",
			BillingInterval: "monthly",
			Quantity:        3,
		})
		req := httptest.NewRequest(http.MethodPost, "/razorpay/cancel", bytes.NewReader(body))
		ctx := auth.WithWorkspaceContext(req.Context(), wsID)
		ctx = auth.WithAccountContext(ctx, &models.AccountProfile{
			ID:          uuid.New(),
			WorkspaceID: wsID,
			Email:       "buyer@acme.dev",
			DisplayName: "Tarun Buyer",
		})
		req = req.WithContext(ctx)

		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200 on cancel checkout, got %d: %s", rec.Code, rec.Body.String())
		}
		var resp map[string]any
		if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		if resp["email_sent"] != true {
			t.Fatalf("expected email_sent=true, got %+v", resp)
		}
		if noopMail.LastRecipient != "buyer@acme.dev" || noopMail.LastLifecycleAction != "checkout_cancelled" {
			t.Fatalf("expected checkout_cancelled mail to buyer@acme.dev, got recipient=%s action=%s", noopMail.LastRecipient, noopMail.LastLifecycleAction)
		}
	})
}

type mockCancelSubscriptionRepo struct {
	*mockBillingRepo
	cancelCalled bool
	periodEndOut time.Time
}

func (m *mockCancelSubscriptionRepo) MarkWorkspaceSubscriptionCancelled(_ context.Context, _ uuid.UUID, _ *time.Time) (time.Time, error) {
	m.cancelCalled = true
	return m.periodEndOut, nil
}

func TestBillingControllerHandleCancelSubscription(t *testing.T) {
	wsID := uuid.New()
	expiry := time.Now().UTC().Add(15 * 24 * time.Hour).Truncate(time.Second)

	t.Run("rejects workspace on free community plan", func(t *testing.T) {
		repo := &mockCancelSubscriptionRepo{
			mockBillingRepo: &mockBillingRepo{
				planDetails: &models.WorkspacePlanDetails{WorkspaceID: wsID, PlanTier: "COMMUNITY"},
			},
			periodEndOut: expiry,
		}
		ctrl := controllers.NewBillingController(nil, repo, llm.NewTokenBudgetLimiter())
		req := httptest.NewRequest(http.MethodPost, "/subscription/cancel", bytes.NewReader([]byte(`{"reason":"not needed"}`)))
		req = req.WithContext(auth.WithWorkspaceContext(req.Context(), wsID))
		rec := httptest.NewRecorder()
		ctrl.ProtectedRoutes().ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 on free plan cancel, got %d: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("cancels active paid subscription at cycle end", func(t *testing.T) {
		repo := &mockCancelSubscriptionRepo{
			mockBillingRepo: &mockBillingRepo{
				planDetails: &models.WorkspacePlanDetails{WorkspaceID: wsID, PlanTier: "TEAM", TotalSeats: 5, ExpiresAt: expiry},
			},
			periodEndOut: expiry,
		}
		ctrl := controllers.NewBillingController(nil, repo, llm.NewTokenBudgetLimiter())
		req := httptest.NewRequest(http.MethodPost, "/subscription/cancel", bytes.NewReader([]byte(`{"reason":"switching tools"}`)))
		req = req.WithContext(auth.WithWorkspaceContext(req.Context(), wsID))
		rec := httptest.NewRecorder()
		ctrl.ProtectedRoutes().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200 on paid plan cancel, got %d: %s", rec.Code, rec.Body.String())
		}
		if !repo.cancelCalled {
			t.Fatalf("expected MarkWorkspaceSubscriptionCancelled to be called")
		}
		var out map[string]any
		_ = json.NewDecoder(rec.Body).Decode(&out)
		if out["status"] != "cancelled" || out["cancelAtCycleEnd"] != true {
			t.Fatalf("unexpected cancel response payload: %+v", out)
		}
	})
}

type mockInvoiceBillingRepo struct {
	*mockBillingRepo
	txs []models.BillingTransaction
}

func (m *mockInvoiceBillingRepo) ListBillingInvoices(_ context.Context, _ uuid.UUID) ([]models.BillingTransaction, error) {
	return m.txs, nil
}

func (m *mockInvoiceBillingRepo) GetBillingInvoice(_ context.Context, _ uuid.UUID, idOrOrder string) (*models.BillingTransaction, error) {
	for i := range m.txs {
		if m.txs[i].ID.String() == idOrOrder || m.txs[i].OrderID == idOrOrder {
			return &m.txs[i], nil
		}
	}
	return nil, nil
}

func TestBillingControllerSettledInvoicesOnly(t *testing.T) {
	wsID := uuid.New()
	paidID := uuid.New()
	pendingID := uuid.New()
	failedID := uuid.New()
	now := time.Now().UTC()

	repo := &mockInvoiceBillingRepo{
		mockBillingRepo: &mockBillingRepo{
			planDetails: &models.WorkspacePlanDetails{WorkspaceID: wsID, PlanTier: "TEAM", TotalSeats: 1},
		},
		txs: []models.BillingTransaction{
			{
				ID: paidID, WorkspaceID: wsID, Provider: "razorpay", OrderID: "order_paid_1",
				PaymentID: "pay_paid_1", Amount: 85000, Currency: "INR", PlanTier: "TEAM",
				BillingInterval: "monthly", Quantity: 1, Status: "captured",
				Receipt: "rcpt_paid_1", CreatedAt: now, UpdatedAt: now,
			},
			{
				ID: pendingID, WorkspaceID: wsID, Provider: "razorpay", OrderID: "order_pending_1",
				Amount: 9600, Currency: "USD", PlanTier: "TEAM",
				BillingInterval: "annual", Quantity: 1, Status: "created",
				Receipt: "rcpt_pending_1", CreatedAt: now, UpdatedAt: now,
			},
			{
				ID: failedID, WorkspaceID: wsID, Provider: "razorpay", OrderID: "order_failed_1",
				Amount: 9600, Currency: "USD", PlanTier: "TEAM",
				BillingInterval: "annual", Quantity: 1, Status: "failed",
				Receipt: "rcpt_failed_1", CreatedAt: now, UpdatedAt: now,
			},
		},
	}

	ctrl := controllers.NewBillingController(nil, repo, llm.NewTokenBudgetLimiter())
	router := ctrl.ProtectedRoutes()

	t.Run("list excludes created pending and failed checkouts", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/invoices", nil)
		req = req.WithContext(auth.WithWorkspaceContext(req.Context(), wsID))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
		}
		var out []struct {
			ID     string `json:"id"`
			Status string `json:"status"`
		}
		if err := json.NewDecoder(rec.Body).Decode(&out); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		if len(out) != 1 || out[0].ID != paidID.String() || out[0].Status != "paid" {
			t.Fatalf("expected only settled paid invoice %s, got %+v", paidID.String(), out)
		}
	})

	t.Run("pdf rejects unsettled checkout with 409 Conflict", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/invoices/"+pendingID.String()+"/pdf", nil)
		req = req.WithContext(auth.WithWorkspaceContext(req.Context(), wsID))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusConflict {
			t.Fatalf("expected 409 Conflict for unsettled checkout PDF, got %d: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("pdf serves settled invoice", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/invoices/"+paidID.String()+"/pdf", nil)
		req = req.WithContext(auth.WithWorkspaceContext(req.Context(), wsID))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200 OK for settled invoice PDF, got %d: %s", rec.Code, rec.Body.String())
		}
	})
}
