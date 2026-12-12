package controllers

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/api/dtos"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/auth/mailer"
	"github.com/scandrix/backend/internal/billing/invoicepdf"
	"github.com/scandrix/backend/internal/billing/razorpay"
	"github.com/scandrix/backend/internal/cache"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/enterprise/license"
	"github.com/scandrix/backend/internal/llm"
	"github.com/scandrix/backend/internal/notifications/templates"
	"github.com/scandrix/backend/pkg/models"
)

// PaymentFailedWebhookPayload models billing payment failure notifications.
type PaymentFailedWebhookPayload struct {
	OrganizationID   string  `json:"organizationId,omitempty"`
	WorkspaceID      string  `json:"workspaceId,omitempty"`
	Amount           float64 `json:"amount"`
	Currency         string  `json:"currency"`
	FailureReason    string  `json:"failureReason"`
	NextRetryAt      string  `json:"nextRetryAt,omitempty"`
	UpdatePaymentURL string  `json:"updatePaymentUrl,omitempty"`
}

// TrialExpiringWebhookPayload models trial expiring reminder notifications.
type TrialExpiringWebhookPayload struct {
	OrganizationID string `json:"organizationId,omitempty"`
	WorkspaceID    string `json:"workspaceId,omitempty"`
	TrialEndsAt    string `json:"trialEndsAt"`
	DaysRemaining  int    `json:"daysRemaining"`
	UpgradeURL     string `json:"upgradeUrl,omitempty"`
}

// PlanChangedWebhookPayload models plan change notifications.
type PlanChangedWebhookPayload struct {
	OrganizationID     string `json:"organizationId,omitempty"`
	WorkspaceID        string `json:"workspaceId,omitempty"`
	TeamID             string `json:"teamId,omitempty"`
	PlanType           string `json:"planType"`
	SubscriptionStatus string `json:"subscriptionStatus,omitempty"`
}

// BillingRepository defines domain data operations required by BillingController (Clean Architecture).
type BillingRepository interface {
	GetWorkspacePlanDetails(ctx context.Context, wsID uuid.UUID) (*models.WorkspacePlanDetails, error)
	InsertOutboxEvent(ctx context.Context, event *models.OutboxRecord) error
	SyncRulesWithPlanLimit(ctx context.Context, workspaceID uuid.UUID, maxAllowedRules int) (int, error)
	UpgradeWorkspacePlan(ctx context.Context, wsID uuid.UUID, planTier string, maxSeats int, expiresAt time.Time, features []string) error
	ListPlanConfigurations(ctx context.Context) ([]models.PlanConfiguration, error)
	RecordWebhookEvent(ctx context.Context, eventID, paymentID, eventType string) (bool, error)
}

type trialCompletenessStore interface {
	StartWorkspaceTrial(ctx context.Context, wsID uuid.UUID, planTier string, trialDays int, baseCredits float64, byok bool) (*database.WorkspaceTrialState, error)
	RecalculateWorkspaceTrialUnlocksFromDB(ctx context.Context, wsID uuid.UUID) (*database.WorkspaceTrialState, error)
	HasWorkspaceVerifiedBYOK(ctx context.Context, wsID uuid.UUID) (bool, error)
	GetWorkspaceTrialState(ctx context.Context, wsID uuid.UUID) (*database.WorkspaceTrialState, error)
	ConsumeTrialReviewCredit(ctx context.Context, wsID uuid.UUID, usageKey string) (bool, string, float64, error)
	MarkWorkspaceTrialStartedEmailSent(ctx context.Context, wsID uuid.UUID) (bool, error)
}

// BillingController handles Razorpay subscription purchases, payment verification, and plan querying.
type BillingController struct {
	billingSvc           *razorpay.BillingService
	repo                 BillingRepository
	db                   *database.Repository
	trialStore           trialCompletenessStore
	limiter              *llm.TokenBudgetLimiter
	resolver             *license.Resolver
	cache                *cache.Client
	mailer               mailer.EmailSender
	appBaseURL           string
	onTierChanged        func(wsID uuid.UUID)
	sem                  chan struct{}
	billingWebhookSecret string
}

// WithLicenseResolver attaches the shared entitlement resolver for summary lookups.
func (c *BillingController) WithLicenseResolver(r *license.Resolver) *BillingController {
	if c != nil {
		c.resolver = r
	}
	return c
}

// WithTrialStore injects a trial store implementation (used primarily for isolated unit testing).
func (c *BillingController) WithTrialStore(store trialCompletenessStore) *BillingController {
	if c != nil {
		c.trialStore = store
	}
	return c
}

func (c *BillingController) resolveTrialStore() trialCompletenessStore {
	if c.trialStore != nil {
		return c.trialStore
	}
	if c.db != nil {
		return c.db
	}
	return nil
}

// WithMailer configures transactional email delivery for trial and plan notifications.
func (c *BillingController) WithMailer(sender mailer.EmailSender, appBaseURL string) *BillingController {
	if c != nil {
		c.mailer = sender
		c.appBaseURL = normalizeMailBaseURL(appBaseURL)
	}
	return c
}

// WithCreditsRepo attaches the database repository for credit ledger & charge reads.
func (c *BillingController) WithCreditsRepo(db *database.Repository) *BillingController {
	if c != nil {
		c.db = db
	}
	return c
}

// SetCacheClient attaches a Redis cache client to invalidate workspace plan & entitlement caches on billing changes.
func (c *BillingController) SetCacheClient(client *cache.Client) {
	if c != nil {
		c.cache = client
	}
}

// SetOnTierChanged registers a hook called when a workspace plan tier changes.
func (c *BillingController) SetOnTierChanged(fn func(wsID uuid.UUID)) {
	if c != nil {
		c.onTierChanged = fn
	}
}

func (c *BillingController) invalidateWorkspaceBillingCache(ctx context.Context, wsID uuid.UUID) {
	if wsID == uuid.Nil {
		return
	}
	if c.cache != nil {
		prefix := "scandrix:v1:ws:" + wsID.String() + ":"
		_ = c.cache.Delete(ctx, prefix+"plan_details", prefix+"license", prefix+"capabilities", prefix+"checklist", prefix+"trial_status", prefix+"credit_balance", prefix+"entitlement_summary")
	}
	if c.onTierChanged != nil {
		c.onTierChanged(wsID)
	}
}

// NewBillingController initializes the controller with billing services.
func NewBillingController(
	billingSvc *razorpay.BillingService,
	repo BillingRepository,
	limiter *llm.TokenBudgetLimiter,
	billingWebhookSecret ...string,
) *BillingController {
	if isNilInterface(repo) {
		repo = nil
	}
	sec := ""
	if len(billingWebhookSecret) > 0 {
		sec = billingWebhookSecret[0]
	}
	if sec == "" {
		sec = os.Getenv("API_BILLING_WEBHOOK_SECRET")
	}
	if sec == "" {
		sec = os.Getenv("BILLING_WEBHOOK_SECRET")
	}
	if sec == "" {
		sec = os.Getenv("RAZORPAY_WEBHOOK_SECRET")
	}
	var mailSender mailer.EmailSender
	var mailBaseURL string
	if billingSvc != nil {
		mailSender = billingSvc.Mailer()
		mailBaseURL = normalizeMailBaseURL(billingSvc.AppBaseURL())
	}
	return &BillingController{
		billingSvc:           billingSvc,
		repo:                 repo,
		limiter:              limiter,
		mailer:               mailSender,
		appBaseURL:           mailBaseURL,
		sem:                  make(chan struct{}, 16),
		billingWebhookSecret: sec,
	}
}

// Routes mounts all billing endpoints (for standalone mounting).
func (c *BillingController) Routes() chi.Router {
	r := chi.NewRouter()

	r.Get("/plans", c.HandleListPlans)
	r.Get("/billing/plans", c.HandleListPlans)
	r.Post("/order", c.handleCreateOrder)
	r.Post("/create-order", c.handleCreateOrder)
	r.Post("/billing/order", c.handleCreateOrder)
	r.Post("/billing/create-order", c.handleCreateOrder)
	r.Post("/razorpay/order", c.handleCreateOrder)
	r.Post("/coupons/validate", c.HandleValidateCoupon)
	r.Post("/billing/coupons/validate", c.HandleValidateCoupon)
	r.Post("/verify", c.handleVerifyPayment)
	r.Post("/billing/verify", c.handleVerifyPayment)
	r.Post("/razorpay/verify", c.handleVerifyPayment)
	r.Post("/cancel", c.handleCancelCheckout)
	r.Post("/billing/cancel", c.handleCancelCheckout)
	r.Post("/subscription/cancel", c.HandleCancelSubscription)
	r.Post("/billing/subscription/cancel", c.HandleCancelSubscription)
	r.Post("/razorpay/cancel", c.handleCancelCheckout)
	r.Post("/billing/razorpay/cancel", c.handleCancelCheckout)
	r.Get("/plan", c.handleGetPlan)
	r.Get("/billing/plan", c.handleGetPlan)
	r.Get("/invoices", c.handleListInvoices)
	r.Get("/billing/invoices", c.handleListInvoices)
	r.Get("/invoices/{id}/pdf", c.handleDownloadInvoicePDF)
	r.Get("/billing/invoices/{id}/pdf", c.handleDownloadInvoicePDF)
	r.Post("/", c.handleWebhook)
	r.Post("/razorpay", c.handleWebhook)
	r.Post("/webhooks/razorpay", c.handleWebhook)
	r.Post("/api/webhooks/razorpay", c.handleWebhook)
	r.Post("/webhook", c.handleWebhook)
	r.Post("/razorpay/webhook", c.handleWebhook)
	r.Post("/downgrade/calculate", c.handleCalculateDowngradeProration)
	r.Post("/billing/downgrade/calculate", c.handleCalculateDowngradeProration)
	r.Post("/downgrade/confirm", c.handleConfirmDowngrade)
	r.Post("/billing/downgrade/confirm", c.handleConfirmDowngrade)
	r.Get("/entitlement-summary", c.HandleGetEntitlementSummary)
	r.Get("/billing/entitlement-summary", c.HandleGetEntitlementSummary)

	// ScanDrix billing webhook lifecycle endpoints
	r.Post("/webhook/payment-failed", c.handlePaymentFailed)
	r.Post("/webhook/trial-expiring", c.handleTrialExpiring)
	r.Post("/webhook/plan-changed", c.handlePlanChanged)

	return r
}

