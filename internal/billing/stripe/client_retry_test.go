package stripe_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/scandrix/backend/internal/billing/stripe"
)

func TestStripeClientRetries5xxWithStableIdempotencyKey(t *testing.T) {
	var mu sync.Mutex
	var attempts int
	var keys []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		attempts++
		cur := attempts
		keys = append(keys, r.Header.Get("Idempotency-Key"))
		mu.Unlock()

		if cur < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"message":"transient stripe outage"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"cs_test_123","url":"https://checkout.stripe.com/c/pay/cs_test_123","status":"open"}`))
	}))
	defer srv.Close()

	c := stripe.NewClient("sk_test_123")
	c.SetBaseURL(srv.URL)

	sess, err := c.CreateCheckoutSession(context.Background(), stripe.CheckoutSessionRequest{
		WorkspaceID: "ws-1",
		PriceID:     "price_team",
		Quantity:    2,
		SuccessURL:  "https://app.example.com/ok",
		CancelURL:   "https://app.example.com/cancel",
	})
	if err != nil {
		t.Fatalf("expected CreateCheckoutSession retry to succeed, got %v", err)
	}
	if sess.ID != "cs_test_123" || attempts != 3 {
		t.Fatalf("unexpected result attempts=%d sess=%+v", attempts, sess)
	}
	if keys[0] == "" || keys[0] != keys[1] || keys[1] != keys[2] {
		t.Fatalf("expected identical non-empty Idempotency-Key across retries, got %+v", keys)
	}
}
