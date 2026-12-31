package razorpay

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestCheckoutReadinessDiagnostics(t *testing.T) {
	svcMissing := NewBillingService(nil, nil, nil, "https://app.scandrix.dev", "", "sec", "wh")
	if ready, reason := svcMissing.CheckoutReadiness(); ready || !strings.Contains(reason, "RAZORPAY_KEY_ID") {
		t.Fatalf("expected missing RAZORPAY_KEY_ID diagnostic, got ready=%v reason=%q", ready, reason)
	}

	svcMissingSecret := NewBillingService(nil, nil, nil, "https://app.scandrix.dev", "rzp_live_123", "", "wh")
	if ready, reason := svcMissingSecret.CheckoutReadiness(); ready || !strings.Contains(reason, "RAZORPAY_KEY_SECRET") {
		t.Fatalf("expected missing RAZORPAY_KEY_SECRET diagnostic, got ready=%v reason=%q", ready, reason)
	}

	t.Setenv("APP_ENV", "production")
	t.Setenv("SCANDRIX_ALLOW_TEST_BILLING", "")
	svcTestInProd := NewBillingService(nil, nil, nil, "https://app.scandrix.dev", "rzp_test_123", "sec_123", "wh")
	if ready, reason := svcTestInProd.CheckoutReadiness(); ready || !strings.Contains(reason, "rzp_test_*") {
		t.Fatalf("expected production test-key diagnostic, got ready=%v reason=%q", ready, reason)
	}

	t.Setenv("SCANDRIX_ALLOW_TEST_BILLING", "true")
	if ready, reason := svcTestInProd.CheckoutReadiness(); ready || !strings.Contains(reason, "rzp_test_*") {
		t.Fatalf("expected production test-key rejection even with SCANDRIX_ALLOW_TEST_BILLING=true, got ready=%v reason=%q", ready, reason)
	}

	t.Setenv("SCANDRIX_ALLOW_TEST_BILLING", "")
	for _, nonProd := range []string{"development", "staging", "preview"} {
		t.Setenv("APP_ENV", nonProd)
		svcLiveInNonProd := NewBillingService(nil, nil, nil, "https://app.scandrix.dev", "rzp_live_123", "sec_123", "wh")
		if ready, reason := svcLiveInNonProd.CheckoutReadiness(); ready || !strings.Contains(reason, "rzp_live_*") {
			t.Fatalf("expected non-prod (%s) live-key rejection, got ready=%v reason=%q", nonProd, ready, reason)
		}
	}
}

func TestRazorpayClientCancelSubscription(t *testing.T) {
	var hits atomic.Int32
	var gotPath, gotMethod string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		gotPath = r.URL.Path
		gotMethod = r.Method
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"sub_123","status":"cancelled"}`))
	}))
	defer srv.Close()

	client := NewRazorpayClient("rzp_test_1", "sec_1")
	client.SetBaseURL(srv.URL)

	if err := client.CancelSubscription(context.Background(), "sub_123", true); err != nil {
		t.Fatalf("CancelSubscription failed: %v", err)
	}
	if hits.Load() != 1 || gotMethod != http.MethodPost || gotPath != "/subscriptions/sub_123/cancel" {
		t.Fatalf("unexpected Razorpay cancel call: hits=%d method=%s path=%s", hits.Load(), gotMethod, gotPath)
	}
}