// ProtectedRoutes mounts authenticated endpoints requiring workspace auth.
func (c *BillingController) ProtectedRoutes() chi.Router {
	r := chi.NewRouter()

	r.Get("/plans", c.HandleListPlans)
	r.Get("/billing/plans", c.HandleListPlans)
	r.Post("/order", c.handleCreateOrder)
	r.Post("/create-order", c.handleCreateOrder)
	r.Post("/billing/order", c.handleCreateOrder)
	r.Post("/billing/create-order", c.handleCreateOrder)
	r.Post("/razorpay/order", c.handleCreateOrder)
	r.Post("/coupons/validate", c.HandleValidateCoupon)
	r.Post("/billing/coupons/validate", c.HandleValidateCoupon)
	r.Post("/verify", c.handleVerifyPayment)
	r.Post("/billing/verify", c.handleVerifyPayment)
	r.Post("/razorpay/verify", c.handleVerifyPayment)
	r.Post("/cancel", c.handleCancelCheckout)
	r.Post("/billing/cancel", c.handleCancelCheckout)
	r.Post("/subscription/cancel", c.HandleCancelSubscription)
	r.Post("/billing/subscription/cancel", c.HandleCancelSubscription)
	r.Post("/razorpay/cancel", c.handleCancelCheckout)
	r.Post("/billing/razorpay/cancel", c.handleCancelCheckout)
	r.Get("/plan", c.handleGetPlan)
	r.Get("/billing/plan", c.handleGetPlan)
	r.Get("/invoices", c.handleListInvoices)
	r.Get("/billing/invoices", c.handleListInvoices)
	r.Get("/invoices/{id}/pdf", c.handleDownloadInvoicePDF)
	r.Get("/billing/invoices/{id}/pdf", c.handleDownloadInvoicePDF)
	r.Post("/downgrade/calculate", c.handleCalculateDowngradeProration)
	r.Post("/billing/downgrade/calculate", c.handleCalculateDowngradeProration)
	r.Post("/downgrade/confirm", c.handleConfirmDowngrade)
	r.Post("/billing/downgrade/confirm", c.handleConfirmDowngrade)
	r.Get("/entitlement-summary", c.HandleGetEntitlementSummary)
	r.Get("/billing/entitlement-summary", c.HandleGetEntitlementSummary)
	r.Get("/credits/balance", c.HandleGetCreditBalance)
	r.Get("/credits/charges", c.HandleGetCreditCharges)
	r.Post("/credits/checkout", c.HandleCreateCreditCheckout)
	r.Post("/credits/verify", c.HandleVerifyCreditCheckout)
	r.Get("/credits/auto-topup", c.HandleGetCreditAutoTopUp)
	r.Put("/credits/auto-topup", c.HandleUpdateCreditAutoTopUp)
	r.Post("/credits/payment-method/checkout", c.HandleCreateCreditPaymentMethodCheckout)
	r.Delete("/credits/payment-method", c.HandleRemoveCreditPaymentMethod)
	r.Get("/trial/terms", c.HandleGetTrialTerms)
	r.Get("/trial-terms", c.HandleGetTrialTerms)
	r.Get("/trial/status", c.HandleGetTrialStatus)
	r.Post("/trial/start", c.HandleStartTrial)
	r.Post("/trial/unlocks/recalculate", c.HandleRecalculateTrialUnlocks)
	r.Post("/trial-review-credit/consume", c.HandleConsumeTrialReviewCredit)
	r.Get("/entitlement-summary", c.HandleGetEntitlementSummary)
	r.Get("/billing/entitlement-summary", c.HandleGetEntitlementSummary)
	r.Post("/manage-link", c.HandleCreateManageBillingLink)
	r.Get("/manage-link", c.HandleCreateManageBillingLink)

	return r
}

func (c *BillingController) buildCreditBalancePayload(ctx context.Context, wsID uuid.UUID) (map[string]any, error) {
	if c == nil || c.db == nil {
		return nil, errors.New("credit ledger database unavailable")
	}
	cKey := ""
	if c.cache != nil && wsID != uuid.Nil {
		cKey = "scandrix:v1:ws:" + wsID.String() + ":credit_balance"
		if cached, ok := cache.GetJSON[map[string]any](ctx, c.cache, cKey); ok {
			return cached, nil
		}
	}
	bal, qErr := c.db.GetWorkspaceCreditBalanceUSD(ctx, wsID)
	if qErr != nil {
		return nil, qErr
	}
	lifetimePurchased, lastPurchaseAt, autoTopUp, sumErr := c.db.GetCreditSummaryState(ctx, wsID)
	if sumErr != nil {
		slog.Warn("Failed reading credit auto top-up state", "workspace_id", wsID, "error", sumErr)
	}

	usedUsd, _ := bal["usedUsd"].(float64)
	resp := map[string]any{
		"balanceUsd":           bal["balanceUsd"],
		"grantedUsd":           bal["grantedUsd"],
		"usedUsd":              usedUsd,
		"low":                  bal["low"],
		"exhausted":            bal["exhausted"],
		"hasLedger":            bal["hasLedger"],
		"lowThresholdUsd":      5,
		"markupPct":            0,
		"packsUsd":             []int{10, 25, 50, 100},
		"minPurchaseUsd":       5,
		"maxPurchaseUsd":       500,
		"lifetimePurchasedUsd": lifetimePurchased,
		"lifetimeDebitedUsd":   usedUsd,
		"lastPurchaseAt":       lastPurchaseAt,
	}
	if autoTopUp != nil {
		resp["autoTopUp"] = autoTopUp
	} else {
		resp["autoTopUp"] = map[string]any{
			"enabled":       false,
			"thresholdUsd":  nil,
			"amountUsd":     nil,
			"paymentMethod": nil,
			"lastAt":        nil,
			"lastError":     nil,
		}
	}
	if cKey != "" {
		cache.SetJSON(ctx, c.cache, cKey, resp, 20*time.Second)
	}
	return resp, nil
}

// HandleGetCreditBalance returns the workspace's prepaid credit balance, commercial terms, and auto top-up settings.
func (c *BillingController) HandleGetCreditBalance(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}
	if c.db == nil {
		http.Error(w, `{"error":"credit ledger database unavailable"}`, http.StatusServiceUnavailable)
		return
	}
	resp, qErr := c.buildCreditBalancePayload(r.Context(), wsID)
	if qErr != nil {
		http.Error(w, `{"error":"failed querying credit balance"}`, http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

// HandleGetCreditCharges returns metered ScanDrix-routed LLM usage charges and combined wallet ledger entries.
func (c *BillingController) HandleGetCreditCharges(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}
	limit := 50
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if n, convErr := strconv.Atoi(raw); convErr == nil && n > 0 && n <= 200 {
			limit = n
		}
	}
	var prNum *int
	if raw := r.URL.Query().Get("prNumber"); raw != "" {
		if n, convErr := strconv.Atoi(raw); convErr == nil {
			prNum = &n
		}
	}
	var beforeTS *time.Time
	if raw := strings.TrimSpace(r.URL.Query().Get("before")); raw != "" {
		if t, parseErr := time.Parse(time.RFC3339, raw); parseErr == nil {
			beforeTS = &t
		}
	}
	if c.db == nil {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"charges": []any{}, "entries": []any{}})
		return
	}
	charges, qErr := c.db.ListCreditCharges(r.Context(), wsID, limit, prNum)
	if qErr != nil {
		http.Error(w, `{"error":"failed querying credit charges"}`, http.StatusInternalServerError)
		return
	}
	entries := make([]map[string]any, 0, len(charges))
	for _, ch := range charges {
		costUsd, _ := ch["costUsd"].(float64)
		createdAtStr := fmt.Sprint(ch["createdAt"])
		if beforeTS != nil {
			if ts, err := time.Parse(time.RFC3339, createdAtStr); err == nil && !ts.Before(*beforeTS) {
				continue
			}
		}
		entries = append(entries, map[string]any{
			"id":              fmt.Sprint(ch["id"]),
			"organizationId":  wsID.String(),
			"type":            "debit",
			"amountUsd":       -math.Abs(costUsd),
			"balanceAfterUsd": 0,
			"usageKey":        fmt.Sprintf("%v:%v", ch["provider"], ch["model"]),
			"createdAt":       createdAtStr,
		})
	}
	if ledgerRows, lErr := c.db.GetCreditLedgerEntries(r.Context(), wsID); lErr == nil {
		for _, lr := range ledgerRows {
			if beforeTS != nil && !lr.CreatedAt.Before(*beforeTS) {
				continue
			}
			entryType := "purchase"
			if lr.DeltaCredits < 0 {
				entryType = "refund"
			}
			entries = append(entries, map[string]any{
				"id":              lr.ID.String(),
				"organizationId":  wsID.String(),
				"type":            entryType,
				"amountUsd":       float64(lr.DeltaCredits) / 100.0,
				"balanceAfterUsd": 0,
				"usageKey":        lr.Reason,
				"createdAt":       lr.CreatedAt.UTC().Format(time.RFC3339),
			})
		}
	}
	sort.Slice(entries, func(i, j int) bool {
		return fmt.Sprint(entries[i]["createdAt"]) > fmt.Sprint(entries[j]["createdAt"])
	})
	if len(entries) > limit {
		entries = entries[:limit]
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"charges": charges, "entries": entries})
}

func writeBillingCodeError(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"code":  code,
		"error": msg,
	})
}

// HandleCreateCreditCheckout creates a Razorpay payment link to purchase prepaid AI wallet credits.
func (c *BillingController) HandleCreateCreditCheckout(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}
	if c.billingSvc == nil {
		writeBillingCodeError(w, http.StatusServiceUnavailable, "BILLING_UNAVAILABLE", "billing service unavailable")
		return
	}
	var req struct {
		TeamID    string  `json:"teamId"`
		CreditUsd float64 `json:"creditUsd"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeBillingCodeError(w, http.StatusBadRequest, "INVALID_REQUEST", "invalid checkout payload")
		return
	}
	actorEmail, _ := auth.CallerEmail(r.Context())
	res, err := c.billingSvc.CreateCreditCheckout(r.Context(), wsID, req.CreditUsd, actorEmail)
	if err != nil {
		status := http.StatusBadGateway
		if strings.Contains(err.Error(), "between 5 and 500") {
			status = http.StatusBadRequest
		} else if strings.Contains(err.Error(), "not configured") {
			status = http.StatusServiceUnavailable
		}
		writeBillingCodeError(w, status, "CHECKOUT_FAILED", err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(res)
}

// HandleVerifyCreditCheckout verifies a Razorpay payment signature/capture and credits the workspace ledger.
func (c *BillingController) HandleVerifyCreditCheckout(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}
	if c.billingSvc == nil {
		writeBillingCodeError(w, http.StatusServiceUnavailable, "BILLING_UNAVAILABLE", "billing service unavailable")
		return
	}
	var req struct {
		OrderID   string `json:"razorpay_order_id"`
		PaymentID string `json:"razorpay_payment_id"`
		Signature string `json:"razorpay_signature"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.OrderID == "" || req.PaymentID == "" {
		writeBillingCodeError(w, http.StatusBadRequest, "INVALID_REQUEST", "razorpay_order_id and razorpay_payment_id are required")
		return
	}
	creditedUsd, err := c.billingSvc.VerifyCreditPayment(r.Context(), wsID, req.OrderID, req.PaymentID, req.Signature)
	if err != nil {
		writeBillingCodeError(w, http.StatusBadRequest, "VERIFICATION_FAILED", err.Error())
		return
	}
	c.invalidateWorkspaceBillingCache(r.Context(), wsID)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"verified":  true,
		"creditUsd": creditedUsd,
	})
}

