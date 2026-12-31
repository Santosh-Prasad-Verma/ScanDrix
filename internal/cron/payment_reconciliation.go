package cron

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/scandrix/backend/internal/billing/razorpay"
	"github.com/scandrix/backend/internal/database"
)

// PaymentReconciler fetches order and payment statuses from Razorpay API.
type PaymentReconciler interface {
	FetchOrder(ctx context.Context, orderID string) (*razorpay.OrderResponse, error)
	FetchPayment(ctx context.Context, paymentID string) (*razorpay.PaymentResponse, error)
}

// PaymentReconciliationCron periodically reconciles pending checkout orders and transactions against the Razorpay ledger.
type PaymentReconciliationCron struct {
	repo       *database.Repository
	client     PaymentReconciler
	interval   time.Duration
	staleAge   time.Duration
	batchLimit int
}

// NewPaymentReconciliationCron constructs an automated payment ledger reconciliation cron job.
func NewPaymentReconciliationCron(repo *database.Repository, client PaymentReconciler, interval time.Duration) *PaymentReconciliationCron {
	if interval <= 0 {
		interval = 30 * time.Minute
	}
	return &PaymentReconciliationCron{
		repo:       repo,
		client:     client,
		interval:   interval,
		staleAge:   1 * time.Hour,
		batchLimit: 50,
	}
}

func (c *PaymentReconciliationCron) Name() string {
	return "PaymentReconciliationCron"
}

// SetStaleAge configures the age threshold for pending transaction reconciliation.
func (c *PaymentReconciliationCron) SetStaleAge(d time.Duration) {
	if d > 0 {
		c.staleAge = d
	}
}

func (c *PaymentReconciliationCron) Interval() time.Duration {
	return c.interval
}

// PaymentOrderPaymentsFetcher fetches payments associated with a Razorpay order.
type PaymentOrderPaymentsFetcher interface {
	FetchOrderPayments(ctx context.Context, orderID string) ([]razorpay.PaymentResponse, error)
}

