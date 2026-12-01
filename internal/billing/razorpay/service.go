package razorpay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/auth/mailer"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/enterprise/license"
	"github.com/scandrix/backend/internal/llm"
	"github.com/scandrix/backend/internal/notifications/templates"
	"github.com/scandrix/backend/pkg/models"
)

// CouponStore validates and records commercial promo coupon redemptions.
type CouponStore interface {
	ValidateAndComputeCouponDiscount(ctx context.Context, wsID uuid.UUID, code, tier, currency string, subtotalMinor int64) (int64, *database.BillingCoupon, error)
	RedeemCoupon(ctx context.Context, wsID uuid.UUID, couponCode, orderID string, discountAmount int64, currency string) error
}

// BillingService coordinates order creation, checkout verification, and quota upgrades.
type BillingService struct {
	client        *RazorpayClient
	repo          *database.Repository
	couponStore   CouponStore
	budgetLimiter *llm.TokenBudgetLimiter
	mailer        mailer.EmailSender
	appBaseURL    string
	keyID         string
	keySecret     string
	webhookSecret string
	upgradeMu     sync.Mutex
}

// SetCouponStore overrides the coupon persistence store (used primarily for unit tests).
func (s *BillingService) SetCouponStore(store CouponStore) {
	if s != nil {
		s.couponStore = store
	}
}

// NewBillingService initializes the billing orchestration service.
func NewBillingService(
	repo *database.Repository,
	limiter *llm.TokenBudgetLimiter,
	mailSender mailer.EmailSender,
	appBaseURL string,
	keyID, keySecret, webhookSecret string,
) *BillingService {
	return &BillingService{
		client:        NewRazorpayClient(keyID, keySecret),
		repo:          repo,
		budgetLimiter: limiter,
		mailer:        mailSender,
		appBaseURL:    appBaseURL,
		keyID:         keyID,
		keySecret:     keySecret,
		webhookSecret: webhookSecret,
	}
}

// SetMailer configures or updates the email sender.
func (s *BillingService) SetMailer(m mailer.EmailSender) {
	s.mailer = m
}

// SetAppBaseURL configures the application public URL for email CTAs.
func (s *BillingService) SetAppBaseURL(url string) {
	s.appBaseURL = url
}

// SetClient overrides the internal Razorpay HTTP client (used for tests).
func (s *BillingService) SetClient(client *RazorpayClient) {
	s.client = client
}

// Mailer returns the configured email sender for billing notifications.
func (s *BillingService) Mailer() mailer.EmailSender {
	if s == nil {
		return nil
	}
	return s.mailer
}

// AppBaseURL returns the public dashboard URL configured for billing notifications.
func (s *BillingService) AppBaseURL() string {
	if s == nil {
		return ""
	}
	return s.appBaseURL
}

func (s *BillingService) sendPaymentInvoiceToOwner(
	ctx context.Context,
	wsID uuid.UUID,
	planTier license.LicenseTier,
	orderID, paymentID string,
	chargedTx *models.BillingTransaction,
	purchasedQty int,
	expiresAt time.Time,
	recipientEmailParam, recipientNameParam string,
) (string, string, string) {
	if s == nil || s.mailer == nil || wsID == uuid.Nil {
		return "", "", ""
	}
	if purchasedQty < 1 {
		purchasedQty = 1
	}
	recipientEmail := ""
	recipientName := "Subscriber"
	orgName := string(planTier) + " Workspace"

	if s.repo != nil {
		email, name, _ := s.repo.GetWorkspaceOwner(ctx, wsID)
		if email != "" {
			recipientEmail = email
		}
		if name != "" {
			recipientName = name
		}
		lic, _ := s.repo.GetActiveLicense(ctx, wsID)
		if lic != nil && lic.OrganizationName != "" {
			orgName = lic.OrganizationName
		}
	}
	if recipientEmail == "" && recipientEmailParam != "" {
		recipientEmail = recipientEmailParam
	}
	if recipientNameParam != "" {
		recipientName = recipientNameParam
	}
	if recipientEmail == "" {
		recipientEmail = "billing@" + wsID.String()[:8] + ".scandrix.internal"
	}

	dashboardURL := strings.TrimRight(strings.TrimSpace(s.appBaseURL), "/")
	if dashboardURL == "" {
		dashboardURL = "https://app.scandrix.dev"
	}
	billingPortalURL := dashboardURL + "/settings/subscription?invoice=" + url.QueryEscape(orderID)

	curr := "INR"
	billingInterval := "monthly"
	majorAmount := 850.00 * float64(purchasedQty)
	if chargedTx != nil && strings.TrimSpace(chargedTx.BillingInterval) != "" {
		billingInterval = strings.ToLower(strings.TrimSpace(chargedTx.BillingInterval))
	}
	if strings.EqualFold(billingInterval, "annual") || strings.EqualFold(billingInterval, "yearly") {
		majorAmount = 8160.00 * float64(purchasedQty)
	}
	if chargedTx != nil && chargedTx.Amount > 0 {
		if strings.EqualFold(chargedTx.Currency, "USD") {
			curr = "USD"
		}
		majorAmount = math.Round(float64(chargedTx.Amount)) / 100.0
	}

	taxRate := 0.0
	taxAmount := 0.0
	if curr == "INR" {
		taxRate = 18.0
		taxAmount = math.Round((majorAmount-(majorAmount/1.18))*100) / 100
	}
	subtotalAmount := math.Round((majorAmount-taxAmount)*100) / 100
	unitSubtotal := math.Round((subtotalAmount/float64(purchasedQty))*100) / 100

	inv := templates.InvoiceDetails{
		InvoiceNumber:      templates.GenerateInvoiceNumber(orderID),
		RecipientName:      recipientName,
		RecipientEmail:     recipientEmail,
		OrganizationName:   orgName,
		PlanTier:           string(planTier),
		BillingInterval:    billingInterval,
		Quantity:           purchasedQty,
		ItemDescription:    fmt.Sprintf("ScanDrix %s Plan (%s)", strings.ToUpper(string(planTier)), billingInterval),
		UnitPriceFormatted: templates.FormatCurrencyDisplay(unitSubtotal, curr),
		AmountFormatted:    templates.FormatCurrencyDisplay(majorAmount, curr),
		AmountSubtotal:     templates.FormatCurrencyDisplay(subtotalAmount, curr),
		TaxAmount:          templates.FormatCurrencyDisplay(taxAmount, curr),
		TaxRatePercent:     taxRate,
		OrderID:            orderID,
		PaymentID:          paymentID,
		PaymentProvider:    "Razorpay",
		PaymentMethod:      "UPI / NetBanking / Cards",
		BillingDate:        time.Now().UTC(),
		NextBillingDate:    expiresAt,
		BillingPortalURL:   billingPortalURL,
	}
	if mailErr := s.mailer.SendPaymentInvoiceEmail(ctx, recipientEmail, inv); mailErr != nil {
		slog.Error("billing.email.payment_invoice_failed", "recipient", recipientEmail, "error", mailErr)
	}
	return recipientEmail, recipientName, orgName
}