// HandleGetCreditAutoTopUp reads the workspace's auto top-up configuration.
func (c *BillingController) HandleGetCreditAutoTopUp(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}
	if c.db == nil {
		http.Error(w, `{"error":"database service unavailable"}`, http.StatusServiceUnavailable)
		return
	}
	_, _, auto, err := c.db.GetCreditSummaryState(r.Context(), wsID)
	if err != nil {
		http.Error(w, `{"error":"failed reading auto top-up configuration"}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(auto)
}

// HandleUpdateCreditAutoTopUp updates prepaid credit auto top-up thresholds and limits.
func (c *BillingController) HandleUpdateCreditAutoTopUp(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}
	if c.db == nil {
		http.Error(w, `{"error":"database service unavailable"}`, http.StatusServiceUnavailable)
		return
	}
	var req struct {
		TeamID          string   `json:"teamId"`
		Enabled         bool     `json:"enabled"`
		ThresholdUsd    *float64 `json:"thresholdUsd"`
		AmountUsd       *float64 `json:"amountUsd"`
		MonthlyLimitUsd *float64 `json:"monthlyLimitUsd"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeBillingCodeError(w, http.StatusBadRequest, "INVALID_PAYLOAD", "invalid auto top-up payload")
		return
	}
	if req.ThresholdUsd != nil && (*req.ThresholdUsd < 1 || *req.ThresholdUsd > 1000) {
		writeBillingCodeError(w, http.StatusBadRequest, "INVALID_THRESHOLD", "thresholdUsd must be between 1 and 1000")
		return
	}
	if req.AmountUsd != nil && (*req.AmountUsd < 5 || *req.AmountUsd > 500) {
		writeBillingCodeError(w, http.StatusBadRequest, "INVALID_AMOUNT", "amountUsd must be between 5 and 500")
		return
	}
	updated, uErr := c.db.UpsertCreditAutoTopUp(r.Context(), wsID, req.Enabled, req.ThresholdUsd, req.AmountUsd, req.MonthlyLimitUsd)
	if uErr != nil {
		switch {
		case errors.Is(uErr, database.ErrNoPaymentMethodOnFile):
			writeBillingCodeError(w, http.StatusConflict, "NO_PAYMENT_METHOD", "Save a card before enabling auto top-up")
		case errors.Is(uErr, database.ErrAutoTopUpPending):
			writeBillingCodeError(w, http.StatusConflict, "AUTO_TOP_UP_PENDING", "A previous auto top-up charge is still pending")
		default:
			writeBillingCodeError(w, http.StatusInternalServerError, "UPDATE_FAILED", "failed saving auto top-up configuration")
		}
		return
	}
	c.invalidateWorkspaceBillingCache(r.Context(), wsID)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(updated)
}

// HandleCreateCreditPaymentMethodCheckout initiates a Razorpay card verification link for auto top-up.
func (c *BillingController) HandleCreateCreditPaymentMethodCheckout(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}
	if c.billingSvc == nil {
		writeBillingCodeError(w, http.StatusServiceUnavailable, "BILLING_UNAVAILABLE", "billing service unavailable")
		return
	}
	actorEmail, _ := auth.CallerEmail(r.Context())
	checkoutURL, err := c.billingSvc.CreateCreditPaymentMethodCheckout(r.Context(), wsID, actorEmail)
	if err != nil {
		status := http.StatusBadGateway
		if strings.Contains(err.Error(), "not configured") {
			status = http.StatusServiceUnavailable
		}
		writeBillingCodeError(w, status, "CARD_SETUP_FAILED", err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"url": checkoutURL})
}

// HandleRemoveCreditPaymentMethod clears any saved payment method and turns off auto top-up.
func (c *BillingController) HandleRemoveCreditPaymentMethod(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}
	if c.db == nil {
		http.Error(w, `{"error":"database service unavailable"}`, http.StatusServiceUnavailable)
		return
	}
	updated, uErr := c.db.ClearCreditPaymentMethod(r.Context(), wsID)
	if uErr != nil {
		if errors.Is(uErr, database.ErrAutoTopUpPending) {
			writeBillingCodeError(w, http.StatusConflict, "AUTO_TOP_UP_PENDING", "A previous auto top-up charge is still pending")
			return
		}
		writeBillingCodeError(w, http.StatusInternalServerError, "REMOVE_CARD_FAILED", "failed removing payment method")
		return
	}
	c.invalidateWorkspaceBillingCache(r.Context(), wsID)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(updated)
}

func resolveTrialConfigDefaults() (int, float64) {
	days := license.DefaultTrialDays
	if raw := strings.TrimSpace(os.Getenv("TRIAL_DAYS")); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v > 0 {
			days = v
		}
	}
	credits := float64(license.DefaultTrialReviews)
	if raw := strings.TrimSpace(os.Getenv("TRIAL_CREDITS_INCLUDED")); raw != "" {
		if v, err := strconv.ParseFloat(raw, 64); err == nil && v >= 0 {
			credits = v
		}
	}
	return days, credits
}

// HandleGetTrialTerms returns configured trial duration and included complimentary PR reviews.
func (c *BillingController) HandleGetTrialTerms(w http.ResponseWriter, r *http.Request) {
	days, credits := resolveTrialConfigDefaults()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"trialDays":                  days,
		"trialReviewCreditsIncluded": credits,
	})
}

func (c *BillingController) loadTrialStatusPayload(ctx context.Context, wsID uuid.UUID) (any, error) {
	if c == nil || c.db == nil {
		return nil, errors.New("database service unavailable")
	}
	cKey := "scandrix:v1:ws:" + wsID.String() + ":trial_status"
	if cached, ok := cache.GetJSON[database.WorkspaceTrialState](ctx, c.cache, cKey); ok {
		return &cached, nil
	}
	state, err := c.db.GetWorkspaceTrialState(ctx, wsID)
	if err != nil {
		return nil, err
	}
	if state == nil {
		return map[string]any{
			"valid":                       false,
			"subscriptionStatus":          "none",
			"trialReviewCreditsTotal":     0,
			"trialReviewCreditsUsed":      0,
			"trialReviewCreditsRemaining": 0,
			"trialUnlocks":                []any{},
		}, nil
	}
	cache.SetJSON(ctx, c.cache, cKey, state, 30*time.Second)
	return state, nil
}

// HandleGetTrialStatus returns the workspace's persisted trial status and milestone unlocks.
func (c *BillingController) HandleGetTrialStatus(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}
	if c.db == nil {
		http.Error(w, `{"error":"database service unavailable"}`, http.StatusServiceUnavailable)
		return
	}
	payload, err := c.loadTrialStatusPayload(r.Context(), wsID)
	if err != nil {
		http.Error(w, `{"error":"failed reading trial status"}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(payload)
}

// HandleConsumeTrialReviewCredit idempotently consumes 1 complimentary PR review credit for an active trial.
func (c *BillingController) HandleConsumeTrialReviewCredit(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}
	store := c.resolveTrialStore()
	if store == nil {
		http.Error(w, `{"error":"database service unavailable"}`, http.StatusServiceUnavailable)
		return
	}
	var req struct {
		UsageKey string `json:"usageKey"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"invalid request payload"}`, http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(req.UsageKey) == "" {
		http.Error(w, `{"error":"usageKey is required"}`, http.StatusBadRequest)
		return
	}
	allowed, reason, remaining, cErr := store.ConsumeTrialReviewCredit(r.Context(), wsID, req.UsageKey)
	if cErr != nil {
		http.Error(w, `{"error":"failed consuming trial review credit"}`, http.StatusInternalServerError)
		return
	}
	c.invalidateWorkspaceBillingCache(r.Context(), wsID)
	w.Header().Set("Content-Type", "application/json")
	if !allowed {
		w.WriteHeader(http.StatusPaymentRequired)
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"allowed":   allowed,
		"reason":    reason,
		"remaining": remaining,
	})
}

// HandleStartTrial initiates or returns the workspace's active trial state.
func (c *BillingController) HandleStartTrial(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}
	store := c.resolveTrialStore()
	if store == nil {
		http.Error(w, `{"error":"database service unavailable"}`, http.StatusServiceUnavailable)
		return
	}
	// Derive BYOK strictly from persisted DB configuration rather than client request payloads.
	hasBYOK, bErr := store.HasWorkspaceVerifiedBYOK(r.Context(), wsID)
	if bErr != nil {
		hasBYOK = false
	}
	days, credits := resolveTrialConfigDefaults()
	state, err := store.StartWorkspaceTrial(r.Context(), wsID, "teams_managed", days, credits, hasBYOK)
	if err != nil {
		http.Error(w, `{"error":"failed starting workspace trial"}`, http.StatusInternalServerError)
		return
	}
	if c.mailer != nil && c.db != nil && state != nil && state.Valid && state.SubscriptionStatus == "trial" {
		if claimed, claimErr := store.MarkWorkspaceTrialStartedEmailSent(r.Context(), wsID); claimErr == nil && claimed {
			ownerEmail, ownerName, orgName := resolveWorkspaceOwnerAndName(r.Context(), c.db, wsID)
			if ownerEmail == "" {
				ownerEmail = actorEmailFromContext(r.Context())
			}
			if ownerEmail != "" {
				if ownerName == "" {
					ownerName = emailLocalPart(ownerEmail)
				}
				var endDate time.Time
				if strings.TrimSpace(state.TrialEnd) != "" {
					if parsed, pErr := time.Parse(time.RFC3339, strings.TrimSpace(state.TrialEnd)); pErr == nil {
						endDate = parsed
					}
				}
				dashURL := normalizeMailBaseURL(c.appBaseURL) + "/cockpit"
				if mailErr := c.mailer.SendTrialStartedEmail(r.Context(), ownerEmail, templates.TrialStartedDetails{
					RecipientName:      ownerName,
					OrgName:            orgName,
					PlanTier:           "Teams Plan",
					TrialDays:          days,
					TrialEndDate:       endDate,
					IncludedCreditsUSD: credits,
					BYOK:               hasBYOK,
					DashboardURL:       dashURL,
				}); mailErr != nil {
					slog.Warn("billing.email.trial_started_failed", "workspace_id", wsID, "error", mailErr)
				}
			}
		}
	}
	c.invalidateWorkspaceBillingCache(r.Context(), wsID)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(state)
}

// HandleRecalculateTrialUnlocks evaluates milestone signals from DB truth and returns the updated trial state.
func (c *BillingController) HandleRecalculateTrialUnlocks(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}
	store := c.resolveTrialStore()
	if store == nil {
		http.Error(w, `{"error":"database service unavailable"}`, http.StatusServiceUnavailable)
		return
	}
	state, err := store.RecalculateWorkspaceTrialUnlocksFromDB(r.Context(), wsID)
	if err != nil {
		http.Error(w, `{"error":"failed recalculating trial unlocks"}`, http.StatusInternalServerError)
		return
	}
	c.invalidateWorkspaceBillingCache(r.Context(), wsID)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(state)
}

// HandleCreateManageBillingLink builds the live subscription/billing management URL for the workspace.
func (c *BillingController) HandleCreateManageBillingLink(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}
	base := strings.TrimRight(strings.TrimSpace(os.Getenv("APP_BASE_URL")), "/")
	targetURL := "/settings/subscription?workspaceId=" + wsID.String()
	if base != "" {
		targetURL = base + targetURL
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"url": targetURL})
}

// WebhookRoutes mounts public webhook receivers authenticated via HMAC signature.
func (c *BillingController) WebhookRoutes() chi.Router {
	r := chi.NewRouter()

	r.Get("/plans", c.HandleListPlans)
	r.Post("/", c.handleWebhook)
	r.Post("/razorpay", c.handleWebhook)
	r.Post("/webhooks/razorpay", c.handleWebhook)
	r.Post("/api/webhooks/razorpay", c.handleWebhook)
	r.Post("/webhook", c.handleWebhook)
	r.Post("/razorpay/webhook", c.handleWebhook)
	r.Post("/payment-failed", c.handlePaymentFailed)
	r.Post("/webhook/payment-failed", c.handlePaymentFailed)
	r.Post("/trial-expiring", c.handleTrialExpiring)
	r.Post("/webhook/trial-expiring", c.handleTrialExpiring)
	r.Post("/plan-changed", c.handlePlanChanged)
	r.Post("/webhook/plan-changed", c.handlePlanChanged)

	return r
}

func (c *BillingController) handleCreateOrder(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}

	var req dtos.CreateOrderDTO
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"invalid request payload"}`, http.StatusBadRequest)
		return
	}

	planTier := license.LicenseTier(req.Plan)
	if req.Plan == "" {
		planTier = license.TierTeam
	}
	normTier := license.NormalizeTier(planTier)
	if normTier != license.TierTeam {
		http.Error(w, `{"error":"only the self-serve Teams plan is available for checkout"}`, http.StatusBadRequest)
		return
	}

	qty := 1
	if req.Quantity < 0 || req.Quantity > 10000 {
		http.Error(w, `{"error":"quantity must be between 1 and 10000"}`, http.StatusBadRequest)
		return
	}
	if req.Quantity > 0 {
		qty = req.Quantity
	}

	idempotencyKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if idempotencyKey == "" {
		idempotencyKey = strings.TrimSpace(req.IdempotencyKey)
	}
	if len(idempotencyKey) > 128 {
		writeJSONError(w, r, http.StatusBadRequest, "Idempotency-Key exceeds 128 characters", nil)
		return
	}
	if c.billingSvc == nil {
		slog.Warn("Checkout blocked: billingSvc is nil", "workspace_id", wsID)
		writeBillingCodeError(w, http.StatusServiceUnavailable, "CHECKOUT_UNAVAILABLE", "Online checkout is temporarily unavailable while payment credentials are configured. Please retry shortly or contact support.")
		return
	}
	if ready, reason := c.billingSvc.CheckoutReadiness(); !ready {
		slog.Warn("Checkout blocked by billing credential configuration", "workspace_id", wsID, "reason", reason)
		writeBillingCodeError(w, http.StatusServiceUnavailable, "CHECKOUT_UNAVAILABLE", "Online checkout is temporarily unavailable while payment credentials are configured. Please retry shortly or contact support.")
		return
	}

	orderResp, err := c.billingSvc.CreateSubscriptionOrderWithIdempotency(r.Context(), wsID, normTier, req.Currency, req.BillingInterval, qty, req.CouponCode, idempotencyKey)
	if err != nil {
		slog.Error("Failed creating subscription order", "workspace_id", wsID, "plan", normTier, "currency", req.Currency, "quantity", qty, "error", err)
		errMsg := err.Error()
		lowerErr := strings.ToLower(errMsg)
		switch {
		case strings.Contains(lowerErr, "coupon") || strings.Contains(lowerErr, "minimum") || strings.Contains(lowerErr, "quantity") || strings.Contains(lowerErr, "idempotency"):
			writeJSONError(w, r, http.StatusBadRequest, errMsg, nil)
		case strings.Contains(lowerErr, "credentials not configured") || strings.Contains(lowerErr, "test credentials"):
			writeBillingCodeError(w, http.StatusServiceUnavailable, "CHECKOUT_UNAVAILABLE", "Online checkout is temporarily unavailable while payment credentials are configured. Please retry shortly or contact support.")
		case strings.Contains(lowerErr, "currency is not supported") || strings.Contains(lowerErr, "international") && strings.Contains(lowerErr, "not allowed"):
			writeBillingCodeError(w, http.StatusUnprocessableEntity, "CURRENCY_UNSUPPORTED", "This currency is not enabled for online card checkout yet. Switch currency to INR and try again.")
		case strings.Contains(lowerErr, "razorpay order creation failed (status 4"):
			if desc := extractSafeRazorpayErrorDescription(errMsg); desc != "" {
				writeBillingCodeError(w, http.StatusUnprocessableEntity, "PAYMENT_PROVIDER_REJECTED", desc)
			} else {
				writeBillingCodeError(w, http.StatusUnprocessableEntity, "PAYMENT_PROVIDER_REJECTED", "Checkout request could not be initialized. Try switching currency to INR or contact support.")
			}
		default:
			writeBillingCodeError(w, http.StatusInternalServerError, "CHECKOUT_ORDER_FAILED", "Failed creating subscription order. Please try again.")
		}
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(orderResp)
}