func (c *PaymentReconciliationCron) Run(ctx context.Context) error {
	if c.repo == nil {
		return nil
	}

	txs, err := c.repo.ListPendingReconciliationTransactions(ctx, c.staleAge, c.batchLimit)
	if err != nil {
		return fmt.Errorf("failed fetching pending reconciliation transactions: %w", err)
	}
	if len(txs) == 0 {
		return nil
	}

	slog.Info("Starting automated payment ledger reconciliation", "pending_count", len(txs))

	for _, tx := range txs {
		if c.client != nil {
			var isPaid bool
			var capturedPaymentID string
			var fraudStatus string

			// 1. Check if client supports FetchOrderPayments (GET /v1/orders/:id/payments)
			if fetcher, ok := c.client.(PaymentOrderPaymentsFetcher); ok {
				payments, err := fetcher.FetchOrderPayments(ctx, tx.OrderID)
				if err == nil {
					for _, p := range payments {
						if p.Status != "captured" {
							continue
						}
						if p.OrderID == "" || p.OrderID != tx.OrderID {
							slog.Warn("Reconciliation skipped payment with mismatched order_id",
								"expected_order_id", tx.OrderID, "provider_order_id", p.OrderID, "payment_id", p.ID)
							continue
						}
						if tx.Amount <= 0 || p.Amount != tx.Amount {
							slog.Warn("Reconciliation detected payment amount mismatch",
								"workspace_id", tx.WorkspaceID, "order_id", tx.OrderID, "payment_id", p.ID,
								"expected_amount", tx.Amount, "paid_amount", p.Amount)
							fraudStatus = "amount_mismatch_fraud"
							capturedPaymentID = p.ID
							break
						}
						if tx.Currency == "" || p.Currency == "" || !strings.EqualFold(p.Currency, tx.Currency) {
							slog.Warn("Reconciliation detected payment currency mismatch",
								"workspace_id", tx.WorkspaceID, "order_id", tx.OrderID, "payment_id", p.ID,
								"expected_currency", tx.Currency, "paid_currency", p.Currency)
							fraudStatus = "currency_mismatch_fraud"
							capturedPaymentID = p.ID
							break
						}
						isPaid = true
						capturedPaymentID = p.ID
						break
					}
				}
			}

			if fraudStatus != "" {
				if err := c.repo.ReconcileTransactionLedger(ctx, tx.WorkspaceID, tx.OrderID, capturedPaymentID, fraudStatus, "Reconciled via Razorpay API: payment mismatch detected"); err != nil {
					slog.Error("CRITICAL RECONCILIATION ERROR recording mismatch status", "order_id", tx.OrderID, "status", fraudStatus, "error", err)
				}
				continue
			}

			// 2. Check Order Status + verify captured payment identity, amount, and currency before upgrading.
			if !isPaid {
				order, err := c.client.FetchOrder(ctx, tx.OrderID)
				if err == nil && order != nil {
					if order.Status == "paid" {
						if order.ID != tx.OrderID || tx.Amount <= 0 || order.Amount != tx.Amount || tx.Currency == "" || !strings.EqualFold(order.Currency, tx.Currency) {
							slog.Warn("Reconciliation skipped paid order due to identity/amount/currency mismatch",
								"workspace_id", tx.WorkspaceID, "order_id", tx.OrderID, "provider_order_id", order.ID,
								"expected_amount", tx.Amount, "order_amount", order.Amount,
								"expected_currency", tx.Currency, "order_currency", order.Currency)
							continue
						}
						if tx.PaymentID != "" {
							p, pErr := c.client.FetchPayment(ctx, tx.PaymentID)
							if pErr == nil && p != nil && p.Status == "captured" &&
								p.OrderID == tx.OrderID && p.Amount == tx.Amount && strings.EqualFold(p.Currency, tx.Currency) {
								isPaid = true
								capturedPaymentID = p.ID
							} else {
								slog.Warn("Reconciliation skipped paid order because payment verification failed or mismatched",
									"workspace_id", tx.WorkspaceID, "order_id", tx.OrderID, "payment_id", tx.PaymentID, "error", pErr)
							}
						} else {
							slog.Warn("Reconciliation skipped paid order lacking a verified captured payment",
								"workspace_id", tx.WorkspaceID, "order_id", tx.OrderID)
						}
					} else if order.Status == "attempted" && time.Since(tx.CreatedAt) > 24*time.Hour {
						_ = c.repo.ReconcileTransactionLedger(ctx, tx.WorkspaceID, tx.OrderID, tx.PaymentID, "failed", "Reconciled via Razorpay API: order expired after 24h")
						slog.Info("Transaction ledger reconciled to failed", "order_id", tx.OrderID, "workspace_id", tx.WorkspaceID)
						continue
					}
				}
			}

			if isPaid {
				pID := tx.PaymentID
				if capturedPaymentID != "" {
					pID = capturedPaymentID
				}
				if err := c.repo.ReconcileTransactionLedger(ctx, tx.WorkspaceID, tx.OrderID, pID, "captured", "Reconciled via Razorpay API order verification"); err != nil {
					slog.Error("CRITICAL RECONCILIATION ERROR in ReconcileTransactionLedger", "order_id", tx.OrderID, "error", err)
				} else {
					slog.Info("Transaction ledger reconciled to captured", "order_id", tx.OrderID, "workspace_id", tx.WorkspaceID, "payment_id", pID)
				}
				continue
			}
		}

		// Fallback timeout: if order was created > 48h ago and never completed, mark expired
		if time.Since(tx.CreatedAt) > 48*time.Hour {
			_ = c.repo.ReconcileTransactionLedger(ctx, tx.WorkspaceID, tx.OrderID, tx.PaymentID, "expired", "Auto-expired: order pending > 48 hours without webhook confirmation")
			slog.Info("Transaction ledger auto-expired stale order", "order_id", tx.OrderID, "workspace_id", tx.WorkspaceID)
		}
	}

	return nil
}
