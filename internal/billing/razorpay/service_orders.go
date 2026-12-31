package razorpay

import (
	"context"
	"errors"
	"fmt"
	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/enterprise/license"
	"github.com/scandrix/backend/internal/llm"
	"github.com/scandrix/backend/pkg/models"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"
)

// isProductionBillingEnv reports whether any runtime env var marks production.
func isProductionBillingEnv() bool {
	for _, key := range []string{"ENVIRONMENT", "APP_ENV", "SCANDRIX_ENV", "GO_ENV"} {
		v := strings.ToLower(strings.TrimSpace(os.Getenv(key)))
		if v == "production" || v == "prod" {
			return true
		}
	}
	return false
}

// isNonProdBillingEnv reports whether any runtime env var explicitly marks a non-production runtime.
func isNonProdBillingEnv() bool {
	for _, key := range []string{"ENVIRONMENT", "APP_ENV", "SCANDRIX_ENV", "GO_ENV"} {
		switch strings.ToLower(strings.TrimSpace(os.Getenv(key))) {
		case "development", "dev", "staging", "stage", "preview", "local":
			return true
		}
	}
	return false
}

// rejectTestCredentialsInProduction enforces strict test-vs-live Razorpay key prefix separation:
// rzp_test_* is unconditionally forbidden in production (no env override bypass), and
// rzp_live_* is forbidden in development/staging/preview/local environments.
func (s *BillingService) rejectTestCredentialsInProduction() error {
	if s == nil {
		return nil
	}
	lowerKey := strings.ToLower(strings.TrimSpace(s.keyID))
	if isProductionBillingEnv() && strings.HasPrefix(lowerKey, "rzp_test_") {
		return errors.New("razorpay test credentials (rzp_test_*) cannot be used in production")
	}
	if isNonProdBillingEnv() && strings.HasPrefix(lowerKey, "rzp_live_") {
		return errors.New("razorpay live credentials (rzp_live_*) cannot be used in non-production environments")
	}
	return nil
}

func (s *BillingService) claimCardSetupInstrument(ctx context.Context, wsID uuid.UUID, paymentID, fallbackRef string) error {
	if s == nil || s.repo == nil || wsID == uuid.Nil {
		return nil
	}
	instrumentFP := ""
	if s.client != nil && paymentID != "" && !strings.HasPrefix(paymentID, "plink_") {
		p, err := s.client.FetchPayment(ctx, paymentID)
		if err != nil {
			return fmt.Errorf("failed fetching card verification payment from razorpay: %w", err)
		}
		if p.Status != "captured" && p.Status != "authorized" {
			return fmt.Errorf("card verification payment not authorized/captured (status=%s)", p.Status)
		}
		switch {
		case p.Card != nil && strings.TrimSpace(p.Card.Fingerprint) != "":
			instrumentFP = "card_fp:" + strings.TrimSpace(p.Card.Fingerprint)
		case strings.TrimSpace(p.CardID) != "":
			instrumentFP = "card_id:" + strings.TrimSpace(p.CardID)
		case strings.TrimSpace(p.VPA) != "":
			instrumentFP = "vpa:" + strings.ToLower(strings.TrimSpace(p.VPA))
		case strings.TrimSpace(p.Email) != "" || strings.TrimSpace(p.Contact) != "":
			instrumentFP = "payer:" + strings.ToLower(strings.TrimSpace(p.Email)) + ":" + strings.TrimSpace(p.Contact)
		}
	}
	if instrumentFP == "" {
		if paymentID != "" && !strings.HasPrefix(paymentID, "plink_") {
			instrumentFP = "pay:" + paymentID
		} else if fallbackRef != "" {
			instrumentFP = "ref:" + fallbackRef
		}
	}
	if instrumentFP == "" {
		return nil
	}
	allowed, err := s.repo.ClaimTrialPaymentFingerprint(ctx, wsID, "razorpay", instrumentFP)
	if err != nil {
		return fmt.Errorf("failed claiming payment instrument fingerprint: %w", err)
	}
	if !allowed {
		return errors.New("payment method rejected: card or payment instrument already used by another workspace")
	}
	return nil
}

