package controllers

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/api/controllers"
	scandrixMiddleware "github.com/scandrix/backend/internal/api/middleware"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/billing/ledger"
	"github.com/scandrix/backend/internal/billing/stripe"
	"github.com/scandrix/backend/internal/enterprise/rbac"
	"github.com/scandrix/backend/internal/rules"
	"github.com/scandrix/backend/pkg/models"
	"github.com/stretchr/testify/require"
)

type stubCtrlLedgerStore struct {
	mu            sync.Mutex
	balances      map[uuid.UUID]ledger.BalanceSnapshot
	idempotency   map[string]int64
	reservations  map[uuid.UUID]int64
	ops           map[uuid.UUID]ledger.OperationType
	settled       map[uuid.UUID]bool
	failNextGrant bool
}

func newStubCtrlLedgerStore() *stubCtrlLedgerStore {
	return &stubCtrlLedgerStore{
		balances:     make(map[uuid.UUID]ledger.BalanceSnapshot),
		idempotency:  make(map[string]int64),
		reservations: make(map[uuid.UUID]int64),
		ops:          make(map[uuid.UUID]ledger.OperationType),
		settled:      make(map[uuid.UUID]bool),
	}
}

func (m *stubCtrlLedgerStore) Grant(ctx context.Context, req ledger.GrantRequest) (ledger.BalanceSnapshot, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failNextGrant {
		m.failNextGrant = false
		return ledger.BalanceSnapshot{}, false, errors.New("transient db failure")
	}
	k := req.WorkspaceID.String() + ":" + req.IdempotencyKey
	if _, ok := m.idempotency[k]; ok {
		return m.balances[req.WorkspaceID], true, nil
	}
	b := m.balances[req.WorkspaceID]
	b.WorkspaceID = req.WorkspaceID
	b.AvailableCredits += req.Credits
	b.MonthlyAllowance = req.MonthlyAllowance
	m.balances[req.WorkspaceID] = b
	m.idempotency[k] = req.Credits
	return b, false, nil
}

func (m *stubCtrlLedgerStore) Reserve(ctx context.Context, req ledger.ReserveRequest, credits int64, weight float64) (ledger.BalanceSnapshot, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := req.WorkspaceID.String() + ":" + req.IdempotencyKey
	if _, ok := m.idempotency[k]; ok {
		return m.balances[req.WorkspaceID], true, nil
	}
	b := m.balances[req.WorkspaceID]
	if b.AvailableCredits < credits {
		return b, false, ledger.ErrInsufficientCredits
	}
	b.AvailableCredits -= credits
	b.ReservedCredits += credits
	m.balances[req.WorkspaceID] = b
	m.reservations[req.ReservationID] += credits
	m.ops[req.ReservationID] = req.Operation
	m.idempotency[k] = credits
	return b, false, nil
}

func (m *stubCtrlLedgerStore) Settle(ctx context.Context, req ledger.SettleRequest, actualCredits int64, weight float64) (ledger.BalanceSnapshot, int64, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.settled[req.ReservationID] {
		return ledger.BalanceSnapshot{}, 0, false, ledger.ErrReservationAlreadySettled
	}
	origOp, hasOp := m.ops[req.ReservationID]
	res := m.reservations[req.ReservationID]
	if res <= 0 || !hasOp {
		return ledger.BalanceSnapshot{}, 0, false, ledger.ErrReservationNotFound
	}
	if origOp != req.Operation {
		return ledger.BalanceSnapshot{}, 0, false, ledger.ErrOperationMismatch
	}
	b := m.balances[req.WorkspaceID]
	refund := res - actualCredits
	b.AvailableCredits += refund
	b.ReservedCredits -= res
	m.balances[req.WorkspaceID] = b
	delete(m.reservations, req.ReservationID)
	m.settled[req.ReservationID] = true
	return b, actualCredits, false, nil
}

func (m *stubCtrlLedgerStore) MarkAlertPeriod(ctx context.Context, wsID uuid.UUID, threshold int, periodKey string) error {
	return nil
}

type stubCtrlPrefStore struct {
	states map[string]rules.CrossRepoGuidelineEntry
}

func (s *stubCtrlPrefStore) SetSoftOptOut(ctx context.Context, wsID, actor uuid.UUID, repo, path string, optedOut bool) error {
	s.states[repo+":"+path] = rules.CrossRepoGuidelineEntry{SourceRepo: repo, FilePath: path, SoftOptedOut: optedOut}
	return nil
}

