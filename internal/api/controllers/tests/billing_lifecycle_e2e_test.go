package controllers_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/api/controllers"
	"github.com/scandrix/backend/internal/api/dtos"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/billing/razorpay"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/enterprise/license"
	"github.com/scandrix/backend/internal/llm"
	"github.com/scandrix/backend/pkg/models"
	"github.com/stretchr/testify/require"
)

type statefulLifecycleBillingRepo struct {
	*mockBillingRepo
	mu         sync.Mutex
	seenEvents map[string]bool
	trial      *database.WorkspaceTrialState
	coupon     *database.BillingCoupon
	discount   int64
}

func newStatefulLifecycleRepo(wsID uuid.UUID) *statefulLifecycleBillingRepo {
	now := time.Now().UTC()
	trialEnds := now.Add(14 * 24 * time.Hour)
	return &statefulLifecycleBillingRepo{
		mockBillingRepo: &mockBillingRepo{
			planDetails: &models.WorkspacePlanDetails{
				WorkspaceID:        wsID,
				PlanTier:           "COMMUNITY",
				TotalSeats:         1,
				SubscriptionStatus: "trial",
				ExpiresAt:          trialEnds,
			},
		},
		seenEvents: make(map[string]bool),
		trial: &database.WorkspaceTrialState{
			Valid:                       true,
			SubscriptionStatus:          "trial",
			PlanType:                    "TEAM",
			TrialStart:                  now.Format(time.RFC3339),
			TrialEnd:                    trialEnds.Format(time.RFC3339),
			TrialReviewCreditsTotal:     5,
			TrialReviewCreditsRemaining: 5,
		},
		coupon:   &database.BillingCoupon{Code: "SAVE20", DiscountType: "percent", DiscountValue: 20},
		discount: 5760,
	}
}

func (r *statefulLifecycleBillingRepo) RecordWebhookEvent(_ context.Context, eventID, _, _ string) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.seenEvents[eventID] {
		return false, nil
	}
	r.seenEvents[eventID] = true
	return true, nil
}

func (r *statefulLifecycleBillingRepo) InsertOutboxEvent(ctx context.Context, ev *models.OutboxRecord) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.mockBillingRepo.InsertOutboxEvent(ctx, ev)
}

func (r *statefulLifecycleBillingRepo) GetWorkspacePlanDetails(ctx context.Context, wsID uuid.UUID) (*models.WorkspacePlanDetails, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.mockBillingRepo.GetWorkspacePlanDetails(ctx, wsID)
}

func (r *statefulLifecycleBillingRepo) UpgradeWorkspacePlan(ctx context.Context, wsID uuid.UUID, planTier string, maxSeats int, expiresAt time.Time, features []string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.mockBillingRepo.planDetails = &models.WorkspacePlanDetails{
		WorkspaceID:        wsID,
		PlanTier:           planTier,
		TotalSeats:         maxSeats,
		SubscriptionStatus: "active",
		ExpiresAt:          expiresAt,
		FeaturesEnabled:    features,
	}
	return r.mockBillingRepo.UpgradeWorkspacePlan(ctx, wsID, planTier, maxSeats, expiresAt, features)
}

func (r *statefulLifecycleBillingRepo) GetActiveLicense(_ context.Context, _ uuid.UUID) (*license.StoredLicense, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.trial != nil && r.trial.Valid && r.mockBillingRepo.planDetails.PlanTier == "COMMUNITY" {
		exp := time.Now().UTC().Add(14 * 24 * time.Hour)
		if parsed, err := time.Parse(time.RFC3339, r.trial.TrialEnd); err == nil {
			exp = parsed
		}
		return &license.StoredLicense{
			Tier:      string(license.TierTeam),
			Features:  license.TrialTeamFeatures(),
			MaxSeats:  10,
			ExpiresAt: exp,
			IsTrial:   true,
		}, nil
	}
	return &license.StoredLicense{
		Tier:      r.mockBillingRepo.planDetails.PlanTier,
		MaxSeats:  r.mockBillingRepo.planDetails.TotalSeats,
		ExpiresAt: r.mockBillingRepo.planDetails.ExpiresAt,
		Features:  r.mockBillingRepo.planDetails.FeaturesEnabled,
	}, nil
}

func (r *statefulLifecycleBillingRepo) ValidateAndComputeCouponDiscount(_ context.Context, _ uuid.UUID, _, _, _ string, _ int64) (int64, *database.BillingCoupon, error) {
	return r.discount, r.coupon, nil
}

func (r *statefulLifecycleBillingRepo) RedeemCoupon(_ context.Context, _ uuid.UUID, _, _ string, _ int64, _ string) error {
	return nil
}

