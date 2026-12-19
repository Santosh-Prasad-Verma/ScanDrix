package razorpay_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/scandrix/backend/internal/billing/razorpay"
)

func TestRazorpayClientRetriesTransient5xxWithBackoff(t *testing.T) {
	var mu sync.Mutex
	var attempts int

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		attempts++
		cur := attempts
		mu.Unlock()

		if cur == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"description":"rate limited"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"order_retry_ok","entity":"order","amount":5000,"currency":"INR","status":"created"}`))
	}))
	defer srv.Close()

	c := razorpay.NewRazorpayClient("rzp_test_id", "rzp_test_secret")
	c.SetBaseURL(srv.URL)

	order, err := c.CreateOrder(context.Background(), razorpay.OrderRequest{
		Amount:   5000,
		Currency: "INR",
		Receipt:  "rcpt_1",
	})
	if err != nil {
		t.Fatalf("expected Razorpay CreateOrder retry to succeed, got %v", err)
	}
	if order.ID != "order_retry_ok" || attempts != 2 {
		t.Fatalf("unexpected retry outcome attempts=%d order=%+v", attempts, order)
	}
}