func (s *stubCtrlPrefStore) HardEraseGuideline(ctx context.Context, wsID uuid.UUID, repo, path string) error {
	delete(s.states, repo+":"+path)
	return nil
}

func (s *stubCtrlPrefStore) ListStates(ctx context.Context, wsID uuid.UUID) (map[string]rules.CrossRepoGuidelineEntry, error) {
	return s.states, nil
}

func TestWorkspacePlatformController_StripeWebhookCheckoutAndLedgerRoutes(t *testing.T) {
	stripeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/checkout/sessions":
			_, _ = w.Write([]byte(`{"id":"cs_live_1","url":"https://checkout.stripe.com/pay/cs_live_1","status":"open"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer stripeSrv.Close()

	sc := stripe.NewClient("sk_test_ctrl_123")
	sc.SetBaseURL(stripeSrv.URL)
	ledgerStore := newStubCtrlLedgerStore()
	ledgerSvc := ledger.NewService(ledgerStore, nil)
	prefStore := &stubCtrlPrefStore{states: make(map[string]rules.CrossRepoGuidelineEntry)}

	ctrl := controllers.NewWorkspacePlatformController(nil).
		WithStripeOverrides(sc, "whsec_ctrl_secret").
		WithStripePriceCatalog(map[string]stripe.PriceSpec{
			"price_1": {
				PriceID:            "price_1",
				Currency:           "usd",
				CreditsPerUnit:     60,
				AmountCentsPerUnit: 2900,
				Mode:               "subscription",
			},
		}).
		WithAppBaseURL("https://app.scandrix.dev").
		WithLedgerService(ledgerSvc).
		WithGuidelineService(rules.NewCrossRepoGuidelineService(nil, nil, prefStore))

	policyEngine := rbac.NewPolicyEngine()
	r := chi.NewRouter()
	r.Post("/webhooks/stripe", ctrl.HandleStripeWebhook)
	r.Group(func(authR chi.Router) {
		ctrl.MountReadRoutes(authR)
		ctrl.MountWriteRoutes(authR)
		authR.Group(func(billRead chi.Router) {
			billRead.Use(rbac.RequirePolicy(policyEngine, rbac.ActionRead, rbac.ResourceBilling))
			ctrl.MountBillingReadRoutes(billRead)
		})
		authR.Group(func(billManage chi.Router) {
			billManage.Use(rbac.RequirePolicy(policyEngine, rbac.ActionManage, rbac.ResourceBilling))
			ctrl.MountBillingManageRoutes(billManage)
		})
	})

	wsID := uuid.New()
	userID := uuid.New()
	withRole := func(role models.UserRole) func(*http.Request) *http.Request {
		return func(req *http.Request) *http.Request {
			ctx := auth.WithWorkspaceContext(req.Context(), wsID)
			ctx = auth.WithAccountContext(ctx, &models.AccountProfile{
				ID:          userID,
				WorkspaceID: wsID,
				Email:       string(role) + "@scandrix.dev",
				Role:        role,
			})
			return req.WithContext(ctx)
		}
	}
	withTenant := withRole(models.RoleOwner)
	withAdmin := withRole(models.RoleAdmin)

	signStripe := func(payload []byte) string {
		nowUnix := time.Now().Unix()
		mac := hmac.New(sha256.New, []byte("whsec_ctrl_secret"))
		mac.Write([]byte(fmt.Sprintf("%d.", nowUnix)))
		mac.Write(payload)
		return fmt.Sprintf("t=%d,v1=%s", nowUnix, hex.EncodeToString(mac.Sum(nil)))
	}

	// 0. Billing catalog discovery reports configured Stripe state & Razorpay INR provider cleanly
	catRec := httptest.NewRecorder()
	r.ServeHTTP(catRec, withAdmin(httptest.NewRequest(http.MethodGet, "/billing/stripe/catalog", nil)))
	require.Equal(t, http.StatusOK, catRec.Code)
	require.Contains(t, catRec.Body.String(), `"stripe_configured":true`)
	require.Contains(t, catRec.Body.String(), `"inr_provider":"razorpay"`)
	require.Contains(t, catRec.Body.String(), `"price_1"`)

	unconfiguredCtrl := controllers.NewWorkspacePlatformController(nil).
		WithStripeOverrides(stripe.NewClient(""), "").
		WithStripePriceCatalog(map[string]stripe.PriceSpec{})
	unconfRouter := chi.NewRouter()
	unconfiguredCtrl.MountBillingReadRoutes(unconfRouter)
	unconfiguredCtrl.MountBillingManageRoutes(unconfRouter)
	unconfCatRec := httptest.NewRecorder()
	unconfRouter.ServeHTTP(unconfCatRec, withTenant(httptest.NewRequest(http.MethodGet, "/billing/stripe/catalog", nil)))
	require.Equal(t, http.StatusOK, unconfCatRec.Code)
	require.Contains(t, unconfCatRec.Body.String(), `"stripe_configured":false`)
	unconfChkRec := httptest.NewRecorder()
	unconfRouter.ServeHTTP(unconfChkRec, withTenant(httptest.NewRequest(http.MethodPost, "/billing/stripe/checkout", bytes.NewBufferString(`{"priceId":"price_1"}`))))
	require.Equal(t, http.StatusServiceUnavailable, unconfChkRec.Code)

	// 1. RBAC + input validation on Stripe checkout/invoice: ADMIN gets 403; OWNER succeeds
	adminChk := withAdmin(httptest.NewRequest(http.MethodPost, "/billing/stripe/checkout", bytes.NewBufferString(`{"priceId":"price_1","quantity":2,"successUrl":"https://app.scandrix.dev/ok","cancelUrl":"https://app.scandrix.dev/cancel"}`)))
	adminChkRec := httptest.NewRecorder()
	r.ServeHTTP(adminChkRec, adminChk)
	require.Equal(t, http.StatusForbidden, adminChkRec.Code)

	badOriginChk := withTenant(httptest.NewRequest(http.MethodPost, "/billing/stripe/checkout", bytes.NewBufferString(`{"priceId":"price_1","quantity":2,"successUrl":"https://evil.test/ok","cancelUrl":"https://app.scandrix.dev/cancel"}`)))
	badOriginRec := httptest.NewRecorder()
	r.ServeHTTP(badOriginRec, badOriginChk)
	require.Equal(t, http.StatusBadRequest, badOriginRec.Code)

	chkReq := withTenant(httptest.NewRequest(http.MethodPost, "/billing/stripe/checkout", bytes.NewBufferString(`{"priceId":"price_1","currency":"usd","quantity":2,"successUrl":"https://app.scandrix.dev/ok","cancelUrl":"https://app.scandrix.dev/cancel"}`)))
	chkRec := httptest.NewRecorder()
	r.ServeHTTP(chkRec, chkReq)
	require.Equal(t, http.StatusOK, chkRec.Code)
	require.Contains(t, chkRec.Body.String(), "cs_live_1")

	// 2. Unpaid checkout.session.completed must grant 0 credits; missing credits metadata must not default to 500
	unpaidPayload := []byte(fmt.Sprintf(`{"id":"evt_unpaid_1","type":"checkout.session.completed","data":{"object":{"payment_status":"unpaid","metadata":{"workspace_id":"%s","credits":"120"}}}}`, wsID.String()))
	unpaidReq := httptest.NewRequest(http.MethodPost, "/webhooks/stripe", bytes.NewReader(unpaidPayload))
	unpaidReq.Header.Set("Stripe-Signature", signStripe(unpaidPayload))
	unpaidRec := httptest.NewRecorder()
	r.ServeHTTP(unpaidRec, unpaidReq)
	require.Equal(t, http.StatusOK, unpaidRec.Code)
	require.Equal(t, int64(0), ledgerStore.balances[wsID].AvailableCredits)

	missingCreditsPayload := []byte(fmt.Sprintf(`{"id":"evt_missing_1","type":"checkout.session.completed","data":{"object":{"payment_status":"paid","metadata":{"workspace_id":"%s"}}}}`, wsID.String()))
	missingReq := httptest.NewRequest(http.MethodPost, "/webhooks/stripe", bytes.NewReader(missingCreditsPayload))
	missingReq.Header.Set("Stripe-Signature", signStripe(missingCreditsPayload))
	missingRec := httptest.NewRecorder()
	r.ServeHTTP(missingRec, missingReq)
	require.Equal(t, http.StatusInternalServerError, missingRec.Code)
	require.Equal(t, int64(0), ledgerStore.balances[wsID].AvailableCredits)

	// 3. Transient GrantCredits failure returns 500; retry grants credits once; second retry deduplicates
	ledgerStore.failNextGrant = true
	paidPayload := []byte(fmt.Sprintf(`{"id":"evt_ws_1","type":"checkout.session.completed","data":{"object":{"payment_status":"paid","metadata":{"workspace_id":"%s","price_id":"price_1","quantity":"2"}}}}`, wsID.String()))
	whReq1 := httptest.NewRequest(http.MethodPost, "/webhooks/stripe", bytes.NewReader(paidPayload))
	whReq1.Header.Set("Stripe-Signature", signStripe(paidPayload))
	whRec1 := httptest.NewRecorder()
	r.ServeHTTP(whRec1, whReq1)
	require.Equal(t, http.StatusInternalServerError, whRec1.Code)
	require.Equal(t, int64(0), ledgerStore.balances[wsID].AvailableCredits)

	whReq2 := httptest.NewRequest(http.MethodPost, "/webhooks/stripe", bytes.NewReader(paidPayload))
	whReq2.Header.Set("Stripe-Signature", signStripe(paidPayload))
	whRec2 := httptest.NewRecorder()
	r.ServeHTTP(whRec2, whReq2)
	require.Equal(t, http.StatusOK, whRec2.Code)
	require.Equal(t, int64(120), ledgerStore.balances[wsID].AvailableCredits)

	whReq3 := httptest.NewRequest(http.MethodPost, "/webhooks/stripe", bytes.NewReader(paidPayload))
	whReq3.Header.Set("Stripe-Signature", signStripe(paidPayload))
	whRec3 := httptest.NewRecorder()
	r.ServeHTTP(whRec3, whReq3)
	require.Equal(t, http.StatusOK, whRec3.Code)
	require.Contains(t, whRec3.Body.String(), `"deduplicated":true`)
	require.Equal(t, int64(120), ledgerStore.balances[wsID].AvailableCredits)

	// 4. Public /ledger/reserve and /ledger/settle HTTP endpoints are removed; service-level settle enforces single-settle and operation match
	resReq := withTenant(httptest.NewRequest(http.MethodPost, "/ledger/reserve", bytes.NewBufferString(`{}`)))
	resRec := httptest.NewRecorder()
	r.ServeHTTP(resRec, resReq)
	require.Equal(t, http.StatusNotFound, resRec.Code)

	settleReq := withTenant(httptest.NewRequest(http.MethodPost, "/ledger/settle", bytes.NewBufferString(`{}`)))
	settleRec := httptest.NewRecorder()
	r.ServeHTTP(settleRec, settleReq)
	require.Equal(t, http.StatusNotFound, settleRec.Code)

	resID := uuid.New()
	bal, reserved, err := ledgerSvc.Reserve(context.Background(), ledger.ReserveRequest{
		WorkspaceID:    wsID,
		ReservationID:  resID,
		IdempotencyKey: "k1",
		Operation:      ledger.OpDeepScan,
		EstimatedUnits: 5,
	})
	require.NoError(t, err)
	require.Equal(t, int64(20), reserved)
	require.Equal(t, int64(100), bal.AvailableCredits)

	// Mismatched operation fails
	_, _, err = ledgerSvc.Settle(context.Background(), ledger.SettleRequest{
		WorkspaceID:    wsID,
		ReservationID:  resID,
		IdempotencyKey: "s-bad-op",
		Operation:      ledger.OpIDECLIReview,
		ActualUnits:    1,
	})
	require.ErrorIs(t, err, ledger.ErrOperationMismatch)

	balSettled, settled, err := ledgerSvc.Settle(context.Background(), ledger.SettleRequest{
		WorkspaceID:    wsID,
		ReservationID:  resID,
		IdempotencyKey: "s1",
		Operation:      ledger.OpDeepScan,
		ActualUnits:    2,
	})
	require.NoError(t, err)
	require.Equal(t, int64(8), settled)
	require.Equal(t, int64(112), balSettled.AvailableCredits)

	// Settling twice fails
	_, _, err = ledgerSvc.Settle(context.Background(), ledger.SettleRequest{
		WorkspaceID:    wsID,
		ReservationID:  resID,
		IdempotencyKey: "s2",
		Operation:      ledger.OpDeepScan,
		ActualUnits:    1,
	})
	require.ErrorIs(t, err, ledger.ErrReservationAlreadySettled)

	// 4. Web UI soft opt-out vs hard erase
	optReq := withTenant(httptest.NewRequest(http.MethodPost, "/platform/guidelines/opt-out", bytes.NewBufferString(`{"sourceRepo":"acme/std","filePath":"go.md"}`)))
	optRec := httptest.NewRecorder()
	r.ServeHTTP(optRec, optReq)
	require.Equal(t, http.StatusOK, optRec.Code)
	require.True(t, prefStore.states["acme/std:go.md"].SoftOptedOut)

	delReq := withTenant(httptest.NewRequest(http.MethodDelete, "/platform/guidelines", bytes.NewBufferString(`{"sourceRepo":"acme/std","filePath":"go.md"}`)))
	delRec := httptest.NewRecorder()
	r.ServeHTTP(delRec, delReq)
	require.Equal(t, http.StatusOK, delRec.Code)
	_, stillPresent := prefStore.states["acme/std:go.md"]
	require.False(t, stillPresent)
}

func TestRequireStepUpAuth_BlocksStaleTokenAndAllowsFreshToken(t *testing.T) {
	guard := scandrixMiddleware.RequireStepUpAuth(10 * time.Minute)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	// Stale token (issued 20m ago) rejected on POST
	staleReq := httptest.NewRequest(http.MethodPost, "/kms/rotate", nil)
	staleReq = staleReq.WithContext(auth.WithClaimsContext(staleReq.Context(), &auth.TokenClaims{
		UserID:      uuid.New(),
		WorkspaceID: uuid.New(),
		IssuedAt:    time.Now().Add(-20 * time.Minute).Unix(),
	}))
	staleRec := httptest.NewRecorder()
	guard.ServeHTTP(staleRec, staleReq)
	require.Equal(t, http.StatusUnauthorized, staleRec.Code)
	require.Contains(t, staleRec.Body.String(), "step_up_required")

	// Fresh token (issued 2m ago) allowed on POST
	freshReq := httptest.NewRequest(http.MethodPost, "/kms/rotate", nil)
	freshReq = freshReq.WithContext(auth.WithClaimsContext(freshReq.Context(), &auth.TokenClaims{
		UserID:      uuid.New(),
		WorkspaceID: uuid.New(),
		IssuedAt:    time.Now().Add(-2 * time.Minute).Unix(),
	}))
	freshRec := httptest.NewRecorder()
	guard.ServeHTTP(freshRec, freshReq)
	require.Equal(t, http.StatusOK, freshRec.Code)
}

func TestWorkspacePlatformController_ReviewV2RoutesValidationAndFailClosed(t *testing.T) {
	ctrl := controllers.NewWorkspacePlatformController(nil)
	r := chi.NewRouter()
	ctrl.MountReadRoutes(r)
	ctrl.MountWriteRoutes(r)

	wsID := uuid.New()
	withTenant := func(req *http.Request) *http.Request {
		ctx := auth.WithWorkspaceContext(req.Context(), wsID)
		ctx = auth.WithAccountContext(ctx, &models.AccountProfile{
			ID:          uuid.New(),
			WorkspaceID: wsID,
			Email:       "lead@scandrix.dev",
			Role:        models.RoleAdmin,
		})
		return req.WithContext(ctx)
	}

	// Missing repo / invalid pr fails with 400
	badReq := withTenant(httptest.NewRequest(http.MethodGet, "/platform/reviews/walkthrough?repo=acme/api&pr=abc", nil))
	badRec := httptest.NewRecorder()
	r.ServeHTTP(badRec, badReq)
	require.Equal(t, http.StatusBadRequest, badRec.Code)

	// Valid query with unattached DB returns explicit 503 (never fabricated data)
	for _, path := range []string{
		"/platform/reviews/walkthrough?repo=acme/api&pr=42",
		"/platform/reviews/tracked-findings?repo=acme/api&pr=42",
		"/platform/reviews/slop?repo=acme/api&pr=42",
		"/platform/reviews/risk-approval?repo=acme/api&pr=42",
		"/platform/reviews/formal-verifications?repo=acme/api&pr=42",
	} {
		req := withTenant(httptest.NewRequest(http.MethodGet, path, nil))
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		require.Equal(t, http.StatusServiceUnavailable, rec.Code, "expected 503 for %s without DB", path)
	}

	// Unauthenticated request fails with 401
	unauthReq := httptest.NewRequest(http.MethodPost, "/platform/reviews/check-overrides", bytes.NewBufferString(`{}`))
	unauthRec := httptest.NewRecorder()
	r.ServeHTTP(unauthRec, unauthReq)
	require.Equal(t, http.StatusUnauthorized, unauthRec.Code)
}
