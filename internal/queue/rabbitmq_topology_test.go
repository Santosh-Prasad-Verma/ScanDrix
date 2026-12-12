package queue_test

import (
	"testing"

	"github.com/scandrix/backend/internal/queue"
)

func TestSelectRetryQueue_BackoffTiers(t *testing.T) {
	cases := []struct {
		target    string
		delayMs   int64
		wantQueue string
		wantTTL   int64
	}{
		{queue.ReviewTaskQueue, 5_000, queue.RetryQueue30s, 30_000},
		{queue.ReviewTaskQueue, 30_000, queue.RetryQueue30s, 30_000},
		{queue.ReviewTaskQueue, 45_000, queue.RetryQueue120s, 120_000},
		{queue.ReviewTaskQueue, 120_000, queue.RetryQueue120s, 120_000},
		{queue.ReviewTaskQueue, 240_000, queue.RetryQueue300s, 300_000},
		{queue.BillingEventQueue, 10_000, "scandrix.billing.v1.retry.30s", 30_000},
		{queue.BillingEventQueue, 90_000, "scandrix.billing.v1.retry.120s", 120_000},
	}

	for _, tc := range cases {
		gotQ, gotTTL := queue.SelectRetryQueue(tc.target, tc.delayMs)
		if gotQ != tc.wantQueue || gotTTL != tc.wantTTL {
			t.Fatalf("SelectRetryQueue(%q, %d) = (%q, %d), want (%q, %d)", tc.target, tc.delayMs, gotQ, gotTTL, tc.wantQueue, tc.wantTTL)
		}
	}
}
