package razorpay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/auth/mailer"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/enterprise/license"
	"github.com/scandrix/backend/internal/llm"
	"github.com/scandrix/backend/internal/notifications/templates"
	"github.com/scandrix/backend/pkg/models"
	"log/slog"
	"math"
	"net/url"
	"strings"
	"sync"
	"time"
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
		return false, err.Error()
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
		if qErr := s.repo.Client().ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
			var orderID string
			if err := tx.QueryRow(ctx, `
				SELECT order_id
				FROM billing_transactions
				WHERE workspace_id = $1
				  AND order_id LIKE 'sub\_order\_%' ESCAPE '\'
				  AND LOWER(status) IN ('paid', 'captured', 'active')
				ORDER BY created_at DESC
				LIMIT 1
			`, wsID).Scan(&orderID); err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return nil
				}
				return err
			}
			if strings.HasPrefix(orderID, "sub_order_") {
				razorpaySubID = strings.TrimPrefix(orderID, "sub_order_")
			}
			return nil
		}); qErr != nil {
			return CancelSubscriptionResult{}, fmt.Errorf("failed looking up active razorpay subscription: %w", qErr)
		}
	}
	if razorpaySubID != "" {
		if s.client == nil || s.keyID == "" || s.keySecret == "" {
			return CancelSubscriptionResult{}, errors.New("razorpay client not configured to cancel active recurring subscription")
		}
		if cErr := s.client.CancelSubscription(ctx, razorpaySubID, cancelAtCycleEnd); cErr != nil {
			slog.Error("Razorpay subscription cancellation failed; aborting DB cancellation",
				"workspace_id", wsID, "subscription_id", razorpaySubID, "error", cErr)
			return CancelSubscriptionResult{}, fmt.Errorf("failed cancelling subscription at payment provider: %w", cErr)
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
	dbOwnerNameFound := false
	orgName := string(planTier) + " Workspace"

	if s.repo != nil {
		email, name, _ := s.repo.GetWorkspaceOwner(ctx, wsID)
		if email != "" {
			recipientEmail = email
		}
		if name != "" {
			recipientName = name
			dbOwnerNameFound = true
		}
		lic, _ := s.repo.GetActiveLicense(ctx, wsID)
		if lic != nil && lic.OrganizationName != "" {
			orgName = lic.OrganizationName
		}
	}
	if recipientEmail == "" && recipientEmailParam != "" {
		recipientEmail = recipientEmailParam
	}
	if !dbOwnerNameFound && recipientNameParam != "" {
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
	totalMinor := int64(85000) * int64(purchasedQty)
	if chargedTx != nil && strings.TrimSpace(chargedTx.BillingInterval) != "" {
		billingInterval = strings.ToLower(strings.TrimSpace(chargedTx.BillingInterval))
	}
	if strings.EqualFold(billingInterval, "annual") || strings.EqualFold(billingInterval, "yearly") {
		totalMinor = int64(816000) * int64(purchasedQty)
	}
	if chargedTx != nil && chargedTx.Amount > 0 {
		if strings.EqualFold(chargedTx.Currency, "USD") {
			curr = "USD"
		}
		totalMinor = chargedTx.Amount
	}

	qty64 := int64(purchasedQty)
	if qty64 <= 0 {
		qty64 = 1
	}
	taxRate := 0.0
	taxMinor := int64(0)
	if curr == "INR" {
		taxRate = 18.0
		// Derive tax-exclusive subtotal in exact minor units (half-up rounding) so subtotal + tax == total invariant holds.
		subtotalExact := (totalMinor*100 + 59) / 118
		taxMinor = totalMinor - subtotalExact
	}
	subtotalMinor := totalMinor - taxMinor
	unitSubtotalMinor := (subtotalMinor + qty64/2) / qty64

	majorAmount := float64(totalMinor) / 100.0
	taxAmount := float64(taxMinor) / 100.0
	subtotalAmount := float64(subtotalMinor) / 100.0
	unitSubtotal := float64(unitSubtotalMinor) / 100.0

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
	if curr != "INR" && curr != "USD" {
		return normTier, curr, "", 0, 0, fmt.Errorf("unsupported currency: %s (only INR and USD are supported)", currency)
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
