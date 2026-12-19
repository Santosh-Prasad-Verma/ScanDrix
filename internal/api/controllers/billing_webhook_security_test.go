package controllers

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/billing/razorpay"
	"github.com/scandrix/backend/pkg/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type dedupBillingRepoStub struct {
	mu       sync.Mutex
	seen     map[string]bool
	outbox   []*models.OutboxRecord
	dedupErr error
}

func (s *dedupBillingRepoStub) GetWorkspacePlanDetails(context.Context, uuid.UUID) (*models.WorkspacePlanDetails, error) {
	return &models.WorkspacePlanDetails{}, nil
}

func (s *dedupBillingRepoStub) InsertOutboxEvent(_ context.Context, evt *models.OutboxRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.outbox = append(s.outbox, evt)
	return nil
}

func (s *dedupBillingRepoStub) SyncRulesWithPlanLimit(context.Context, uuid.UUID, int) (int, error) {
	return 0, nil
}

func (s *dedupBillingRepoStub) UpgradeWorkspacePlan(context.Context, uuid.UUID, string, int, time.Time, []string) error {
	return nil
}

func (s *dedupBillingRepoStub) ListPlanConfigurations(context.Context) ([]models.PlanConfiguration, error) {
	return nil, nil
}

func (s *dedupBillingRepoStub) RecordWebhookEvent(_ context.Context, eventID, _, _ string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dedupErr != nil {
		return false, s.dedupErr
	}
	if s.seen == nil {
		s.seen = make(map[string]bool)
	}
	if s.seen[eventID] {
		return false, nil
	}
	s.seen[eventID] = true
	return true, nil
}

func signBillingBody(secret, body string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(body))
	return hex.EncodeToString(mac.Sum(nil))
}

func TestBillingSimpleWebhookDeduplicatesReplaysAndFailsClosed(t *testing.T) {
	const secret = "billing-sec-015-secret"
	wsID := uuid.New()
	repo := &dedupBillingRepoStub{}
	ctrl := NewBillingController(nil, repo, nil, secret)

	body := `{"workspaceId":"` + wsID.String() + `","amount":49,"currency":"USD","failureReason":"card_declined"}`
	sig := signBillingBody(secret, body)

	send := func(fn http.HandlerFunc) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/webhooks/billing/payment-failed", strings.NewReader(body))
		req.Header.Set("X-Billing-Signature", sig)
		req.Header.Set("X-Webhook-Event-Id", "evt-pay-fail-1")
		rr := httptest.NewRecorder()
		fn(rr, req)
		return rr
	}

	rr1 := send(ctrl.handlePaymentFailed)
	require.Equal(t, http.StatusOK, rr1.Code)
	assert.Contains(t, rr1.Body.String(), `"status":"ok"`)
	assert.Len(t, repo.outbox, 1)

	// Replayed event must be deduplicated cleanly without inserting a duplicate outbox event
	rr2 := send(ctrl.handlePaymentFailed)
	require.Equal(t, http.StatusOK, rr2.Code)
	assert.Contains(t, rr2.Body.String(), `"status":"already_processed"`)
	assert.Len(t, repo.outbox, 1)

	// Fail closed with 503 if deduplication store is unreachable
	repo.dedupErr = errors.New("pq: connection refused")
	rr3 := send(ctrl.handleTrialExpiring)
	assert.Equal(t, http.StatusServiceUnavailable, rr3.Code)
}

func TestBillingCreditErrorsDoNotLeakInternals(t *testing.T) {
	wsID := uuid.New()
	// Unconfigured Razorpay service triggers internal error messages on verify/checkout
	svc := razorpay.NewBillingService(nil, nil, nil, "", "", "", "")
	ctrl := NewBillingController(svc, &dedupBillingRepoStub{}, nil, "secret")

	req := httptest.NewRequest(http.MethodPost, "/credits/verify", strings.NewReader(`{"razorpay_order_id":"ord_1","razorpay_payment_id":"pay_1","razorpay_signature":"bad"}`))
	req = req.WithContext(context.WithValue(req.Context(), auth.WorkspaceContextKey, wsID))
	rr := httptest.NewRecorder()
	ctrl.HandleVerifyCreditCheckout(rr, req)
	require.Equal(t, http.StatusBadRequest, rr.Code)
	assert.NotContains(t, rr.Body.String(), "RAZORPAY_KEY_SECRET")
	assert.NotContains(t, rr.Body.String(), "pq:")
}
