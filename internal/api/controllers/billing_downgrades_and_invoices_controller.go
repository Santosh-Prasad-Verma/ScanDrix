package controllers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/api/dtos"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/billing/invoicepdf"
	"github.com/scandrix/backend/internal/enterprise/license"
	"github.com/scandrix/backend/pkg/models"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

type billingDowngradeLedger interface {
	ScheduleWorkspaceDowngrade(ctx context.Context, wsID uuid.UUID, targetTier string, effectiveAt time.Time) error
	DowngradeWorkspacePlanWithCredit(ctx context.Context, wsID uuid.UUID, planTier string, maxSeats int, expiresAt time.Time, features []string, orderID, paymentID string, deltaCreditsUSD int, reason string) error
}

type billingPaidTxReader interface {
	GetLatestCapturedSubscriptionTransaction(ctx context.Context, wsID uuid.UUID) (*models.BillingTransaction, bool, error)
}

type downgradeCalculation struct {
	normCurrent     license.LicenseTier
	normTarget      license.LicenseTier
	targetConfig    *models.PlanConfiguration
	proration       dtos.ProrationResultDTO
	deltaCreditsUSD int
}

func validateDowngradeEligibility(currentPlan *models.WorkspacePlanDetails, targetPlanRaw string, now time.Time) (license.LicenseTier, license.LicenseTier, int, string) {
	if currentPlan == nil {
		return "", "", http.StatusInternalServerError, "failed querying workspace plan details"
	}

	trimmedTarget := strings.TrimSpace(targetPlanRaw)
	if trimmedTarget == "" {
		trimmedTarget = string(license.TierCommunity)
	}
	if !license.IsRecognizedTier(trimmedTarget) {
		return "", "", http.StatusBadRequest, "invalid target plan tier"
	}

	normCurrent := license.NormalizeTier(license.LicenseTier(currentPlan.PlanTier))
	normTarget := license.NormalizeTier(license.LicenseTier(trimmedTarget))

	if license.TierRank(normCurrent) == 0 {
		return "", "", http.StatusBadRequest, "workspace is already on the free Community plan"
	}
	if currentPlan.IsExpired || strings.EqualFold(currentPlan.SubscriptionStatus, "EXPIRED") || currentPlan.ExpiresAt.IsZero() || !currentPlan.ExpiresAt.After(now) {
		return "", "", http.StatusBadRequest, "active unpaid or expired subscription cannot be downgraded for proration"
	}
	if license.TierRank(normTarget) >= license.TierRank(normCurrent) {
		return "", "", http.StatusBadRequest, "target_plan must be strictly lower than current plan tier"
	}
	return normCurrent, normTarget, 0, ""
}