type subscriptionCancelLedger interface {
	MarkWorkspaceSubscriptionCancelled(ctx context.Context, wsID uuid.UUID, periodEnd *time.Time) (time.Time, error)
}

// HandleCancelSubscription processes a workspace's self-serve paid subscription cancellation request.
func (c *BillingController) HandleCancelSubscription(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || wsID == uuid.Nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}

	var req struct {
		Reason           string `json:"reason"`
		CancelAtCycleEnd *bool  `json:"cancelAtCycleEnd"`
	}
	if r.Body != nil {
		if decErr := json.NewDecoder(io.LimitReader(r.Body, 8192)).Decode(&req); decErr != nil && !errors.Is(decErr, io.EOF) {
			writeJSONError(w, r, http.StatusBadRequest, "invalid cancellation request payload", decErr)
			return
		}
	}
	cancelAtCycleEnd := true
	if req.CancelAtCycleEnd != nil {
		cancelAtCycleEnd = *req.CancelAtCycleEnd
	}

	actorEmail := ""
	if profile, ok := auth.AccountProfileFromContext(r.Context()); ok && profile != nil {
		actorEmail = strings.TrimSpace(profile.Email)
	}

	if c.billingSvc != nil && c.billingSvc.HasRepository() {
		res, cancelErr := c.billingSvc.CancelWorkspaceSubscription(r.Context(), wsID, actorEmail, req.Reason, cancelAtCycleEnd)
		if cancelErr != nil {
			if errors.Is(cancelErr, razorpay.ErrNoActivePaidSubscription) {
				writeJSONError(w, r, http.StatusBadRequest, "Workspace does not have an active paid subscription to cancel.", nil)
				return
			}
			slog.Error("Self-serve subscription cancellation failed", "workspace_id", wsID, "error", cancelErr)
			writeJSONError(w, r, http.StatusInternalServerError, "Failed cancelling workspace subscription", cancelErr)
			return
		}
		c.invalidateWorkspaceBillingCache(r.Context(), wsID)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(res)
		return
	}

	cancelStore, ok := c.repo.(subscriptionCancelLedger)
	if !ok || cancelStore == nil || c.repo == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "billing service unavailable", nil)
		return
	}
	currentPlan, planErr := c.repo.GetWorkspacePlanDetails(r.Context(), wsID)
	if planErr != nil || currentPlan == nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed querying workspace plan details", planErr)
		return
	}
	tierUpper := strings.ToUpper(strings.TrimSpace(currentPlan.PlanTier))
	if tierUpper == "" || tierUpper == "COMMUNITY" || tierUpper == "FREE" {
		writeJSONError(w, r, http.StatusBadRequest, "Workspace does not have an active paid subscription to cancel.", nil)
		return
	}
	var forcedEnd *time.Time
	if !cancelAtCycleEnd {
		now := time.Now().UTC()
		forcedEnd = &now
	}
	effectiveAt, mErr := cancelStore.MarkWorkspaceSubscriptionCancelled(r.Context(), wsID, forcedEnd)
	if mErr != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "Failed cancelling workspace subscription", mErr)
		return
	}
	c.invalidateWorkspaceBillingCache(r.Context(), wsID)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(razorpay.CancelSubscriptionResult{
		Success:          true,
		Status:           "cancelled",
		PlanTier:         tierUpper,
		EffectiveAt:      effectiveAt,
		CancelAtCycleEnd: cancelAtCycleEnd,
	})
}

func extractSafeRazorpayErrorDescription(errMsg string) string {
	idx := strings.Index(errMsg, "{")
	if idx < 0 {
		return ""
	}
	var parsed struct {
		Error struct {
			Description string `json:"description"`
		} `json:"error"`
	}
	if json.Unmarshal([]byte(errMsg[idx:]), &parsed) != nil {
		return ""
	}
	desc := strings.TrimSpace(parsed.Error.Description)
	if len(desc) > 180 {
		desc = desc[:180]
	}
	return desc
}

type billingCouponValidator interface {
	ValidateAndComputeCouponDiscount(ctx context.Context, wsID uuid.UUID, code, tier, currency string, subtotalMinor int64) (int64, *database.BillingCoupon, error)
}

// HandleValidateCoupon checks coupon validity and computes minor-unit discount for checkout previews.
func (c *BillingController) HandleValidateCoupon(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}
	var req dtos.ValidateCouponDTO
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid request payload", err)
		return
	}
	if strings.TrimSpace(req.CouponCode) == "" {
		writeJSONError(w, r, http.StatusBadRequest, "coupon_code is required", nil)
		return
	}
	if c.billingSvc == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "billing service unavailable", nil)
		return
	}
	var validator billingCouponValidator
	if v, ok := c.repo.(billingCouponValidator); ok {
		validator = v
	} else if c.db != nil {
		validator = c.db
	}
	if validator == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "coupon validation store unavailable", nil)
		return
	}

	planTier := license.LicenseTier(req.Plan)
	if strings.TrimSpace(req.Plan) == "" {
		planTier = license.TierTeam
	}
	qty := req.Quantity
	if qty <= 0 {
		qty = 1
	}
	normTier, curr, interval, unitAmount, subtotal, err := c.billingSvc.ResolvePlanSubtotal(r.Context(), planTier, req.Currency, req.BillingInterval, qty)
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, err.Error(), nil)
		return
	}
	discountMinor, coupon, err := validator.ValidateAndComputeCouponDiscount(r.Context(), wsID, req.CouponCode, string(normTier), curr, subtotal)
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, err.Error(), nil)
		return
	}
	finalMinor := subtotal - discountMinor
	if finalMinor < 100 {
		writeJSONError(w, r, http.StatusBadRequest, "discounted order amount must be at least 1.00 currency unit for checkout", nil)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"valid":            true,
		"coupon_code":      coupon.Code,
		"plan_tier":        string(normTier),
		"currency":         curr,
		"billing_interval": interval,
		"quantity":         qty,
		"unit_amount":      unitAmount,
		"subtotal_minor":   subtotal,
		"discount_minor":   discountMinor,
		"final_minor":      finalMinor,
	})
}

