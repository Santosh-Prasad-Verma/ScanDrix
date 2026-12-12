package razorpay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/url"
	"os"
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

type couponLifecycleStore interface {
	FinalizeCouponOrderID(ctx context.Context, wsID uuid.UUID, couponCode, tempOrderID, realOrderID string) error
	ReleaseCouponRedemption(ctx context.Context, wsID uuid.UUID, couponCode, orderID string) error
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
	orderIdemMu   sync.Mutex
	orderKeyLocks map[string]*sync.Mutex
}

func (s *BillingService) lockOrderIdempotencyKey(wsID uuid.UUID, idempotencyKey string) func() {
	if s == nil || strings.TrimSpace(idempotencyKey) == "" {
		return func() {}
	}
	mapKey := wsID.String() + ":" + strings.TrimSpace(idempotencyKey)
	s.orderIdemMu.Lock()
	if s.orderKeyLocks == nil {
		s.orderKeyLocks = make(map[string]*sync.Mutex)
	}
	mu, ok := s.orderKeyLocks[mapKey]
	if !ok {
		mu = &sync.Mutex{}
		s.orderKeyLocks[mapKey] = mu
	}
	s.orderIdemMu.Unlock()
	mu.Lock()
	return func() {
		mu.Unlock()
	}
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
	svc := &BillingService{
		client:        NewRazorpayClient(keyID, keySecret),
		repo:          repo,
		budgetLimiter: limiter,
		mailer:        mailSender,
		appBaseURL:    appBaseURL,
		keyID:         strings.TrimSpace(keyID),
		keySecret:     strings.TrimSpace(keySecret),
		webhookSecret: strings.TrimSpace(webhookSecret),
	}
	if ready, reason := svc.CheckoutReadiness(); !ready {
		slog.Warn("Razorpay online checkout is not ready; checkout requests will return CHECKOUT_UNAVAILABLE", "reason", reason)
	} else {
		slog.Info("Razorpay online checkout initialized")
	}
	return svc
}

// CheckoutReadiness inspects configured Razorpay credentials without exposing secrets.
func (s *BillingService) CheckoutReadiness() (bool, string) {
	if s == nil {
		return false, "billing service is nil"
	}
	if strings.TrimSpace(s.keyID) == "" {
		return false, "RAZORPAY_KEY_ID is missing"
	}
	if strings.TrimSpace(s.keySecret) == "" {
		return false, "RAZORPAY_KEY_SECRET is missing"
	}
	if err := s.rejectTestCredentialsInProduction(); err != nil {
		return false, "RAZORPAY_KEY_ID uses rzp_test_* in production without SCANDRIX_ALLOW_TEST_BILLING=true"
	}
	return true, "ready"
}

// ErrNoActivePaidSubscription indicates a workspace is already on the free/community tier.
var ErrNoActivePaidSubscription = errors.New("workspace does not have an active paid subscription")

// CancelSubscriptionResult reports cancellation state and effective end timestamp.
type CancelSubscriptionResult struct {
	Success          bool      `json:"success"`
	Status           string    `json:"status"`
	PlanTier         string    `json:"planTier"`
	EffectiveAt      time.Time `json:"effectiveAt"`
	CancelAtCycleEnd bool      `json:"cancelAtCycleEnd"`
}