func computeDowngradeProration(currentPlan *models.WorkspacePlanDetails, paidTx *models.BillingTransaction, hasClawback bool, targetPlanRaw string, plans []models.PlanConfiguration, now time.Time) (*downgradeCalculation, int, string) {
	normCurrent, normTarget, errCode, errMsg := validateDowngradeEligibility(currentPlan, targetPlanRaw, now)
	if errCode != 0 {
		return nil, errCode, errMsg
	}

	// Proration credits must come strictly from an actual captured, unrefunded payment transaction.
	if paidTx == nil {
		return nil, http.StatusBadRequest, "verified captured payment transaction required for downgrade proration"
	}
	txStatus := strings.ToLower(strings.TrimSpace(paidTx.Status))
	if txStatus != "captured" && txStatus != "paid" {
		return nil, http.StatusBadRequest, "refunded or disputed subscription cannot receive proration credits"
	}
	if hasClawback {
		return nil, http.StatusBadRequest, "subscription transaction has a refund or chargeback clawback and cannot receive proration credits"
	}
	if paidTx.Amount <= 0 {
		return nil, http.StatusBadRequest, "trial, free, or zero-amount subscriptions are not eligible for downgrade proration credits"
	}

	currency := strings.ToUpper(strings.TrimSpace(paidTx.Currency))
	if currency != "USD" && currency != "INR" {
		return nil, http.StatusBadRequest, "unsupported transaction currency for downgrade proration"
	}

	var catalogCurrentINR, catalogCurrentUSD int64
	var targetConfig *models.PlanConfiguration
	for i := range plans {
		p := &plans[i]
		pTier := license.NormalizeTier(license.LicenseTier(p.Tier))
		if pTier == normCurrent {
			catalogCurrentINR = p.AmountINR
			catalogCurrentUSD = p.AmountUSD
		}
		if pTier == normTarget {
			targetConfig = p
		}
	}

	totalCycleDays := 30
	duration := currentPlan.ExpiresAt.Sub(now)
	daysRemaining := int(duration.Hours() / 24)
	isAnnual := strings.EqualFold(paidTx.BillingInterval, "annual") || strings.EqualFold(paidTx.BillingInterval, "yearly") || daysRemaining > 31
	if isAnnual {
		totalCycleDays = 365
		if catalogCurrentINR > 0 && catalogCurrentUSD > 0 {
			catalogCurrentINR = (catalogCurrentINR * 12 * 80) / 100
			catalogCurrentUSD = (catalogCurrentUSD * 12 * 80) / 100
		}
	}
	if daysRemaining > totalCycleDays {
		daysRemaining = totalCycleDays
	}

	qty := int64(paidTx.Quantity)
	if qty <= 0 {
		qty = 1
	}

	var targetAmountMinor int64
	var targetUSDMinor int64
	if targetConfig != nil && license.TierRank(normTarget) > 0 {
		if currency == "USD" {
			unit := targetConfig.AmountUSD
			if isAnnual && targetConfig.AnnualAmountUSD != nil {
				unit = *targetConfig.AnnualAmountUSD
			} else if isAnnual {
				unit = (unit * 12 * 80) / 100
			}
			targetAmountMinor = unit * qty
		} else {
			unit := targetConfig.AmountINR
			if isAnnual && targetConfig.AnnualAmountINR != nil {
				unit = *targetConfig.AnnualAmountINR
			} else if isAnnual {
				unit = (unit * 12 * 80) / 100
			}
			targetAmountMinor = unit * qty
		}
		unitUSD := targetConfig.AmountUSD
		if isAnnual && targetConfig.AnnualAmountUSD != nil {
			unitUSD = *targetConfig.AnnualAmountUSD
		} else if isAnnual {
			unitUSD = (unitUSD * 12 * 80) / 100
		}
		targetUSDMinor = unitUSD * qty
	}

	currentRate := float64(paidTx.Amount) / 100.0
	targetRate := float64(targetAmountMinor) / 100.0

	var proratedCredit float64
	if daysRemaining > 0 && paidTx.Amount > targetAmountMinor {
		dailyDiff := (currentRate - targetRate) / float64(totalCycleDays)
		proratedCredit = math.Round(dailyDiff*float64(daysRemaining)*100) / 100
	}

	deltaCreditsUSD := 0
	if daysRemaining > 0 && paidTx.Amount > targetAmountMinor {
		if currency == "USD" {
			usdDiff := float64(paidTx.Amount - targetAmountMinor)
			deltaCreditsUSD = int(math.Round((usdDiff / float64(totalCycleDays)) * float64(daysRemaining)))
		} else if catalogCurrentINR > 0 && catalogCurrentUSD > 0 {
			paidRatio := float64(paidTx.Amount) / float64(catalogCurrentINR*qty)
			if paidRatio > 1.0 {
				paidRatio = 1.0
			}
			effectivePaidUSD := float64(catalogCurrentUSD*qty) * paidRatio
			usdDiff := effectivePaidUSD - float64(targetUSDMinor)
			if usdDiff > 0 {
				deltaCreditsUSD = int(math.Round((usdDiff / float64(totalCycleDays)) * float64(daysRemaining)))
			}
		}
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

func (c *BillingController) loadPaidTxForDowngrade(ctx context.Context, wsID uuid.UUID) (*models.BillingTransaction, bool, int, string) {
	reader, ok := c.repo.(billingPaidTxReader)
	if !ok || reader == nil {
		return nil, false, http.StatusBadRequest, "verified captured payment transaction required for downgrade proration"
	}
	paidTx, hasClawback, err := reader.GetLatestCapturedSubscriptionTransaction(ctx, wsID)
	if err != nil {
		slog.Error("Failed loading captured subscription transaction for downgrade proration", "workspace_id", wsID, "error", err)
		return nil, false, http.StatusInternalServerError, "failed verifying subscription payment history"
	}
	return paidTx, hasClawback, 0, ""
}

func (c *BillingController) handleCalculateDowngradeProration(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}

	if c.repo == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "database service unavailable", nil)
		return
	}

	var req dtos.CalculateDowngradeDTO
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid request payload", nil)
		return
	}

	currentPlan, err := c.repo.GetWorkspacePlanDetails(r.Context(), wsID)
	if err != nil || currentPlan == nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed querying workspace plan details", nil)
		return
	}

	paidTx, hasClawback, txCode, txMsg := c.loadPaidTxForDowngrade(r.Context(), wsID)
	if txCode != 0 {
		writeJSONError(w, r, txCode, txMsg, nil)
		return
	}

	plans, _ := c.repo.ListPlanConfigurations(r.Context())
	calc, errCode, errMsg := computeDowngradeProration(currentPlan, paidTx, hasClawback, req.TargetPlan, plans, time.Now().UTC())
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
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}

	if c.repo == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "database service unavailable", nil)
		return
	}

	var req dtos.ConfirmDowngradeDTO
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid request payload", nil)
		return
	}

	currentPlan, err := c.repo.GetWorkspacePlanDetails(r.Context(), wsID)
	if err != nil || currentPlan == nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed querying workspace plan details", nil)
		return
	}

	now := time.Now().UTC()
	expiresAt := currentPlan.ExpiresAt
	ledgerStore, hasLedgerStore := c.repo.(billingDowngradeLedger)

	if !req.ImmediateEffect {
		_, normTarget, errCode, errMsg := validateDowngradeEligibility(currentPlan, req.TargetPlan, now)
		if errCode != 0 {
			writeJSONError(w, r, errCode, errMsg, nil)
			return
		}
		targetTier := string(normTarget)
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
		if err := c.repo.InsertOutboxEvent(r.Context(), &models.OutboxRecord{
			ID:          uuid.New(),
			WorkspaceID: wsID,
			EventType:   "billing.plan_downgrade_scheduled",
			Payload:     outboxPayload,
		}); err != nil {
			slog.Error("Failed to enqueue billing downgrade scheduled outbox event", "workspace_id", wsID, "error", err)
			writeJSONError(w, r, http.StatusInternalServerError, "failed recording scheduled plan downgrade event", err)
			return
		}

		resp := dtos.ConfirmDowngradeResponse{
			Success:              true,
			NewPlanTier:          targetTier,
			CreditBalanceAdded:   0,
			Currency:             "INR",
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

	paidTx, hasClawback, txCode, txMsg := c.loadPaidTxForDowngrade(r.Context(), wsID)
	if txCode != 0 {
		writeJSONError(w, r, txCode, txMsg, nil)
		return
	}
	plans, _ := c.repo.ListPlanConfigurations(r.Context())
	calc, errCode, errMsg := computeDowngradeProration(currentPlan, paidTx, hasClawback, req.TargetPlan, plans, now)
	if errCode != 0 {
		writeJSONError(w, r, errCode, errMsg, nil)
		return
	}
	targetTier := string(calc.normTarget)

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
			writeJSONError(w, r, http.StatusInternalServerError, "failed executing plan downgrade", nil)
			return
		}
	} else if err := c.repo.UpgradeWorkspacePlan(r.Context(), wsID, targetTier, maxSeats, expiresAt, features); err != nil {
		slog.Error("Failed executing plan downgrade", "workspace_id", wsID, "target_plan", targetTier, "error", err)
		writeJSONError(w, r, http.StatusInternalServerError, "failed executing plan downgrade", nil)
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
	if err := c.repo.InsertOutboxEvent(r.Context(), &models.OutboxRecord{
		ID:          uuid.New(),
		WorkspaceID: wsID,
		EventType:   "billing.plan_downgraded",
		Payload:     outboxPayload,
	}); err != nil {
		slog.Error("Failed to enqueue billing downgrade outbox event", "workspace_id", wsID, "error", err)
		writeJSONError(w, r, http.StatusInternalServerError, "failed recording plan downgrade event", err)
		return
	}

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

func isSettledInvoiceStatus(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "paid", "captured", "refunded":
		return true
	default:
		return false
	}
}