func (c *BillingController) handleVerifyPayment(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}

	var req dtos.VerifyPaymentDTO
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"invalid request payload"}`, http.StatusBadRequest)
		return
	}

	if req.OrderID == "" || req.PaymentID == "" {
		http.Error(w, `{"error":"razorpay_order_id and razorpay_payment_id are required"}`, http.StatusBadRequest)
		return
	}

	lic, err := c.billingSvc.VerifyAndUpgrade(r.Context(), wsID, razorpay.VerifyPaymentRequest{
		OrderID:        req.OrderID,
		PaymentID:      req.PaymentID,
		Signature:      req.Signature,
		PlanTier:       req.PlanTier,
		RecipientEmail: req.RecipientEmail,
		RecipientName:  req.RecipientName,
	})
	if err != nil {
		slog.Warn("Payment verification failed", "workspace_id", wsID, "order_id", req.OrderID, "error", err)
		if strings.Contains(strings.ToLower(err.Error()), "not found for workspace") || strings.Contains(strings.ToLower(err.Error()), "cross_tenant") {
			http.Error(w, `{"error":"forbidden: cross-tenant order swap detected"}`, http.StatusForbidden)
			return
		}
		http.Error(w, `{"error":"payment verification failed"}`, http.StatusBadRequest)
		return
	}

	c.invalidateWorkspaceBillingCache(r.Context(), wsID)

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"success":     true,
		"plan_tier":   lic.PlanTier,
		"total_seats": lic.TotalSeats,
		"expires_at":  lic.ExpiresAt,
	})
}

func (c *BillingController) handleCancelCheckout(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}
	if c.billingSvc == nil {
		http.Error(w, `{"error":"billing service unavailable"}`, http.StatusServiceUnavailable)
		return
	}

	var req dtos.CancelCheckoutDTO
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"invalid request payload"}`, http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(req.OrderID) == "" {
		http.Error(w, `{"error":"razorpay_order_id is required"}`, http.StatusBadRequest)
		return
	}

	actorEmail := actorEmailFromContext(r.Context())
	actorName := ""
	if profile, ok := auth.AccountProfileFromContext(r.Context()); ok && profile != nil {
		actorName = strings.TrimSpace(profile.DisplayName)
	}

	res, err := c.billingSvc.CancelCheckoutOrder(r.Context(), wsID, razorpay.CancelCheckoutRequest{
		OrderID:         req.OrderID,
		Reason:          req.Reason,
		PlanTier:        req.PlanTier,
		BillingInterval: req.BillingInterval,
		Quantity:        req.Quantity,
		RecipientEmail:  actorEmail,
		RecipientName:   actorName,
	})
	if err != nil {
		lowerErr := strings.ToLower(err.Error())
		if strings.Contains(lowerErr, "not found for workspace") {
			http.Error(w, `{"error":"billing order not found for workspace"}`, http.StatusNotFound)
			return
		}
		if strings.Contains(lowerErr, "required") {
			http.Error(w, `{"error":"valid razorpay_order_id is required"}`, http.StatusBadRequest)
			return
		}
		slog.Warn("Checkout cancellation recording failed", "workspace_id", wsID, "order_id", req.OrderID, "error", err)
		http.Error(w, `{"error":"failed recording checkout cancellation"}`, http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"success":          true,
		"order_id":         res.OrderID,
		"status":           res.Status,
		"email_sent":       res.EmailSent,
		"already_notified": res.AlreadyNotified,
	})
}

func (c *BillingController) loadWorkspacePlanPayload(ctx context.Context, wsID uuid.UUID) (*models.WorkspacePlanDetails, error) {
	if c == nil || c.repo == nil {
		return nil, errors.New("database service unavailable")
	}
	planDetails, err := c.repo.GetWorkspacePlanDetails(ctx, wsID)
	if err != nil || planDetails == nil {
		return nil, err
	}
	if c.limiter != nil {
		_, _, usedMin, _, exists := c.limiter.GetUsage(wsID)
		if exists && usedMin > planDetails.BurstTokensUsed {
			planDetails.BurstTokensUsed = usedMin
		}
	}
	return planDetails, nil
}

func (c *BillingController) loadOrgStatusPayload(ctx context.Context, wsID uuid.UUID) map[string]any {
	var ent *license.Entitlement
	if c != nil && c.resolver != nil {
		ent = c.resolver.Resolve(ctx, wsID)
	} else {
		ent = license.CommunityEntitlement()
	}
	subStatus := "active"
	if !ent.Valid {
		subStatus = "expired"
	}
	return map[string]any{
		"valid":              ent.Valid,
		"subscriptionStatus": subStatus,
		"plan":               string(ent.Tier),
	}
}

// BuildEntitlementSummary consolidates license status, plan details, trial state, and credit balance
// into one concurrent payload so callers do not need 4 separate HTTP round-trips.
func (c *BillingController) BuildEntitlementSummary(ctx context.Context, wsID uuid.UUID) map[string]any {
	var (
		wg          sync.WaitGroup
		orgStatus   map[string]any
		planDetails *models.WorkspacePlanDetails
		trialState  any
		creditBal   map[string]any
	)

	wg.Add(4)
	go func() {
		defer wg.Done()
		orgStatus = c.loadOrgStatusPayload(ctx, wsID)
	}()
	go func() {
		defer wg.Done()
		if p, err := c.loadWorkspacePlanPayload(ctx, wsID); err == nil {
			planDetails = p
		}
	}()
	go func() {
		defer wg.Done()
		if t, err := c.loadTrialStatusPayload(ctx, wsID); err == nil {
			trialState = t
		}
	}()
	go func() {
		defer wg.Done()
		if cb, err := c.buildCreditBalancePayload(ctx, wsID); err == nil {
			creditBal = cb
		}
	}()
	wg.Wait()

	return map[string]any{
		"orgStatus":     orgStatus,
		"workspacePlan": planDetails,
		"trialStatus":   trialState,
		"creditBalance": creditBal,
	}
}

// HandleGetEntitlementSummary serves combined org entitlement, plan details, trial status, and credit balance in 1 hop.
func (c *BillingController) HandleGetEntitlementSummary(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}

	summary := c.BuildEntitlementSummary(r.Context(), wsID)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(summary)
}

func (c *BillingController) handleGetPlan(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}

	if c.repo == nil {
		http.Error(w, `{"error":"database service unavailable"}`, http.StatusServiceUnavailable)
		return
	}

	planDetails, err := c.loadWorkspacePlanPayload(r.Context(), wsID)
	if err != nil || planDetails == nil {
		http.Error(w, `{"error":"failed querying workspace plan details"}`, http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(planDetails)
}

// HandleListPlans returns all active subscription plans from PostgreSQL.
func (c *BillingController) HandleListPlans(w http.ResponseWriter, r *http.Request) {
	if c.repo == nil {
		http.Error(w, `{"error":"database service unavailable"}`, http.StatusServiceUnavailable)
		return
	}

	plans, err := c.repo.ListPlanConfigurations(r.Context())
	if err != nil {
		slog.Error("Failed listing plan configurations", "error", err)
		http.Error(w, `{"error":"failed querying plans"}`, http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"success": true,
		"plans":   plans,
	})
}

// HandleWebhook exposes public billing webhook processing directly for routing.
func (c *BillingController) HandleWebhook(w http.ResponseWriter, r *http.Request) {
	c.handleWebhook(w, r)
}

type webhookOrderResolver interface {
	LookupBillingTransactionByOrderID(ctx context.Context, orderID string) (*models.BillingTransaction, error)
}

func (c *BillingController) handleWebhook(w http.ResponseWriter, r *http.Request) {
	signature := r.Header.Get("X-Razorpay-Signature")

	// Bound incoming payload size to 1MB to prevent memory exhaustion DoS (Master Rule 5.3)
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, `{"error":"payload too large or failed reading body"}`, http.StatusBadRequest)
		return
	}

	// 1. Verify cryptographic signature first (fail-closed)
	verified := false
	if c.billingSvc != nil {
		verified = c.billingSvc.VerifyWebhookSignature(body, signature)
	} else {
		verified = c.verifyBillingSignature(r, body)
	}
	if !verified {
		slog.Warn("Razorpay webhook verification rejected: invalid signature")
		http.Error(w, `{"error":"unauthorized webhook delivery"}`, http.StatusUnauthorized)
		return
	}

	// 1b. Resolve deterministic event ID (falling back to SHA-256 of verified body if header omitted).
	eventID := strings.TrimSpace(r.Header.Get("X-Razorpay-Event-Id"))
	if eventID == "" {
		sum := sha256.Sum256(body)
		eventID = "sha256:" + hex.EncodeToString(sum[:])
	}

	// 2. Prepare verified webhook: resolve true workspace from stored order and sanitize PII
	var wsID uuid.UUID
	sanitizedBody := body
	if c.billingSvc != nil {
		var prepErr error
		wsID, sanitizedBody, prepErr = c.billingSvc.PrepareVerifiedWebhook(r.Context(), body)
		if prepErr != nil {
			if resolver, ok := c.repo.(webhookOrderResolver); ok && !c.billingSvc.HasRepository() {
				var hdr struct {
					Payload struct {
						Payment struct {
							Entity struct {
								OrderID string `json:"order_id"`
							} `json:"entity"`
						} `json:"payment"`
						Order struct {
							Entity struct {
								ID string `json:"id"`
							} `json:"entity"`
						} `json:"order"`
					} `json:"payload"`
				}
				_ = json.Unmarshal(body, &hdr)
				orderID := strings.TrimSpace(hdr.Payload.Payment.Entity.OrderID)
				if orderID == "" {
					orderID = strings.TrimSpace(hdr.Payload.Order.Entity.ID)
				}
				if orderID != "" {
					if tx, lkErr := resolver.LookupBillingTransactionByOrderID(r.Context(), orderID); lkErr == nil && tx != nil && tx.WorkspaceID != uuid.Nil {
						wsID = tx.WorkspaceID
						prepErr = nil
					}
				}
			}
		}
		if prepErr != nil {
			slog.Warn("Failed to resolve webhook order from database", "event_id", eventID, "error", prepErr)
			if c.repo != nil {
				http.Error(w, `{"error":"unrecognized billing order"}`, http.StatusUnprocessableEntity)
				return
			}
		}
	}
	if c.repo != nil && wsID == uuid.Nil {
		slog.Warn("Rejected webhook without database-verified workspace identity", "event_id", eventID)
		http.Error(w, `{"error":"unrecognized billing order"}`, http.StatusUnprocessableEntity)
		return
	}

	// 3. Atomically deduplicate webhook event_id and persist billing event into outbox.
	if c.repo != nil {
		var outboxRecord *models.OutboxRecord
		if wsID != uuid.Nil {
			outboxID := uuid.NewSHA1(uuid.NameSpaceOID, sanitizedBody)
			outboxRecord = &models.OutboxRecord{
				ID:          outboxID,
				WorkspaceID: wsID,
				EventType:   "billing.razorpay.webhook",
				Payload:     sanitizedBody,
			}
		}
		if exactRepo, isDirectRepo := c.repo.(*database.Repository); isDirectRepo {
			inserted, err := exactRepo.EnqueueVerifiedWebhookTx(r.Context(), eventID, "", "razorpay_webhook", outboxRecord)
			if err != nil {
				slog.Error("Failed to atomically deduplicate and enqueue billing webhook", "workspace_id", wsID, "event_id", eventID, "error", err)
				http.Error(w, `{"error":"storage service unavailable"}`, http.StatusServiceUnavailable)
				return
			}
			if !inserted {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"status":"already_processed"}`))
				return
			}
		} else {
			inserted, err := c.repo.RecordWebhookEvent(r.Context(), eventID, "", "razorpay_webhook")
			if err != nil {
				slog.Error("Failed to record billing webhook deduplication event", "workspace_id", wsID, "event_id", eventID, "error", err)
				http.Error(w, `{"error":"storage service unavailable"}`, http.StatusServiceUnavailable)
				return
			}
			if !inserted {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"status":"already_processed"}`))
				return
			}
			if outboxRecord != nil {
				if err := c.repo.InsertOutboxEvent(r.Context(), outboxRecord); err != nil {
					if compensable, ok := c.repo.(interface{ DeleteWebhookEvent(context.Context, string) error }); ok {
						_ = compensable.DeleteWebhookEvent(r.Context(), eventID)
					}
					slog.Error("Failed to record billing webhook in outbox", "workspace_id", wsID, "error", err)
					http.Error(w, `{"error":"storage service unavailable"}`, http.StatusServiceUnavailable)
					return
				}
			}
		}
	}

	// 4. Immediately acknowledge webhook with HTTP 200 to prevent Razorpay delivery timeouts
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"status":"accepted"}`))

	// 5. Asynchronously process the verified payment upgrade off the HTTP thread with bounded concurrency
	select {
	case c.sem <- struct{}{}:
		go func(payload []byte) {
			defer func() { <-c.sem }()
			defer func() {
				if r := recover(); r != nil {
					slog.Error("Asynchronous Razorpay webhook processing panicked", "panic", r)
				}
			}()
			if c.billingSvc != nil {
				asyncCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				if err := c.billingSvc.ProcessVerifiedWebhook(asyncCtx, payload); err != nil {
					slog.Error("Asynchronous Razorpay webhook processing failed", "error", err)
				} else if wsID != uuid.Nil {
					c.invalidateWorkspaceBillingCache(asyncCtx, wsID)
				}
			}
		}(sanitizedBody)
	default:
		slog.Warn("Billing webhook worker pool saturated; relying on transactional outbox relay for asynchronous processing", "workspace_id", wsID)
	}
}

func (c *BillingController) verifyBillingSignature(r *http.Request, body []byte) bool {
	secret := c.billingWebhookSecret
	if secret == "" {
		slog.Error("Billing webhook secret is not configured — rejecting webhook")
		return false
	}

	sigHeader := r.Header.Get("X-ScanDrix-Signature")
	if sigHeader == "" {
		sigHeader = r.Header.Get("X-Billing-Signature")
	}
	if sigHeader == "" {
		sigHeader = r.Header.Get("X-Signature")
	}
	if sigHeader == "" {
		sigHeader = r.Header.Get("X-Razorpay-Signature")
	}
	if sigHeader == "" {
		return false
	}

	sig := strings.TrimPrefix(sigHeader, "sha256=")
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	expectedMAC := hex.EncodeToString(mac.Sum(nil))

	return subtle.ConstantTimeCompare([]byte(sig), []byte(expectedMAC)) == 1
}

func (c *BillingController) handlePaymentFailed(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, `{"error":"payload too large or failed reading body"}`, http.StatusBadRequest)
		return
	}

	if !c.verifyBillingSignature(r, body) {
		http.Error(w, `{"error":"invalid billing signature"}`, http.StatusUnauthorized)
		return
	}

	var payload PaymentFailedWebhookPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		http.Error(w, `{"error":"invalid json payload"}`, http.StatusBadRequest)
		return
	}

	targetID := payload.WorkspaceID
	if targetID == "" {
		targetID = payload.OrganizationID
	}
	if targetID == "" {
		http.Error(w, `{"error":"missing organizationId or workspaceId"}`, http.StatusBadRequest)
		return
	}

	var wsID uuid.UUID
	if parsed, err := uuid.Parse(targetID); err == nil {
		wsID = parsed
	}

	if c.repo != nil && wsID != uuid.Nil {
		if err := c.repo.InsertOutboxEvent(r.Context(), &models.OutboxRecord{
			ID:          uuid.New(),
			WorkspaceID: wsID,
			EventType:   "billing.payment_failed",
			Payload:     body,
		}); err != nil {
			// Fail closed: acknowledging now would drop the event permanently.
			// 5xx makes the provider redeliver the webhook.
			slog.Error("Failed to enqueue billing outbox event",
				"event_type", "billing.payment_failed", "workspace_id", wsID, "error", err)
			http.Error(w, `{"error":"failed to record billing event"}`, http.StatusInternalServerError)
			return
		}
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"status":"ok"}`))
}

