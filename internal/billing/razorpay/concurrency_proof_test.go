package razorpay_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/auth/mailer"
	"github.com/scandrix/backend/internal/billing/razorpay"
	"github.com/scandrix/backend/internal/enterprise/license"
	"github.com/scandrix/backend/internal/llm"
	"github.com/scandrix/backend/internal/notifications/templates"
	"github.com/scandrix/backend/pkg/models"
	"github.com/stretchr/testify/require"
)

const (
	proofKeyID         = "rzp_test_concurrency"
	proofKeySecret     = "billing-concurrency-proof-key-secret"
	proofWebhookSecret = "billing-concurrency-proof-webhook-secret"
)

func signedPaymentProof(orderID, paymentID string) string {
	mac := hmac.New(sha256.New, []byte(proofKeySecret))
	mac.Write([]byte(orderID + "|" + paymentID))
	return hex.EncodeToString(mac.Sum(nil))
}

func signedWebhookProof(payload []byte) string {
	mac := hmac.New(sha256.New, []byte(proofWebhookSecret))
	mac.Write(payload)
	return hex.EncodeToString(mac.Sum(nil))
}

type billingSpyMailer struct {
	*mailer.NoopSender
	invoiceEmails atomic.Int32
	welcomeEmails atomic.Int32
	creditEmails  atomic.Int32
}

func newBillingSpyMailer() *billingSpyMailer {
	return &billingSpyMailer{NoopSender: mailer.NewNoopSender()}
}

func (m *billingSpyMailer) SendPaymentInvoiceEmail(ctx context.Context, recipientEmail string, invoice templates.InvoiceDetails) error {
	m.invoiceEmails.Add(1)
	return m.NoopSender.SendPaymentInvoiceEmail(ctx, recipientEmail, invoice)
}

func (m *billingSpyMailer) SendSubscriptionWelcomeEmail(ctx context.Context, recipientEmail, subscriberName, orgName, planTier string, monthlyTokens int64, allocatedModels []string, dashboardURL string) error {
	m.welcomeEmails.Add(1)
	return m.NoopSender.SendSubscriptionWelcomeEmail(ctx, recipientEmail, subscriberName, orgName, planTier, monthlyTokens, allocatedModels, dashboardURL)
}

func (m *billingSpyMailer) SendCreditsPurchasedEmail(ctx context.Context, recipientEmail string, details templates.CreditsPurchasedDetails) error {
	m.creditEmails.Add(1)
	return m.NoopSender.SendCreditsPurchasedEmail(ctx, recipientEmail, details)
}