// CreateSubscriptionOrderWithIdempotency creates a Razorpay order with optional Idempotency-Key
// deduplication and pre-order atomic coupon reservation so concurrent double-clicks or coupon
// races cannot mint duplicate provider orders or bypass max_per_workspace limits.
func (s *BillingService) CreateSubscriptionOrderWithIdempotency(ctx context.Context, wsID uuid.UUID, plan license.LicenseTier, currency, billingInterval string, qty int, couponCode, idempotencyKey string) (*CreateOrderResponse, error) {
	if err := s.rejectTestCredentialsInProduction(); err != nil {
		return nil, err
	}
	idemKey := strings.TrimSpace(idempotencyKey)
	if len(idemKey) > 128 {
		return nil, errors.New("idempotency_key exceeds 128 characters")
	}

	unlock := s.lockOrderIdempotencyKey(wsID, idemKey)
	defer unlock()

	normTier, curr, interval, unitAmount, originalAmount, err := s.ResolvePlanSubtotal(ctx, plan, currency, billingInterval, qty)
	if err != nil {
		return nil, err
	}
	if qty <= 0 {
		qty = 1
	}

	if idemKey != "" && s.repo != nil {
		existingTx, lookupErr := s.repo.GetBillingTransactionByIdempotencyKey(ctx, wsID, idemKey)
		if lookupErr != nil {
			return nil, fmt.Errorf("failed checking billing order idempotency: %w", lookupErr)
		}
		if existingTx != nil && existingTx.Status != "failed" && existingTx.Status != "cancelled" && existingTx.Status != "expired" {
			return &CreateOrderResponse{
				OrderID:         existingTx.OrderID,
				Amount:          existingTx.Amount,
				OriginalAmount:  existingTx.Amount,
				UnitAmount:      unitAmount,
				Quantity:        existingTx.Quantity,
				Currency:        existingTx.Currency,
				KeyID:           s.keyID,
				Receipt:         existingTx.Receipt,
				PlanTier:        existingTx.PlanTier,
				BillingInterval: existingTx.BillingInterval,
			}, nil
		}
	}

	amount := originalAmount
	var discountAmount int64
	appliedCoupon := ""
	cStore := s.couponStore
	if cStore == nil && s.repo != nil {
		cStore = s.repo
	}

	trimmedCoupon := strings.ToUpper(strings.TrimSpace(couponCode))
	if trimmedCoupon != "" {
		if cStore == nil {
			return nil, errors.New("coupon validation store unavailable")
		}
		discountMinor, validatedCoupon, cErr := cStore.ValidateAndComputeCouponDiscount(ctx, wsID, trimmedCoupon, string(normTier), curr, originalAmount)
		if cErr != nil {
			return nil, fmt.Errorf("invalid coupon: %w", cErr)
		}
		if originalAmount-discountMinor < 100 {
			return nil, errors.New("discounted order amount must be at least 1.00 currency unit for checkout")
		}
		discountAmount = discountMinor
		amount = originalAmount - discountMinor
		appliedCoupon = validatedCoupon.Code
	}

	receipt := fmt.Sprintf("rcpt_%s_%d", wsID.String()[:8], time.Now().Unix())

	if s.keyID == "" || s.keySecret == "" || s.client == nil {
		return nil, errors.New("razorpay credentials not configured: RAZORPAY_KEY_ID and RAZORPAY_KEY_SECRET must be set")
	}

	// Atomically claim/reserve coupon capacity BEFORE hitting Razorpay external API
	// when the store supports reservation finalization/rollback.
	pendingCouponRef := ""
	lifecycleStore, supportsCouponRollback := cStore.(couponLifecycleStore)
	if appliedCoupon != "" && supportsCouponRollback {
		pendingCouponRef = "pending_" + uuid.NewString()
		if rErr := cStore.RedeemCoupon(ctx, wsID, appliedCoupon, pendingCouponRef, discountAmount, curr); rErr != nil {
			return nil, fmt.Errorf("failed claiming coupon redemption: %w", rErr)
		}
	}

	notes := map[string]string{
		"workspace_id": wsID.String(),
		"plan_tier":    string(normTier),
		"quantity":     strconv.Itoa(qty),
	}
	if appliedCoupon != "" {
		notes["coupon_code"] = appliedCoupon
		notes["discount_amount"] = strconv.FormatInt(discountAmount, 10)
	}

	req := OrderRequest{
		Amount:   amount,
		Currency: curr,
		Receipt:  receipt,
		Notes:    notes,
	}
	orderResp, err := s.client.CreateOrder(ctx, req)
	if err != nil {
		if pendingCouponRef != "" && supportsCouponRollback {
			_ = lifecycleStore.ReleaseCouponRedemption(ctx, wsID, appliedCoupon, pendingCouponRef)
		}
		return nil, fmt.Errorf("failed creating razorpay order: %w", err)
	}
	orderID := orderResp.ID

	if appliedCoupon != "" && cStore != nil {
		if pendingCouponRef != "" && supportsCouponRollback {
			if fErr := lifecycleStore.FinalizeCouponOrderID(ctx, wsID, appliedCoupon, pendingCouponRef, orderID); fErr != nil {
				_ = lifecycleStore.ReleaseCouponRedemption(ctx, wsID, appliedCoupon, pendingCouponRef)
				return nil, fmt.Errorf("failed finalizing coupon redemption order mapping: %w", fErr)
			}
		} else {
			if rErr := cStore.RedeemCoupon(ctx, wsID, appliedCoupon, orderID, discountAmount, curr); rErr != nil {
				return nil, fmt.Errorf("failed claiming coupon redemption: %w", rErr)
			}
		}
	}

	// Persist pending transaction atomically and fail cleanly if DB persistence fails.
	tx := &models.BillingTransaction{
		ID:              uuid.New(),
		WorkspaceID:     wsID,
		Provider:        "razorpay",
		OrderID:         orderID,
		Amount:          amount,
		Currency:        curr,
		PlanTier:        string(normTier),
		BillingInterval: interval,
		Quantity:        qty,
		Status:          "created",
		Receipt:         receipt,
		IdempotencyKey:  idemKey,
		CreatedAt:       time.Now().UTC(),
		UpdatedAt:       time.Now().UTC(),
	}

	if s.repo != nil {
		if recErr := s.repo.RecordBillingTransaction(ctx, tx); recErr != nil {
			if appliedCoupon != "" && supportsCouponRollback {
				_ = lifecycleStore.ReleaseCouponRedemption(ctx, wsID, appliedCoupon, orderID)
			}
			if errors.Is(recErr, database.ErrDuplicateOrderIdempotency) && idemKey != "" {
				if existingTx, lErr := s.repo.GetBillingTransactionByIdempotencyKey(ctx, wsID, idemKey); lErr == nil && existingTx != nil {
					return &CreateOrderResponse{
						OrderID:         existingTx.OrderID,
						Amount:          existingTx.Amount,
						OriginalAmount:  existingTx.Amount,
						UnitAmount:      unitAmount,
						Quantity:        existingTx.Quantity,
						Currency:        existingTx.Currency,
						KeyID:           s.keyID,
						Receipt:         existingTx.Receipt,
						PlanTier:        existingTx.PlanTier,
						BillingInterval: existingTx.BillingInterval,
					}, nil
				}
			}
			return nil, fmt.Errorf("failed recording billing transaction: %w", recErr)
		}
	}

	return &CreateOrderResponse{
		OrderID:         orderID,
		Amount:          amount,
		OriginalAmount:  originalAmount,
		DiscountAmount:  discountAmount,
		CouponCode:      appliedCoupon,
		UnitAmount:      unitAmount,
		Quantity:        qty,
		Currency:        curr,
		KeyID:           s.keyID,
		Receipt:         receipt,
		PlanTier:        string(normTier),
		BillingInterval: interval,
	}, nil
}

