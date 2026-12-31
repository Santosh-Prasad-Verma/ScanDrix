package razorpay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/enterprise/license"
	"github.com/scandrix/backend/internal/llm"
	"github.com/scandrix/backend/internal/notifications/templates"
	"github.com/scandrix/backend/pkg/models"
	"log/slog"
	"math"
	"strings"
	"time"
)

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
		paymentID := strings.TrimSpace(event.Payload.Payment.Entity.ID)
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
		storedOrder, ordErr := s.repo.GetCreditCheckoutOrder(ctx, wsID, orderRef, pl.ID)
		if ordErr != nil || storedOrder == nil {
			return fmt.Errorf("credit checkout order '%s' could not be loaded: %w", orderRef, ordErr)
		}
		if creditUsd > 0 {
			if paymentID == "" || strings.HasPrefix(paymentID, "plink_") {
				return fmt.Errorf("payment_link.paid missing verifiable razorpay payment_id for order '%s'", storedOrder.OrderID)
			}
			if s.client == nil {
				return errors.New("razorpay client unavailable for payment_link.paid verification")
			}
			p, err := s.client.FetchPayment(ctx, paymentID)
			if err != nil {
				return fmt.Errorf("failed fetching payment from razorpay API: %w", err)
			}
			if p.Status != "captured" {
				return fmt.Errorf("payment link payment is not captured (status=%s)", p.Status)
			}
			if p.ID == "" || p.ID != paymentID {
				return errors.New("payment link payment ID mismatch")
			}
			plOrderID := strings.TrimSpace(pl.OrderID)
			if p.OrderID == "" || (p.OrderID != storedOrder.OrderID && (plOrderID == "" || p.OrderID != plOrderID)) {
				return errors.New("payment link order ID mismatch")
			}
			expectedAmount := int64(math.Round(storedOrder.ChargeUSD * 100))
			if expectedAmount <= 0 || p.Amount != expectedAmount {
				return fmt.Errorf("payment link amount mismatch (expected %d, got %d)", expectedAmount, p.Amount)
			}
			expectedCurrency := strings.ToUpper(strings.TrimSpace(storedOrder.Currency))
			if expectedCurrency == "" || !strings.EqualFold(p.Currency, expectedCurrency) {
				return fmt.Errorf("payment link currency mismatch (expected %s, got %s)", expectedCurrency, p.Currency)
			}
			credited, claimed, err := s.repo.CompleteCreditCheckoutOrderWithClaim(ctx, wsID, storedOrder.OrderID, paymentID)
			if err != nil {
				return fmt.Errorf("failed completing credit top-up payment link: %w", err)
			}
			if claimed {
				s.sendCreditsPurchasedToOwner(ctx, wsID, credited, storedOrder.OrderID, paymentID, false)
			}
			return nil
		}
		if chargeUsd == 1.0 {
			if paymentID == "" {
				paymentID = "plink_" + pl.ID
			}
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
				storedOrder, ordErr := s.repo.GetCreditCheckoutOrder(ctx, creditWS, orderID, "")
				if ordErr != nil || storedOrder == nil {
					return fmt.Errorf("credit checkout order '%s' could not be loaded: %w", orderID, ordErr)
				}
				if creditUsd > 0 {
					if paymentID == "" {
						return fmt.Errorf("credit order '%s' webhook missing payment_id", orderID)
					}
					if s.client == nil {
						return errors.New("razorpay client unavailable for credit order verification")
					}
					p, err := s.client.FetchPayment(ctx, paymentID)
					if err != nil {
						return fmt.Errorf("failed fetching payment from razorpay API: %w", err)
					}
					if p.Status != "captured" {
						return fmt.Errorf("signed event claims cannot replace provider capture: razorpay status is %s", p.Status)
					}
					if p.ID == "" || p.ID != paymentID {
						return errors.New("credit order payment ID mismatch")
					}
					if p.OrderID == "" || p.OrderID != storedOrder.OrderID {
						return errors.New("credit order ID mismatch")
					}
					expectedAmount := int64(math.Round(storedOrder.ChargeUSD * 100))
					if expectedAmount <= 0 || p.Amount != expectedAmount {
						return fmt.Errorf("credit order amount mismatch (expected %d, got %d)", expectedAmount, p.Amount)
					}
					expectedCurrency := strings.ToUpper(strings.TrimSpace(storedOrder.Currency))
					if expectedCurrency == "" || !strings.EqualFold(p.Currency, expectedCurrency) {
						return fmt.Errorf("credit order currency mismatch (expected %s, got %s)", expectedCurrency, p.Currency)
					}
					credited, claimed, err := s.repo.CompleteCreditCheckoutOrderWithClaim(ctx, creditWS, storedOrder.OrderID, paymentID)
					if err != nil {
						return fmt.Errorf("failed completing credit checkout order: %w", err)
					}
					if claimed {
						s.sendCreditsPurchasedToOwner(ctx, creditWS, credited, storedOrder.OrderID, paymentID, false)
					}
					return nil
				}
				if chargeUsd == 1.0 {
					if paymentID != "" && s.client != nil {
						p, err := s.client.FetchPayment(ctx, paymentID)
						if err != nil {
							return fmt.Errorf("failed fetching payment from razorpay API: %w", err)
						}
						if p.Status != "captured" {
							return fmt.Errorf("signed event claims cannot replace provider capture: razorpay status is %s", p.Status)
						}
					}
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
			if providerPayment.ID == "" || providerPayment.ID != paymentID {
				return errors.New("webhook payment ID mismatch")
			}
			if providerPayment.OrderID == "" || providerPayment.OrderID != orderID {
				return errors.New("webhook payment order ID mismatch")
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

		if tx.Amount > 0 && (providerPayment != nil || webhookAmount > 0) && webhookAmount != tx.Amount {
			slog.Warn("Payment amount tampering attempt detected in webhook",
				"workspace_id", wsID, "order_id", orderID, "payment_id", paymentID,
				"expected_amount", tx.Amount, "paid_amount", webhookAmount)
			if s.repo != nil {
				_ = s.repo.UpdateBillingTransactionStatus(ctx, wsID, orderID, paymentID, "", "amount_mismatch_fraud")
			}
			return fmt.Errorf("webhook payment verification rejected: amount mismatch (expected %d, got %d)", tx.Amount, webhookAmount)
		}

		if tx.Currency != "" && (providerPayment != nil || webhookCurrency != "") && !strings.EqualFold(webhookCurrency, tx.Currency) {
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
		if wsID == uuid.Nil && s.repo != nil && paymentID != "" {
			if creditOrder, err := s.repo.LookupCreditCheckoutOrderByPaymentID(ctx, paymentID); err == nil && creditOrder != nil && creditOrder.CreditUSD > 0 {
				refundCredits := int(math.Round(creditOrder.CreditUSD * 100))
				if event.Payload.Refund.Entity.Amount > 0 && int(event.Payload.Refund.Entity.Amount) < refundCredits {
					refundCredits = int(event.Payload.Refund.Entity.Amount)
				}
				if err := s.repo.RevokePaymentCredits(ctx, creditOrder.WorkspaceID, creditOrder.OrderID, paymentID, "CREDIT_REFUND", refundCredits); err != nil {
					slog.Error("Failed revoking refunded prepaid credits", "workspace_id", creditOrder.WorkspaceID, "order_id", creditOrder.OrderID, "payment_id", paymentID, "error", err)
					return fmt.Errorf("failed revoking refunded credit order '%s': %w", creditOrder.OrderID, err)
				}
				// NOTE: billing_credit_checkout_orders.status CHECK constraint currently permits only
				// ('created', 'paid', 'failed', 'expired'); ledger clawback is recorded in org_credit_ledger.
				slog.Warn("Razorpay prepaid credit refund clawed back in org_credit_ledger", "workspace_id", creditOrder.WorkspaceID, "order_id", creditOrder.OrderID, "payment_id", paymentID, "credits_cents", refundCredits)
				return nil
			}
		}
		if wsID != uuid.Nil && s.repo != nil {
			refundAmount := event.Payload.Refund.Entity.Amount
			reason := "PARTIAL_REFUND"
			if refundAmount <= 0 || (matchedTx != nil && matchedTx.Amount > 0 && refundAmount >= matchedTx.Amount) || (matchedTx == nil && refundAmount >= 85000) {
				reason = "FULL_REFUND"
			}
			if err := s.repo.RevokePaymentCredits(ctx, wsID, orderID, paymentID, reason, 1000); err != nil {
				slog.Error("Failed revoking credits for refunded payment", "workspace_id", wsID, "order_id", orderID, "payment_id", paymentID, "error", err)
				return fmt.Errorf("failed revoking payment credits for refund: %w", err)
			}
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
		clawbackCredits := 1000
		if wsID == uuid.Nil && s.repo != nil && paymentID != "" {
			if creditOrder, err := s.repo.LookupCreditCheckoutOrderByPaymentID(ctx, paymentID); err == nil && creditOrder != nil {
				wsID = creditOrder.WorkspaceID
				orderID = creditOrder.OrderID
				if creditOrder.CreditUSD > 0 {
					clawbackCredits = int(math.Round(creditOrder.CreditUSD * 100))
				}
			}
		}
		if wsID != uuid.Nil {
			if s.repo != nil {
				if err := s.repo.RevokePaymentCredits(ctx, wsID, orderID, paymentID, "DISPUTE_CHARGEBACK", clawbackCredits); err != nil {
					slog.Error("Failed revoking credits on dispute chargeback", "workspace_id", wsID, "order_id", orderID, "payment_id", paymentID, "error", err)
					return fmt.Errorf("failed revoking credits for disputed payment '%s': %w", paymentID, err)
				}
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
			subOrderID := "sub_order_" + subID
			subPayID := "sub_pay_" + subID
			if _, lookupErr := s.repo.LookupBillingTransactionByOrderID(ctx, subOrderID); lookupErr != nil {
				if !errors.Is(lookupErr, pgx.ErrNoRows) {
					return fmt.Errorf("failed checking subscription activation transaction '%s': %w", subOrderID, lookupErr)
				}
				initTx := &models.BillingTransaction{
					ID:              uuid.New(),
					WorkspaceID:     wsID,
					Provider:        "razorpay",
					OrderID:         subOrderID,
					PaymentID:       subPayID,
					Amount:          event.Payload.Payment.Entity.Amount,
					Currency:        "INR",
					PlanTier:        string(planTier),
					BillingInterval: billingInterval,
					Quantity:        seats,
					Status:          "created",
				}
				if recErr := s.repo.RecordBillingTransaction(ctx, initTx); recErr != nil && !errors.Is(recErr, database.ErrDuplicateOrderIdempotency) {
					return fmt.Errorf("failed recording subscription activation transaction '%s': %w", subOrderID, recErr)
				}
			}
			upgraded, err := s.repo.UpgradeWorkspacePlanAtomicWithClaim(ctx, wsID, subOrderID, subPayID, "", string(planTier), maxSeats, expiresAt, features)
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
				if !errors.Is(lookupErr, pgx.ErrNoRows) {
					return fmt.Errorf("failed checking subscription billing transaction '%s': %w", orderID, lookupErr)
				}
				if recErr := s.repo.RecordBillingTransaction(ctx, chargedTx); recErr != nil && !errors.Is(recErr, database.ErrDuplicateOrderIdempotency) {
					return fmt.Errorf("failed recording subscription billing transaction '%s': %w", orderID, recErr)
				}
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
