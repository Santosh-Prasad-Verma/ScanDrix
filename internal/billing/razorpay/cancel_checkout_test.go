package razorpay_test

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/auth/mailer"
	"github.com/scandrix/backend/internal/billing/razorpay"
	"github.com/scandrix/backend/internal/llm"
	"github.com/scandrix/backend/pkg/models"
)

func TestBillingServiceCancelCheckoutValidationAndEmail(t *testing.T) {
	ctx := context.Background()
	noop := mailer.NewNoopSender()
	svc := razorpay.NewBillingService(nil, llm.NewTokenBudgetLimiter(), noop, "https://app.scandrix.dev", "rzp_test_1", "sec_1", "wh_1")

	if _, err := svc.CancelCheckoutOrder(ctx, uuid.Nil, razorpay.CancelCheckoutRequest{OrderID: "order_1"}); err == nil {
		t.Fatal("expected error for missing workspace id")
	}
	if _, err := svc.CancelCheckoutOrder(ctx, uuid.New(), razorpay.CancelCheckoutRequest{OrderID: "   "}); err == nil {
		t.Fatal("expected error for empty order id")
	}

	res, err := svc.CancelCheckoutOrder(ctx, uuid.New(), razorpay.CancelCheckoutRequest{
		OrderID:         "order_unit_exit_1",
		Reason:          "modal_dismissed",
		PlanTier:        "TEAM",
		BillingInterval: "annual",
		Quantity:        4,
		RecipientEmail:  "founder@acme.dev",
		RecipientName:   "Tarun",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.Status != "cancelled" || !res.EmailSent || res.AlreadyNotified {
		t.Fatalf("unexpected cancel result: %+v", res)
	}
	if noop.LastRecipient != "founder@acme.dev" || noop.LastLifecycleAction != "checkout_cancelled" {
		t.Fatalf("unexpected mailer dispatch: recipient=%s action=%s", noop.LastRecipient, noop.LastLifecycleAction)
	}
	if !strings.Contains(noop.LastSubject, "Teams Plan") {
		t.Fatalf("expected normalized Teams Plan in subject, got %q", noop.LastSubject)
	}
}

func TestBillingServiceCancelCheckoutDBIdempotency(t *testing.T) {
	repo, wsID := billingTestRepository(t)
	otherWsID := uuid.New()
	ctx := context.Background()

	orderID := "order_db_cancel_" + uuid.NewString()[:8]
	if err := repo.RecordBillingTransaction(ctx, &models.BillingTransaction{
		ID:              uuid.New(),
		WorkspaceID:     wsID,
		Provider:        "razorpay",
		OrderID:         orderID,
		Amount:          800,
		Currency:        "USD",
		PlanTier:        "TEAM",
		BillingInterval: "monthly",
		Quantity:        2,
		Status:          "created",
		Receipt:         "rcpt_test_cancel",
	}); err != nil {
		t.Fatalf("seed billing transaction: %v", err)
	}

	noop := mailer.NewNoopSender()
	svc := razorpay.NewBillingService(repo, llm.NewTokenBudgetLimiter(), noop, "https://app.scandrix.dev", "rzp_test_1", "sec_1", "wh_1")

	// Cross-tenant cancellation attempt must fail closed.
	if _, err := svc.CancelCheckoutOrder(ctx, otherWsID, razorpay.CancelCheckoutRequest{
		OrderID:        orderID,
		RecipientEmail: "attacker@example.com",
	}); err == nil {
		t.Fatal("expected cross-tenant cancel checkout attempt to fail")
	}

	// First cancellation marks transaction cancelled and sends one email.
	first, err := svc.CancelCheckoutOrder(ctx, wsID, razorpay.CancelCheckoutRequest{
		OrderID:        orderID,
		Reason:         "modal_dismissed",
		RecipientEmail: "buyer@acme.dev",
	})
	if err != nil {
		t.Fatalf("first cancel failed: %v", err)
	}
	if first.Status != "cancelled" || !first.EmailSent || first.AlreadyNotified {
		t.Fatalf("expected first cancel email_sent=true, got %+v", first)
	}
	if len(noop.SentActions) != 1 {
		t.Fatalf("expected exactly 1 email dispatched, got %d", len(noop.SentActions))
	}

	// Second cancellation (e.g. concurrent pagehide + ondismiss) must be idempotent.
	second, err := svc.CancelCheckoutOrder(ctx, wsID, razorpay.CancelCheckoutRequest{
		OrderID:        orderID,
		Reason:         "page_closed",
		RecipientEmail: "buyer@acme.dev",
	})
	if err != nil {
		t.Fatalf("second cancel failed: %v", err)
	}
	if !second.AlreadyNotified || second.EmailSent {
		t.Fatalf("expected idempotent already_notified=true without duplicate email, got %+v", second)
	}
	if len(noop.SentActions) != 1 {
		t.Fatalf("expected zero duplicate emails on repeat cancel, got %d", len(noop.SentActions))
	}

	// Captured order must never be overwritten to cancelled or trigger cancel email.
	capturedOrderID := "order_db_captured_" + uuid.NewString()[:8]
	if err := repo.RecordBillingTransaction(ctx, &models.BillingTransaction{
		ID:              uuid.New(),
		WorkspaceID:     wsID,
		Provider:        "razorpay",
		OrderID:         capturedOrderID,
		PaymentID:       "pay_captured_1",
		Amount:          800,
		Currency:        "USD",
		PlanTier:        "TEAM",
		BillingInterval: "monthly",
		Quantity:        1,
		Status:          "captured",
		Receipt:         "rcpt_test_captured",
	}); err != nil {
		t.Fatalf("seed captured transaction: %v", err)
	}
	capturedRes, err := svc.CancelCheckoutOrder(ctx, wsID, razorpay.CancelCheckoutRequest{
		OrderID:        capturedOrderID,
		RecipientEmail: "buyer@acme.dev",
	})
	if err != nil {
		t.Fatalf("cancel on captured order returned unexpected error: %v", err)
	}
	if capturedRes.Status != "captured" || capturedRes.EmailSent {
		t.Fatalf("expected captured order to remain captured with no cancel email, got %+v", capturedRes)
	}
}