func (c *BillingController) handleTrialExpiring(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, `{"error":"payload too large or failed reading body"}`, http.StatusBadRequest)
		return
	}

	if !c.verifyBillingSignature(r, body) {
		http.Error(w, `{"error":"invalid billing signature"}`, http.StatusUnauthorized)
		return
	}

	var payload TrialExpiringWebhookPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		http.Error(w, `{"error":"invalid json payload"}`, http.StatusBadRequest)
		return
	}

	targetID := payload.WorkspaceID
	if targetID == "" {
		targetID = payload.OrganizationID
	}
	if targetID == "" {
		http.Error(w, `{"error":"missing organizationId or workspaceId"}`, http.StatusBadRequest)
		return
	}

	var wsID uuid.UUID
	if parsed, err := uuid.Parse(targetID); err == nil {
		wsID = parsed
	}

	if c.repo != nil && wsID != uuid.Nil {
		if err := c.repo.InsertOutboxEvent(r.Context(), &models.OutboxRecord{
			ID:          uuid.New(),
			WorkspaceID: wsID,
			EventType:   "billing.trial_expiring",
			Payload:     body,
		}); err != nil {
			// Fail closed: acknowledging now would drop the event permanently.
			// 5xx makes the provider redeliver the webhook.
			slog.Error("Failed to enqueue billing outbox event",
				"event_type", "billing.trial_expiring", "workspace_id", wsID, "error", err)
			http.Error(w, `{"error":"failed to record billing event"}`, http.StatusInternalServerError)
			return
		}
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"status":"ok"}`))
}

func (c *BillingController) handlePlanChanged(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, `{"error":"payload too large or failed reading body"}`, http.StatusBadRequest)
		return
	}

	if !c.verifyBillingSignature(r, body) {
		http.Error(w, `{"error":"invalid billing signature"}`, http.StatusUnauthorized)
		return
	}

	var payload PlanChangedWebhookPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		http.Error(w, `{"error":"invalid json payload"}`, http.StatusBadRequest)
		return
	}

	targetID := payload.WorkspaceID
	if targetID == "" {
		targetID = payload.OrganizationID
	}
	if targetID == "" {
		http.Error(w, `{"error":"missing organizationId or workspaceId"}`, http.StatusBadRequest)
		return
	}

	var wsID uuid.UUID
	if parsed, err := uuid.Parse(targetID); err == nil {
		wsID = parsed
	}

	// Normalize plan tier and determine rule limits
	tier := license.NormalizeTier(license.LicenseTier(payload.PlanType))
	maxRules := license.MaxCustomRulesForPlan(tier, false)

	disabledCount := 0
	if c.repo != nil && wsID != uuid.Nil {
		eventID := strings.TrimSpace(r.Header.Get("X-Webhook-Event-Id"))
		if eventID == "" {
			sum := sha256.Sum256(body)
			eventID = "plan_changed:" + hex.EncodeToString(sum[:])
		}
		inserted, dedupErr := c.repo.RecordWebhookEvent(r.Context(), eventID, "", "billing.plan_changed")
		if dedupErr != nil {
			http.Error(w, `{"error":"storage service unavailable"}`, http.StatusServiceUnavailable)
			return
		}
		if !inserted {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"already_processed"}`))
			return
		}

		// Sync custom rules quota
		var err error
		disabledCount, err = c.repo.SyncRulesWithPlanLimit(r.Context(), wsID, maxRules)
		if err != nil {
			slog.Error("Failed syncing rules with plan limit in billing webhook", "workspace_id", wsID, "error", err)
		}

		// Update workspace license tier in database
		maxSeats := license.GetPlanQuota(tier).MaxSeats
		expiresAt := time.Now().UTC().AddDate(1, 0, 0)
		features := []string{"automated_reviews", "custom_rules_10", "plugins_3", "unlimited_repos", "unlimited_users", "byok_encryption"}
		if tier == license.TierTeam {
			features = []string{"automated_reviews", "custom_rules", "global_rule_sources", "plugins_unlimited", "unlimited_repos", "unlimited_users", "byok_encryption", "scandrix_credits", "custom_agents", "business_logic_validation", "heavy_mode", "ultra_review", "dora_metrics"}
		} else if tier == license.TierEnterprise {
			features = []string{"automated_reviews", "custom_rules", "global_rule_sources", "plugins_unlimited", "unlimited_repos", "unlimited_users", "byok_encryption", "scandrix_credits", "custom_agents", "business_logic_validation", "heavy_mode", "ultra_review", "dora_metrics", "saml_sso", "scim_provisioning", "audit_log_cef", "air_gapped"}
		}
		planName := strings.ToUpper(strings.TrimSpace(payload.PlanType))
		if planName == "" {
			planName = string(tier)
		}
		_ = c.repo.UpgradeWorkspacePlan(r.Context(), wsID, planName, maxSeats, expiresAt, features)
		c.invalidateWorkspaceBillingCache(r.Context(), wsID)
		if tier != license.TierCommunity {
			if c.db != nil {
				_ = c.db.MarkWorkspaceTrialConverted(r.Context(), wsID)
			}
			if c.mailer != nil {
				ownerEmail, ownerName, orgName := resolveWorkspaceOwnerAndName(r.Context(), c.repo, wsID)
				if ownerEmail != "" {
					if ownerName == "" {
						ownerName = emailLocalPart(ownerEmail)
					}
					quota := license.GetPlanQuota(tier)
					allocatedModels := license.GetAllocatedModelsList(tier)
					if mailErr := c.mailer.SendSubscriptionWelcomeEmail(
						r.Context(), ownerEmail, ownerName, orgName, string(tier),
						quota.MonthlyTokens, allocatedModels, normalizeMailBaseURL(c.appBaseURL),
					); mailErr != nil {
						slog.Warn("billing.email.plan_changed_welcome_failed", "workspace_id", wsID, "error", mailErr)
					}
				}
			}
		}

		// Record deterministic outbox event
		if err := c.repo.InsertOutboxEvent(r.Context(), &models.OutboxRecord{
			ID:          uuid.NewSHA1(uuid.NameSpaceOID, body),
			WorkspaceID: wsID,
			EventType:   "billing.plan_changed",
			Payload:     body,
		}); err != nil {
			// Fail closed: acknowledging now would drop the event permanently.
			// 5xx makes the provider redeliver the webhook.
			slog.Error("Failed to enqueue billing outbox event",
				"event_type", "billing.plan_changed", "workspace_id", wsID, "error", err)
			http.Error(w, `{"error":"failed to record billing event"}`, http.StatusInternalServerError)
			return
		}
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status":         "ok",
		"rules_synced":   true,
		"disabled_rules": disabledCount,
	})
}