// CancelWorkspaceSubscription cancels a workspace's paid subscription cleanly at period end
// (or immediately if cancelAtCycleEnd is false), updating Razorpay, DB entitlements, outbox, and email.
func (s *BillingService) CancelWorkspaceSubscription(
	ctx context.Context,
	wsID uuid.UUID,
	actorEmail string,
	reason string,
	cancelAtCycleEnd bool,
) (CancelSubscriptionResult, error) {
	if s == nil || s.repo == nil || wsID == uuid.Nil {
		return CancelSubscriptionResult{}, errors.New("billing service repository unavailable")
	}
	currentPlan, err := s.repo.GetWorkspacePlanDetails(ctx, wsID)
	if err != nil {
		return CancelSubscriptionResult{}, fmt.Errorf("failed fetching workspace plan details: %w", err)
	}
	tierUpper := "COMMUNITY"
	if currentPlan != nil && strings.TrimSpace(currentPlan.PlanTier) != "" {
		tierUpper = strings.ToUpper(strings.TrimSpace(currentPlan.PlanTier))
	}
	if tierUpper == "COMMUNITY" || tierUpper == "FREE" {
		return CancelSubscriptionResult{}, ErrNoActivePaidSubscription
	}

	// Resolve associated Razorpay subscription record from durable billing_subscriptions first,
	// falling back to legacy sub_order_<id> billing_transactions rows.
	var razorpaySubID string
	if subRec, subErr := s.repo.GetActiveBillingSubscription(ctx, wsID); subErr == nil && subRec != nil {
		razorpaySubID = strings.TrimSpace(subRec.SubscriptionID)
	}
	if razorpaySubID == "" && s.repo.Client() != nil && s.repo.Client().Pool != nil {
		_ = s.repo.Client().ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
			var orderID string
			if qErr := tx.QueryRow(ctx, `
				SELECT order_id
				FROM billing_transactions
				WHERE workspace_id = $1
				  AND order_id LIKE 'sub\_order\_%' ESCAPE '\'
				  AND LOWER(status) IN ('paid', 'captured', 'active')
				ORDER BY created_at DESC
				LIMIT 1
			`, wsID).Scan(&orderID); qErr == nil && strings.HasPrefix(orderID, "sub_order_") {
				razorpaySubID = strings.TrimPrefix(orderID, "sub_order_")
			}
			return nil
		})
	}
	if razorpaySubID != "" && s.client != nil && s.keyID != "" && s.keySecret != "" {
		if cErr := s.client.CancelSubscription(ctx, razorpaySubID, cancelAtCycleEnd); cErr != nil {
			slog.Warn("Razorpay subscription cancellation returned warning; proceeding with DB cancellation scheduling",
				"workspace_id", wsID, "subscription_id", razorpaySubID, "error", cErr)
		}
	}

	var forcedEnd *time.Time
	if !cancelAtCycleEnd {
		now := time.Now().UTC()
		forcedEnd = &now
	}
	effectiveAt, mErr := s.repo.MarkWorkspaceSubscriptionCancelled(ctx, wsID, forcedEnd)
	if mErr != nil {
		return CancelSubscriptionResult{}, fmt.Errorf("failed marking workspace subscription cancelled: %w", mErr)
	}

	notice := resolvePaymentFailedNotice(ctx, s.repo, wsID, nil, WebhookEvent{}, s.appBaseURL)
	recipientEmail := strings.TrimSpace(notice.RecipientEmail)
	if recipientEmail == "" {
		recipientEmail = strings.TrimSpace(actorEmail)
	}
	if s.mailer != nil && recipientEmail != "" {
		cleanReason := strings.TrimSpace(reason)
		if cleanReason == "" {
			cleanReason = "Self-serve cancellation requested from billing settings"
		}
		if mailErr := s.mailer.SendSubscriptionCancelledEmail(ctx, recipientEmail, templates.SubscriptionCancelledDetails{
			SubscriberName: notice.RecipientName,
			OrgName:        notice.OrgName,
			PlanTier:       tierUpper,
			EffectiveDate:  effectiveAt,
			Reason:         cleanReason,
			BillingURL:     strings.TrimRight(strings.TrimSpace(s.appBaseURL), "/") + "/settings/subscription",
		}); mailErr != nil {
			slog.Error("billing.email.self_serve_cancel_failed", "workspace_id", wsID, "error", mailErr)
		}
	}

	payloadBytes, _ := json.Marshal(map[string]any{
		"workspace_id":        wsID.String(),
		"plan_tier":           tierUpper,
		"effective_at":        effectiveAt,
		"cancel_at_cycle_end": cancelAtCycleEnd,
		"reason":              strings.TrimSpace(reason),
		"actor_email":         strings.TrimSpace(actorEmail),
	})
	_ = s.repo.InsertOutboxEvent(ctx, &models.OutboxRecord{
		ID:          uuid.New(),
		WorkspaceID: wsID,
		EventType:   "billing.subscription_cancelled",
		Payload:     payloadBytes,
		Status:      models.OutboxPending,
	})

	return CancelSubscriptionResult{
		Success:          true,
		Status:           "cancelled",
		PlanTier:         tierUpper,
		EffectiveAt:      effectiveAt,
		CancelAtCycleEnd: cancelAtCycleEnd,
	}, nil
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

// HasRepository reports whether a database repository is attached to the billing service.
func (s *BillingService) HasRepository() bool {
	return s != nil && s.repo != nil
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
	return s.CreateSubscriptionOrderWithIdempotency(ctx, wsID, plan, currency, billingInterval, qty, couponCode, "")
}

// rejectTestCredentialsInProduction fails closed when Razorpay test-mode keys
// (`rzp_test_*`) are configured in a production runtime without an explicit test opt-in.
func isProductionBillingEnv() bool {
	for _, key := range []string{"ENVIRONMENT", "APP_ENV", "SCANDRIX_ENV", "GO_ENV"} {
		if strings.EqualFold(strings.TrimSpace(os.Getenv(key)), "production") {
			return true
		}
	}
	return false
}

func (s *BillingService) rejectTestCredentialsInProduction() error {
	if s == nil || !isProductionBillingEnv() {
		return nil
	}
	if strings.EqualFold(strings.TrimSpace(os.Getenv("SCANDRIX_ALLOW_TEST_BILLING")), "true") {
		return nil
	}
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(s.keyID)), "rzp_test_") {
		return errors.New("razorpay test credentials (rzp_test_*) cannot be used in production")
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
				ID           string            `json:"id"`
				PlanID       string            `json:"plan_id"`
				Status       string            `json:"status"`
				Quantity     int               `json:"quantity"`
				CurrentStart int64             `json:"current_start"`
				CurrentEnd   int64             `json:"current_end"`
				Notes        map[string]string `json:"notes"`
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
	if err := s.rejectTestCredentialsInProduction(); err != nil {
		slog.Warn("Rejecting webhook verification: test billing key configured in production", "error", err)
		return false
	}
	if s.webhookSecret == "" {
		return false
	}
	return VerifyWebhookSignature(payload, signature, s.webhookSecret)
}

