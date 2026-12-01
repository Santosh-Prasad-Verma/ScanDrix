package controllers

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/api/dtos"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/billing/razorpay"
	"github.com/scandrix/backend/internal/cache"
	"github.com/scandrix/backend/internal/enterprise/license"
	"github.com/scandrix/backend/internal/llm"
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

// BillingController handles Razorpay subscription purchases, payment verification, and plan querying.
type BillingController struct {
	billingSvc           *razorpay.BillingService
	repo                 BillingRepository
	limiter              *llm.TokenBudgetLimiter
	cache                *cache.Client
	onTierChanged        func(wsID uuid.UUID)
	sem                  chan struct{}
	billingWebhookSecret string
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
		_ = c.cache.Delete(ctx, prefix+"plan_details", prefix+"license", prefix+"capabilities", prefix+"checklist")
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
	return &BillingController{
		billingSvc:           billingSvc,
		repo:                 repo,
		limiter:              limiter,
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
	r.Post("/verify", c.handleVerifyPayment)
	r.Post("/billing/verify", c.handleVerifyPayment)
	r.Post("/razorpay/verify", c.handleVerifyPayment)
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
	r.Post("/verify", c.handleVerifyPayment)
	r.Post("/billing/verify", c.handleVerifyPayment)
	r.Post("/razorpay/verify", c.handleVerifyPayment)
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

	return r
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

	// An annual selection must be priced as annual. The term was previously
	// dropped here, so the UI's annual option was charged at the monthly rate.
	orderResp, err := c.billingSvc.CreateSubscriptionOrder(r.Context(), wsID, planTier, req.Currency, req.BillingInterval)
	if err != nil {
		slog.Error("Failed creating subscription order", "workspace_id", wsID, "plan", planTier, "error", err)
		http.Error(w, `{"error":"failed creating subscription order"}`, http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(orderResp)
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

	planDetails, err := c.repo.GetWorkspacePlanDetails(r.Context(), wsID)
	if err != nil || planDetails == nil {
		http.Error(w, `{"error":"failed querying workspace plan details"}`, http.StatusInternalServerError)
		return
	}

	if c.limiter != nil {
		_, _, usedMin, _, exists := c.limiter.GetUsage(wsID)
		if exists && usedMin > planDetails.BurstTokensUsed {
			planDetails.BurstTokensUsed = usedMin
		}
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

	// 1b. Deduplicate event ID if present (e.g., X-Razorpay-Event-Id header)
	eventID := r.Header.Get("X-Razorpay-Event-Id")
	if eventID != "" && c.repo != nil {
		inserted, err := c.repo.RecordWebhookEvent(r.Context(), eventID, "", "razorpay_webhook")
		if err == nil && !inserted {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"already_processed"}`))
			return
		}
	}

	// 2. Prepare verified webhook: resolve true workspace from stored order and sanitize PII
	var wsID uuid.UUID
	sanitizedBody := body
	if c.billingSvc != nil {
		var prepErr error
		wsID, sanitizedBody, prepErr = c.billingSvc.PrepareVerifiedWebhook(r.Context(), body)
		if prepErr != nil {
			slog.Warn("Failed to resolve webhook order from database; falling back to payload notes", "error", prepErr)
		}
	}
	if wsID == uuid.Nil {
		var rawEvent struct {
			Payload struct {
				Payment struct {
					Entity struct {
						Notes map[string]string `json:"notes"`
					} `json:"entity"`
				} `json:"payment"`
				Order struct {
					Entity struct {
						Notes map[string]string `json:"notes"`
					} `json:"entity"`
				} `json:"order"`
			} `json:"payload"`
		}
		_ = json.Unmarshal(body, &rawEvent)
		wsIDStr := rawEvent.Payload.Payment.Entity.Notes["workspace_id"]
		if wsIDStr == "" {
			wsIDStr = rawEvent.Payload.Order.Entity.Notes["workspace_id"]
		}
		if parsed, err := uuid.Parse(wsIDStr); err == nil {
			wsID = parsed
		}
	}

	// 3. Persist billing event into outbox for guaranteed transactional delivery
	if c.repo != nil && wsID != uuid.Nil {
		outboxID := uuid.NewSHA1(uuid.NameSpaceOID, sanitizedBody)
		outboxRecord := &models.OutboxRecord{
			ID:          outboxID,
			WorkspaceID: wsID,
			EventType:   "billing.razorpay.webhook",
			Payload:     sanitizedBody,
		}
		if err := c.repo.InsertOutboxEvent(r.Context(), outboxRecord); err != nil {
			slog.Error("Failed to record billing webhook in outbox", "workspace_id", wsID, "error", err)
			http.Error(w, `{"error":"storage service unavailable"}`, http.StatusServiceUnavailable)
			return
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
		}(body)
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
	maxRules := 5 // default Community/Free limit
	switch tier {
	case license.TierEnterprise:
		maxRules = 0 // unlimited
	case license.TierTeam:
		maxRules = 50
	case license.TierDeveloper:
		maxRules = 20
	}

	disabledCount := 0
	if c.repo != nil && wsID != uuid.Nil {
		// Sync custom rules quota
		var err error
		disabledCount, err = c.repo.SyncRulesWithPlanLimit(r.Context(), wsID, maxRules)
		if err != nil {
			slog.Error("Failed syncing rules with plan limit in billing webhook", "workspace_id", wsID, "error", err)
		}

		// Update workspace license tier in database
		maxSeats := 5
		if tier == license.TierDeveloper {
			maxSeats = 10
		} else if tier == license.TierTeam {
			maxSeats = 25
		} else if tier == license.TierEnterprise {
			maxSeats = 100
		}
		expiresAt := time.Now().UTC().AddDate(1, 0, 0)
		features := []string{"pr_reviews", "automated_rules"}
		planName := strings.ToUpper(strings.TrimSpace(payload.PlanType))
		if planName == "" {
			planName = string(tier)
		}
		_ = c.repo.UpgradeWorkspacePlan(r.Context(), wsID, planName, maxSeats, expiresAt, features)

		// Record outbox event
		if err := c.repo.InsertOutboxEvent(r.Context(), &models.OutboxRecord{
			ID:          uuid.New(),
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

	targetTier := strings.ToUpper(strings.TrimSpace(req.TargetPlan))
	if targetTier == "" {
		targetTier = "COMMUNITY"
	}

	currentPlan, err := c.repo.GetWorkspacePlanDetails(r.Context(), wsID)
	if err != nil || currentPlan == nil {
		http.Error(w, `{"error":"failed querying workspace plan details"}`, http.StatusInternalServerError)
		return
	}

	plans, _ := c.repo.ListPlanConfigurations(r.Context())

	currency := strings.ToUpper(strings.TrimSpace(req.Currency))
	if currency == "" {
		currency = "INR"
	}

	var currentRate, targetRate float64
	for _, p := range plans {
		tierUpper := strings.ToUpper(p.Tier)
		if tierUpper == strings.ToUpper(currentPlan.PlanTier) {
			if currency == "USD" {
				currentRate = float64(p.AmountUSD) / 100.0
			} else {
				currentRate = float64(p.AmountINR) / 100.0
			}
		}
		if tierUpper == targetTier {
			if currency == "USD" {
				targetRate = float64(p.AmountUSD) / 100.0
			} else {
				targetRate = float64(p.AmountINR) / 100.0
			}
		}
	}

	now := time.Now().UTC()
	daysRemaining := 0
	totalCycleDays := 30
	if !currentPlan.ExpiresAt.IsZero() && currentPlan.ExpiresAt.After(now) {
		duration := currentPlan.ExpiresAt.Sub(now)
		daysRemaining = int(duration.Hours() / 24)
		if daysRemaining > 31 {
			totalCycleDays = 365
		}
	}

	var proratedCredit float64
	if daysRemaining > 0 && currentRate > targetRate {
		dailyDiff := (currentRate - targetRate) / float64(totalCycleDays)
		proratedCredit = math.Round(dailyDiff*float64(daysRemaining)*100) / 100
	}

	resp := dtos.ProrationResultDTO{
		CurrentPlan:          currentPlan.PlanTier,
		TargetPlan:           targetTier,
		Currency:             currency,
		CurrentPlanRate:      currentRate,
		TargetPlanRate:       targetRate,
		TotalCycleDays:       totalCycleDays,
		DaysRemaining:        daysRemaining,
		ProratedCreditAmount: proratedCredit,
		CreditBalanceApplied: proratedCredit,
		NextBillingDate:      currentPlan.ExpiresAt,
		ImmediateEffect:      true,
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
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

	targetTier := strings.ToUpper(strings.TrimSpace(req.TargetPlan))
	if targetTier == "" {
		targetTier = "COMMUNITY"
	}

	currentPlan, err := c.repo.GetWorkspacePlanDetails(r.Context(), wsID)
	if err != nil || currentPlan == nil {
		http.Error(w, `{"error":"failed querying workspace plan details"}`, http.StatusInternalServerError)
		return
	}

	plans, _ := c.repo.ListPlanConfigurations(r.Context())
	var currentRate, targetRate float64
	var targetConfig *models.PlanConfiguration
	for i := range plans {
		p := &plans[i]
		if strings.EqualFold(p.Tier, currentPlan.PlanTier) {
			currentRate = float64(p.AmountINR) / 100.0
		}
		if strings.EqualFold(p.Tier, targetTier) {
			targetRate = float64(p.AmountINR) / 100.0
			targetConfig = p
		}
	}

	now := time.Now().UTC()
	daysRemaining := 0
	totalCycleDays := 30
	if !currentPlan.ExpiresAt.IsZero() && currentPlan.ExpiresAt.After(now) {
		daysRemaining = int(currentPlan.ExpiresAt.Sub(now).Hours() / 24)
		if daysRemaining > 31 {
			totalCycleDays = 365
		}
	}

	var proratedCredit float64
	if daysRemaining > 0 && currentRate > targetRate {
		dailyDiff := (currentRate - targetRate) / float64(totalCycleDays)
		proratedCredit = math.Round(dailyDiff*float64(daysRemaining)*100) / 100
	}

	maxSeats := 5
	var monthlyTokens int64 = 1000000
	features := []string{"pr_reviews", "automated_rules"}

	if targetConfig != nil {
		maxSeats = targetConfig.MaxSeats
		monthlyTokens = targetConfig.MonthlyTokens
		if len(targetConfig.FeaturesEnabled) > 0 {
			features = targetConfig.FeaturesEnabled
		}
	} else {
		targetQuota := license.GetPlanQuota(license.LicenseTier(targetTier))
		monthlyTokens = targetQuota.MonthlyTokens
		if targetTier == "DEVELOPER" {
			maxSeats = 1
		} else if targetTier == "TEAM" {
			maxSeats = 10
		}
	}

	expiresAt := currentPlan.ExpiresAt
	if expiresAt.IsZero() || expiresAt.Before(now) {
		expiresAt = now.AddDate(0, 1, 0)
	}

	if err := c.repo.UpgradeWorkspacePlan(r.Context(), wsID, targetTier, maxSeats, expiresAt, features); err != nil {
		slog.Error("Failed executing plan downgrade", "workspace_id", wsID, "target_plan", targetTier, "error", err)
		http.Error(w, `{"error":"failed executing plan downgrade"}`, http.StatusInternalServerError)
		return
	}
	c.invalidateWorkspaceBillingCache(r.Context(), wsID)

	maxRules := 5
	if targetTier == "DEVELOPER" {
		maxRules = 15
	} else if targetTier == "TEAM" {
		maxRules = 50
	} else if targetTier == "SCALE" || targetTier == "ENTERPRISE" {
		maxRules = 200
	}
	_, _ = c.repo.SyncRulesWithPlanLimit(r.Context(), wsID, maxRules)

	outboxPayload, _ := json.Marshal(map[string]any{
		"workspace_id":          wsID.String(),
		"previous_plan":         currentPlan.PlanTier,
		"new_plan":              targetTier,
		"prorated_credit_added": proratedCredit,
		"currency":              "INR",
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
		CreditBalanceAdded:   proratedCredit,
		Currency:             "INR",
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
	ID             string  `json:"id"`
	InvoiceNumber  string  `json:"invoiceNumber"`
	Date           string  `json:"date"`
	PeriodStart    string  `json:"periodStart"`
	PeriodEnd      string  `json:"periodEnd"`
	Amount         float64 `json:"amount"`
	Currency       string  `json:"currency"`
	Status         string  `json:"status"`
	TaxAmount      float64 `json:"taxAmount"`
	TaxRatePercent float64 `json:"taxRatePercent"`
	CustomerName   string  `json:"customerName"`
	DownloadURL    string  `json:"downloadUrl"`
}

func mapBillingTxToInvoiceDTO(tx models.BillingTransaction, customerName string) billingInvoiceDTO {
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

	return billingInvoiceDTO{
		ID:             tx.ID.String(),
		InvoiceNumber:  invoiceNum,
		Date:           periodStart.Format(time.RFC3339),
		PeriodStart:    periodStart.Format(time.RFC3339),
		PeriodEnd:      periodEnd.Format(time.RFC3339),
		Amount:         majorAmount,
		Currency:       curr,
		Status:         status,
		TaxAmount:      taxAmount,
		TaxRatePercent: taxRate,
		CustomerName:   customerName,
		DownloadURL:    fmt.Sprintf("/api/v1/billing/invoices/%s/pdf", tx.ID.String()),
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
	_, _, orgName := resolveWorkspaceOwnerAndName(r.Context(), c.repo, wsID)
	out := make([]billingInvoiceDTO, 0, len(txs))
	for _, tx := range txs {
		out = append(out, mapBillingTxToInvoiceDTO(tx, orgName))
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

	_, _, orgName := resolveWorkspaceOwnerAndName(r.Context(), c.repo, wsID)
	dto := mapBillingTxToInvoiceDTO(*tx, orgName)
	pdfBytes := buildInvoicePDFBytes(dto, *tx)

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

func escapePDFText(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, "(", `\(`)
	s = strings.ReplaceAll(s, ")", `\)`)
	return strings.Map(func(r rune) rune {
		if r >= 32 && r <= 126 {
			return r
		}
		return ' '
	}, s)
}

func buildInvoicePDFBytes(dto billingInvoiceDTO, tx models.BillingTransaction) []byte {
	lines := []string{
		"ScanDrix AI - Tax Invoice & Billing Receipt",
		"Invoice Number: " + dto.InvoiceNumber,
		"Customer Workspace: " + dto.CustomerName,
		"Plan Tier: " + tx.PlanTier + " (" + tx.BillingInterval + ")",
		fmt.Sprintf("Total Amount: %.2f %s", dto.Amount, dto.Currency),
		fmt.Sprintf("Included Tax (%.0f%% GST): %.2f %s", dto.TaxRatePercent, dto.TaxAmount, dto.Currency),
		"Status: " + strings.ToUpper(dto.Status),
		"Order Reference: " + tx.OrderID,
		"Payment Reference: " + tx.PaymentID,
		"Issued Date (UTC): " + tx.CreatedAt.UTC().Format("2006-01-02 15:04:05 UTC"),
	}
	var stream bytes.Buffer
	stream.WriteString("BT\n/F1 12 Tf\n50 740 Td\n18 TL\n")
	for _, line := range lines {
		stream.WriteString(fmt.Sprintf("(%s) Tj T*\n", escapePDFText(line)))
	}
	stream.WriteString("ET\n")
	streamData := stream.String()

	objs := []string{
		"1 0 obj\n<< /Type /Catalog /Pages 2 0 R >>\nendobj\n",
		"2 0 obj\n<< /Type /Pages /Kids [3 0 R] /Count 1 >>\nendobj\n",
		"3 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 4 0 R /Resources << /Font << /F1 5 0 R >> >> >>\nendobj\n",
		fmt.Sprintf("4 0 obj\n<< /Length %d >>\nstream\n%s\nendstream\nendobj\n", len(streamData), streamData),
		"5 0 obj\n<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>\nendobj\n",
	}

	var out bytes.Buffer
	out.WriteString("%PDF-1.4\n")
	offsets := make([]int, len(objs))
	for i, obj := range objs {
		offsets[i] = out.Len()
		out.WriteString(obj)
	}
	xrefOffset := out.Len()
	out.WriteString(fmt.Sprintf("xref\n0 %d\n0000000000 65535 f \n", len(objs)+1))
	for _, off := range offsets {
		out.WriteString(fmt.Sprintf("%010d 00000 n \n", off))
	}
	out.WriteString(fmt.Sprintf("trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objs)+1, xrefOffset))
	return out.Bytes()
}
