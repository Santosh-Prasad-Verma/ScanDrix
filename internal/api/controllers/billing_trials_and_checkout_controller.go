package controllers

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/api/dtos"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/billing/razorpay"
	"github.com/scandrix/backend/internal/cache"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/enterprise/license"
	"github.com/scandrix/backend/internal/notifications/templates"
	"github.com/scandrix/backend/pkg/models"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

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
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}
	if c.db == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "database service unavailable", nil)
		return
	}
	payload, err := c.loadTrialStatusPayload(r.Context(), wsID)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed reading trial status", nil)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(payload)
}

// HandleConsumeTrialReviewCredit idempotently consumes 1 complimentary PR review credit for an active trial.
func (c *BillingController) HandleConsumeTrialReviewCredit(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}
	store := c.resolveTrialStore()
	if store == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "database service unavailable", nil)
		return
	}
	var req struct {
		UsageKey string `json:"usageKey"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid request payload", nil)
		return
	}
	if strings.TrimSpace(req.UsageKey) == "" {
		writeJSONError(w, r, http.StatusBadRequest, "usageKey is required", nil)
		return
	}
	allowed, reason, remaining, cErr := store.ConsumeTrialReviewCredit(r.Context(), wsID, req.UsageKey)
	if cErr != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed consuming trial review credit", nil)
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
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}
	store := c.resolveTrialStore()
	if store == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "database service unavailable", nil)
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
		writeJSONError(w, r, http.StatusInternalServerError, "failed starting workspace trial", nil)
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
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}
	store := c.resolveTrialStore()
	if store == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "database service unavailable", nil)
		return
	}
	state, err := store.RecalculateWorkspaceTrialUnlocksFromDB(r.Context(), wsID)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed recalculating trial unlocks", nil)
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
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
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
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}

	var req dtos.CreateOrderDTO
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid request payload", nil)
		return
	}

	planTier := license.LicenseTier(req.Plan)
	if req.Plan == "" {
		planTier = license.TierTeam
	}
	normTier := license.NormalizeTier(planTier)
	if normTier != license.TierTeam {
		writeJSONError(w, r, http.StatusBadRequest, "only the self-serve Teams plan is available for checkout", nil)
		return
	}

	qty := 1
	if req.Quantity < 0 || req.Quantity > 10000 {
		writeJSONError(w, r, http.StatusBadRequest, "quantity must be between 1 and 10000", nil)
		return
	}
	if req.Quantity > 0 {
		qty = req.Quantity
	}
	currUpper := strings.ToUpper(strings.TrimSpace(req.Currency))
	if currUpper != "" && currUpper != "INR" && currUpper != "USD" {
		writeJSONError(w, r, http.StatusBadRequest, "unsupported currency: only INR and USD are allowed", nil)
		return
	}
	req.Currency = currUpper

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
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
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
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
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
	currUpper := strings.ToUpper(strings.TrimSpace(req.Currency))
	if currUpper != "" && currUpper != "INR" && currUpper != "USD" {
		writeJSONError(w, r, http.StatusBadRequest, "unsupported currency: only INR and USD are allowed", nil)
		return
	}
	req.Currency = currUpper
	normTier, curr, interval, unitAmount, subtotal, err := c.billingSvc.ResolvePlanSubtotal(r.Context(), planTier, req.Currency, req.BillingInterval, qty)
	if err != nil {
		slog.Warn("HandleValidateCoupon plan resolution failed", "workspace_id", wsID, "error", err)
		writeJSONError(w, r, http.StatusBadRequest, "invalid plan, currency, or billing interval", nil)
		return
	}
	discountMinor, coupon, err := validator.ValidateAndComputeCouponDiscount(r.Context(), wsID, req.CouponCode, string(normTier), curr, subtotal)
	if err != nil {
		slog.Warn("HandleValidateCoupon coupon validation failed", "workspace_id", wsID, "error", err)
		writeJSONError(w, r, http.StatusBadRequest, "coupon code is invalid or expired", nil)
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
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}

	var req dtos.VerifyPaymentDTO
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid request payload", nil)
		return
	}

	if req.OrderID == "" || req.PaymentID == "" {
		writeJSONError(w, r, http.StatusBadRequest, "razorpay_order_id and razorpay_payment_id are required", nil)
		return
	}

	// Never trust client-supplied invoice RecipientEmail or RecipientName; derive from DB owner record.
	var ownerEmail, ownerName string
	if c.repo != nil {
		ownerEmail, ownerName, _ = resolveWorkspaceOwnerAndName(r.Context(), c.repo, wsID)
	}
	lic, err := c.billingSvc.VerifyAndUpgrade(r.Context(), wsID, razorpay.VerifyPaymentRequest{
		OrderID:        req.OrderID,
		PaymentID:      req.PaymentID,
		Signature:      req.Signature,
		PlanTier:       req.PlanTier,
		RecipientEmail: ownerEmail,
		RecipientName:  ownerName,
	})
	if err != nil {
		slog.Warn("Payment verification failed", "workspace_id", wsID, "order_id", req.OrderID, "error", err)
		if strings.Contains(strings.ToLower(err.Error()), "not found for workspace") || strings.Contains(strings.ToLower(err.Error()), "cross_tenant") {
			writeJSONError(w, r, http.StatusForbidden, "forbidden: cross-tenant order swap detected", nil)
			return
		}
		writeJSONError(w, r, http.StatusBadRequest, "payment verification failed", nil)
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
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}
	if c.billingSvc == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "billing service unavailable", nil)
		return
	}

	var req dtos.CancelCheckoutDTO
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid request payload", nil)
		return
	}
	if strings.TrimSpace(req.OrderID) == "" {
		writeJSONError(w, r, http.StatusBadRequest, "razorpay_order_id is required", nil)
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
			writeJSONError(w, r, http.StatusNotFound, "billing order not found for workspace", nil)
			return
		}
		if strings.Contains(lowerErr, "required") {
			writeJSONError(w, r, http.StatusBadRequest, "valid razorpay_order_id is required", nil)
			return
		}
		slog.Warn("Checkout cancellation recording failed", "workspace_id", wsID, "order_id", req.OrderID, "error", err)
		writeJSONError(w, r, http.StatusInternalServerError, "failed recording checkout cancellation", nil)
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
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}

	summary := c.BuildEntitlementSummary(r.Context(), wsID)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(summary)
}

func (c *BillingController) handleGetPlan(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}

	if c.repo == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "database service unavailable", nil)
		return
	}

	planDetails, err := c.loadWorkspacePlanPayload(r.Context(), wsID)
	if err != nil || planDetails == nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed querying workspace plan details", nil)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(planDetails)
}

// HandleListPlans returns all active subscription plans from PostgreSQL.
func (c *BillingController) HandleListPlans(w http.ResponseWriter, r *http.Request) {
	if c.repo == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "database service unavailable", nil)
		return
	}

	plans, err := c.repo.ListPlanConfigurations(r.Context())
	if err != nil {
		slog.Error("Failed listing plan configurations", "error", err)
		writeJSONError(w, r, http.StatusInternalServerError, "failed querying plans", nil)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"success": true,
		"plans":   plans,
	})
}
