package razorpay

import (
	"context"
	"errors"
	"fmt"
	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/enterprise/license"
	"github.com/scandrix/backend/internal/notifications/templates"
	"github.com/scandrix/backend/pkg/models"
	"log/slog"
	"math"
	"strings"
	"time"
)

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
		if err := s.repo.CreateCreditCheckoutOrder(ctx, wsID, linkOrderID, roundedUsd, chargeUsd, 0, "USD", pl.ID, pl.ShortURL); err != nil {
			return nil, fmt.Errorf("failed persisting credit checkout order: %w", err)
		}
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
		if err := s.repo.CreateCreditCheckoutOrder(ctx, wsID, linkOrderID, 0, 1.0, 0, "USD", pl.ID, pl.ShortURL); err != nil {
			return "", fmt.Errorf("failed persisting card verification checkout order: %w", err)
		}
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
	if s.repo == nil {
		return 0, errors.New("database unavailable")
	}
	order, err := s.repo.GetCreditCheckoutOrder(ctx, wsID, orderID, "")
	if err != nil || order == nil {
		return 0, errors.New("credit checkout order not found for workspace")
	}
	if order.CreditUSD <= 0 || order.ChargeUSD <= 0 {
		return 0, errors.New("order is not a prepaid credit purchase")
	}
	if s.client == nil {
		return 0, errors.New("razorpay client unavailable for payment verification")
	}
	p, err := s.client.FetchPayment(ctx, paymentID)
	if err != nil {
		return 0, fmt.Errorf("failed fetching payment from razorpay API: %w", err)
	}
	if p.Status != "captured" {
		return 0, fmt.Errorf("payment is not captured (status=%s)", p.Status)
	}
	if p.ID == "" || p.ID != paymentID {
		return 0, errors.New("payment ID mismatch")
	}
	if p.OrderID == "" || p.OrderID != order.OrderID {
		return 0, errors.New("payment order ID mismatch")
	}
	expectedAmount := int64(math.Round(order.ChargeUSD * 100))
	if expectedAmount <= 0 || p.Amount != expectedAmount {
		return 0, fmt.Errorf("payment amount mismatch (expected %d, got %d)", expectedAmount, p.Amount)
	}
	expectedCurrency := strings.ToUpper(strings.TrimSpace(order.Currency))
	if expectedCurrency == "" || !strings.EqualFold(p.Currency, expectedCurrency) {
		return 0, fmt.Errorf("payment currency mismatch (expected %s, got %s)", expectedCurrency, p.Currency)
	}
	credited, claimed, err := s.repo.CompleteCreditCheckoutOrderWithClaim(ctx, wsID, order.OrderID, paymentID)
	if err != nil {
		return 0, err
	}
	if claimed {
		s.sendCreditsPurchasedToOwner(ctx, wsID, credited, order.OrderID, paymentID, false)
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