// PrepareVerifiedWebhook verifies tenant identity from the stored transaction, scrubs sensitive customer PII,
// and returns the resolved workspace ID along with the sanitized payload.
func (s *BillingService) PrepareVerifiedWebhook(ctx context.Context, payload []byte) (uuid.UUID, []byte, error) {
	if err := s.rejectTestCredentialsInProduction(); err != nil {
		return uuid.Nil, nil, err
	}
	var event WebhookEvent
	if err := json.Unmarshal(payload, &event); err != nil {
		return uuid.Nil, nil, fmt.Errorf("failed parsing webhook event payload: %w", err)
	}

	pl := event.Payload.PaymentLink.Entity
	subID := strings.TrimSpace(event.Payload.Subscription.Entity.ID)
	orderID := strings.TrimSpace(event.Payload.Payment.Entity.OrderID)
	if orderID == "" {
		orderID = strings.TrimSpace(event.Payload.Order.Entity.ID)
	}
	creditRef := orderID
	if creditRef == "" {
		creditRef = strings.TrimSpace(pl.ReferenceID)
	}
	if creditRef == "" {
		creditRef = strings.TrimSpace(pl.OrderID)
	}
	if orderID == "" && creditRef == "" && strings.TrimSpace(pl.ID) == "" && subID == "" {
		return uuid.Nil, nil, errors.New("webhook payload missing order_id and subscription_id")
	}

	if s.repo == nil {
		return uuid.Nil, nil, errors.New("repository unavailable for webhook resolution")
	}

	var resolvedWS uuid.UUID
	if orderID != "" {
		if tx, err := s.repo.LookupBillingTransactionByOrderID(ctx, orderID); err == nil && tx != nil {
			resolvedWS = tx.WorkspaceID
		}
	}
	if resolvedWS == uuid.Nil && (creditRef != "" || strings.TrimSpace(pl.ID) != "") {
		if cWS, _, _, err := s.repo.LookupCreditCheckoutWorkspaceByOrderOrLink(ctx, creditRef, pl.ID); err == nil && cWS != uuid.Nil {
			resolvedWS = cWS
		}
	}
	if resolvedWS == uuid.Nil && subID != "" {
		if subRec, err := s.repo.LookupWorkspaceBySubscriptionID(ctx, subID); err == nil && subRec != nil && subRec.WorkspaceID != uuid.Nil {
			resolvedWS = subRec.WorkspaceID
		}
	}
	if resolvedWS == uuid.Nil {
		return uuid.Nil, nil, fmt.Errorf("unrecognized order_id '%s' / subscription_id '%s': transaction not found in database", orderID, subID)
	}

	// Sanitize payload: strip PII (email, customer info) and untrusted client notes,
	// then re-attach only the DB-verified workspace_id on subscription entities so
	// downstream webhook processing receives trusted tenant context without client spoofing.
	var rawMap map[string]any
	if err := json.Unmarshal(payload, &rawMap); err != nil {
		return resolvedWS, payload, nil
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
		if paymentLink, ok := p["payment_link"].(map[string]any); ok {
			if entity, ok := paymentLink["entity"].(map[string]any); ok {
				delete(entity, "notes")
				delete(entity, "customer")
			}
		}
		if subscription, ok := p["subscription"].(map[string]any); ok {
			if entity, ok := subscription["entity"].(map[string]any); ok {
				delete(entity, "notes")
				if subID != "" && resolvedWS != uuid.Nil {
					entity["notes"] = map[string]any{
						"workspace_id": resolvedWS.String(),
					}
				}
			}
		}
	}

	filteredBytes, err := json.Marshal(rawMap)
	if err != nil {
		filteredBytes = payload
	}

	return resolvedWS, filteredBytes, nil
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
		if s.repo == nil {
			return errors.New("cannot fulfill payment_link.paid without repository")
		}
		wsID, creditUsd, chargeUsd, lookupErr := s.repo.LookupCreditCheckoutWorkspaceByOrderOrLink(ctx, orderRef, pl.ID)
		if lookupErr != nil || wsID == uuid.Nil {
			return fmt.Errorf("unrecognized payment link order '%s': not found in database", orderRef)
		}
		if creditUsd > 0 {
			credited, claimed, err := s.repo.CompleteCreditCheckoutOrderWithClaim(ctx, wsID, orderRef, paymentID)
			if err != nil {
				return fmt.Errorf("failed completing credit top-up payment link: %w", err)
			}
			if claimed {
				s.sendCreditsPurchasedToOwner(ctx, wsID, credited, orderRef, paymentID, false)
			}
			return nil
		}
		if chargeUsd == 1.0 {
			if err := s.claimCardSetupInstrument(ctx, wsID, paymentID, pl.ID); err != nil {
				return err
			}
			label := "Razorpay Card"
			if event.Payload.Payment.Entity.Method != "" {
				label = "Razorpay " + strings.ToUpper(event.Payload.Payment.Entity.Method)
			}
			return s.repo.SaveCreditPaymentMethod(ctx, wsID, paymentID, pl.ID, label)
		}
		return fmt.Errorf("payment link '%s' has unsupported zero credit amount", orderRef)

	case "order.paid", "payment.captured":
		orderID := event.Payload.Payment.Entity.OrderID
		if orderID == "" {
			orderID = event.Payload.Order.Entity.ID
		}
		paymentID := event.Payload.Payment.Entity.ID

		if s.repo != nil && orderID != "" {
			if creditWS, creditUsd, chargeUsd, cErr := s.repo.LookupCreditCheckoutWorkspaceByOrderOrLink(ctx, orderID, ""); cErr == nil && creditWS != uuid.Nil {
				if paymentID != "" && s.client != nil {
					p, err := s.client.FetchPayment(ctx, paymentID)
					if err != nil {
						return fmt.Errorf("failed fetching payment from razorpay API: %w", err)
					}
					if p.Status != "captured" {
						return fmt.Errorf("signed event claims cannot replace provider capture: razorpay status is %s", p.Status)
					}
				}
				if creditUsd > 0 {
					credited, claimed, err := s.repo.CompleteCreditCheckoutOrderWithClaim(ctx, creditWS, orderID, paymentID)
					if err != nil {
						return fmt.Errorf("failed completing credit checkout order: %w", err)
					}
					if claimed {
						s.sendCreditsPurchasedToOwner(ctx, creditWS, credited, orderID, paymentID, false)
					}
					return nil
				}
				if chargeUsd == 1.0 {
					if err := s.claimCardSetupInstrument(ctx, creditWS, paymentID, orderID); err != nil {
						return err
					}
					return s.repo.SaveCreditPaymentMethod(ctx, creditWS, paymentID, orderID, "Saved Card")
				}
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
		wsID, subID, subRec, resErr := s.resolveSubscriptionWebhookContext(ctx, event)
		if resErr != nil {
			return resErr
		}
		if s.repo != nil && subID != "" {
			if err := s.upsertSubscriptionWebhookState(ctx, wsID, event, subRec, "authenticated", nil); err != nil {
				return err
			}
		}
		slog.Info("Subscription authenticated (mandate active)", "subscription_id", subID, "workspace_id", wsID)

	case "subscription.activated":
		wsID, subID, subRec, resErr := s.resolveSubscriptionWebhookContext(ctx, event)
		if resErr != nil {
			return resErr
		}
		if wsID != uuid.Nil && s.repo != nil {
			planTier, billingInterval, seats, maxSeats, expiresAt, features := s.resolveSubscriptionUpgradeParams(ctx, event, subRec)
			if err := s.upsertSubscriptionWebhookState(ctx, wsID, event, subRec, "active", nil); err != nil {
				return err
			}
			upgraded, err := s.repo.UpgradeWorkspacePlanAtomicWithClaim(ctx, wsID, "sub_order_"+subID, "sub_pay_"+subID, "", string(planTier), maxSeats, expiresAt, features)
			if err != nil {
				return fmt.Errorf("failed activating subscription '%s' for workspace %s: %w", subID, wsID, err)
			}
			_ = s.repo.SetLicenseSubscriptionID(ctx, wsID, subID)
			if upgraded && planTier != license.TierCommunity {
				_ = s.repo.MarkWorkspaceTrialConverted(ctx, wsID)
				s.sendSubscriptionWelcomeToOwner(ctx, wsID, planTier)
			}
			slog.Info("Subscription activated", "subscription_id", subID, "workspace_id", wsID, "plan_tier", planTier, "billing_interval", billingInterval, "seats", seats, "total_seats", maxSeats)
		}

	case "subscription.charged":
		wsID, subID, subRec, resErr := s.resolveSubscriptionWebhookContext(ctx, event)
		if resErr != nil {
			return resErr
		}
		rawPayID := strings.TrimSpace(event.Payload.Payment.Entity.ID)
		paymentID := rawPayID
		if paymentID == "" {
			paymentID = "sub_charge_" + subID
		}
		if wsID != uuid.Nil && s.repo != nil {
			// Deduplicate repeat delivery of the exact same Razorpay subscription payment.
			if rawPayID != "" {
				if existingPayTx, pErr := s.repo.LookupBillingTransactionByPaymentID(ctx, paymentID); pErr == nil && existingPayTx != nil && strings.EqualFold(existingPayTx.Status, "captured") {
					slog.Info("Subscription charge already captured idempotently", "subscription_id", subID, "payment_id", paymentID)
					return nil
				}
			}

			planTier, billingInterval, seats, maxSeats, expiresAt, features := s.resolveSubscriptionUpgradeParams(ctx, event, subRec)
			if err := s.upsertSubscriptionWebhookState(ctx, wsID, event, subRec, "active", nil); err != nil {
				return err
			}

			orderID := "sub_order_" + subID
			if rawPayID != "" {
				// Use payment-scoped order key if the initial sub_order_<subID> was already captured during activation,
				// so subsequent recurring cycles extend expires_at instead of short-circuiting as a duplicate.
				if initialTx, txErr := s.repo.LookupBillingTransactionByOrderID(ctx, orderID); txErr == nil && initialTx != nil && strings.EqualFold(initialTx.Status, "captured") {
					orderID = "sub_cycle_" + rawPayID
				}
			}

			amt := event.Payload.Payment.Entity.Amount
			curr := strings.ToUpper(strings.TrimSpace(event.Payload.Payment.Entity.Currency))
			if curr == "" {
				curr = "INR"
			}
			chargedTx := &models.BillingTransaction{
				ID:              uuid.New(),
				WorkspaceID:     wsID,
				Provider:        "razorpay",
				OrderID:         orderID,
				PaymentID:       paymentID,
				Amount:          amt,
				Currency:        curr,
				PlanTier:        string(planTier),
				BillingInterval: billingInterval,
				Quantity:        seats,
				Status:          "created",
			}
			if amt <= 0 {
				if existingTx, txErr := s.repo.LookupBillingTransactionByOrderID(ctx, "sub_order_"+subID); txErr == nil && existingTx != nil {
					chargedTx.Amount = existingTx.Amount
					chargedTx.Currency = existingTx.Currency
				}
			}
			if _, lookupErr := s.repo.LookupBillingTransactionByOrderID(ctx, orderID); lookupErr != nil {
				_ = s.repo.RecordBillingTransaction(ctx, chargedTx)
			}

			upgraded, upgErr := s.repo.UpgradeWorkspacePlanAtomicWithClaim(ctx, wsID, orderID, paymentID, "", string(planTier), maxSeats, expiresAt, features)
			if upgErr != nil {
				return fmt.Errorf("failed charging/extending subscription '%s': %w", subID, upgErr)
			}
			_ = s.repo.SetLicenseSubscriptionID(ctx, wsID, subID)
			if upgraded {
				_, _, _ = s.sendPaymentInvoiceToOwner(ctx, wsID, planTier, orderID, paymentID, chargedTx, seats, expiresAt, "", "")
			}
			slog.Info("Subscription charged and extended", "subscription_id", subID, "workspace_id", wsID, "payment_id", paymentID, "seats", maxSeats)
		}

	case "subscription.pending":
		// Card/UPI retry or RBI pre-debit window: enable grace period (+3 days) without revoking active PR reviews
		wsID, subID, subRec, resErr := s.resolveSubscriptionWebhookContext(ctx, event)
		if resErr != nil {
			return resErr
		}
		if wsID != uuid.Nil && s.repo != nil {
			if err := s.upsertSubscriptionWebhookState(ctx, wsID, event, subRec, "pending", nil); err != nil {
				return err
			}
			graceExpiry := time.Now().UTC().Add(3 * 24 * time.Hour)
			if err := s.repo.Client().ExecWithTenant(ctx, wsID, func(pgTx pgx.Tx) error {
				_, err := pgTx.Exec(ctx, `UPDATE organization_licenses SET expires_at = GREATEST(expires_at, $2), dunning_state = 'past_due', dunning_grace_end = $2, updated_at = NOW() WHERE workspace_id = $1`, wsID, graceExpiry)
				return err
			}); err != nil {
				return fmt.Errorf("failed setting subscription grace period: %w", err)
			}
			s.repo.InvalidateWorkspaceCache(ctx, wsID, "license", "plan_details", "capabilities", "checklist")
			slog.Warn("Subscription pending: grace period enabled", "subscription_id", subID, "workspace_id", wsID, "grace_until", graceExpiry)
		}

	case "subscription.halted":
		// Retries exhausted: clean downgrade to COMMUNITY tier without deleting historical review data
		wsID, subID, subRec, resErr := s.resolveSubscriptionWebhookContext(ctx, event)
		if resErr != nil {
			return resErr
		}
		if wsID != uuid.Nil && s.repo != nil {
			if err := s.upsertSubscriptionWebhookState(ctx, wsID, event, subRec, "halted", nil); err != nil {
				return err
			}
			notice := resolvePaymentFailedNotice(ctx, s.repo, wsID, nil, event, s.appBaseURL)
			if err := s.repo.Client().ExecWithTenant(ctx, wsID, func(pgTx pgx.Tx) error {
				if _, err := pgTx.Exec(ctx, `UPDATE organization_licenses SET plan_tier = 'COMMUNITY', total_seats = 0, dunning_state = 'grace_expired', updated_at = NOW() WHERE workspace_id = $1`, wsID); err != nil {
					return err
				}
				_, err := pgTx.Exec(ctx, `UPDATE organization_billing_seats SET tier = 'COMMUNITY', max_seats = 0, updated_at = NOW() WHERE workspace_id = $1`, wsID)
				return err
			}); err != nil {
				return fmt.Errorf("failed downgrading halted subscription workspace: %w", err)
			}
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
		wsID, subID, subRec, resErr := s.resolveSubscriptionWebhookContext(ctx, event)
		if resErr != nil {
			return resErr
		}
		if wsID != uuid.Nil && s.repo != nil {
			notice := resolvePaymentFailedNotice(ctx, s.repo, wsID, nil, event, s.appBaseURL)
			var periodEnd *time.Time
			if ce := event.Payload.Subscription.Entity.CurrentEnd; ce > 0 {
				t := time.Unix(ce, 0).UTC()
				periodEnd = &t
			} else if subRec != nil && subRec.CurrentEnd != nil {
				t := *subRec.CurrentEnd
				periodEnd = &t
			}
			now := time.Now().UTC()
			if err := s.upsertSubscriptionWebhookState(ctx, wsID, event, subRec, "cancelled", &now); err != nil {
				return err
			}
			effectiveAt, mErr := s.repo.MarkWorkspaceSubscriptionCancelled(ctx, wsID, periodEnd)
			if mErr != nil {
				return fmt.Errorf("failed marking workspace subscription cancelled: %w", mErr)
			}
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
		wsID, subID, subRec, resErr := s.resolveSubscriptionWebhookContext(ctx, event)
		if resErr != nil {
			return resErr
		}
		newSeats := event.Payload.Subscription.Entity.Quantity
		if wsID != uuid.Nil && s.repo != nil && newSeats > 0 {
			if err := s.upsertSubscriptionWebhookState(ctx, wsID, event, subRec, "active", nil); err != nil {
				return err
			}
			if err := s.repo.UpdateSeatCapacity(ctx, wsID, newSeats); err != nil {
				slog.Warn("Subscription seat update gated or failed", "workspace_id", wsID, "error", err)
				return err
			}
			slog.Info("Subscription seat capacity updated", "subscription_id", subID, "workspace_id", wsID, "new_seats", newSeats)
		}
	}

	return nil
}

// CreateRazorpaySubscription initializes a recurring subscription at Razorpay and persists
// its workspace binding in billing_subscriptions so incoming subscription.* webhooks resolve safely.
func (s *BillingService) CreateRazorpaySubscription(
	ctx context.Context,
	wsID uuid.UUID,
	planID string,
	planTier license.LicenseTier,
	billingInterval string,
	seats int,
) (*SubscriptionResponse, error) {
	if s == nil || s.client == nil {
		return nil, errors.New("razorpay client unavailable")
	}
	if wsID == uuid.Nil {
		return nil, errors.New("valid workspace_id is required")
	}
	if seats <= 0 {
		seats = 1
	}
	normTier := license.NormalizeTier(planTier)
	if normTier == license.TierCommunity {
		return nil, errors.New("free plan does not require a recurring subscription")
	}
	interval := strings.ToLower(strings.TrimSpace(billingInterval))
	totalCount := 12
	if interval == "annual" || interval == "yearly" {
		interval = "annual"
		totalCount = 5
	} else {
		interval = "monthly"
	}

	resp, err := s.client.CreateSubscription(ctx, CreateSubscriptionRequest{
		PlanID:         strings.TrimSpace(planID),
		TotalCount:     totalCount,
		Quantity:       seats,
		CustomerNotify: 1,
		Notes: map[string]string{
			"workspace_id":     wsID.String(),
			"plan_tier":        string(normTier),
			"billing_interval": interval,
		},
	})
	if err != nil {
		return nil, err
	}
	if s.repo != nil && resp != nil && strings.TrimSpace(resp.ID) != "" {
		rec := &database.BillingSubscriptionRecord{
			ID:              uuid.New(),
			WorkspaceID:     wsID,
			SubscriptionID:  strings.TrimSpace(resp.ID),
			PlanID:          strings.TrimSpace(planID),
			PlanTier:        string(normTier),
			BillingInterval: interval,
			SeatCount:       seats,
			Status:          strings.ToLower(strings.TrimSpace(resp.Status)),
		}
		if rec.Status == "" {
			rec.Status = "created"
		}
		if resp.CurrentStart > 0 {
			t := time.Unix(resp.CurrentStart, 0).UTC()
			rec.CurrentStart = &t
		}
		if resp.CurrentEnd > 0 {
			t := time.Unix(resp.CurrentEnd, 0).UTC()
			rec.CurrentEnd = &t
		}
		if err := s.repo.UpsertBillingSubscription(ctx, rec); err != nil {
			return nil, fmt.Errorf("failed persisting subscription record: %w", err)
		}
	}
	return resp, nil
}

func (s *BillingService) resolveSubscriptionWebhookContext(
	ctx context.Context,
	event WebhookEvent,
) (uuid.UUID, string, *database.BillingSubscriptionRecord, error) {
	subID := strings.TrimSpace(event.Payload.Subscription.Entity.ID)
	notesWS, _ := uuid.Parse(strings.TrimSpace(event.Payload.Subscription.Entity.Notes["workspace_id"]))

	if s.repo == nil {
		if notesWS == uuid.Nil {
			return uuid.Nil, subID, nil, fmt.Errorf("unrecognized subscription '%s': missing repository and workspace context", subID)
		}
		return notesWS, subID, nil, nil
	}

	if subID == "" {
		return uuid.Nil, "", nil, errors.New("subscription webhook payload missing subscription entity id")
	}

	subRec, err := s.repo.LookupWorkspaceBySubscriptionID(ctx, subID)
	if err != nil {
		return uuid.Nil, subID, nil, fmt.Errorf("failed resolving workspace for subscription '%s': %w", subID, err)
	}
	if subRec == nil || subRec.WorkspaceID == uuid.Nil {
		return uuid.Nil, subID, nil, fmt.Errorf("unrecognized subscription '%s': not found in database", subID)
	}
	if notesWS != uuid.Nil && notesWS != subRec.WorkspaceID {
		slog.Warn("Ignoring mismatched workspace_id in subscription webhook notes in favor of database record",
			"subscription_id", subID, "notes_workspace_id", notesWS, "db_workspace_id", subRec.WorkspaceID)
	}
	return subRec.WorkspaceID, subID, subRec, nil
}

func (s *BillingService) resolveSubscriptionUpgradeParams(
	ctx context.Context,
	event WebhookEvent,
	subRec *database.BillingSubscriptionRecord,
) (planTier license.LicenseTier, billingInterval string, seats int, maxSeats int, expiresAt time.Time, features []string) {
	planTier = license.TierTeam
	billingInterval = "monthly"
	seats = 1
	if subRec != nil {
		if strings.TrimSpace(subRec.PlanTier) != "" {
			planTier = license.NormalizeTier(license.LicenseTier(subRec.PlanTier))
		}
		if strings.TrimSpace(subRec.BillingInterval) != "" {
			billingInterval = strings.ToLower(strings.TrimSpace(subRec.BillingInterval))
		}
		if subRec.SeatCount > 0 {
			seats = subRec.SeatCount
		}
	}
	if event.Payload.Subscription.Entity.Quantity > 0 {
		seats = event.Payload.Subscription.Entity.Quantity
	}
	if seats < 1 {
		seats = 1
	}

	now := time.Now().UTC()
	if billingInterval == "annual" || billingInterval == "yearly" {
		billingInterval = "annual"
		expiresAt = now.AddDate(1, 0, 0)
	} else {
		billingInterval = "monthly"
		expiresAt = now.AddDate(0, 1, 0)
	}
	if ce := event.Payload.Subscription.Entity.CurrentEnd; ce > 0 {
		if parsedEnd := time.Unix(ce, 0).UTC(); parsedEnd.After(now) {
			expiresAt = parsedEnd
		}
	} else if subRec != nil && subRec.CurrentEnd != nil && subRec.CurrentEnd.After(now) {
		expiresAt = *subRec.CurrentEnd
	}

	maxSeats = seats
	features = []string{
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
		if dbPlan, pErr := s.repo.GetPlanConfiguration(ctx, string(planTier)); pErr == nil && dbPlan != nil {
			if planTier == license.TierTeam {
				if dbPlan.MaxSeats > 0 {
					maxSeats = dbPlan.MaxSeats * seats
				}
			} else if dbPlan.MaxSeats > maxSeats {
				maxSeats = dbPlan.MaxSeats
			}
			if len(dbPlan.FeaturesEnabled) > 0 {
				features = dbPlan.FeaturesEnabled
			}
		}
	}
	return planTier, billingInterval, seats, maxSeats, expiresAt, features
}

func (s *BillingService) upsertSubscriptionWebhookState(
	ctx context.Context,
	wsID uuid.UUID,
	event WebhookEvent,
	existing *database.BillingSubscriptionRecord,
	status string,
	cancelledAt *time.Time,
) error {
	if s.repo == nil || wsID == uuid.Nil {
		return nil
	}
	sub := event.Payload.Subscription.Entity
	subID := strings.TrimSpace(sub.ID)
	if subID == "" {
		return nil
	}
	rec := &database.BillingSubscriptionRecord{
		WorkspaceID:     wsID,
		SubscriptionID:  subID,
		PlanID:          strings.TrimSpace(sub.PlanID),
		PlanTier:        "TEAM",
		BillingInterval: "monthly",
		SeatCount:       sub.Quantity,
		Status:          status,
		CancelledAt:     cancelledAt,
	}
	if existing != nil {
		if rec.PlanID == "" {
			rec.PlanID = existing.PlanID
		}
		if existing.PlanTier != "" {
			rec.PlanTier = existing.PlanTier
		}
		if existing.BillingInterval != "" {
			rec.BillingInterval = existing.BillingInterval
		}
		if rec.SeatCount <= 0 {
			rec.SeatCount = existing.SeatCount
		}
	}
	if rec.SeatCount <= 0 {
		rec.SeatCount = 1
	}
	if sub.CurrentStart > 0 {
		t := time.Unix(sub.CurrentStart, 0).UTC()
		rec.CurrentStart = &t
	}
	if sub.CurrentEnd > 0 {
		t := time.Unix(sub.CurrentEnd, 0).UTC()
		rec.CurrentEnd = &t
	}
	return s.repo.UpsertBillingSubscription(ctx, rec)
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
	if err := s.rejectTestCredentialsInProduction(); err != nil {
		return nil, err
	}
	if math.IsNaN(creditUsd) || math.IsInf(creditUsd, 0) {
		return nil, errors.New("creditUsd must be between 5 and 500")
	}
	roundedUsd := math.Round(creditUsd*100) / 100
	if roundedUsd < 5 || roundedUsd > 500 {
		return nil, errors.New("creditUsd must be between 5 and 500")
	}
	if s.keyID == "" || s.keySecret == "" || s.client == nil {
		return nil, errors.New("razorpay credentials not configured (RAZORPAY_KEY_ID and RAZORPAY_KEY_SECRET required)")
	}
	chargeUsd := roundedUsd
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
		Description:    fmt.Sprintf("ScanDrix AI Prepaid Credits ($%.2f)", roundedUsd),
		ReferenceID:    orderRef,
		CallbackURL:    callbackURL,
		CallbackMethod: "get",
		Customer:       cust,
		Notes: map[string]string{
			"workspace_id": wsID.String(),
			"kind":         "credit_topup",
			"credit_usd":   fmt.Sprintf("%.2f", roundedUsd),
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
		_ = s.repo.CreateCreditCheckoutOrder(ctx, wsID, linkOrderID, roundedUsd, chargeUsd, 0, "USD", pl.ID, pl.ShortURL)
	}
	return &CreditCheckoutResult{
		URL:           pl.ShortURL,
		CreditUsd:     roundedUsd,
		ChargeUsd:     chargeUsd,
		MarkupPct:     0,
		OrderID:       linkOrderID,
		PaymentLinkID: pl.ID,
		Currency:      "USD",
	}, nil
}

// CreateCreditPaymentMethodCheckout initializes a $1 card verification link via Razorpay.
func (s *BillingService) CreateCreditPaymentMethodCheckout(ctx context.Context, wsID uuid.UUID, customerEmail string) (string, error) {
	if err := s.rejectTestCredentialsInProduction(); err != nil {
		return "", err
	}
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
	if s.repo != nil {
		linkOrderID := pl.OrderID
		if linkOrderID == "" {
			linkOrderID = refID
		}
		_ = s.repo.CreateCreditCheckoutOrder(ctx, wsID, linkOrderID, 0, 1.0, 0, "USD", pl.ID, pl.ShortURL)
	}
	return pl.ShortURL, nil
}

// VerifyCreditPayment verifies a completed Razorpay credit checkout and credits org_credit_ledger once.
func (s *BillingService) VerifyCreditPayment(ctx context.Context, wsID uuid.UUID, orderID, paymentID, signature string) (float64, error) {
	if err := s.rejectTestCredentialsInProduction(); err != nil {
		return 0, err
	}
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
	credited, claimed, err := s.repo.CompleteCreditCheckoutOrderWithClaim(ctx, wsID, orderID, paymentID)
	if err != nil {
		return 0, err
	}
	if claimed {
		s.sendCreditsPurchasedToOwner(ctx, wsID, credited, orderID, paymentID, false)
	}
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

func formatMinorCurrencyAmount(amt int64, currency string) string {
	if amt <= 0 {
		return ""
	}
	curr := strings.ToUpper(strings.TrimSpace(currency))
	if curr == "" {
		curr = "INR"
	}
	if curr == "USD" {
		return fmt.Sprintf("$%.2f USD", float64(amt)/100.0)
	}
	return fmt.Sprintf("₹%.2f %s", float64(amt)/100.0, curr)
}

func formatRefundAmount(refundSmallestUnit int64, tx *models.BillingTransaction, payloadCurrency string) string {
	curr := strings.ToUpper(strings.TrimSpace(payloadCurrency))
	if curr == "" && tx != nil {
		curr = strings.ToUpper(strings.TrimSpace(tx.Currency))
	}
	amt := refundSmallestUnit
	if amt <= 0 && tx != nil {
		amt = tx.Amount
	}
	if formatted := formatMinorCurrencyAmount(amt, curr); formatted != "" {
		return formatted
	}
	return "Full payment refund"
}

// CancelCheckoutRequest describes an incomplete or user-exited checkout order.
type CancelCheckoutRequest struct {
	OrderID         string
	Reason          string
	PlanTier        string
	BillingInterval string
	Quantity        int
	RecipientEmail  string
	RecipientName   string
}

// CancelCheckoutResult reports the state transition and email notification status.
type CancelCheckoutResult struct {
	OrderID         string `json:"order_id"`
	Status          string `json:"status"`
	EmailSent       bool   `json:"email_sent"`
	AlreadyNotified bool   `json:"already_notified"`
}

func displayPlanTitle(rawTier string) string {
	norm := license.NormalizeTier(license.LicenseTier(strings.TrimSpace(rawTier)))
	switch norm {
	case license.TierTeam:
		return "Teams Plan"
	case license.TierDeveloper:
		return "Developer Plan"
	case license.TierEnterprise:
		return "Enterprise Plan"
	default:
		if strings.TrimSpace(rawTier) != "" {
			return strings.TrimSpace(rawTier)
		}
		return "ScanDrix Teams"
	}
}

// CancelCheckoutOrder marks a pending checkout order as cancelled/abandoned for the
// authenticated workspace and dispatches at most one professional reminder email
// inviting the buyer to complete their payment.
func (s *BillingService) CancelCheckoutOrder(ctx context.Context, wsID uuid.UUID, req CancelCheckoutRequest) (*CancelCheckoutResult, error) {
	if s == nil {
		return nil, errors.New("billing service unavailable")
	}
	if wsID == uuid.Nil {
		return nil, errors.New("missing workspace context")
	}
	orderID := strings.TrimSpace(req.OrderID)
	if orderID == "" || strings.ContainsAny(orderID, "\r\n") {
		return nil, errors.New("valid razorpay_order_id is required")
	}

	reason := strings.TrimSpace(req.Reason)
	if reason == "" {
		reason = "modal_dismissed"
	}

	var tx *models.BillingTransaction
	claimed := true
	if s.repo != nil {
		var found bool
		var err error
		tx, claimed, found, err = s.repo.MarkBillingTransactionCancelledAndClaimNotice(ctx, wsID, orderID, reason)
		if err != nil {
			return nil, fmt.Errorf("failed recording checkout cancellation: %w", err)
		}
		if !found {
			return nil, fmt.Errorf("billing order %s not found for workspace %s", orderID, wsID)
		}
	}

	status := "cancelled"
	planTier := req.PlanTier
	interval := req.BillingInterval
	qty := req.Quantity
	var amount int64
	currency := ""
	if tx != nil {
		status = tx.Status
		if strings.TrimSpace(tx.PlanTier) != "" {
			planTier = tx.PlanTier
		}
		if strings.TrimSpace(tx.BillingInterval) != "" {
			interval = tx.BillingInterval
		}
		if tx.Quantity > 0 {
			qty = tx.Quantity
		}
		amount = tx.Amount
		currency = tx.Currency
	}

	lowerStatus := strings.ToLower(strings.TrimSpace(status))
	if lowerStatus == "captured" || lowerStatus == "paid" || lowerStatus == "refunded" {
		return &CancelCheckoutResult{
			OrderID:         orderID,
			Status:          status,
			EmailSent:       false,
			AlreadyNotified: false,
		}, nil
	}

	if !claimed {
		return &CancelCheckoutResult{
			OrderID:         orderID,
			Status:          status,
			EmailSent:       false,
			AlreadyNotified: true,
		}, nil
	}

	if s.mailer == nil {
		return &CancelCheckoutResult{
			OrderID:         orderID,
			Status:          status,
			EmailSent:       false,
			AlreadyNotified: false,
		}, nil
	}

	notice := resolvePaymentFailedNotice(ctx, s.repo, wsID, tx, WebhookEvent{}, s.appBaseURL)
	recipientEmail := strings.TrimSpace(req.RecipientEmail)
	recipientName := strings.TrimSpace(req.RecipientName)
	if recipientEmail == "" {
		recipientEmail = notice.RecipientEmail
		if recipientName == "" {
			recipientName = notice.RecipientName
		}
	} else if recipientName == "" {
		if strings.EqualFold(recipientEmail, notice.RecipientEmail) {
			recipientName = notice.RecipientName
		} else if at := strings.Index(recipientEmail, "@"); at > 0 {
			recipientName = recipientEmail[:at]
		}
	}
	if recipientEmail == "" || !strings.Contains(recipientEmail, "@") {
		return &CancelCheckoutResult{
			OrderID:         orderID,
			Status:          status,
			EmailSent:       false,
			AlreadyNotified: false,
		}, nil
	}
	if recipientName == "" {
		recipientName = "Subscriber"
	}

	baseURL := strings.TrimRight(strings.TrimSpace(s.appBaseURL), "/")
	if baseURL == "" {
		baseURL = "https://app.scandrix.dev"
	}

	mailErr := s.mailer.SendCheckoutCancelledEmail(ctx, recipientEmail, templates.CheckoutCancelledDetails{
		RecipientName:   recipientName,
		OrgName:         notice.OrgName,
		PlanTier:        displayPlanTitle(planTier),
		BillingInterval: interval,
		Quantity:        qty,
		AmountFormatted: formatMinorCurrencyAmount(amount, currency),
		OrderID:         orderID,
		Reason:          reason,
		ResumeURL:       baseURL + "/choose-plan",
	})
	if mailErr != nil {
		slog.Warn("Failed sending checkout cancellation reminder email",
			"workspace_id", wsID,
			"order_id", orderID,
			"recipient", recipientEmail,
			"error", mailErr,
		)
	}

	return &CancelCheckoutResult{
		OrderID:         orderID,
		Status:          status,
		EmailSent:       mailErr == nil,
		AlreadyNotified: false,
	}, nil
}