// VerifyAndUpgrade cryptographically verifies the payment and upgrades the workspace.
func (s *BillingService) VerifyAndUpgrade(ctx context.Context, wsID uuid.UUID, req VerifyPaymentRequest) (*models.OrganizationLicense, error) {
	if err := s.rejectTestCredentialsInProduction(); err != nil {
		return nil, err
	}
	if req.OrderID == "" || req.PaymentID == "" {
		return nil, errors.New("missing order_id or payment_id")
	}

	// Signature verification: fail-closed if key secret is missing
	if s.keySecret == "" {
		return nil, errors.New("unauthorized: razorpay key secret is not configured")
	}

	if !VerifyPaymentSignature(req.OrderID, req.PaymentID, req.Signature, s.keySecret) {
		if s.repo != nil {
			_ = s.repo.UpdateBillingTransactionStatus(ctx, wsID, req.OrderID, req.PaymentID, req.Signature, "signature_verification_failed")
		}
		return nil, errors.New("cryptographic signature mismatch: payment verification failed")
	}

	// Derive and verify order record from database to prevent client tampering
	planTier := req.PlanTier
	var chargedTx *models.BillingTransaction
	if s.repo != nil {
		var err error
		chargedTx, err = s.repo.GetBillingTransaction(ctx, wsID, req.OrderID)
		if err != nil || chargedTx == nil {
			return nil, errors.New("unauthorized: order transaction not found for workspace")
		}
		if chargedTx.PlanTier != "" {
			planTier = chargedTx.PlanTier
		}
	}

	// Server-side payment verification with Razorpay API (Master Rule 2.1 & 5.5)
	if s.client != nil && s.keyID != "" && s.keySecret != "" {
		payment, err := s.client.FetchPayment(ctx, req.PaymentID)
		if err != nil {
			slog.Error("Failed to fetch payment status from Razorpay", "payment_id", req.PaymentID, "error", err)
			return nil, fmt.Errorf("failed verifying payment status with razorpay API: %w", err)
		}
		// Only a captured payment entitles a workspace to a plan. An authorized
		// payment is funds-held and still voidable, so accepting it granted a
		// paid plan that could later evaporate. ProcessVerifiedWebhook already
		// required captured; this keeps the two ingress paths from disagreeing.
		if payment.Status != "captured" {
			return nil, fmt.Errorf("payment verification rejected: razorpay status is %s", payment.Status)
		}
		if payment.OrderID != "" && payment.OrderID != req.OrderID {
			return nil, errors.New("payment order ID mismatch")
		}
		// The provider must confirm the payment we asked about, not merely some
		// captured payment. Without this, only OrderID was bound, so a response
		// describing a different payment passed every later identity check.
		if payment.ID != "" && payment.ID != req.PaymentID {
			slog.Warn("Payment identity tampering attempt detected",
				"workspace_id", wsID, "order_id", req.OrderID, "requested_payment_id", req.PaymentID,
				"provider_payment_id", payment.ID)
			return nil, errors.New("payment ID mismatch")
		}
		// Enforce amount and currency consistency to prevent price/tier tampering
		if chargedTx != nil {
			if chargedTx.Amount > 0 && payment.Amount != chargedTx.Amount {
				slog.Warn("Payment amount tampering attempt detected",
					"workspace_id", wsID, "order_id", req.OrderID, "payment_id", req.PaymentID,
					"expected_amount", chargedTx.Amount, "paid_amount", payment.Amount)
				if s.repo != nil {
					_ = s.repo.UpdateBillingTransactionStatus(ctx, wsID, req.OrderID, req.PaymentID, req.Signature, "amount_mismatch_fraud")
				}
				return nil, fmt.Errorf("payment verification rejected: amount mismatch (expected %d paise, got %d paise)", chargedTx.Amount, payment.Amount)
			}
			if chargedTx.Currency != "" && payment.Currency != "" && !strings.EqualFold(payment.Currency, chargedTx.Currency) {
				slog.Warn("Payment currency tampering attempt detected",
					"workspace_id", wsID, "order_id", req.OrderID, "payment_id", req.PaymentID,
					"expected_currency", chargedTx.Currency, "paid_currency", payment.Currency)
				if s.repo != nil {
					_ = s.repo.UpdateBillingTransactionStatus(ctx, wsID, req.OrderID, req.PaymentID, req.Signature, "currency_mismatch_fraud")
				}
				return nil, fmt.Errorf("payment verification rejected: currency mismatch (expected %s, got %s)", chargedTx.Currency, payment.Currency)
			}
		}
	}

	return s.applyWorkspaceUpgrade(ctx, wsID, req.OrderID, req.PaymentID, req.Signature, planTier, req.RecipientEmail, req.RecipientName)
}