type billingDowngradeLedger interface {
	ScheduleWorkspaceDowngrade(ctx context.Context, wsID uuid.UUID, targetTier string, effectiveAt time.Time) error
	DowngradeWorkspacePlanWithCredit(ctx context.Context, wsID uuid.UUID, planTier string, maxSeats int, expiresAt time.Time, features []string, orderID, paymentID string, deltaCreditsUSD int, reason string) error
}

type downgradeCalculation struct {
	normCurrent     license.LicenseTier
	normTarget      license.LicenseTier
	targetConfig    *models.PlanConfiguration
	proration       dtos.ProrationResultDTO
	deltaCreditsUSD int
}

func computeDowngradeProration(currentPlan *models.WorkspacePlanDetails, targetPlanRaw, currencyRaw string, plans []models.PlanConfiguration, now time.Time) (*downgradeCalculation, int, string) {
	if currentPlan == nil {
		return nil, http.StatusInternalServerError, "failed querying workspace plan details"
	}

	trimmedTarget := strings.TrimSpace(targetPlanRaw)
	if trimmedTarget == "" {
		trimmedTarget = string(license.TierCommunity)
	}
	if !license.IsRecognizedTier(trimmedTarget) {
		return nil, http.StatusBadRequest, "invalid target plan tier"
	}

	normCurrent := license.NormalizeTier(license.LicenseTier(currentPlan.PlanTier))
	normTarget := license.NormalizeTier(license.LicenseTier(trimmedTarget))

	if license.TierRank(normCurrent) == 0 {
		return nil, http.StatusBadRequest, "workspace is already on the free Community plan"
	}
	if currentPlan.IsExpired || strings.EqualFold(currentPlan.SubscriptionStatus, "EXPIRED") || currentPlan.ExpiresAt.IsZero() || !currentPlan.ExpiresAt.After(now) {
		return nil, http.StatusBadRequest, "active unpaid or expired subscription cannot be downgraded for proration"
	}
	if license.TierRank(normTarget) >= license.TierRank(normCurrent) {
		return nil, http.StatusBadRequest, "target_plan must be strictly lower than current plan tier"
	}

	currency := strings.ToUpper(strings.TrimSpace(currencyRaw))
	if currency != "USD" {
		currency = "INR"
	}

	var currentRate, targetRate float64
	var currentUSD, targetUSD int64
	var targetConfig *models.PlanConfiguration
	for i := range plans {
		p := &plans[i]
		pTier := license.NormalizeTier(license.LicenseTier(p.Tier))
		if pTier == normCurrent {
			currentUSD = p.AmountUSD
			if currency == "USD" {
				currentRate = float64(p.AmountUSD) / 100.0
			} else {
				currentRate = float64(p.AmountINR) / 100.0
			}
		}
		if pTier == normTarget {
			targetUSD = p.AmountUSD
			targetConfig = p
			if currency == "USD" {
				targetRate = float64(p.AmountUSD) / 100.0
			} else {
				targetRate = float64(p.AmountINR) / 100.0
			}
		}
	}

	totalCycleDays := 30
	duration := currentPlan.ExpiresAt.Sub(now)
	daysRemaining := int(duration.Hours() / 24)
	if daysRemaining > 31 {
		totalCycleDays = 365
	}

	var proratedCredit float64
	if daysRemaining > 0 && currentRate > targetRate {
		dailyDiff := (currentRate - targetRate) / float64(totalCycleDays)
		proratedCredit = math.Round(dailyDiff*float64(daysRemaining)*100) / 100
	}

	deltaCreditsUSD := 0
	if daysRemaining > 0 && currentUSD > targetUSD {
		usdDiff := float64(currentUSD - targetUSD)
		deltaCreditsUSD = int(math.Round((usdDiff / float64(totalCycleDays)) * float64(daysRemaining)))
	}

	return &downgradeCalculation{
		normCurrent:  normCurrent,
		normTarget:   normTarget,
		targetConfig: targetConfig,
		proration: dtos.ProrationResultDTO{
			CurrentPlan:          string(normCurrent),
			TargetPlan:           string(normTarget),
			Currency:             currency,
			CurrentPlanRate:      currentRate,
			TargetPlanRate:       targetRate,
			TotalCycleDays:       totalCycleDays,
			DaysRemaining:        daysRemaining,
			ProratedCreditAmount: proratedCredit,
			CreditBalanceApplied: proratedCredit,
			NextBillingDate:      currentPlan.ExpiresAt,
			ImmediateEffect:      true,
		},
		deltaCreditsUSD: deltaCreditsUSD,
	}, 0, ""
}