func TestConcurrencyProof_CheckoutIdempotencyKey(t *testing.T) {
	repo, workspace := billingTestRepository(t)
	ctx := context.Background()

	var razorpayOrderCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req razorpay.OrderRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		n := razorpayOrderCalls.Add(1)
		_ = json.NewEncoder(w).Encode(razorpay.OrderResponse{
			ID:        fmt.Sprintf("order_idem_%d_%s", n, uuid.NewString()[:8]),
			Entity:    "order",
			Amount:    req.Amount,
			AmountDue: req.Amount,
			Currency:  req.Currency,
			Receipt:   req.Receipt,
			Status:    "created",
		})
	}))
	defer server.Close()

	client := razorpay.NewRazorpayClient(proofKeyID, proofKeySecret)
	client.SetBaseURL(server.URL)
	service := razorpay.NewBillingService(repo, nil, newBillingSpyMailer(), "https://app.scandrix.dev", proofKeyID, proofKeySecret, proofWebhookSecret)
	service.SetClient(client)

	const workers = 20
	idemKey := "checkout-idem-" + uuid.NewString()
	start := make(chan struct{})
	var wg sync.WaitGroup
	results := make(chan *razorpay.CreateOrderResponse, workers)
	errs := make(chan error, workers)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			resp, err := service.CreateSubscriptionOrderWithIdempotency(
				ctx, workspace, license.TierTeam, "INR", "monthly", 2, "", idemKey,
			)
			if err != nil {
				errs <- err
				return
			}
			results <- resp
		}()
	}
	close(start)
	wg.Wait()
	close(results)
	close(errs)

	for err := range errs {
		require.NoError(t, err)
	}
	var orderIDs []string
	for res := range results {
		require.NotNil(t, res)
		orderIDs = append(orderIDs, res.OrderID)
	}
	require.Len(t, orderIDs, workers)
	for _, id := range orderIDs {
		require.Equal(t, orderIDs[0], id, "all concurrent idempotent requests must receive identical order_id")
	}
	require.EqualValues(t, 1, razorpayOrderCalls.Load(), "idempotency must allow only 1 upstream Razorpay order HTTP call")

	var dbCount int
	require.NoError(t, repo.Client().ExecWithTenant(ctx, workspace, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT COUNT(*)
			FROM billing_transactions
			WHERE workspace_id = $1 AND idempotency_key = $2
		`, workspace, idemKey).Scan(&dbCount)
	}))
	require.Equal(t, 1, dbCount, "billing_transactions must contain strictly 1 row for workspace + idempotency_key")
}

func TestConcurrencyProof_CouponMaxPerWorkspaceAndGlobalCap(t *testing.T) {
	t.Run("max_per_workspace=1 under 20 parallel checkouts", func(t *testing.T) {
		repo, workspace := billingTestRepository(t)
		ctx := context.Background()
		couponCode := "WS1_" + strings.ToUpper(strings.ReplaceAll(uuid.NewString()[:8], "-", ""))

		require.NoError(t, repo.Client().ExecAsSystem(ctx, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `
				INSERT INTO billing_coupons (
					code, discount_type, discount_value, currency, applicable_tiers,
					max_redemptions, times_redeemed, max_per_workspace, active
				) VALUES ($1, 'percent', 50, 'INR', '["TEAM","PRO","ENTERPRISE"]'::jsonb, 100, 0, 1, true)
			`, couponCode)
			return err
		}))

		var razorpayOrderCalls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req razorpay.OrderRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			n := razorpayOrderCalls.Add(1)
			_ = json.NewEncoder(w).Encode(razorpay.OrderResponse{
				ID:        fmt.Sprintf("order_cpn_%d_%s", n, uuid.NewString()[:8]),
				Entity:    "order",
				Amount:    req.Amount,
				AmountDue: req.Amount,
				Currency:  req.Currency,
				Receipt:   req.Receipt,
				Status:    "created",
			})
		}))
		defer server.Close()

		client := razorpay.NewRazorpayClient(proofKeyID, proofKeySecret)
		client.SetBaseURL(server.URL)
		service := razorpay.NewBillingService(repo, nil, newBillingSpyMailer(), "https://app.scandrix.dev", proofKeyID, proofKeySecret, proofWebhookSecret)
		service.SetClient(client)

		const workers = 20
		start := make(chan struct{})
		var wg sync.WaitGroup
		var succeeded atomic.Int32
		var failed atomic.Int32

		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				idemKey := fmt.Sprintf("ws-cpn-%d-%s", idx, uuid.NewString()[:8])
				_, err := service.CreateSubscriptionOrderWithIdempotency(
					ctx, workspace, license.TierTeam, "INR", "monthly", 1, couponCode, idemKey,
				)
				if err == nil {
					succeeded.Add(1)
				} else {
					failed.Add(1)
				}
			}(i)
		}
		close(start)
		wg.Wait()

		require.EqualValues(t, 1, succeeded.Load(), "strictly 1 checkout may redeem max_per_workspace=1 coupon")
		require.EqualValues(t, workers-1, failed.Load(), "19 concurrent checkouts must fail")
		require.EqualValues(t, 1, razorpayOrderCalls.Load(), "failed coupon claims must abort BEFORE calling Razorpay")

		var timesRedeemed, redemptionRows int
		require.NoError(t, repo.Client().ExecAsSystem(ctx, func(tx pgx.Tx) error {
			if err := tx.QueryRow(ctx, `SELECT times_redeemed FROM billing_coupons WHERE code = $1`, couponCode).Scan(&timesRedeemed); err != nil {
				return err
			}
			return tx.QueryRow(ctx, `SELECT COUNT(*) FROM billing_coupon_redemptions WHERE coupon_code = $1`, couponCode).Scan(&redemptionRows)
		}))
		require.Equal(t, 1, timesRedeemed)
		require.Equal(t, 1, redemptionRows)
	})

	t.Run("max_redemptions=1 global cap across 20 workspaces", func(t *testing.T) {
		const workers = 20
		workspaces := make([]uuid.UUID, 0, workers)
		var repo = func() *razorpay.BillingService { return nil }()
		_ = repo

		baseRepo, firstWS := billingTestRepository(t)
		workspaces = append(workspaces, firstWS)
		for i := 1; i < workers; i++ {
			_, ws := billingTestRepository(t)
			workspaces = append(workspaces, ws)
		}

		ctx := context.Background()
		couponCode := "GLOBAL1_" + strings.ToUpper(strings.ReplaceAll(uuid.NewString()[:8], "-", ""))

		require.NoError(t, baseRepo.Client().ExecAsSystem(ctx, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `
				INSERT INTO billing_coupons (
					code, discount_type, discount_value, currency, applicable_tiers,
					max_redemptions, times_redeemed, max_per_workspace, active
				) VALUES ($1, 'percent', 25, 'INR', '["TEAM","PRO","ENTERPRISE"]'::jsonb, 1, 0, 1, true)
			`, couponCode)
			return err
		}))

		var razorpayOrderCalls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req razorpay.OrderRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			n := razorpayOrderCalls.Add(1)
			_ = json.NewEncoder(w).Encode(razorpay.OrderResponse{
				ID:        fmt.Sprintf("order_gcpn_%d_%s", n, uuid.NewString()[:8]),
				Entity:    "order",
				Amount:    req.Amount,
				AmountDue: req.Amount,
				Currency:  req.Currency,
				Receipt:   req.Receipt,
				Status:    "created",
			})
		}))
		defer server.Close()

		client := razorpay.NewRazorpayClient(proofKeyID, proofKeySecret)
		client.SetBaseURL(server.URL)
		service := razorpay.NewBillingService(baseRepo, nil, newBillingSpyMailer(), "https://app.scandrix.dev", proofKeyID, proofKeySecret, proofWebhookSecret)
		service.SetClient(client)

		start := make(chan struct{})
		var wg sync.WaitGroup
		var succeeded atomic.Int32
		var failed atomic.Int32

		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				idemKey := fmt.Sprintf("global-cpn-%d-%s", idx, uuid.NewString()[:8])
				_, err := service.CreateSubscriptionOrderWithIdempotency(
					ctx, workspaces[idx], license.TierTeam, "INR", "monthly", 1, couponCode, idemKey,
				)
				if err == nil {
					succeeded.Add(1)
				} else {
					failed.Add(1)
				}
			}(i)
		}
		close(start)
		wg.Wait()

		require.EqualValues(t, 1, succeeded.Load(), "strictly 1 workspace may claim a global max_redemptions=1 coupon")
		require.EqualValues(t, workers-1, failed.Load())
		require.EqualValues(t, 1, razorpayOrderCalls.Load())

		var timesRedeemed, redemptionRows int
		require.NoError(t, baseRepo.Client().ExecAsSystem(ctx, func(tx pgx.Tx) error {
			if err := tx.QueryRow(ctx, `SELECT times_redeemed FROM billing_coupons WHERE code = $1`, couponCode).Scan(&timesRedeemed); err != nil {
				return err
			}
			return tx.QueryRow(ctx, `SELECT COUNT(*) FROM billing_coupon_redemptions WHERE coupon_code = $1`, couponCode).Scan(&redemptionRows)
		}))
		require.Equal(t, 1, timesRedeemed)
		require.Equal(t, 1, redemptionRows)
	})
}

func TestConcurrencyProof_UpgradeWebhookAndVerifySingleEmailAuditCredit(t *testing.T) {
	t.Run("10 VerifyAndUpgrade + 10 ProcessWebhook send exactly 1 invoice + 1 welcome + 1 audit row", func(t *testing.T) {
		repo, workspace := billingTestRepository(t)
		ctx := context.Background()

		orderID := "order_up_" + uuid.NewString()[:8]
		payID := "pay_up_" + uuid.NewString()[:8]
		txRecord := &models.BillingTransaction{
			ID:              uuid.New(),
			WorkspaceID:     workspace,
			Provider:        "razorpay",
			OrderID:         orderID,
			Amount:          85000,
			Currency:        "INR",
			PlanTier:        "TEAM",
			BillingInterval: "monthly",
			Quantity:        1,
			Status:          "created",
		}
		require.NoError(t, repo.RecordBillingTransaction(ctx, txRecord))

		payment := razorpay.PaymentResponse{
			ID:       payID,
			OrderID:  orderID,
			Amount:   txRecord.Amount,
			Currency: txRecord.Currency,
			Status:   "captured",
		}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(payment)
		}))
		defer server.Close()

		spyMail := newBillingSpyMailer()
		client := razorpay.NewRazorpayClient(proofKeyID, proofKeySecret)
		client.SetBaseURL(server.URL)
		service := razorpay.NewBillingService(repo, llm.NewTokenBudgetLimiter(), spyMail, "https://app.scandrix.dev", proofKeyID, proofKeySecret, proofWebhookSecret)
		service.SetClient(client)

		verifyReq := razorpay.VerifyPaymentRequest{
			OrderID:   orderID,
			PaymentID: payID,
			Signature: signedPaymentProof(orderID, payID),
		}
		webhookPayload := []byte(fmt.Sprintf(
			`{"event":"payment.captured","payload":{"payment":{"entity":{"id":"%s","order_id":"%s"}}}}`,
			payID, orderID,
		))
		webhookSig := signedWebhookProof(webhookPayload)

		const half = 10
		start := make(chan struct{})
		var wg sync.WaitGroup
		errs := make(chan error, half*2)

		for i := 0; i < half; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_, err := service.VerifyAndUpgrade(ctx, workspace, verifyReq)
				errs <- err
			}()
		}
		for i := 0; i < half; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				errs <- service.ProcessWebhook(ctx, webhookPayload, webhookSig)
			}()
		}
		close(start)
		wg.Wait()
		close(errs)

		for err := range errs {
			require.NoError(t, err)
		}

		require.EqualValues(t, 1, spyMail.invoiceEmails.Load(), "strictly 1 payment invoice email must be sent")
		require.EqualValues(t, 1, spyMail.welcomeEmails.Load(), "strictly 1 subscription welcome email must be sent")

		var licensesCount, auditCount int
		require.NoError(t, repo.Client().ExecWithTenant(ctx, workspace, func(tx pgx.Tx) error {
			if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM organization_licenses WHERE workspace_id = $1`, workspace).Scan(&licensesCount); err != nil {
				return err
			}
			return tx.QueryRow(ctx, `SELECT COUNT(*) FROM audit_logs WHERE workspace_id = $1 AND action = 'workspace.plan_upgrade'`, workspace).Scan(&auditCount)
		}))
		require.Equal(t, 1, licensesCount)
		require.Equal(t, 1, auditCount)
	})

	t.Run("20 concurrent VerifyCreditPayment write strictly 1 org_credit_ledger row", func(t *testing.T) {
		repo, workspace := billingTestRepository(t)
		ctx := context.Background()

		orderID := "order_cred_" + uuid.NewString()[:8]
		payID := "pay_cred_" + uuid.NewString()[:8]
		require.NoError(t, repo.CreateCreditCheckoutOrder(
			ctx, workspace, orderID, 25.00, 25.00, 0, "USD", "plink_"+uuid.NewString()[:8], "https://rzp.io/test",
		))

		payment := razorpay.PaymentResponse{
			ID:       payID,
			OrderID:  orderID,
			Amount:   2500,
			Currency: "USD",
			Status:   "captured",
		}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(payment)
		}))
		defer server.Close()

		creditMailer := newBillingSpyMailer()
		client := razorpay.NewRazorpayClient(proofKeyID, proofKeySecret)
		client.SetBaseURL(server.URL)
		service := razorpay.NewBillingService(repo, nil, creditMailer, "https://app.scandrix.dev", proofKeyID, proofKeySecret, proofWebhookSecret)
		service.SetClient(client)

		sig := signedPaymentProof(orderID, payID)
		const workers = 20
		start := make(chan struct{})
		var wg sync.WaitGroup
		errs := make(chan error, workers)
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_, err := service.VerifyCreditPayment(ctx, workspace, orderID, payID, sig)
				errs <- err
			}()
		}
		close(start)
		wg.Wait()
		close(errs)
		for err := range errs {
			require.NoError(t, err)
		}

		require.EqualValues(t, 1, creditMailer.creditEmails.Load(), "strictly 1 credits_purchased email must be sent")

		var ledgerRows int
		var totalCredits int
		require.NoError(t, repo.Client().ExecWithTenant(ctx, workspace, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, `
				SELECT COUNT(*), COALESCE(SUM(delta_credits), 0)
				FROM org_credit_ledger
				WHERE workspace_id = $1 AND payment_id = $2
			`, workspace, payID).Scan(&ledgerRows, &totalCredits)
		}))
		require.Equal(t, 1, ledgerRows, "org_credit_ledger must record strictly 1 entry for payment_id")
		require.Equal(t, 2500, totalCredits)
	})
}