// applyWorkspaceUpgrade executes database plan elevation, quota updates, and email notifications.
func (s *BillingService) applyWorkspaceUpgrade(ctx context.Context, wsID uuid.UUID, orderID, paymentID, signature, planTierStr, recipientEmailParam, recipientNameParam string) (*models.OrganizationLicense, error) {
	s.upgradeMu.Lock()
	defer s.upgradeMu.Unlock()

	planTier := license.NormalizeTier(license.LicenseTier(planTierStr))
	quota := license.GetPlanQuota(planTier)

	var chargedTx *models.BillingTransaction
	if s.repo != nil {
		// Idempotency check: if transaction is already captured, do not re-run side effects
		chargedTx, _ = s.repo.GetBillingTransaction(ctx, wsID, orderID)
		if chargedTx != nil && chargedTx.Status == "captured" {
			if activeLic, _ := s.repo.GetActiveLicense(ctx, wsID); activeLic != nil {
				return activeLic, nil
			}
		}
	}

	purchasedQty := 1
	if chargedTx != nil && chargedTx.Quantity > 0 {
		purchasedQty = chargedTx.Quantity
	}

	// Expiry: default 1 month, or 1 year if annual
	expiresAt := time.Now().UTC().AddDate(0, 1, 0)
	if chargedTx != nil {
		if strings.EqualFold(chargedTx.BillingInterval, "annual") || strings.EqualFold(chargedTx.BillingInterval, "yearly") {
			expiresAt = time.Now().UTC().AddDate(1, 0, 0)
		}
	}
	maxSeats := quota.MaxSeats
	features := []string{
		"automated_reviews", "custom_rules", "global_rule_sources", "plugins_unlimited",
		"unlimited_repos", "unlimited_users", "byok_encryption", "scandrix_credits",
		"conditional_approval", "risk_assessment", "custom_agents", "business_logic_validation",
		"heavy_mode", "ultra_review", "linked_repositories", "fixed_egress_ip",
		"cockpit", "dora_metrics", "code_hotspots", "priority_ai_router",
	}
	if planTier == license.TierEnterprise {
		features = append(features, "saml_sso", "scim_provisioning", "rbac_guards", "audit_log_cef", "data_warehouse_exports", "soc2_controls", "air_gapped", "self_hosted", "dedicated_sla", "managed_llm_agreement")
	}

	if s.repo != nil {
		// Read dynamic entitlements and quotas from DB Single Source of Truth
		dbPlan, _ := s.repo.GetPlanConfiguration(ctx, string(planTier))
		if dbPlan != nil {
			maxSeats = dbPlan.MaxSeats
			if dbPlan.MonthlyTokens > 0 {
				quota.MonthlyTokens = dbPlan.MonthlyTokens
			}
			if dbPlan.BurstLimitPerMin > 0 {
				quota.BurstLimitPerMin = dbPlan.BurstLimitPerMin
			}
			if len(dbPlan.FeaturesEnabled) > 0 {
				features = dbPlan.FeaturesEnabled
			}
		}
	}
	if planTier == license.TierTeam {
		if maxSeats <= 0 {
			maxSeats = purchasedQty
		} else {
			maxSeats = maxSeats * purchasedQty
		}
	}

	upgraded := true
	if s.repo != nil {
		// Atomically lock workspace + transaction FOR UPDATE, transition non-captured -> 'captured',
		// and upsert license + seats + credit ledger + audit log once across all pods/delivery paths.
		var upgErr error
		upgraded, upgErr = s.repo.UpgradeWorkspacePlanAtomicWithClaim(ctx, wsID, orderID, paymentID, signature, string(planTier), maxSeats, expiresAt, features)
		if upgErr != nil {
			return nil, fmt.Errorf("failed atomically upgrading workspace plan in database: %w", upgErr)
		}
		if upgraded && planTier != license.TierCommunity {
			_ = s.repo.MarkWorkspaceTrialConverted(ctx, wsID)
		}
	}

	// Upgrade in-memory token rate limiter
	if upgraded && s.budgetLimiter != nil {
		s.budgetLimiter.SetBudget(llm.WorkspaceTokenBudget{
			WorkspaceID:       wsID,
			MonthlyTokenLimit: quota.MonthlyTokens,
			BurstLimitPerMin:  quota.BurstLimitPerMin,
			LastMonthWindow:   time.Now().UTC(),
			LastMinuteWindow:  time.Now().UTC(),
		})
	}

	// 5. Automatic Email Triggers: Itemized Tax Invoice & Subscription Welcome (strictly once on first capture)
	if upgraded {
		recipientEmail, recipientName, orgName := s.sendPaymentInvoiceToOwner(ctx, wsID, planTier, orderID, paymentID, chargedTx, purchasedQty, expiresAt, recipientEmailParam, recipientNameParam)
		if s.mailer != nil && recipientEmail != "" {
			dashURL := strings.TrimRight(strings.TrimSpace(s.appBaseURL), "/")
			if dashURL == "" {
				dashURL = "https://app.scandrix.dev"
			}
			allocatedModels := license.GetAllocatedModelsList(planTier)
			if mailErr := s.mailer.SendSubscriptionWelcomeEmail(ctx, recipientEmail, recipientName, orgName, string(planTier), quota.MonthlyTokens, allocatedModels, dashURL); mailErr != nil {
				slog.Error("billing.email.subscription_welcome_failed", "workspace_id", wsID, "error", mailErr)
			}
		}
	}

	return &models.OrganizationLicense{
		WorkspaceID: wsID,
		// The full workspace UUID keeps this identical to the key
		// UpgradeWorkspacePlanAtomic persists, so the returned license and the
		// stored row agree instead of differing in their last segment.
		LicenseKey:       fmt.Sprintf("SUB-%s-%s", planTier, wsID.String()),
		OrganizationName: fmt.Sprintf("%s Plan", planTier),
		PlanTier:         string(planTier),
		TotalSeats:       maxSeats,
		AllocatedSeats:   1,
		ExpiresAt:        expiresAt,
		FeaturesEnabled:  features,
		ActivatedAt:      time.Now().UTC(),
	}, nil
}
