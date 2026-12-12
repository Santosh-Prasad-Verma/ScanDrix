package try

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/scandrix/backend/internal/rules"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestPublicReviewService_WriteLockCapsConcurrentJobsAndStopIsIdempotent(t *testing.T) {
	evaluator, err := rules.NewEvaluator(rules.DefaultCatalog())
	if err != nil {
		t.Fatalf("NewEvaluator failed: %v", err)
	}
	limiter := NewRateLimiter(100, time.Hour)
	svc := NewPublicReviewService(limiter, NewFeaturedRegistry(), evaluator)
	svc.maxJobs = 2
	defer svc.Stop()

	const sampleDiff = "diff --git a/a.go b/a.go\nindex 0000000..1111111 100644\n--- a/a.go\n+++ b/a.go\n@@ -1 +1,2 @@\n package a\n+var x = 1\n"

	var arrived atomic.Int32
	allReady := make(chan struct{})
	svc.httpClient = &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			// Hold all 6 concurrent requests past the pre-fetch RLock capacity check so
			// they race on the post-fetch write lock.
			if arrived.Add(1) == 6 {
				close(allReady)
			}
			select {
			case <-allReady:
			case <-time.After(2 * time.Second):
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(sampleDiff)),
				Header:     make(http.Header),
			}, nil
		}),
	}

	var wg sync.WaitGroup
	var accepted, busy atomic.Int32
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, enqErr := svc.EnqueueReview(context.Background(), EnqueueRequest{
				PRURL:       "https://github.com/acme/repo/pull/101",
				Fingerprint: fmt.Sprintf("fp-%d", idx),
			})
			if enqErr == nil {
				accepted.Add(1)
				return
			}
			if strings.Contains(enqErr.Error(), "service_busy") {
				busy.Add(1)
			}
		}(i)
	}
	wg.Wait()

	if accepted.Load() != 2 {
		t.Fatalf("expected exactly maxJobs=2 accepted under concurrent race, got accepted=%d busy=%d", accepted.Load(), busy.Load())
	}
	if busy.Load() != 4 {
		t.Fatalf("expected 4 service_busy rejections, got %d", busy.Load())
	}

	svc.mu.RLock()
	storedCount := len(svc.jobs)
	svc.mu.RUnlock()
	if storedCount > svc.maxJobs {
		t.Fatalf("stored jobs %d exceeded maxJobs %d", storedCount, svc.maxJobs)
	}

	// Stop must be safe when called multiple times.
	svc.Stop()
	svc.Stop()
}
