package github

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestReviewPublisher_PublishBatchedReview_Success(t *testing.T) {
	var requestedBody createReviewPayload
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-pat-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if r.Header.Get("X-GitHub-Api-Version") != "2022-11-28" {
			http.Error(w, "missing api version", http.StatusBadRequest)
			return
		}

		bodyBytes, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(bodyBytes, &requestedBody)

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id": 98765, "html_url": "https://github.com/scandrix/test/pull/1#review-98765", "state": "COMMENTED"}`))
	}))
	defer server.Close()

	pacer := NewRedisInstallationPacer(nil, PacerConfig{
		MinSpacing: 10 * time.Millisecond,
	})
	tokenProvider := NewStaticTokenProvider("test-pat-token")
	publisher := NewReviewPublisher(server.Client(), tokenProvider, pacer, slog.Default())
	publisher.baseURL = server.URL

	// 55 findings: 50 inline, 5 rolled up
	var findings []InlineFinding
	for i := 1; i <= 55; i++ {
		findings = append(findings, InlineFinding{
			Path: fmt.Sprintf("file_%d.go", i),
			Line: i * 2,
			Body: fmt.Sprintf("Issue %d", i),
			Side: "RIGHT",
		})
	}

	resp, err := publisher.PublishBatchedReview(context.Background(), BatchedReviewRequest{
		InstallationID: 12345,
		Owner:          "scandrix",
		Repo:           "test",
		PullNumber:     1,
		CommitSHA:      "commit123",
		Event:          ReviewEventComment,
		SummaryBody:    "Summary header",
		Findings:       findings,
	})
	if err != nil {
		t.Fatalf("expected success, got %v", err)
	}

	if resp.ID != 98765 {
		t.Errorf("expected review id 98765, got %d", resp.ID)
	}
	if len(requestedBody.Comments) != 50 {
		t.Errorf("expected exactly 50 inline comments, got %d", len(requestedBody.Comments))
	}
	if !strings.Contains(requestedBody.Body, "Additional Findings (5 items rolled up") {
		t.Errorf("expected body to contain overflow roll-up, got %s", requestedBody.Body)
	}
}

func TestReviewPublisher_RateLimit_Retry(t *testing.T) {
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		att := attempts.Add(1)
		if att == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"message": "rate limit exceeded"}`))
			return
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id": 111, "html_url": "url", "state": "APPROVED"}`))
	}))
	defer server.Close()

	pacer := NewRedisInstallationPacer(nil, PacerConfig{
		MinSpacing: 10 * time.Millisecond,
	})
	tokenProvider := NewStaticTokenProvider("test-token")
	publisher := NewReviewPublisher(server.Client(), tokenProvider, pacer, slog.Default())
	publisher.baseURL = server.URL

	resp, err := publisher.PublishBatchedReview(context.Background(), BatchedReviewRequest{
		InstallationID: 100,
		Owner:          "org",
		Repo:           "repo",
		PullNumber:     42,
		CommitSHA:      "sha42",
		Event:          ReviewEventApprove,
		SummaryBody:    "Looks good",
	})
	if err != nil {
		t.Fatalf("expected success after retry, got: %v", err)
	}
	if resp.ID != 111 {
		t.Errorf("expected review id 111, got %d", resp.ID)
	}
	if attempts.Load() < 2 {
		t.Errorf("expected at least 2 attempts, got %d", attempts.Load())
	}
}