func (c *BillingController) handleCalculateDowngradeProration(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}

	if c.repo == nil {
		http.Error(w, `{"error":"database service unavailable"}`, http.StatusServiceUnavailable)
		return
	}

	var req dtos.CalculateDowngradeDTO
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"invalid request payload"}`, http.StatusBadRequest)
		return
	}

	currentPlan, err := c.repo.GetWorkspacePlanDetails(r.Context(), wsID)
	if err != nil || currentPlan == nil {
		http.Error(w, `{"error":"failed querying workspace plan details"}`, http.StatusInternalServerError)
		return
	}

	plans, _ := c.repo.ListPlanConfigurations(r.Context())
	calc, errCode, errMsg := computeDowngradeProration(currentPlan, req.TargetPlan, req.Currency, plans, time.Now().UTC())
	if errCode != 0 {
		writeJSONError(w, r, errCode, errMsg, nil)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(calc.proration)
}

func (c *BillingController) handleConfirmDowngrade(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}

	if c.repo == nil {
		http.Error(w, `{"error":"database service unavailable"}`, http.StatusServiceUnavailable)
		return
	}

	var req dtos.ConfirmDowngradeDTO
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"invalid request payload"}`, http.StatusBadRequest)
		return
	}

	currentPlan, err := c.repo.GetWorkspacePlanDetails(r.Context(), wsID)
	if err != nil || currentPlan == nil {
		http.Error(w, `{"error":"failed querying workspace plan details"}`, http.StatusInternalServerError)
		return
	}

	now := time.Now().UTC()
	plans, _ := c.repo.ListPlanConfigurations(r.Context())
	calc, errCode, errMsg := computeDowngradeProration(currentPlan, req.TargetPlan, "", plans, now)
	if errCode != 0 {
		writeJSONError(w, r, errCode, errMsg, nil)
		return
	}

	targetTier := string(calc.normTarget)
	expiresAt := currentPlan.ExpiresAt
	ledgerStore, hasLedgerStore := c.repo.(billingDowngradeLedger)

	if !req.ImmediateEffect {
		if !hasLedgerStore {
			writeJSONError(w, r, http.StatusServiceUnavailable, "scheduled downgrade store unavailable", nil)
			return
		}
		if err := ledgerStore.ScheduleWorkspaceDowngrade(r.Context(), wsID, targetTier, expiresAt); err != nil {
			slog.Error("Failed scheduling period-end plan downgrade", "workspace_id", wsID, "target_plan", targetTier, "error", err)
			writeJSONError(w, r, http.StatusInternalServerError, "failed scheduling plan downgrade", err)
			return
		}
		c.invalidateWorkspaceBillingCache(r.Context(), wsID)

		outboxPayload, _ := json.Marshal(map[string]any{
			"workspace_id":  wsID.String(),
			"previous_plan": currentPlan.PlanTier,
			"new_plan":      targetTier,
			"effective_at":  expiresAt,
			"reason":        req.Reason,
			"scheduled_at":  now,
		})
		_ = c.repo.InsertOutboxEvent(r.Context(), &models.OutboxRecord{
			ID:          uuid.New(),
			WorkspaceID: wsID,
			EventType:   "billing.plan_downgrade_scheduled",
			Payload:     outboxPayload,
		})

		resp := dtos.ConfirmDowngradeResponse{
			Success:              true,
			NewPlanTier:          targetTier,
			CreditBalanceAdded:   0,
			Currency:             calc.proration.Currency,
			Message:              "Scheduled plan downgrade to " + targetTier + " effective at period end.",
			EffectiveAt:          expiresAt,
			NextBillingDate:      expiresAt,
			NewTotalSeats:        currentPlan.TotalSeats,
			NewMonthlyTokenLimit: currentPlan.MonthlyTokenLimit,
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
		return
	}

	maxSeats := license.GetPlanQuota(calc.normTarget).MaxSeats
	monthlyTokens := license.GetPlanQuota(calc.normTarget).MonthlyTokens
	features := []string{"automated_reviews", "custom_rules_10", "plugins_3", "unlimited_repos", "unlimited_users", "byok_encryption", "unconditional_auto_approve", "issues_tracker"}

	if calc.targetConfig != nil {
		maxSeats = calc.targetConfig.MaxSeats
		monthlyTokens = calc.targetConfig.MonthlyTokens
		if len(calc.targetConfig.FeaturesEnabled) > 0 {
			features = calc.targetConfig.FeaturesEnabled
		}
	}

	if hasLedgerStore {
		prorationCycleID := fmt.Sprintf("prorate-%s-%s-%s", wsID.String(), targetTier, expiresAt.UTC().Format("20060102150405"))
		reason := fmt.Sprintf("Prorated credit from %s -> %s downgrade", calc.normCurrent, targetTier)
		if err := ledgerStore.DowngradeWorkspacePlanWithCredit(r.Context(), wsID, targetTier, maxSeats, expiresAt, features, prorationCycleID, prorationCycleID, calc.deltaCreditsUSD, reason); err != nil {
			slog.Error("Failed executing plan downgrade with proration credit", "workspace_id", wsID, "target_plan", targetTier, "error", err)
			http.Error(w, `{"error":"failed executing plan downgrade"}`, http.StatusInternalServerError)
			return
		}
	} else if err := c.repo.UpgradeWorkspacePlan(r.Context(), wsID, targetTier, maxSeats, expiresAt, features); err != nil {
		slog.Error("Failed executing plan downgrade", "workspace_id", wsID, "target_plan", targetTier, "error", err)
		http.Error(w, `{"error":"failed executing plan downgrade"}`, http.StatusInternalServerError)
		return
	}
	c.invalidateWorkspaceBillingCache(r.Context(), wsID)

	maxRules := license.MaxCustomRulesForPlan(calc.normTarget, false)
	_, _ = c.repo.SyncRulesWithPlanLimit(r.Context(), wsID, maxRules)

	outboxPayload, _ := json.Marshal(map[string]any{
		"workspace_id":          wsID.String(),
		"previous_plan":         currentPlan.PlanTier,
		"new_plan":              targetTier,
		"prorated_credit_added": calc.proration.ProratedCreditAmount,
		"prorated_credits_usd":  calc.deltaCreditsUSD,
		"currency":              calc.proration.Currency,
		"reason":                req.Reason,
		"downgraded_at":         now,
	})
	_ = c.repo.InsertOutboxEvent(r.Context(), &models.OutboxRecord{
		ID:          uuid.New(),
		WorkspaceID: wsID,
		EventType:   "billing.plan_downgraded",
		Payload:     outboxPayload,
	})

	resp := dtos.ConfirmDowngradeResponse{
		Success:              true,
		NewPlanTier:          targetTier,
		CreditBalanceAdded:   calc.proration.ProratedCreditAmount,
		Currency:             calc.proration.Currency,
		Message:              "Successfully downgraded plan to " + targetTier + ". Prorated credit balance has been credited to your workspace account.",
		EffectiveAt:          now,
		NextBillingDate:      expiresAt,
		NewTotalSeats:        maxSeats,
		NewMonthlyTokenLimit: monthlyTokens,
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

type billingInvoiceReader interface {
	ListBillingInvoices(ctx context.Context, wsID uuid.UUID) ([]models.BillingTransaction, error)
	GetBillingInvoice(ctx context.Context, wsID uuid.UUID, idOrOrder string) (*models.BillingTransaction, error)
}

type billingInvoiceDTO struct {
	ID              string  `json:"id"`
	InvoiceNumber   string  `json:"invoiceNumber"`
	Date            string  `json:"date"`
	PeriodStart     string  `json:"periodStart"`
	PeriodEnd       string  `json:"periodEnd"`
	Quantity        int     `json:"quantity"`
	UnitPrice       float64 `json:"unitPrice"`
	Amount          float64 `json:"amount"`
	SubtotalAmount  float64 `json:"subtotalAmount"`
	Currency        string  `json:"currency"`
	Status          string  `json:"status"`
	TaxAmount       float64 `json:"taxAmount"`
	TaxRatePercent  float64 `json:"taxRatePercent"`
	CustomerName    string  `json:"customerName"`
	CustomerEmail   string  `json:"customerEmail,omitempty"`
	PlanTier        string  `json:"planTier,omitempty"`
	BillingInterval string  `json:"billingInterval,omitempty"`
	Description     string  `json:"description,omitempty"`
	OrderID         string  `json:"orderId,omitempty"`
	PaymentID       string  `json:"paymentId,omitempty"`
	Provider        string  `json:"provider,omitempty"`
	DownloadURL     string  `json:"downloadUrl"`
}

func formatInvoiceLineDescription(tx models.BillingTransaction) string {
	tier := strings.TrimSpace(tx.PlanTier)
	interval := strings.TrimSpace(tx.BillingInterval)
	switch strings.ToUpper(tier) {
	case "", "CREDITS", "CREDIT_PACK", "TOPUP":
		if strings.Contains(strings.ToUpper(tier), "CREDIT") || strings.EqualFold(tier, "TOPUP") {
			return "ScanDrix AI Review Credits Top-up"
		}
		return "ScanDrix AI Workspace Subscription"
	default:
		if interval == "" {
			interval = "monthly"
		}
		return fmt.Sprintf("ScanDrix %s Plan (%s)", strings.ToUpper(tier), strings.ToLower(interval))
	}
}

func mapBillingTxToInvoiceDTO(tx models.BillingTransaction, customerName, customerEmail string) billingInvoiceDTO {
	curr := strings.ToUpper(strings.TrimSpace(tx.Currency))
	if curr != "USD" {
		curr = "INR"
	}
	majorAmount := math.Round(float64(tx.Amount)) / 100.0
	taxRate := 0.0
	taxAmount := 0.0
	if curr == "INR" {
		taxRate = 18.0
		taxAmount = math.Round((majorAmount-(majorAmount/1.18))*100) / 100
	}
	subtotalAmount := math.Round((majorAmount-taxAmount)*100) / 100

	status := strings.ToLower(strings.TrimSpace(tx.Status))
	switch status {
	case "paid", "captured":
		status = "paid"
	case "failed", "refunded", "disputed":
		status = "failed"
	default:
		status = "pending"
	}

	invoiceNum := strings.TrimSpace(tx.Receipt)
	if invoiceNum == "" {
		suffix := tx.OrderID
		if len(suffix) > 8 {
			suffix = suffix[len(suffix)-8:]
		}
		if suffix == "" {
			suffix = tx.ID.String()[:8]
		}
		invoiceNum = "INV-" + tx.CreatedAt.UTC().Format("2006") + "-" + strings.ToUpper(suffix)
	}

	periodStart := tx.CreatedAt.UTC()
	periodEnd := periodStart.AddDate(0, 1, 0)
	if strings.EqualFold(tx.BillingInterval, "annual") || strings.EqualFold(tx.BillingInterval, "yearly") {
		periodEnd = periodStart.AddDate(1, 0, 0)
	}

	interval := strings.TrimSpace(tx.BillingInterval)
	if interval == "" {
		interval = "monthly"
	}
	provider := strings.TrimSpace(tx.Provider)
	if provider == "" {
		provider = "Razorpay"
	}

	qty := tx.Quantity
	if qty <= 0 {
		qty = 1
	}
	unitPrice := math.Round((subtotalAmount/float64(qty))*100) / 100

	return billingInvoiceDTO{
		ID:              tx.ID.String(),
		InvoiceNumber:   invoiceNum,
		Date:            periodStart.Format(time.RFC3339),
		PeriodStart:     periodStart.Format(time.RFC3339),
		PeriodEnd:       periodEnd.Format(time.RFC3339),
		Quantity:        qty,
		UnitPrice:       unitPrice,
		Amount:          majorAmount,
		SubtotalAmount:  subtotalAmount,
		Currency:        curr,
		Status:          status,
		TaxAmount:       taxAmount,
		TaxRatePercent:  taxRate,
		CustomerName:    customerName,
		CustomerEmail:   customerEmail,
		PlanTier:        strings.TrimSpace(tx.PlanTier),
		BillingInterval: interval,
		Description:     formatInvoiceLineDescription(tx),
		OrderID:         tx.OrderID,
		PaymentID:       tx.PaymentID,
		Provider:        provider,
		DownloadURL:     fmt.Sprintf("/api/v1/billing/invoices/%s/pdf", tx.ID.String()),
	}
}

func (c *BillingController) handleListInvoices(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || wsID == uuid.Nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}
	reader, ok := c.repo.(billingInvoiceReader)
	if !ok || reader == nil {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("[]"))
		return
	}
	txs, err := reader.ListBillingInvoices(r.Context(), wsID)
	if err != nil {
		slog.Error("Failed listing billing invoices", "workspace_id", wsID, "error", err)
		http.Error(w, `{"error":"failed loading invoices"}`, http.StatusInternalServerError)
		return
	}
	ownerEmail, _, orgName := resolveWorkspaceOwnerAndName(r.Context(), c.repo, wsID)
	out := make([]billingInvoiceDTO, 0, len(txs))
	for _, tx := range txs {
		out = append(out, mapBillingTxToInvoiceDTO(tx, orgName, ownerEmail))
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

func (c *BillingController) handleDownloadInvoicePDF(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || wsID == uuid.Nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}
	invID := strings.TrimSpace(chi.URLParam(r, "id"))
	if invID == "" {
		http.Error(w, `{"error":"invoice id is required"}`, http.StatusBadRequest)
		return
	}
	reader, ok := c.repo.(billingInvoiceReader)
	if !ok || reader == nil {
		http.Error(w, `{"error":"invoice storage unavailable"}`, http.StatusServiceUnavailable)
		return
	}
	tx, err := reader.GetBillingInvoice(r.Context(), wsID, invID)
	if err != nil {
		slog.Error("Failed resolving billing invoice", "workspace_id", wsID, "invoice_id", invID, "error", err)
		http.Error(w, `{"error":"failed resolving invoice"}`, http.StatusInternalServerError)
		return
	}
	if tx == nil || tx.WorkspaceID != wsID {
		http.Error(w, `{"error":"invoice not found"}`, http.StatusNotFound)
		return
	}

	ownerEmail, _, orgName := resolveWorkspaceOwnerAndName(r.Context(), c.repo, wsID)
	dto := mapBillingTxToInvoiceDTO(*tx, orgName, ownerEmail)
	pdfBytes, renderErr := buildInvoicePDFBytes(dto, *tx)
	if renderErr != nil {
		slog.Error("Failed rendering editorial invoice PDF", "workspace_id", wsID, "invoice_id", invID, "error", renderErr)
		http.Error(w, `{"error":"failed generating invoice pdf"}`, http.StatusInternalServerError)
		return
	}

	safeNum := strings.Map(func(ch rune) rune {
		if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '-' || ch == '_' {
			return ch
		}
		return '-'
	}, dto.InvoiceNumber)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Type", "application/pdf")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="scandrix-%s.pdf"`, safeNum))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(pdfBytes)
}

func buildInvoicePDFBytes(dto billingInvoiceDTO, tx models.BillingTransaction) ([]byte, error) {
	periodStart := tx.CreatedAt.UTC()
	periodEnd := periodStart.AddDate(0, 1, 0)
	if strings.EqualFold(tx.BillingInterval, "annual") || strings.EqualFold(tx.BillingInterval, "yearly") {
		periodEnd = periodStart.AddDate(1, 0, 0)
	}

	var billedDetails []string
	if dto.CustomerEmail != "" {
		billedDetails = append(billedDetails, dto.CustomerEmail)
	}
	billedDetails = append(billedDetails, "Workspace ID: "+tx.WorkspaceID.String())

	taxLabel := "TAX (0%)"
	if dto.TaxRatePercent > 0 {
		taxLabel = fmt.Sprintf("TAX (%.0f%% GST)", dto.TaxRatePercent)
	}

	providerLabel := strings.TrimSpace(tx.Provider)
	if strings.EqualFold(providerLabel, "razorpay") {
		providerLabel = "Razorpay"
	} else if providerLabel == "" {
		providerLabel = "Razorpay"
	}

	qty := dto.Quantity
	if qty <= 0 {
		qty = 1
	}
	unitPrice := dto.UnitPrice
	if unitPrice <= 0 {
		unitPrice = math.Round((dto.SubtotalAmount/float64(qty))*100) / 100
	}
	subtotalFormatted := invoicepdf.FormatAmount(dto.SubtotalAmount, dto.Currency)
	return invoicepdf.Render(invoicepdf.Data{
		InvoiceNumber:   dto.InvoiceNumber,
		IssuedAt:        periodStart,
		BilledToName:    dto.CustomerName,
		BilledToDetails: billedDetails,
		Items: []invoicepdf.LineItem{
			{
				Description: dto.Description,
				Qty:         strconv.Itoa(qty),
				UnitPrice:   invoicepdf.FormatAmount(unitPrice, dto.Currency),
				Total:       subtotalFormatted,
			},
		},
		Subtotal:          subtotalFormatted,
		TaxLabel:          taxLabel,
		TaxAmount:         invoicepdf.FormatAmount(dto.TaxAmount, dto.Currency),
		GrandTotal:        invoicepdf.FormatAmount(dto.Amount, dto.Currency),
		PaymentProvider:   providerLabel,
		PaymentMethod:     "Online Checkout",
		PaymentID:         tx.PaymentID,
		OrderID:           tx.OrderID,
		Status:            dto.Status,
		BillingPeriodText: fmt.Sprintf("Period: %s - %s", periodStart.Format("Jan 2, 2006"), periodEnd.Format("Jan 2, 2006")),
	})
}