func (s *BillingService) sendSubscriptionWelcomeToOwner(ctx context.Context, wsID uuid.UUID, planTier license.LicenseTier) {
	if s == nil || s.mailer == nil || s.repo == nil || wsID == uuid.Nil {
		return
	}
	notice := resolvePaymentFailedNotice(ctx, s.repo, wsID, nil, WebhookEvent{}, s.appBaseURL)
	recipientEmail := notice.RecipientEmail
	if recipientEmail == "" {
		return
	}
	dashURL := strings.TrimRight(strings.TrimSpace(s.appBaseURL), "/")
	if dashURL == "" {
		dashURL = "https://app.scandrix.dev"
	}
	quota := license.GetPlanQuota(planTier)
	models := license.GetAllocatedModelsList(planTier)
	if err := s.mailer.SendSubscriptionWelcomeEmail(ctx, recipientEmail, notice.RecipientName, notice.OrgName, string(planTier), quota.MonthlyTokens, models, dashURL); err != nil {
		slog.Error("billing.email.subscription_welcome_failed", "recipient", recipientEmail, "error", err)
	}
}

func (s *BillingService) sendCreditsPurchasedToOwner(ctx context.Context, wsID uuid.UUID, creditUSD float64, orderID, paymentID string, isAutoTopUp bool) {
	if s == nil || s.mailer == nil || s.repo == nil || wsID == uuid.Nil || creditUSD <= 0 {
		return
	}
	notice := resolvePaymentFailedNotice(ctx, s.repo, wsID, nil, WebhookEvent{}, s.appBaseURL)
	if notice.RecipientEmail == "" {
		return
	}
	baseURL := strings.TrimRight(strings.TrimSpace(s.appBaseURL), "/")
	if baseURL == "" {
		baseURL = "https://app.scandrix.dev"
	}
	if err := s.mailer.SendCreditsPurchasedEmail(ctx, notice.RecipientEmail, templates.CreditsPurchasedDetails{
		RecipientName:   notice.RecipientName,
		OrgName:         notice.OrgName,
		CreditAmountUSD: creditUSD,
		ChargeAmountUSD: creditUSD,
		OrderID:         orderID,
		PaymentID:       paymentID,
		IsAutoTopUp:     isAutoTopUp,
		WalletURL:       baseURL + "/byok#scandrix",
	}); err != nil {
		slog.Warn("billing.email.credits_purchased_failed", "recipient", notice.RecipientEmail, "error", err)
	}
}

// CreateOrderResponse returns checkout parameters needed by the frontend Razorpay SDK.
type CreateOrderResponse struct {
	OrderID         string `json:"order_id"`
	Amount          int64  `json:"amount"`
	OriginalAmount  int64  `json:"original_amount,omitempty"`
	DiscountAmount  int64  `json:"discount_amount,omitempty"`
	CouponCode      string `json:"coupon_code,omitempty"`
	UnitAmount      int64  `json:"unit_amount"`
	Quantity        int    `json:"quantity"`
	Currency        string `json:"currency"`
	KeyID           string `json:"key_id"`
	Receipt         string `json:"receipt"`
	PlanTier        string `json:"plan_tier"`
	BillingInterval string `json:"billing_interval"`
}

// VerifyPaymentRequest contains client-side cryptographic proof of payment.
type VerifyPaymentRequest struct {
	OrderID         string `json:"razorpay_order_id"`
	PaymentID       string `json:"razorpay_payment_id"`
	Signature       string `json:"razorpay_signature"`
	PlanTier        string `json:"plan_tier"`
	BillingInterval string `json:"billing_interval,omitempty"`
	Quantity        int    `json:"quantity,omitempty"`
	RecipientEmail  string `json:"recipient_email,omitempty"`
	RecipientName   string `json:"recipient_name,omitempty"`
}

// SubscriptionAmount computes the total charged unit amount based on monthly price and billing interval.
// Annual subscriptions apply a 20% discount across 12 months (e.g. $10/mo -> $8/mo = $96/yr, ₹850/mo -> ₹680/mo = ₹8,160/yr).
func SubscriptionAmount(baseAmount int64, interval string) (int64, error) {
	if baseAmount < 0 {
		return 0, errors.New("negative base amount")
	}
	switch strings.ToLower(strings.TrimSpace(interval)) {
	case "annual", "yearly":
		if baseAmount > math.MaxInt64/12 {
			return 0, errors.New("subscription amount overflow")
		}
		return (baseAmount * 12 * 80) / 100, nil
	case "monthly", "":
		return baseAmount, nil
	default:
		return 0, fmt.Errorf("unsupported billing interval: %s", interval)
	}
}

// CreateSubscriptionOrder generates a Razorpay order and saves a pending transaction record.
//
// Only self-serve paid plans (TEAM) may be purchased through checkout. Annual billing
// prefers the tier's stored annual price ($96/dev/yr USD, ₹8,160/dev/yr INR) and falls back
// to 20% off 12 months. Optional quantity (>= 1) multiplies per-developer license seats.
// CreateSubscriptionOrder creates a Razorpay checkout order for a paid self-serve subscription.
func (s *BillingService) CreateSubscriptionOrder(ctx context.Context, wsID uuid.UUID, plan license.LicenseTier, currency, billingInterval string, quantity ...int) (*CreateOrderResponse, error) {
	qty := 1
	if len(quantity) > 0 {
		if quantity[0] < 0 || quantity[0] > 10000 {
			return nil, fmt.Errorf("invalid seat quantity: %d", quantity[0])
		}
		if quantity[0] > 0 {
			qty = quantity[0]
		}
	}
	return s.CreateSubscriptionOrderWithCoupon(ctx, wsID, plan, currency, billingInterval, qty, "")
}

// ResolvePlanSubtotal computes the normalized plan unit amount and total subtotal in minor units
// strictly from database pricing configuration (with canonical self-serve defaults when DB is empty).
func (s *BillingService) ResolvePlanSubtotal(ctx context.Context, plan license.LicenseTier, currency, billingInterval string, qty int) (normTier license.LicenseTier, curr, interval string, unitAmount, subtotal int64, err error) {
	normTier = license.NormalizeTier(plan)
	if normTier == license.TierCommunity {
		return normTier, "", "", 0, 0, errors.New("free community plan does not require paid checkout")
	}
	if normTier == license.TierEnterprise {
		return normTier, "", "", 0, 0, errors.New("enterprise plan is custom quoted and not available for self-serve checkout")
	}
	if qty <= 0 {
		qty = 1
	}
	if qty > 10000 {
		return normTier, "", "", 0, 0, fmt.Errorf("invalid seat quantity: %d", qty)
	}

	curr = strings.ToUpper(strings.TrimSpace(currency))
	if curr == "" {
		curr = "INR"
	}
	interval = strings.ToLower(strings.TrimSpace(billingInterval))
	if interval == "" {
		interval = "monthly"
	}
	if interval != "monthly" && interval != "annual" {
		return normTier, curr, interval, 0, 0, fmt.Errorf("unsupported billing interval: %s", billingInterval)
	}

	if s.repo != nil {
		dbPlan, dbErr := s.repo.GetPlanConfiguration(ctx, string(normTier))
		if dbErr != nil {
			return normTier, curr, interval, 0, 0, fmt.Errorf("could not read plan pricing: %w", dbErr)
		}
		if dbPlan != nil {
			if !dbPlan.SelfServe {
				return normTier, curr, interval, 0, 0, fmt.Errorf("plan %s is not available for self-serve checkout", normTier)
			}
			if curr == "USD" {
				unitAmount = dbPlan.AmountUSD
			} else {
				unitAmount = dbPlan.AmountINR
			}
			if interval == "annual" {
				var annual *int64
				if curr == "USD" {
					annual = dbPlan.AnnualAmountUSD
				} else {
					annual = dbPlan.AnnualAmountINR
				}
				if annual != nil {
					unitAmount = *annual
				} else {
					scaled, sErr := SubscriptionAmount(unitAmount, interval)
					if sErr != nil {
						return normTier, curr, interval, 0, 0, sErr
					}
					unitAmount = scaled
				}
			}
		}
	}

	// Fallback only if database record not found
	if unitAmount == 0 {
		normTier = license.TierTeam
		if curr == "USD" {
			unitAmount = 1000 // $10.00 / dev / month
		} else {
			unitAmount = 85000 // ₹850.00 / dev / month
		}
		if interval == "annual" {
			scaled, sErr := SubscriptionAmount(unitAmount, interval)
			if sErr != nil {
				return normTier, curr, interval, 0, 0, sErr
			}
			unitAmount = scaled
		}
	}

	if unitAmount > math.MaxInt64/int64(qty) {
		return normTier, curr, interval, 0, 0, errors.New("subscription total amount overflow")
	}
	subtotal = unitAmount * int64(qty)
	return normTier, curr, interval, unitAmount, subtotal, nil
}

