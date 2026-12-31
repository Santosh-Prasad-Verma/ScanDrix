package controllers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/auth/mailer"
	"github.com/scandrix/backend/internal/billing/razorpay"
	"github.com/scandrix/backend/internal/cache"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/enterprise/license"
	"github.com/scandrix/backend/internal/llm"
	"github.com/scandrix/backend/pkg/models"
	"log/slog"
	"math"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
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
	// Do not fall back to RAZORPAY_WEBHOOK_SECRET: internal billing webhooks require a distinct secret.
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
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}
	if c.db == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "credit ledger database unavailable", nil)
		return
	}
	resp, qErr := c.buildCreditBalancePayload(r.Context(), wsID)
	if qErr != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed querying credit balance", nil)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

// HandleGetCreditCharges returns metered ScanDrix-routed LLM usage charges and combined wallet ledger entries.
func (c *BillingController) HandleGetCreditCharges(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}
	limit := ParsePagination(r, PaginationOptions{DefaultLimit: 50, MaxLimit: 200}).Limit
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
		writeJSONError(w, r, http.StatusInternalServerError, "failed querying credit charges", nil)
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
	writeJSONErrorWithCode(w, nil, status, code, msg, nil)
}

// HandleCreateCreditCheckout creates a Razorpay payment link to purchase prepaid AI wallet credits.
func (c *BillingController) HandleCreateCreditCheckout(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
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
		slog.Error("CreateCreditCheckout failed", "workspace_id", wsID, "error", err)
		status := http.StatusBadGateway
		msg := "failed to create credit checkout"
		if strings.Contains(err.Error(), "between 5 and 500") {
			status = http.StatusBadRequest
			msg = "creditUsd must be between 5 and 500"
		} else if strings.Contains(err.Error(), "not configured") {
			status = http.StatusServiceUnavailable
			msg = "credit billing provider is not configured"
		}
		writeBillingCodeError(w, status, "CHECKOUT_FAILED", msg)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(res)
}

// HandleVerifyCreditCheckout verifies a Razorpay payment signature/capture and credits the workspace ledger.
func (c *BillingController) HandleVerifyCreditCheckout(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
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
		slog.Error("VerifyCreditPayment failed", "workspace_id", wsID, "order_id", req.OrderID, "error", err)
		msg := safeBillingVerificationErrorMessage(err)
		writeBillingCodeError(w, http.StatusBadRequest, "VERIFICATION_FAILED", msg)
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
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}
	if c.db == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "database service unavailable", nil)
		return
	}
	_, _, auto, err := c.db.GetCreditSummaryState(r.Context(), wsID)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed reading auto top-up configuration", nil)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(auto)
}

// HandleUpdateCreditAutoTopUp updates prepaid credit auto top-up thresholds and limits.
func (c *BillingController) HandleUpdateCreditAutoTopUp(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}
	if c.db == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "database service unavailable", nil)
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
	if req.ThresholdUsd != nil && (math.IsNaN(*req.ThresholdUsd) || math.IsInf(*req.ThresholdUsd, 0) || *req.ThresholdUsd < 1 || *req.ThresholdUsd > 1000) {
		writeBillingCodeError(w, http.StatusBadRequest, "INVALID_THRESHOLD", "thresholdUsd must be between 1 and 1000")
		return
	}
	if req.AmountUsd != nil && (math.IsNaN(*req.AmountUsd) || math.IsInf(*req.AmountUsd, 0) || *req.AmountUsd < 5 || *req.AmountUsd > 500) {
		writeBillingCodeError(w, http.StatusBadRequest, "INVALID_AMOUNT", "amountUsd must be between 5 and 500")
		return
	}
	if req.MonthlyLimitUsd != nil && (math.IsNaN(*req.MonthlyLimitUsd) || math.IsInf(*req.MonthlyLimitUsd, 0) || *req.MonthlyLimitUsd < 5 || *req.MonthlyLimitUsd > 50000) {
		writeBillingCodeError(w, http.StatusBadRequest, "INVALID_MONTHLY_LIMIT", "monthlyLimitUsd must be between 5 and 50000")
		return
	}
	if req.MonthlyLimitUsd != nil && req.AmountUsd != nil && *req.MonthlyLimitUsd < *req.AmountUsd {
		writeBillingCodeError(w, http.StatusBadRequest, "INVALID_MONTHLY_LIMIT", "monthlyLimitUsd must be at least amountUsd")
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
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}
	if c.billingSvc == nil {
		writeBillingCodeError(w, http.StatusServiceUnavailable, "BILLING_UNAVAILABLE", "billing service unavailable")
		return
	}
	actorEmail, _ := auth.CallerEmail(r.Context())
	checkoutURL, err := c.billingSvc.CreateCreditPaymentMethodCheckout(r.Context(), wsID, actorEmail)
	if err != nil {
		slog.Error("CreateCreditPaymentMethodCheckout failed", "workspace_id", wsID, "error", err)
		status := http.StatusBadGateway
		msg := "failed to initialize payment method verification"
		if strings.Contains(err.Error(), "not configured") {
			status = http.StatusServiceUnavailable
			msg = "credit billing provider is not configured"
		}
		writeBillingCodeError(w, status, "CARD_SETUP_FAILED", msg)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"url": checkoutURL})
}

// HandleRemoveCreditPaymentMethod clears any saved payment method and turns off auto top-up.
func (c *BillingController) HandleRemoveCreditPaymentMethod(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}
	if c.db == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "database service unavailable", nil)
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
