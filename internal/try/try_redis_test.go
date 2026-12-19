package try_test

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/scandrix/backend/internal/rules"
	"github.com/scandrix/backend/internal/try"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestPublicReviewService_SharesJobsAcrossReplicasViaRedis(t *testing.T) {
	mr := miniredis.RunT(t)
	rdbA := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer func() { _ = rdbA.Close() }()
	rdbB := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer func() { _ = rdbB.Close() }()

	eval, err := rules.NewEvaluator(nil)
	if err != nil {
		t.Fatalf("NewEvaluator failed: %v", err)
	}
	svcPodA := try.NewPublicReviewService(try.NewRateLimiter(10, time.Hour), try.NewFeaturedRegistry(), eval)
	defer svcPodA.Stop()
	svcPodA.SetCacheClient(rdbA)
	svcPodA.SetHTTPClient(&http.Client{
		Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			diffBody := "diff --git a/main.go b/main.go\n--- a/main.go\n+++ b/main.go\n@@ -1,1 +1,2 @@\n package main\n+// cross-pod ok\n"
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(diffBody)),
				Header:     make(http.Header),
			}, nil
		}),
	})

	svcPodB := try.NewPublicReviewService(try.NewRateLimiter(10, time.Hour), try.NewFeaturedRegistry(), eval)
	defer svcPodB.Stop()
	svcPodB.SetCacheClient(rdbB)

	enq, err := svcPodA.EnqueueReview(context.Background(), try.EnqueueRequest{
		PRURL:       "https://github.com/octocat/Hello-World/pull/1",
		Fingerprint: "198.51.100.10",
	})
	if err != nil {
		t.Fatalf("EnqueueReview failed: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		job, ok := svcPodB.GetJob(enq.JobID, false)
		if ok && job.Status == try.JobStatusCompleted {
			if job.Result == nil || job.Result.FilesAnalyzed != 1 {
				t.Fatalf("unexpected completed job payload from Pod B: %+v", job.Result)
			}
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("expected Pod B to observe COMPLETED public review job %s via Redis", enq.JobID)
}