// CreateSubscriptionOrderWithCoupon creates a Razorpay order after validating and applying any server-side coupon.
func (s *BillingService) CreateSubscriptionOrderWithCoupon(ctx context.Context, wsID uuid.UUID, plan license.LicenseTier, currency, billingInterval string, qty int, couponCode string) (*CreateOrderResponse, error) {
	normTier, curr, interval, unitAmount, originalAmount, err := s.ResolvePlanSubtotal(ctx, plan, currency, billingInterval, qty)
	if err != nil {
		return nil, err
	}
	if qty <= 0 {
		qty = 1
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
		return nil, fmt.Errorf("failed creating razorpay order: %w", err)
	}
	orderID := orderResp.ID

	if appliedCoupon != "" && cStore != nil {
		if rErr := cStore.RedeemCoupon(ctx, wsID, appliedCoupon, orderID, discountAmount, curr); rErr != nil {
			return nil, fmt.Errorf("failed claiming coupon redemption: %w", rErr)
		}
	}

	// Persist pending transaction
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
		CreatedAt:       time.Now().UTC(),
		UpdatedAt:       time.Now().UTC(),
	}

	if s.repo != nil {
		_ = s.repo.RecordBillingTransaction(ctx, tx)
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

	if s.repo != nil {

		// Claim the order before writing the audit side effect. Concurrent
		// deliveries all read status "created" before any of them commits, so
		// without the claim each one recorded its own plan_upgrade audit for a
		// single payment. The upserts above are idempotent and still run; only the
		// audit is gated. An order left in processing_upgrade by a crashed attempt
		// is recovered by reconciliation rather than by a second claim.
		claimed, claimErr := s.repo.ClaimBillingUpgrade(ctx, wsID, orderID)
		if claimErr != nil {
			return nil, fmt.Errorf("failed claiming billing upgrade: %w", claimErr)
		}

		// Atomically update transaction status and upgrade workspace plan in a single transaction
		err := s.repo.UpgradeWorkspacePlanAtomic(ctx, wsID, orderID, paymentID, signature, string(planTier), maxSeats, expiresAt, features)
		if err != nil {
			return nil, fmt.Errorf("failed atomically upgrading workspace plan in database: %w", err)
		}
		if planTier != license.TierCommunity {
			_ = s.repo.MarkWorkspaceTrialConverted(ctx, wsID)
		}
		if claimed {
			_ = s.repo.InsertAuditLog(ctx, wsID, "system:billing", "", "", "workspace.plan_upgrade", "workspace", wsID.String(), fmt.Appendf(nil, `{"plan":"%s","order_id":"%s","payment_id":"%s"}`, planTier, orderID, paymentID))
		}
	}

	// Upgrade in-memory token rate limiter
	if s.budgetLimiter != nil {
		s.budgetLimiter.SetBudget(llm.WorkspaceTokenBudget{
			WorkspaceID:       wsID,
			MonthlyTokenLimit: quota.MonthlyTokens,
			BurstLimitPerMin:  quota.BurstLimitPerMin,
			LastMonthWindow:   time.Now().UTC(),
			LastMinuteWindow:  time.Now().UTC(),
		})
	}

	// 5. Automatic Email Triggers: Itemized Tax Invoice & Subscription Welcome
	recipientEmail, recipientName, orgName := s.sendPaymentInvoiceToOwner(ctx, wsID, planTier, orderID, paymentID, chargedTx, purchasedQty, expiresAt, recipientEmailParam, recipientNameParam)
	if s.mailer != nil && recipientEmail != "" {
		dashURL := strings.TrimRight(strings.TrimSpace(s.appBaseURL), "/")
		if dashURL == "" {
			dashURL = "https://app.scandrix.dev"
		}
		allocatedModels := license.GetAllocatedModelsList(planTier)
		if mailErr := s.mailer.SendSubscriptionWelcomeEmail(ctx, recipientEmail, recipientName, orgName, string(planTier), quota.MonthlyTokens, allocatedModels, dashURL); mailErr != nil {
			slog.Error("billing.email.subscription_welcome_failed", "recipient", recipientEmail, "error", mailErr)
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

// WebhookEvent represents an incoming event from Razorpay Webhook.
type WebhookEvent struct {
	Entity    string   `json:"entity"`
	AccountID string   `json:"account_id"`
	Event     string   `json:"event"` // e.g. "order.paid", "payment.captured", "payment.failed", "payment.authorized", "refund.processed", "payment.dispute.created", "subscription.*"
	Contains  []string `json:"contains"`
	Payload   struct {
		Payment struct {
			Entity struct {
				ID               string            `json:"id"`
				OrderID          string            `json:"order_id"`
				Amount           int64             `json:"amount"`
				Currency         string            `json:"currency"`
				Status           string            `json:"status"`
				Method           string            `json:"method"`
				ErrorDescription string            `json:"error_description"`
				ErrorReason      string            `json:"error_reason"`
				Notes            map[string]string `json:"notes"`
			} `json:"entity"`
		} `json:"payment"`
		Order struct {
			Entity struct {
				ID     string            `json:"id"`
				Amount int64             `json:"amount"`
				Status string            `json:"status"`
				Notes  map[string]string `json:"notes"`
			} `json:"entity"`
		} `json:"order"`
		Subscription struct {
			Entity struct {
				ID         string            `json:"id"`
				PlanID     string            `json:"plan_id"`
				Status     string            `json:"status"`
				Quantity   int               `json:"quantity"`
				CurrentEnd int64             `json:"current_end"`
				Notes      map[string]string `json:"notes"`
			} `json:"entity"`
		} `json:"subscription"`
		Dispute struct {
			Entity struct {
				ID        string `json:"id"`
				PaymentID string `json:"payment_id"`
				Amount    int64  `json:"amount"`
				Status    string `json:"status"`
				Reason    string `json:"reason_code"`
			} `json:"entity"`
		} `json:"dispute"`
		Refund struct {
			Entity struct {
				ID        string `json:"id"`
				PaymentID string `json:"payment_id"`
				Amount    int64  `json:"amount"`
				Status    string `json:"status"`
			} `json:"entity"`
		} `json:"refund"`
		PaymentLink struct {
			Entity struct {
				ID          string            `json:"id"`
				OrderID     string            `json:"order_id"`
				Amount      int64             `json:"amount"`
				AmountPaid  int64             `json:"amount_paid"`
				Currency    string            `json:"currency"`
				ReferenceID string            `json:"reference_id"`
				Status      string            `json:"status"`
				Notes       map[string]string `json:"notes"`
			} `json:"entity"`
		} `json:"payment_link"`
	} `json:"payload"`
	CreatedAt int64 `json:"created_at"`
}

// VerifyWebhookSignature checks if the HMAC-SHA256 signature is valid.
func (s *BillingService) VerifyWebhookSignature(payload []byte, signature string) bool {
	if s.webhookSecret == "" {
		return false
	}
	return VerifyWebhookSignature(payload, signature, s.webhookSecret)
}

// PrepareVerifiedWebhook verifies tenant identity from the stored transaction, scrubs sensitive customer PII,
// and returns the resolved workspace ID along with the sanitized payload.
func (s *BillingService) PrepareVerifiedWebhook(ctx context.Context, payload []byte) (uuid.UUID, []byte, error) {
	var event WebhookEvent
	if err := json.Unmarshal(payload, &event); err != nil {
		return uuid.Nil, nil, fmt.Errorf("failed parsing webhook event payload: %w", err)
	}

	orderID := event.Payload.Payment.Entity.OrderID
	if orderID == "" {
		orderID = event.Payload.Order.Entity.ID
	}
	if orderID == "" {
		return uuid.Nil, nil, errors.New("webhook payload missing order_id")
	}

	if s.repo == nil {
		return uuid.Nil, nil, errors.New("repository unavailable for webhook resolution")
	}

	tx, err := s.repo.LookupBillingTransactionByOrderID(ctx, orderID)
	if err != nil || tx == nil {
		return uuid.Nil, nil, fmt.Errorf("unrecognized order_id '%s': transaction not found in database", orderID)
	}

	// Sanitize payload: strip PII (email, customer info) and untrusted notes from payload
	var rawMap map[string]any
	if err := json.Unmarshal(payload, &rawMap); err != nil {
		return tx.WorkspaceID, payload, nil
	}

	if p, ok := rawMap["payload"].(map[string]any); ok {
		if payment, ok := p["payment"].(map[string]any); ok {
			if entity, ok := payment["entity"].(map[string]any); ok {
				delete(entity, "email")
				delete(entity, "contact")
				delete(entity, "notes")
			}
		}
		if order, ok := p["order"].(map[string]any); ok {
			if entity, ok := order["entity"].(map[string]any); ok {
				delete(entity, "notes")
			}
		}
	}

	filteredBytes, err := json.Marshal(rawMap)
	if err != nil {
		filteredBytes = payload
	}

	return tx.WorkspaceID, filteredBytes, nil
}

// ProcessVerifiedWebhook processes an unmarshaled or already signature-verified webhook payload asynchronously.
func (s *BillingService) ProcessVerifiedWebhook(ctx context.Context, payload []byte) error {
	var event WebhookEvent
	if err := json.Unmarshal(payload, &event); err != nil {
		return fmt.Errorf("failed parsing webhook event payload: %w", err)
	}

	switch event.Event {
	case "payment_link.paid":
		pl := event.Payload.PaymentLink.Entity
		notes := pl.Notes
		wsIDStr := notes["workspace_id"]
		if wsIDStr == "" {
			wsIDStr = event.Payload.Payment.Entity.Notes["workspace_id"]
		}
		wsID, _ := uuid.Parse(wsIDStr)
		paymentID := event.Payload.Payment.Entity.ID
		if paymentID == "" {
			paymentID = "plink_" + pl.ID
		}
		orderRef := pl.ReferenceID
		if orderRef == "" {
			orderRef = pl.OrderID
		}
		if orderRef == "" {
			orderRef = pl.ID
		}
		if wsID != uuid.Nil && s.repo != nil {
			switch notes["kind"] {
			case "credit_topup":
				credited, err := s.repo.CompleteCreditCheckoutOrder(ctx, wsID, orderRef, paymentID)
				if err != nil {
					return fmt.Errorf("failed completing credit top-up payment link: %w", err)
				}
				s.sendCreditsPurchasedToOwner(ctx, wsID, credited, orderRef, paymentID, false)
				return nil
			case "card_setup":
				label := "Razorpay Card"
				if event.Payload.Payment.Entity.Method != "" {
					label = "Razorpay " + strings.ToUpper(event.Payload.Payment.Entity.Method)
				}
				_ = s.repo.SaveCreditPaymentMethod(ctx, wsID, paymentID, pl.ID, label)
				return nil
			}
		}

	case "order.paid", "payment.captured":
		notes := event.Payload.Payment.Entity.Notes
		if len(notes) == 0 {
			notes = event.Payload.Order.Entity.Notes
		}
		orderID := event.Payload.Payment.Entity.OrderID
		if orderID == "" {
			orderID = event.Payload.Order.Entity.ID
		}
		paymentID := event.Payload.Payment.Entity.ID

		if notes["kind"] == "credit_topup" {
			if wsID, err := uuid.Parse(notes["workspace_id"]); err == nil && wsID != uuid.Nil && s.repo != nil {
				credited, err := s.repo.CompleteCreditCheckoutOrder(ctx, wsID, orderID, paymentID)
				if err != nil {
					return fmt.Errorf("failed completing credit checkout order: %w", err)
				}
				s.sendCreditsPurchasedToOwner(ctx, wsID, credited, orderID, paymentID, false)
				return nil
			}
		}
		if notes["kind"] == "card_setup" {
			if wsID, err := uuid.Parse(notes["workspace_id"]); err == nil && wsID != uuid.Nil && s.repo != nil {
				_ = s.repo.SaveCreditPaymentMethod(ctx, wsID, paymentID, orderID, "Saved Card")
				return nil
			}
		}

		if orderID == "" || paymentID == "" {
			return errors.New("missing order_id or payment_id in webhook")
		}

		// Server-side provider verification: provider payment must be captured
		var providerPayment *PaymentResponse
		if s.client != nil {
			var err error
			providerPayment, err = s.client.FetchPayment(ctx, paymentID)
			if err != nil {
				return fmt.Errorf("failed fetching payment from razorpay API: %w", err)
			}
			if providerPayment.Status != "captured" {
				return fmt.Errorf("signed event claims cannot replace provider capture: razorpay status is %s", providerPayment.Status)
			}
		}

		// Look up stored transaction to get the genuine tenant workspace ID and plan tier
		var tx *models.BillingTransaction
		if s.repo != nil {
			var err error
			tx, err = s.repo.LookupBillingTransactionByOrderID(ctx, orderID)
			if err != nil {
				return fmt.Errorf("transaction not found for order: %s: %w", orderID, err)
			}
			if tx == nil {
				return fmt.Errorf("transaction not found for order: %s", orderID)
			}
		}
		if tx == nil {
			return errors.New("cannot verify payment without database transaction")
		}

		wsID := tx.WorkspaceID

		// Enforce amount and currency consistency to prevent price/currency tampering fraud
		webhookAmount := event.Payload.Payment.Entity.Amount
		if webhookAmount == 0 {
			webhookAmount = event.Payload.Order.Entity.Amount
		}
		if providerPayment != nil && providerPayment.Amount > 0 {
			webhookAmount = providerPayment.Amount
		}

		webhookCurrency := event.Payload.Payment.Entity.Currency
		if providerPayment != nil && providerPayment.Currency != "" {
			webhookCurrency = providerPayment.Currency
		}

		if tx.Amount > 0 && webhookAmount > 0 && webhookAmount != tx.Amount {
			slog.Warn("Payment amount tampering attempt detected in webhook",
				"workspace_id", wsID, "order_id", orderID, "payment_id", paymentID,
				"expected_amount", tx.Amount, "paid_amount", webhookAmount)
			if s.repo != nil {
				_ = s.repo.UpdateBillingTransactionStatus(ctx, wsID, orderID, paymentID, "", "amount_mismatch_fraud")
			}
			return fmt.Errorf("webhook payment verification rejected: amount mismatch (expected %d, got %d)", tx.Amount, webhookAmount)
		}

		if tx.Currency != "" && webhookCurrency != "" && !strings.EqualFold(tx.Currency, webhookCurrency) {
			slog.Warn("Payment currency tampering attempt detected in webhook",
				"workspace_id", wsID, "order_id", orderID, "payment_id", paymentID,
				"expected_currency", tx.Currency, "paid_currency", webhookCurrency)
			if s.repo != nil {
				_ = s.repo.UpdateBillingTransactionStatus(ctx, wsID, orderID, paymentID, "", "currency_mismatch_fraud")
			}
			return fmt.Errorf("webhook payment verification rejected: currency mismatch (expected %s, got %s)", tx.Currency, webhookCurrency)
		}

		planTierStr := tx.PlanTier
		if planTierStr == "" {
			planTierStr = "TEAM"
		}

		if err := func() error {
			_, err := s.applyWorkspaceUpgrade(ctx, wsID, orderID, paymentID, "", planTierStr, "", "")
			return err
		}(); err != nil {
			slog.Error("Razorpay webhook upgrade failed", "workspace_id", wsID, "order_id", orderID, "error", err)
			return err
		}

	case "payment.authorized":
		orderID := event.Payload.Payment.Entity.OrderID
		if orderID == "" {
			orderID = event.Payload.Order.Entity.ID
		}
		paymentID := event.Payload.Payment.Entity.ID
		var wsID uuid.UUID
		if s.repo != nil && orderID != "" {
			if tx, err := s.repo.LookupBillingTransactionByOrderID(ctx, orderID); err == nil && tx != nil {
				wsID = tx.WorkspaceID
			}
		}
		if wsID != uuid.Nil && s.repo != nil {
			// Update status to authorized (pending capture), but 0 paid credits/seats unlocked
			_ = s.repo.UpdateBillingTransactionStatus(ctx, wsID, orderID, paymentID, "", "authorized")
			slog.Info("Razorpay payment authorized: pending capture", "workspace_id", wsID, "order_id", orderID, "payment_id", paymentID)
		}

	case "payment.failed":
		orderID := event.Payload.Payment.Entity.OrderID
		paymentID := event.Payload.Payment.Entity.ID
		var wsID uuid.UUID
		var failedTx *models.BillingTransaction
		if s.repo != nil && orderID != "" {
			if tx, err := s.repo.LookupBillingTransactionByOrderID(ctx, orderID); err == nil && tx != nil {
				wsID = tx.WorkspaceID
				failedTx = tx
			}
		}
		if wsID == uuid.Nil {
			if parsed, err := uuid.Parse(event.Payload.Payment.Entity.Notes["workspace_id"]); err == nil {
				wsID = parsed
			}
		}
		if wsID != uuid.Nil {
			if s.repo != nil {
				_ = s.repo.UpdateBillingTransactionStatus(ctx, wsID, orderID, paymentID, "", "failed")
				_, _, _ = s.repo.RecordWorkspacePaymentFailureDunning(ctx, wsID, 7)
			}
			if s.mailer != nil {
				var reader paymentFailureMetadataReader
				if s.repo != nil {
					reader = s.repo
				}
				notice := resolvePaymentFailedNotice(ctx, reader, wsID, failedTx, event, s.appBaseURL)
				if notice.RecipientEmail != "" {
					if mailErr := s.mailer.SendPaymentFailedEmail(
						ctx,
						notice.RecipientEmail,
						notice.RecipientName,
						notice.OrgName,
						notice.PlanTier,
						orderID,
						notice.FailureReason,
						notice.RetryURL,
					); mailErr != nil {
						slog.Error("billing.email.payment_failed_notification_failed", "recipient", notice.RecipientEmail, "error", mailErr)
					}
				}
			}
		}

	case "refund.processed", "refund.created":
		paymentID := event.Payload.Payment.Entity.ID
		if paymentID == "" {
			paymentID = event.Payload.Refund.Entity.PaymentID
		}
		orderID := event.Payload.Payment.Entity.OrderID
		var wsID uuid.UUID
		var matchedTx *models.BillingTransaction
		if s.repo != nil && orderID != "" {
			if tx, err := s.repo.LookupBillingTransactionByOrderID(ctx, orderID); err == nil && tx != nil {
				wsID = tx.WorkspaceID
				matchedTx = tx
			}
		}
		if wsID == uuid.Nil && s.repo != nil && paymentID != "" {
			if tx, err := s.repo.LookupBillingTransactionByPaymentID(ctx, paymentID); err == nil && tx != nil {
				wsID = tx.WorkspaceID
				orderID = tx.OrderID
				matchedTx = tx
			}
		}
		if wsID != uuid.Nil && s.repo != nil {
			refundAmount := event.Payload.Refund.Entity.Amount
			reason := "PARTIAL_REFUND"
			if refundAmount <= 0 || (matchedTx != nil && matchedTx.Amount > 0 && refundAmount >= matchedTx.Amount) || (matchedTx == nil && refundAmount >= 85000) {
				reason = "FULL_REFUND"
			}
			_ = s.repo.RevokePaymentCredits(ctx, wsID, orderID, paymentID, reason, 1000)
			if s.mailer != nil {
				notice := resolvePaymentFailedNotice(ctx, s.repo, wsID, matchedTx, event, s.appBaseURL)
				if notice.RecipientEmail != "" {
					amtFormatted := formatRefundAmount(refundAmount, matchedTx, event.Payload.Payment.Entity.Currency)
					if mailErr := s.mailer.SendRefundIssuedEmail(ctx, notice.RecipientEmail, templates.RefundIssuedDetails{
						SubscriberName:  notice.RecipientName,
						OrgName:         notice.OrgName,
						AmountFormatted: amtFormatted,
						PaymentID:       paymentID,
						OrderID:         orderID,
						Reason:          reason,
						BillingURL:      notice.RetryURL,
					}); mailErr != nil {
						slog.Error("billing.email.refund_issued_failed", "recipient", notice.RecipientEmail, "error", mailErr)
					}
				}
			}
			slog.Warn("Razorpay refund processed and credits revoked", "workspace_id", wsID, "payment_id", paymentID, "reason", reason)
		}

	case "payment.dispute.created":
		paymentID := event.Payload.Dispute.Entity.PaymentID
		if paymentID == "" {
			paymentID = event.Payload.Payment.Entity.ID
		}
		orderID := event.Payload.Payment.Entity.OrderID
		var wsID uuid.UUID
		if s.repo != nil && orderID != "" {
			if tx, err := s.repo.LookupBillingTransactionByOrderID(ctx, orderID); err == nil && tx != nil {
				wsID = tx.WorkspaceID
			}
		}
		if wsID == uuid.Nil && s.repo != nil && paymentID != "" {
			if tx, err := s.repo.LookupBillingTransactionByPaymentID(ctx, paymentID); err == nil && tx != nil {
				wsID = tx.WorkspaceID
				orderID = tx.OrderID
			}
		}
		if wsID != uuid.Nil {
			if s.repo != nil {
				_ = s.repo.RevokePaymentCredits(ctx, wsID, orderID, paymentID, "DISPUTE_CHARGEBACK", 1000)
			}
			// FinOps Kill-Switch: immediately freeze active token budget for runaway LLM reviews
			if s.budgetLimiter != nil {
				s.budgetLimiter.SetBudget(llm.WorkspaceTokenBudget{
					WorkspaceID:       wsID,
					MonthlyTokenLimit: 0,
					BurstLimitPerMin:  0,
					LastMonthWindow:   time.Now().UTC(),
					LastMinuteWindow:  time.Now().UTC(),
				})
			}
			slog.Warn("FinOps dispute kill-switch engaged: credits revoked and LLM budget frozen", "workspace_id", wsID, "payment_id", paymentID)
		}

	case "subscription.authenticated":
		subID := event.Payload.Subscription.Entity.ID
		notes := event.Payload.Subscription.Entity.Notes
		wsID, _ := uuid.Parse(notes["workspace_id"])
		slog.Info("Subscription authenticated (mandate active)", "subscription_id", subID, "workspace_id", wsID)

	case "subscription.activated":
		subID := event.Payload.Subscription.Entity.ID
		notes := event.Payload.Subscription.Entity.Notes
		wsID, _ := uuid.Parse(notes["workspace_id"])
		if wsID != uuid.Nil && s.repo != nil {
			seats := event.Payload.Subscription.Entity.Quantity
			if seats <= 0 {
				seats = 1
			}
			expiresAt := time.Now().UTC().AddDate(0, 1, 0)
			if ce := event.Payload.Subscription.Entity.CurrentEnd; ce > 0 {
				if parsedEnd := time.Unix(ce, 0).UTC(); parsedEnd.After(time.Now().UTC()) {
					expiresAt = parsedEnd
				}
			}
			features := []string{
				"automated_reviews", "custom_rules", "global_rule_sources", "plugins_unlimited",
				"unlimited_repos", "unlimited_users", "byok_encryption", "scandrix_credits",
				"conditional_approval", "risk_assessment", "custom_agents", "business_logic_validation",
				"heavy_mode", "ultra_review", "linked_repositories", "fixed_egress_ip",
				"cockpit", "dora_metrics", "code_hotspots", "priority_ai_router",
			}
			if dbPlan, pErr := s.repo.GetPlanConfiguration(ctx, "TEAM"); pErr == nil && dbPlan != nil && len(dbPlan.FeaturesEnabled) > 0 {
				features = dbPlan.FeaturesEnabled
			}
			if err := s.repo.UpgradeWorkspacePlanAtomic(ctx, wsID, "sub_order_"+subID, "sub_pay_"+subID, "", "TEAM", seats, expiresAt, features); err == nil {
				_ = s.repo.MarkWorkspaceTrialConverted(ctx, wsID)
				s.sendSubscriptionWelcomeToOwner(ctx, wsID, license.TierTeam)
			}
			slog.Info("Subscription activated", "subscription_id", subID, "workspace_id", wsID, "seats", seats)
		}

	case "subscription.charged":
		subID := event.Payload.Subscription.Entity.ID
		notes := event.Payload.Subscription.Entity.Notes
		wsID, _ := uuid.Parse(notes["workspace_id"])
		paymentID := event.Payload.Payment.Entity.ID
		if paymentID == "" {
			paymentID = "sub_charge_" + subID
		}
		if wsID != uuid.Nil && s.repo != nil {
			seats := event.Payload.Subscription.Entity.Quantity
			if seats <= 0 {
				seats = 1
			}
			// Reconciles cleanly into ACTIVE subscription even if charged arrives before activated
			expiresAt := time.Now().UTC().AddDate(0, 1, 0)
			if ce := event.Payload.Subscription.Entity.CurrentEnd; ce > 0 {
				if parsedEnd := time.Unix(ce, 0).UTC(); parsedEnd.After(time.Now().UTC()) {
					expiresAt = parsedEnd
				}
			}
			features := []string{
				"automated_reviews", "custom_rules", "global_rule_sources", "plugins_unlimited",
				"unlimited_repos", "unlimited_users", "byok_encryption", "scandrix_credits",
				"conditional_approval", "risk_assessment", "custom_agents", "business_logic_validation",
				"heavy_mode", "ultra_review", "linked_repositories", "fixed_egress_ip",
				"cockpit", "dora_metrics", "code_hotspots", "priority_ai_router",
			}
			if dbPlan, pErr := s.repo.GetPlanConfiguration(ctx, "TEAM"); pErr == nil && dbPlan != nil && len(dbPlan.FeaturesEnabled) > 0 {
				features = dbPlan.FeaturesEnabled
			}
			orderID := "sub_order_" + subID
			var chargedTx *models.BillingTransaction
			if amt := event.Payload.Payment.Entity.Amount; amt > 0 {
				curr := strings.ToUpper(strings.TrimSpace(event.Payload.Payment.Entity.Currency))
				if curr == "" {
					curr = "INR"
				}
				chargedTx = &models.BillingTransaction{
					OrderID:   orderID,
					PaymentID: paymentID,
					Amount:    amt,
					Currency:  curr,
					PlanTier:  "TEAM",
					Quantity:  seats,
				}
			}
			if chargedTx == nil {
				if existingTx, txErr := s.repo.LookupBillingTransactionByOrderID(ctx, orderID); txErr == nil && existingTx != nil {
					chargedTx = existingTx
				} else if existingTx, txErr := s.repo.LookupBillingTransactionByPaymentID(ctx, paymentID); txErr == nil && existingTx != nil {
					chargedTx = existingTx
				}
			}
			if upgErr := s.repo.UpgradeWorkspacePlanAtomic(ctx, wsID, orderID, paymentID, "", "TEAM", seats, expiresAt, features); upgErr == nil {
				_, _, _ = s.sendPaymentInvoiceToOwner(ctx, wsID, license.TierTeam, orderID, paymentID, chargedTx, seats, expiresAt, "", "")
			}
			slog.Info("Subscription charged and extended", "subscription_id", subID, "workspace_id", wsID, "payment_id", paymentID)
		}

	case "subscription.pending":
		// Card/UPI retry or RBI pre-debit window: enable grace period (+3 days) without revoking active PR reviews
		subID := event.Payload.Subscription.Entity.ID
		notes := event.Payload.Subscription.Entity.Notes
		wsID, _ := uuid.Parse(notes["workspace_id"])
		if wsID != uuid.Nil && s.repo != nil {
			graceExpiry := time.Now().UTC().Add(3 * 24 * time.Hour)
			_ = s.repo.Client().ExecWithTenant(ctx, wsID, func(pgTx pgx.Tx) error {
				_, err := pgTx.Exec(ctx, `UPDATE organization_licenses SET expires_at = GREATEST(expires_at, $2), dunning_state = 'past_due', dunning_grace_end = $2, updated_at = NOW() WHERE workspace_id = $1`, wsID, graceExpiry)
				return err
			})
			s.repo.InvalidateWorkspaceCache(ctx, wsID, "license", "plan_details", "capabilities", "checklist")
			slog.Warn("Subscription pending: grace period enabled", "subscription_id", subID, "workspace_id", wsID, "grace_until", graceExpiry)
		}

	case "subscription.halted":
		// Retries exhausted: clean downgrade to COMMUNITY tier without deleting historical review data
		subID := event.Payload.Subscription.Entity.ID
		notes := event.Payload.Subscription.Entity.Notes
		wsID, _ := uuid.Parse(notes["workspace_id"])
		if wsID != uuid.Nil && s.repo != nil {
			notice := resolvePaymentFailedNotice(ctx, s.repo, wsID, nil, event, s.appBaseURL)
			_ = s.repo.Client().ExecWithTenant(ctx, wsID, func(pgTx pgx.Tx) error {
				_, err := pgTx.Exec(ctx, `UPDATE organization_licenses SET plan_tier = 'COMMUNITY', total_seats = 0, dunning_state = 'grace_expired', updated_at = NOW() WHERE workspace_id = $1`, wsID)
				if err != nil {
					return err
				}
				_, err = pgTx.Exec(ctx, `UPDATE organization_billing_seats SET tier = 'COMMUNITY', max_seats = 0, updated_at = NOW() WHERE workspace_id = $1`, wsID)
				return err
			})
			s.repo.InvalidateWorkspaceCache(ctx, wsID, "license", "plan_details", "capabilities", "checklist")
			if s.mailer != nil && notice.RecipientEmail != "" {
				if mailErr := s.mailer.SendSubscriptionCancelledEmail(ctx, notice.RecipientEmail, templates.SubscriptionCancelledDetails{
					SubscriberName: notice.RecipientName,
					OrgName:        notice.OrgName,
					PlanTier:       notice.PlanTier,
					EffectiveDate:  time.Now().UTC(),
					Reason:         "Subscription retries exhausted (halted)",
					BillingURL:     notice.RetryURL,
				}); mailErr != nil {
					slog.Error("billing.email.subscription_halted_failed", "recipient", notice.RecipientEmail, "error", mailErr)
				}
			}
			slog.Warn("Subscription halted: workspace downgraded cleanly to COMMUNITY", "subscription_id", subID, "workspace_id", wsID)
		}

	case "subscription.cancelled":
		subID := event.Payload.Subscription.Entity.ID
		notes := event.Payload.Subscription.Entity.Notes
		wsID, _ := uuid.Parse(notes["workspace_id"])
		if wsID != uuid.Nil && s.repo != nil {
			notice := resolvePaymentFailedNotice(ctx, s.repo, wsID, nil, event, s.appBaseURL)
			var periodEnd *time.Time
			if ce := event.Payload.Subscription.Entity.CurrentEnd; ce > 0 {
				t := time.Unix(ce, 0).UTC()
				periodEnd = &t
			}
			effectiveAt, _ := s.repo.MarkWorkspaceSubscriptionCancelled(ctx, wsID, periodEnd)
			if s.mailer != nil && notice.RecipientEmail != "" {
				if mailErr := s.mailer.SendSubscriptionCancelledEmail(ctx, notice.RecipientEmail, templates.SubscriptionCancelledDetails{
					SubscriberName: notice.RecipientName,
					OrgName:        notice.OrgName,
					PlanTier:       notice.PlanTier,
					EffectiveDate:  effectiveAt,
					Reason:         "Subscription cancelled (access continues through paid period end)",
					BillingURL:     notice.RetryURL,
				}); mailErr != nil {
					slog.Error("billing.email.subscription_cancelled_failed", "recipient", notice.RecipientEmail, "error", mailErr)
				}
			}
			slog.Info("Subscription cancelled", "subscription_id", subID, "workspace_id", wsID, "effective_at", effectiveAt)
		}

	case "subscription.updated":
		// Mid-cycle seat quantity change
		subID := event.Payload.Subscription.Entity.ID
		notes := event.Payload.Subscription.Entity.Notes
		wsID, _ := uuid.Parse(notes["workspace_id"])
		newSeats := event.Payload.Subscription.Entity.Quantity
		if wsID != uuid.Nil && s.repo != nil && newSeats > 0 {
			if err := s.repo.UpdateSeatCapacity(ctx, wsID, newSeats); err != nil {
				slog.Warn("Subscription seat update gated or failed", "workspace_id", wsID, "error", err)
				return err
			}
			slog.Info("Subscription seat capacity updated", "subscription_id", subID, "workspace_id", wsID, "new_seats", newSeats)
		}
	}

	return nil
}

// ProcessWebhook validates the webhook signature and processes payment state changes synchronously.
func (s *BillingService) ProcessWebhook(ctx context.Context, payload []byte, signature string) error {
	if !s.VerifyWebhookSignature(payload, signature) {
		return errors.New("unauthorized webhook: invalid razorpay signature or secret unconfigured")
	}
	return s.ProcessVerifiedWebhook(ctx, payload)
}

// CreditCheckoutResult contains the hosted payment link URL and fee breakdown.
type CreditCheckoutResult struct {
	URL           string  `json:"url"`
	CreditUsd     float64 `json:"creditUsd"`
	ChargeUsd     float64 `json:"chargeUsd"`
	MarkupPct     float64 `json:"markupPct"`
	OrderID       string  `json:"orderId,omitempty"`
	PaymentLinkID string  `json:"paymentLinkId,omitempty"`
	Currency      string  `json:"currency"`
}

// CreateCreditCheckout creates a hosted Razorpay payment link to purchase prepaid AI wallet credits.
func (s *BillingService) CreateCreditCheckout(
	ctx context.Context,
	wsID uuid.UUID,
	creditUsd float64,
	customerEmail string,
) (*CreditCheckoutResult, error) {
	if creditUsd < 5 || creditUsd > 500 {
		return nil, errors.New("creditUsd must be between 5 and 500")
	}
	if s.keyID == "" || s.keySecret == "" || s.client == nil {
		return nil, errors.New("razorpay credentials not configured (RAZORPAY_KEY_ID and RAZORPAY_KEY_SECRET required)")
	}
	chargeUsd := math.Round(creditUsd*100) / 100
	amountMinor := int64(math.Round(chargeUsd * 100))
	orderRef := fmt.Sprintf("cred_%s_%d", wsID.String()[:8], time.Now().UnixNano())
	base := strings.TrimRight(strings.TrimSpace(s.appBaseURL), "/")
	callbackURL := ""
	if base != "" {
		callbackURL = base + "/byok?credits=success#scandrix"
	}
	var cust *PaymentLinkCustomer
	if strings.TrimSpace(customerEmail) != "" {
		cust = &PaymentLinkCustomer{Email: strings.TrimSpace(customerEmail)}
	}
	pl, err := s.client.CreatePaymentLink(ctx, PaymentLinkRequest{
		Amount:         amountMinor,
		Currency:       "USD",
		Description:    fmt.Sprintf("ScanDrix AI Prepaid Credits ($%.2f)", creditUsd),
		ReferenceID:    orderRef,
		CallbackURL:    callbackURL,
		CallbackMethod: "get",
		Customer:       cust,
		Notes: map[string]string{
			"workspace_id": wsID.String(),
			"kind":         "credit_topup",
			"credit_usd":   fmt.Sprintf("%.2f", creditUsd),
		},
	})
	if err != nil {
		return nil, err
	}
	linkOrderID := pl.OrderID
	if linkOrderID == "" {
		linkOrderID = orderRef
	}
	if s.repo != nil {
		_ = s.repo.CreateCreditCheckoutOrder(ctx, wsID, linkOrderID, creditUsd, chargeUsd, 0, "USD", pl.ID, pl.ShortURL)
	}
	return &CreditCheckoutResult{
		URL:           pl.ShortURL,
		CreditUsd:     creditUsd,
		ChargeUsd:     chargeUsd,
		MarkupPct:     0,
		OrderID:       linkOrderID,
		PaymentLinkID: pl.ID,
		Currency:      "USD",
	}, nil
}

// CreateCreditPaymentMethodCheckout initializes a $1 card verification link via Razorpay.
func (s *BillingService) CreateCreditPaymentMethodCheckout(ctx context.Context, wsID uuid.UUID, customerEmail string) (string, error) {
	if s.keyID == "" || s.keySecret == "" || s.client == nil {
		return "", errors.New("razorpay credentials not configured (RAZORPAY_KEY_ID and RAZORPAY_KEY_SECRET required)")
	}
	refID := fmt.Sprintf("card_%s_%d", wsID.String()[:8], time.Now().UnixNano())
	base := strings.TrimRight(strings.TrimSpace(s.appBaseURL), "/")
	callbackURL := ""
	if base != "" {
		callbackURL = base + "/byok?credits=card_saved#scandrix"
	}
	var cust *PaymentLinkCustomer
	if strings.TrimSpace(customerEmail) != "" {
		cust = &PaymentLinkCustomer{Email: strings.TrimSpace(customerEmail)}
	}
	pl, err := s.client.CreatePaymentLink(ctx, PaymentLinkRequest{
		Amount:         100, // $1.00 authorization verification
		Currency:       "USD",
		Description:    "ScanDrix Auto Top-Up Card Verification",
		ReferenceID:    refID,
		CallbackURL:    callbackURL,
		CallbackMethod: "get",
		Customer:       cust,
		Notes: map[string]string{
			"workspace_id": wsID.String(),
			"kind":         "card_setup",
		},
	})
	if err != nil {
		return "", err
	}
	return pl.ShortURL, nil
}

// VerifyCreditPayment verifies a completed Razorpay credit checkout and credits org_credit_ledger once.
func (s *BillingService) VerifyCreditPayment(ctx context.Context, wsID uuid.UUID, orderID, paymentID, signature string) (float64, error) {
	if s.keySecret == "" {
		return 0, errors.New("unauthorized: razorpay key secret is not configured")
	}
	if !VerifyPaymentSignature(orderID, paymentID, signature, s.keySecret) {
		return 0, errors.New("cryptographic signature mismatch: payment verification failed")
	}
	if s.client != nil {
		p, err := s.client.FetchPayment(ctx, paymentID)
		if err != nil {
			return 0, fmt.Errorf("failed fetching payment from razorpay API: %w", err)
		}
		if p.Status != "captured" {
			return 0, fmt.Errorf("payment is not captured (status=%s)", p.Status)
		}
	}
	if s.repo == nil {
		return 0, errors.New("database unavailable")
	}
	credited, err := s.repo.CompleteCreditCheckoutOrder(ctx, wsID, orderID, paymentID)
	if err != nil {
		return 0, err
	}
	s.sendCreditsPurchasedToOwner(ctx, wsID, credited, orderID, paymentID, false)
	return credited, nil
}

type paymentFailureMetadataReader interface {
	GetWorkspaceByID(ctx context.Context, id uuid.UUID) (*models.Workspace, error)
	GetActiveLicense(ctx context.Context, wsID uuid.UUID) (*models.OrganizationLicense, error)
	GetWorkspaceOwner(ctx context.Context, wsID uuid.UUID) (email, displayName string, err error)
}

type paymentFailedNotice struct {
	RecipientEmail string
	RecipientName  string
	OrgName        string
	PlanTier       string
	FailureReason  string
	RetryURL       string
}

func resolvePaymentFailedNotice(
	ctx context.Context,
	reader paymentFailureMetadataReader,
	wsID uuid.UUID,
	failedTx *models.BillingTransaction,
	event WebhookEvent,
	appBaseURL string,
) paymentFailedNotice {
	baseURL := strings.TrimRight(strings.TrimSpace(appBaseURL), "/")
	if baseURL == "" {
		baseURL = "https://app.scandrix.dev"
	}

	notice := paymentFailedNotice{
		RecipientName: "Subscriber",
		OrgName:       "Your ScanDrix Workspace",
		PlanTier:      "Active Subscription",
		FailureReason: "Transaction could not be completed by your payment method",
		RetryURL:      baseURL + "/billing",
	}

	if failedTx != nil && strings.TrimSpace(failedTx.PlanTier) != "" {
		notice.PlanTier = strings.TrimSpace(failedTx.PlanTier)
	} else if notePlan := strings.TrimSpace(event.Payload.Payment.Entity.Notes["plan_tier"]); notePlan != "" {
		notice.PlanTier = notePlan
	}

	if desc := strings.TrimSpace(event.Payload.Payment.Entity.ErrorDescription); desc != "" {
		notice.FailureReason = desc
	} else if reason := strings.TrimSpace(event.Payload.Payment.Entity.ErrorReason); reason != "" {
		notice.FailureReason = reason
	}

	if reader == nil {
		return notice
	}

	if email, name, err := reader.GetWorkspaceOwner(ctx, wsID); err == nil {
		notice.RecipientEmail = strings.TrimSpace(email)
		if strings.TrimSpace(name) != "" {
			notice.RecipientName = strings.TrimSpace(name)
		}
	}

	if ws, err := reader.GetWorkspaceByID(ctx, wsID); err == nil && ws != nil && strings.TrimSpace(ws.Name) != "" {
		notice.OrgName = strings.TrimSpace(ws.Name)
	}

	if lic, err := reader.GetActiveLicense(ctx, wsID); err == nil && lic != nil {
		if notice.OrgName == "Your ScanDrix Workspace" && strings.TrimSpace(lic.OrganizationName) != "" {
			notice.OrgName = strings.TrimSpace(lic.OrganizationName)
		}
		if notice.PlanTier == "Active Subscription" && strings.TrimSpace(lic.PlanTier) != "" {
			notice.PlanTier = strings.TrimSpace(lic.PlanTier)
		}
	}

	return notice
}

func formatRefundAmount(refundSmallestUnit int64, tx *models.BillingTransaction, payloadCurrency string) string {
	curr := strings.ToUpper(strings.TrimSpace(payloadCurrency))
	if curr == "" && tx != nil {
		curr = strings.ToUpper(strings.TrimSpace(tx.Currency))
	}
	if curr == "" {
		curr = "INR"
	}
	amt := refundSmallestUnit
	if amt <= 0 && tx != nil {
		amt = tx.Amount
	}
	if amt <= 0 {
		return "Full payment refund"
	}
	if curr == "USD" {
		return fmt.Sprintf("$%.2f USD", float64(amt)/100.0)
	}
	return fmt.Sprintf("₹%.2f %s", float64(amt)/100.0, curr)
}