func (r *statefulLifecycleBillingRepo) StartWorkspaceTrial(_ context.Context, _ uuid.UUID, _ string, _ int, baseCredits float64, byok bool) (*database.WorkspaceTrialState, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.trial.BYOK = byok
	r.trial.TrialReviewCreditsTotal = baseCredits
	return r.trial, nil
}

func (r *statefulLifecycleBillingRepo) RecalculateWorkspaceTrialUnlocksFromDB(_ context.Context, _ uuid.UUID) (*database.WorkspaceTrialState, error) {
	return r.trial, nil
}

func (r *statefulLifecycleBillingRepo) HasWorkspaceVerifiedBYOK(_ context.Context, _ uuid.UUID) (bool, error) {
	return false, nil
}

func (r *statefulLifecycleBillingRepo) GetWorkspaceTrialState(_ context.Context, _ uuid.UUID) (*database.WorkspaceTrialState, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	cp := *r.trial
	return &cp, nil
}

func (r *statefulLifecycleBillingRepo) ConsumeTrialReviewCredit(_ context.Context, _ uuid.UUID, _ string) (bool, string, float64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.trial.TrialReviewCreditsRemaining <= 0 {
		return false, "exhausted", 0, nil
	}
	r.trial.TrialReviewCreditsRemaining--
	return true, "", r.trial.TrialReviewCreditsRemaining, nil
}

func (r *statefulLifecycleBillingRepo) MarkWorkspaceTrialStartedEmailSent(_ context.Context, _ uuid.UUID) (bool, error) {
	return false, nil
}

func (r *statefulLifecycleBillingRepo) LookupBillingTransactionByOrderID(_ context.Context, orderID string) (*models.BillingTransaction, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if orderID == "order_e2e_001" && r.mockBillingRepo != nil && r.mockBillingRepo.planDetails != nil {
		return &models.BillingTransaction{
			WorkspaceID: r.mockBillingRepo.planDetails.WorkspaceID,
			OrderID:     orderID,
			PlanTier:    "TEAM",
			Status:      "created",
		}, nil
	}
	return nil, nil
}