func (c *BillingController) handleListInvoices(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || wsID == uuid.Nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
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
		writeJSONError(w, r, http.StatusInternalServerError, "failed loading invoices", nil)
		return
	}
	ownerEmail, _, orgName := resolveWorkspaceOwnerAndName(r.Context(), c.repo, wsID)
	out := make([]billingInvoiceDTO, 0, len(txs))
	for _, tx := range txs {
		if !isSettledInvoiceStatus(tx.Status) {
			continue
		}
		out = append(out, mapBillingTxToInvoiceDTO(tx, orgName, ownerEmail))
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

func (c *BillingController) handleDownloadInvoicePDF(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || wsID == uuid.Nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}
	invID := strings.TrimSpace(chi.URLParam(r, "id"))
	if invID == "" {
		writeJSONError(w, r, http.StatusBadRequest, "invoice id is required", nil)
		return
	}
	reader, ok := c.repo.(billingInvoiceReader)
	if !ok || reader == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "invoice storage unavailable", nil)
		return
	}
	tx, err := reader.GetBillingInvoice(r.Context(), wsID, invID)
	if err != nil {
		slog.Error("Failed resolving billing invoice", "workspace_id", wsID, "invoice_id", invID, "error", err)
		writeJSONError(w, r, http.StatusInternalServerError, "failed resolving invoice", nil)
		return
	}
	if tx == nil || tx.WorkspaceID != wsID {
		writeJSONError(w, r, http.StatusNotFound, "invoice not found", nil)
		return
	}
	if !isSettledInvoiceStatus(tx.Status) {
		writeJSONError(w, r, http.StatusConflict, "tax invoice PDF is only issued for completed payments", nil)
		return
	}

	ownerEmail, _, orgName := resolveWorkspaceOwnerAndName(r.Context(), c.repo, wsID)
	dto := mapBillingTxToInvoiceDTO(*tx, orgName, ownerEmail)
	pdfBytes, renderErr := buildInvoicePDFBytes(dto, *tx)
	if renderErr != nil {
		slog.Error("Failed rendering editorial invoice PDF", "workspace_id", wsID, "invoice_id", invID, "error", renderErr)
		writeJSONError(w, r, http.StatusInternalServerError, "failed generating invoice pdf", nil)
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

func (c *BillingController) deduplicateBillingWebhook(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	eventType string,
	body []byte,
) bool {
	if c == nil || c.repo == nil {
		return true
	}
	eventID := strings.TrimSpace(r.Header.Get("X-Webhook-Event-Id"))
	if eventID == "" {
		sum := sha256.Sum256(body)
		eventID = eventType + ":" + hex.EncodeToString(sum[:])
	}
	inserted, dedupErr := c.repo.RecordWebhookEvent(ctx, eventID, "", eventType)
	if dedupErr != nil {
		http.Error(w, `{"error":"storage service unavailable"}`, http.StatusServiceUnavailable)
		return false
	}
	if !inserted {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"already_processed"}`))
		return false
	}
	return true
}

func safeBillingVerificationErrorMessage(err error) string {
	lower := strings.ToLower(err.Error())
	switch {
	case strings.Contains(lower, "signature mismatch"):
		return "payment signature verification failed"
	case strings.Contains(lower, "not captured"):
		return "payment has not been captured"
	case strings.Contains(lower, "not configured"):
		return "credit billing provider is not configured"
	case strings.Contains(lower, "not found"):
		return "credit checkout order not found"
	default:
		return "credit payment verification failed"
	}
}
