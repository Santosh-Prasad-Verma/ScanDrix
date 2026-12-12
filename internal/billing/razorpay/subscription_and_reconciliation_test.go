package razorpay_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/api/controllers"
	"github.com/scandrix/backend/internal/billing/razorpay"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/pkg/models"
	"github.com/stretchr/testify/require"
)

func signWebhookPayload(payload []byte) string {
	mac := hmac.New(sha256.New, []byte(fixturePaymentSecret))
	mac.Write(payload)
	return hex.EncodeToString(mac.Sum(nil))
}

// TestBillingSubscriptionWebhookLifecycleWithoutOrderIDOrTrustedNotes verifies that:
// 1. subscription.* webhooks lacking order_id resolve their tenant solely from billing_subscriptions
//    (ignoring/replacing forged notes["workspace_id"] and stripping PII);
// 2. subscription.activated, charged, pending, halted, and cancelled transition license tier,
//    seat count, expiry, dunning_state, and billing_subscriptions status accurately;
// 3. unknown subscription IDs fail closed with 422.
func TestBillingSubscriptionWebhookLifecycleWithoutOrderIDOrTrustedNotes(t *testing.T) {
	repo, wsA := billingTestRepository(t)
	_, wsB := billingTestRepository(t)
	ctx := context.Background()

	subID := "sub_live_" + uuid.NewString()[:8]
	annualEnd := time.Now().UTC().AddDate(1, 0, 0).Truncate(time.Second)

	mockRzp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost && r.URL.Path == "/subscriptions" {
			_ = json.NewEncoder(w).Encode(razorpay.SubscriptionResponse{
				ID:           subID,
				Entity:       "subscription",
				PlanID:       "plan_ent_annual",
				Status:       "created",
				Quantity:     15,
				CurrentStart: time.Now().UTC().Unix(),
				CurrentEnd:   annualEnd.Unix(),
				ShortURL:     "https://rzp.io/i/" + subID,
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer mockRzp.Close()

	svc := razorpay.NewBillingService(repo, nil, nil, "", "rzp_test_fixture", fixturePaymentSecret, fixturePaymentSecret)
	client := razorpay.NewRazorpayClient("rzp_test_fixture", fixturePaymentSecret)
	client.SetBaseURL(mockRzp.URL)
	svc.SetClient(client)

	// Create recurring subscription for wsA (15 seats, ENTERPRISE, annual).
	createdSub, err := svc.CreateRazorpaySubscription(ctx, wsA, "plan_ent_annual", "ENTERPRISE", "annual", 15)
	require.NoError(t, err)
	require.Equal(t, subID, createdSub.ID)

	ctrl := controllers.NewBillingController(svc, repo, nil)
	routes := ctrl.WebhookRoutes()

	// Unknown subscription must be rejected 422 even if attacker sets notes.workspace_id = wsA.
	unknownBody := []byte(fmt.Sprintf(`{
		"event":"subscription.activated",
		"payload":{"subscription":{"entity":{"id":"sub_unknown_forged","quantity":99,"notes":{"workspace_id":"%s"}}}}
	}`, wsA.String()))
	unknownReq := httptest.NewRequest(http.MethodPost, "/razorpay", bytes.NewReader(unknownBody))
	unknownReq.Header.Set("X-Razorpay-Signature", signWebhookPayload(unknownBody))
	unknownRec := httptest.NewRecorder()
	routes.ServeHTTP(unknownRec, unknownReq)
	require.Equal(t, http.StatusUnprocessableEntity, unknownRec.Code)

	// Replay subscription.activated with NO order_id and FORGED workspace_id targeting wsB + PII.
	activatedBody := []byte(fmt.Sprintf(`{
		"event":"subscription.activated",
		"payload":{
			"payment":{"entity":{"email":"forged-pii@evil.test"}},
			"subscription":{"entity":{
				"id":"%s",
				"plan_id":"plan_ent_annual",
				"status":"active",
				"quantity":15,
				"current_end":%d,
				"notes":{"workspace_id":"%s","email":"forged-note@evil.test"}
			}}
		}
	}`, subID, annualEnd.Unix(), wsB.String()))
	actReq := httptest.NewRequest(http.MethodPost, "/razorpay", bytes.NewReader(activatedBody))
	actReq.Header.Set("X-Razorpay-Signature", signWebhookPayload(activatedBody))
	actRec := httptest.NewRecorder()
	routes.ServeHTTP(actRec, actReq)
	require.Equal(t, http.StatusOK, actRec.Code)

	// Verify HTTP webhook preparation resolved wsA (NOT forged wsB) and completed activation.
	require.Eventually(t, func() bool {
		lic, lErr := repo.GetActiveLicense(ctx, wsA)
		return lErr == nil && lic != nil && lic.PlanTier == "ENTERPRISE" && lic.TotalSeats == 15
	}, 10*time.Second, 25*time.Millisecond, "subscription.activated must activate ENTERPRISE license with 15 seats on wsA")

	// Ensure wsB was never modified by the forged notes.
	licB, err := repo.GetActiveLicense(ctx, wsB)
	require.NoError(t, err)
	if licB != nil {
		require.NotEqual(t, "ENTERPRISE", licB.PlanTier)
	}

	// Ensure outbox sanitized client PII/forged notes and stamped wsA in subscription.entity.notes.
	require.NoError(t, repo.Client().ExecWithTenant(ctx, wsA, func(tx pgx.Tx) error {
		var outboxPayload string
		if qErr := tx.QueryRow(ctx, `SELECT payload::text FROM outbox_events WHERE workspace_id = $1 AND event_type = 'billing.razorpay.webhook' ORDER BY created_at DESC LIMIT 1`, wsA).Scan(&outboxPayload); qErr != nil {
			return qErr
		}
		require.NotContains(t, outboxPayload, "forged-pii@evil.test")
		require.NotContains(t, outboxPayload, "forged-note@evil.test")
		require.NotContains(t, outboxPayload, wsB.String())
		require.Contains(t, outboxPayload, wsA.String())
		return nil
	}))

	// Verify billing_subscriptions row reflects active state and license expires ~1 year out.
	subRec, err := repo.LookupWorkspaceBySubscriptionID(ctx, subID)
	require.NoError(t, err)
	require.NotNil(t, subRec)
	require.Equal(t, "active", subRec.Status)
	licA, err := repo.GetActiveLicense(ctx, wsA)
	require.NoError(t, err)
	require.WithinDuration(t, annualEnd, licA.ExpiresAt, 2*time.Minute)

	// subscription.charged (renewal) with forged notes and NO order_id extends expiry cleanly.
	renewedEnd := time.Now().UTC().AddDate(1, 1, 0).Truncate(time.Second)
	chargedPayID := "pay_sub_cycle_" + uuid.NewString()[:8]
	chargedBody := []byte(fmt.Sprintf(`{
		"event":"subscription.charged",
		"payload":{
			"payment":{"entity":{"id":"%s","amount":12240000,"currency":"INR"}},
			"subscription":{"entity":{"id":"%s","quantity":15,"current_end":%d,"notes":{"workspace_id":"%s"}}}
		}
	}`, chargedPayID, subID, renewedEnd.Unix(), wsB.String()))
	require.NoError(t, svc.ProcessWebhook(ctx, chargedBody, signWebhookPayload(chargedBody)))
	licAfterCharge, err := repo.GetActiveLicense(ctx, wsA)
	require.NoError(t, err)
	require.WithinDuration(t, renewedEnd, licAfterCharge.ExpiresAt, 2*time.Minute)

	// subscription.pending sets dunning_state = 'past_due'.
	pendingBody := []byte(fmt.Sprintf(`{"event":"subscription.pending","payload":{"subscription":{"entity":{"id":"%s"}}}}`, subID))
	require.NoError(t, svc.ProcessWebhook(ctx, pendingBody, signWebhookPayload(pendingBody)))
	require.NoError(t, repo.Client().ExecWithTenant(ctx, wsA, func(tx pgx.Tx) error {
		var dunning string
		require.NoError(t, tx.QueryRow(ctx, `SELECT dunning_state FROM organization_licenses WHERE workspace_id = $1`, wsA).Scan(&dunning))
		require.Equal(t, "past_due", dunning)
		return nil
	}))

	// subscription.halted downgrades workspace cleanly to COMMUNITY with 0 seats and updates billing_subscriptions.
	haltedBody := []byte(fmt.Sprintf(`{"event":"subscription.halted","payload":{"subscription":{"entity":{"id":"%s"}}}}`, subID))
	require.NoError(t, svc.ProcessWebhook(ctx, haltedBody, signWebhookPayload(haltedBody)))
	licHalted, err := repo.GetActiveLicense(ctx, wsA)
	require.NoError(t, err)
	require.Equal(t, "COMMUNITY", licHalted.PlanTier)
	require.Equal(t, 0, licHalted.TotalSeats)
	subHalted, err := repo.LookupWorkspaceBySubscriptionID(ctx, subID)
	require.NoError(t, err)
	require.Equal(t, "halted", subHalted.Status)

	// Second workspace: test subscription.cancelled preserves access through future current_end.
	_, wsC := billingTestRepository(t)
	subCancelID := "sub_cancel_" + uuid.NewString()[:8]
	cancelEnd := time.Now().UTC().Add(30 * 24 * time.Hour).Truncate(time.Second)
	require.NoError(t, repo.UpsertBillingSubscription(ctx, &database.BillingSubscriptionRecord{
		WorkspaceID:     wsC,
		SubscriptionID:  subCancelID,
		PlanID:          "plan_team_monthly",
		PlanTier:        "TEAM",
		BillingInterval: "monthly",
		SeatCount:       8,
		Status:          "created",
		CurrentEnd:      &cancelEnd,
	}))
	cancelActBody := []byte(fmt.Sprintf(`{"event":"subscription.activated","payload":{"subscription":{"entity":{"id":"%s","quantity":8,"current_end":%d}}}}`, subCancelID, cancelEnd.Unix()))
	require.NoError(t, svc.ProcessWebhook(ctx, cancelActBody, signWebhookPayload(cancelActBody)))

	cancelledBody := []byte(fmt.Sprintf(`{"event":"subscription.cancelled","payload":{"subscription":{"entity":{"id":"%s","current_end":%d}}}}`, subCancelID, cancelEnd.Unix()))
	require.NoError(t, svc.ProcessWebhook(ctx, cancelledBody, signWebhookPayload(cancelledBody)))

	subCancelled, err := repo.LookupWorkspaceBySubscriptionID(ctx, subCancelID)
	require.NoError(t, err)
	require.Equal(t, "cancelled", subCancelled.Status)
	require.NotNil(t, subCancelled.CancelledAt)
	require.NoError(t, repo.Client().ExecWithTenant(ctx, wsC, func(tx pgx.Tx) error {
		var dunning, schedTier string
		require.NoError(t, tx.QueryRow(ctx, `SELECT dunning_state, COALESCE(scheduled_plan_tier, '') FROM organization_licenses WHERE workspace_id = $1`, wsC).Scan(&dunning, &schedTier))
		require.Equal(t, "cancelled", dunning)
		require.Equal(t, "COMMUNITY", schedTier)
		return nil
	}))
}

// TestReconcileTransactionLedgerHonoursSeatsAndAnnualTerm proves ledger reconciliation reads
// real purchased seat count, annual interval, and plan_configurations features instead of
// hardcoded (5, 1) seats, 1-month expiry, or synthetic 1000 bonus credits.
func TestReconcileTransactionLedgerHonoursSeatsAndAnnualTerm(t *testing.T) {
	repo, wsID := billingTestRepository(t)
	ctx := context.Background()

	orderID := "order_reconcile_" + uuid.NewString()[:8]
	payID := "pay_reconcile_" + uuid.NewString()[:8]

	require.NoError(t, repo.RecordBillingTransaction(ctx, &models.BillingTransaction{
		ID:              uuid.New(),
		WorkspaceID:     wsID,
		Provider:        "razorpay",
		OrderID:         orderID,
		Amount:          20400000, // 25 annual seats
		Currency:        "INR",
		PlanTier:        "TEAM",
		BillingInterval: "annual",
		Quantity:        25,
		Status:          "created",
	}))

	beforeReconcile := time.Now().UTC()
	require.NoError(t, repo.ReconcileTransactionLedger(ctx, wsID, orderID, payID, "captured", "recovered annual 25-seat order"))

	storedTx, err := repo.GetBillingTransaction(ctx, wsID, orderID)
	require.NoError(t, err)
	require.Equal(t, "captured", storedTx.Status)
	require.Equal(t, payID, storedTx.PaymentID)

	lic, err := repo.GetActiveLicense(ctx, wsID)
	require.NoError(t, err)
	require.Equal(t, "TEAM", lic.PlanTier)
	require.Equal(t, 25, lic.TotalSeats, "reconciliation must honour purchased 25 seats, not hardcode 5")
	require.True(t, lic.ExpiresAt.After(beforeReconcile.AddDate(0, 11, 0)), "annual reconciliation must grant ~1 year expiry, not 1 month (got %v)", lic.ExpiresAt)
	require.NotContains(t, lic.FeaturesEnabled, "saml_sso", "TEAM reconciliation must use plan_configurations features, not hardcoded Enterprise list")

	require.NoError(t, repo.Client().ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		var seatCap, ledgerCount int
		require.NoError(t, tx.QueryRow(ctx, `SELECT max_seats FROM organization_billing_seats WHERE workspace_id = $1`, wsID).Scan(&seatCap))
		require.Equal(t, 25, seatCap)
		require.NoError(t, tx.QueryRow(ctx, `SELECT COUNT(*) FROM org_credit_ledger WHERE workspace_id = $1`, wsID).Scan(&ledgerCount))
		require.Equal(t, 0, ledgerCount, "plan reconciliation must not invent 1000 bonus credits")
		return nil
	}))
}