func TestBillingLifecycle_FullEndToEndAndEntitlements(t *testing.T) {
	const rzpKeySecret = "rzp_lifecycle_key_secret"
	const webhookSecret = "rzp_lifecycle_wh_secret"
	wsID := uuid.New()
	limiter := llm.NewTokenBudgetLimiter()

	// Mock Razorpay order & payment capture server
	rzpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		if strings.HasPrefix(r.URL.Path, "/payments/") {
			_, _ = w.Write([]byte(`{"id":"pay_e2e_001","entity":"payment","amount":23040,"currency":"USD","status":"captured","order_id":"order_e2e_001"}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":"order_e2e_001","entity":"order","amount":23040,"currency":"USD","status":"created"}`))
	}))
	defer rzpSrv.Close()

	repo := newStatefulLifecycleRepo(wsID)
	rzpClient := razorpay.NewRazorpayClient("rzp_test_key", rzpKeySecret)
	rzpClient.SetBaseURL(rzpSrv.URL)

	billingSvc := razorpay.NewBillingService(nil, limiter, nil, "https://app.scandrix.dev", "rzp_test_key", rzpKeySecret, webhookSecret)
	billingSvc.SetClient(rzpClient)
	billingSvc.SetCouponStore(repo)

	ctrl := controllers.NewBillingController(billingSvc, repo, limiter, webhookSecret).WithTrialStore(repo)
	protected := ctrl.ProtectedRoutes()
	webhooks := ctrl.WebhookRoutes()
	resolver := license.NewResolver(nil, repo, &seatStubCounter{count: 1})

	// Stage 1: Active 14-day Trial grants Team features, denies Enterprise-only SSO/SCIM, consumes trial credit cleanly
	entTrial := resolver.Resolve(context.Background(), wsID)
	require.True(t, entTrial.IsTrial)
	require.True(t, entTrial.Allows(license.FeatureDORAMetrics))
	require.True(t, entTrial.Allows(license.FeatureCustomRules))
	require.False(t, entTrial.Allows(license.FeatureSSOSAML))
	require.False(t, entTrial.Allows(license.FeatureSCIM))

	consumeReq := httptest.NewRequest(http.MethodPost, "/trial-review-credit/consume", bytes.NewReader([]byte(`{"usageKey":"pr_review_1"}`)))
	consumeReq = consumeReq.WithContext(auth.WithWorkspaceContext(consumeReq.Context(), wsID))
	consumeRec := httptest.NewRecorder()
	protected.ServeHTTP(consumeRec, consumeReq)
	require.Equal(t, http.StatusOK, consumeRec.Code)
	require.Equal(t, float64(4), repo.trial.TrialReviewCreditsRemaining)

	// Stage 2: Coupon preview + Annual 3-seat TEAM order creation
	couponBody, _ := json.Marshal(dtos.ValidateCouponDTO{
		CouponCode:      "SAVE20",
		Plan:            "TEAM",
		Currency:        "USD",
		BillingInterval: "annual",
		Quantity:        3,
	})
	couponReq := httptest.NewRequest(http.MethodPost, "/coupons/validate", bytes.NewReader(couponBody))
	couponReq = couponReq.WithContext(auth.WithWorkspaceContext(couponReq.Context(), wsID))
	couponRec := httptest.NewRecorder()
	protected.ServeHTTP(couponRec, couponReq)
	require.Equal(t, http.StatusOK, couponRec.Code, couponRec.Body.String())

	orderBody, _ := json.Marshal(dtos.CreateOrderDTO{
		Plan:            "TEAM",
		Currency:        "USD",
		BillingInterval: "annual",
		Quantity:        3,
		CouponCode:      "SAVE20",
	})
	orderReq := httptest.NewRequest(http.MethodPost, "/razorpay/order", bytes.NewReader(orderBody))
	orderReq = orderReq.WithContext(auth.WithWorkspaceContext(orderReq.Context(), wsID))
	orderRec := httptest.NewRecorder()
	protected.ServeHTTP(orderRec, orderReq)
	require.Equal(t, http.StatusOK, orderRec.Code, orderRec.Body.String())

	var orderResp razorpay.CreateOrderResponse
	require.NoError(t, json.Unmarshal(orderRec.Body.Bytes(), &orderResp))
	require.Equal(t, "order_e2e_001", orderResp.OrderID)
	require.Equal(t, int64(28800), orderResp.OriginalAmount)
	require.Equal(t, int64(5760), orderResp.DiscountAmount)
	require.Equal(t, int64(23040), orderResp.Amount)

	// Stage 3: Verify payment upgrades workspace from Trial -> Paid TEAM (3 seats)
	payID := "pay_e2e_001"
	mac := hmac.New(sha256.New, []byte(rzpKeySecret))
	mac.Write([]byte(orderResp.OrderID + "|" + payID))
	verifyBody, _ := json.Marshal(dtos.VerifyPaymentDTO{
		OrderID:   orderResp.OrderID,
		PaymentID: payID,
		Signature: hex.EncodeToString(mac.Sum(nil)),
		PlanTier:  "TEAM",
		Quantity:  3,
	})
	verifyReq := httptest.NewRequest(http.MethodPost, "/razorpay/verify", bytes.NewReader(verifyBody))
	verifyReq = verifyReq.WithContext(auth.WithWorkspaceContext(verifyReq.Context(), wsID))
	verifyRec := httptest.NewRecorder()
	protected.ServeHTTP(verifyRec, verifyReq)
	require.Equal(t, http.StatusOK, verifyRec.Code, verifyRec.Body.String())

	var verifyResp map[string]any
	require.NoError(t, json.Unmarshal(verifyRec.Body.Bytes(), &verifyResp))
	require.Equal(t, true, verifyResp["success"])
	require.Equal(t, "TEAM", verifyResp["plan_tier"])

	// Simulate billingSvc DB persistence for paid TEAM (3 seats, Team features)
	require.NoError(t, repo.UpgradeWorkspacePlan(
		context.Background(),
		wsID,
		"TEAM",
		3,
		time.Now().UTC().Add(365*24*time.Hour),
		license.TrialTeamFeatures(),
	))

	// Trial ends, workspace remains paid TEAM with Team features unlocked and Enterprise locked
	repo.mu.Lock()
	repo.trial.Valid = false
	repo.mu.Unlock()
	entPaid := resolver.Resolve(context.Background(), wsID)
	require.Equal(t, license.TierTeam, entPaid.Tier)
	require.False(t, entPaid.IsTrial)
	require.Equal(t, 3, entPaid.MaxSeats)
	require.True(t, entPaid.Allows(license.FeatureDORAMetrics))
	require.False(t, entPaid.Allows(license.FeatureSSOSAML))

	// Stage 4: Webhook replay idempotency
	rawHook := []byte(`{"event":"payment.captured","payload":{"payment":{"entity":{"id":"pay_e2e_001","order_id":"order_e2e_001","notes":{"workspace_id":"` + wsID.String() + `"}}}}}`)
	sig := signPayload(webhookSecret, rawHook)

	for attempt := 0; attempt < 2; attempt++ {
		whReq := httptest.NewRequest(http.MethodPost, "/razorpay", bytes.NewReader(rawHook))
		whReq.Header.Set("X-Razorpay-Signature", sig)
		whReq.Header.Set("X-Razorpay-Event-Id", "evt_replay_001")
		whRec := httptest.NewRecorder()
		webhooks.ServeHTTP(whRec, whReq)
		require.Equal(t, http.StatusOK, whRec.Code)
	}
	require.Len(t, repo.outboxEvents, 1, "replayed webhook must enqueue outbox at most once")

	// Stage 5: Scheduled period-end downgrade keeps TEAM access active while recording downgrade
	schedBody, _ := json.Marshal(dtos.ConfirmDowngradeDTO{
		TargetPlan:      "COMMUNITY",
		ImmediateEffect: false,
		Reason:          "Consolidating at renewal",
	})
	schedReq := httptest.NewRequest(http.MethodPost, "/downgrade/confirm", bytes.NewReader(schedBody))
	schedReq = schedReq.WithContext(auth.WithWorkspaceContext(schedReq.Context(), wsID))
	schedRec := httptest.NewRecorder()
	protected.ServeHTTP(schedRec, schedReq)
	require.Equal(t, http.StatusOK, schedRec.Code, schedRec.Body.String())
	require.Len(t, repo.scheduledDowngrades, 1)
	require.True(t, resolver.Resolve(context.Background(), wsID).Allows(license.FeatureDORAMetrics))

	// Stage 6: Plan downgrade webhook drops entitlements back to COMMUNITY; reactivation restores TEAM
	planChangedPayload, _ := json.Marshal(controllers.PlanChangedWebhookPayload{
		WorkspaceID:        wsID.String(),
		PlanType:           "COMMUNITY",
		SubscriptionStatus: "CANCELLED",
	})
	pcReq := httptest.NewRequest(http.MethodPost, "/webhook/plan-changed", bytes.NewReader(planChangedPayload))
	pcReq.Header.Set("X-ScanDrix-Signature", signPayload(webhookSecret, planChangedPayload))
	pcRec := httptest.NewRecorder()
	webhooks.ServeHTTP(pcRec, pcReq)
	require.Equal(t, http.StatusOK, pcRec.Code)
	require.NotEmpty(t, repo.syncRulesCalls)

	repo.mu.Lock()
	repo.planDetails.PlanTier = "COMMUNITY"
	repo.planDetails.FeaturesEnabled = nil
	repo.mu.Unlock()
	entDowngraded := resolver.Resolve(context.Background(), wsID)
	require.Equal(t, license.TierCommunity, entDowngraded.Tier)
	require.False(t, entDowngraded.Allows(license.FeatureDORAMetrics))

	// Reactivation -> verifies payment again + webhook sync restores TEAM access cleanly
	reVerifyReq := httptest.NewRequest(http.MethodPost, "/razorpay/verify", bytes.NewReader(verifyBody))
	reVerifyReq = reVerifyReq.WithContext(auth.WithWorkspaceContext(reVerifyReq.Context(), wsID))
	reVerifyRec := httptest.NewRecorder()
	protected.ServeHTTP(reVerifyRec, reVerifyReq)
	require.Equal(t, http.StatusOK, reVerifyRec.Code)

	reactivatePayload, _ := json.Marshal(controllers.PlanChangedWebhookPayload{
		WorkspaceID:        wsID.String(),
		PlanType:           "TEAM",
		SubscriptionStatus: "ACTIVE",
	})
	reactReq := httptest.NewRequest(http.MethodPost, "/webhook/plan-changed", bytes.NewReader(reactivatePayload))
	reactReq.Header.Set("X-ScanDrix-Signature", signPayload(webhookSecret, reactivatePayload))
	reactRec := httptest.NewRecorder()
	webhooks.ServeHTTP(reactRec, reactReq)
	require.Equal(t, http.StatusOK, reactRec.Code)

	entReactivated := resolver.Resolve(context.Background(), wsID)
	require.Equal(t, license.TierTeam, entReactivated.Tier)
	require.True(t, entReactivated.Allows(license.FeatureDORAMetrics))
}

type raceSafeSeatCounter struct {
	mu    sync.Mutex
	seats int
}

func (c *raceSafeSeatCounter) CountSeats(_ context.Context, _ uuid.UUID) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.seats, nil
}

func TestTeamSeatQuota_ConcurrentInvitesRace(t *testing.T) {
	wsID := uuid.New()
	teamID := uuid.New()
	counter := &raceSafeSeatCounter{seats: 4}
	resolver := license.NewResolver(nil, seatPlanStore{tier: license.TierTeam, maxSeats: 4}, counter)
	ctrl := controllers.NewTeamController(nil).WithEntitlements(resolver)

	var wg sync.WaitGroup
	var rejected int32
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			rec := postInvite(t, ctrl, inviteBody(teamID.String(), "dev"+string(rune('a'+idx))+"@acme.dev"), wsID)
			if rec.Code == http.StatusConflict {
				atomic.AddInt32(&rejected, 1)
			}
		}(i)
	}
	wg.Wait()
	require.Equal(t, int32(10), rejected, "all concurrent invite requests beyond maxSeats must fail closed with 409")
}
