package main

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/config"
	"github.com/scandrix/backend/internal/queue"
	"github.com/scandrix/backend/internal/queue/consumer"
	"github.com/scandrix/backend/internal/queue/failover"
	"github.com/scandrix/backend/pkg/models"
)

func TestInitWorkerQueueRouterStrictOrderAndZeroCrashWhenBlank(t *testing.T) {
	// 1. Blank failover config -> zero panics, pure Postgres outbox mode
	blankCfg := &config.Config{}
	rBlank, b1, b2 := initWorkerQueueRouter(blankCfg)
	defer rBlank.Close()
	if b1 != nil || b2 != nil {
		t.Fatalf("expected nil brokers for blank config")
	}
	if rBlank.HasAnyRemoteTier() {
		t.Fatalf("expected HasAnyRemoteTier() == false for blank config")
	}
	healthFn := buildWorkerQueueHealthCheck(rBlank)
	ok, details := healthFn()
	if !ok || details["mode"] != "postgres_outbox_in_process" {
		t.Fatalf("unexpected blank health check: ok=%v details=%+v", ok, details)
	}

	// 2. All 5 remote tiers configured (using unreachable localhost test ports -> deferred without crashing)
	fullCfg := &config.Config{
		RabbitMQURL:                     "amqp://user:pass@127.0.0.1:59991/",
		RabbitMQFallbackURL:             "amqp://user:pass@127.0.0.1:59992/",
		SQSFallbackQueueURL:             "https://sqs.ap-south-1.amazonaws.com/123456789012/jobs.fifo",
		CloudflareAccountID:             "cf-acc",
		CloudflareQueueID:               "cf-q",
		CloudflareQueuesToken:           "cf-tok",
		CloudflareQueuesPollIntervalSec: 30,
		QStashURL:                       "https://qstash.upstash.io",
		QStashToken:                     "qs-tok",
		QStashCallbackURL:               "https://hooks.scandrix.dev/webhooks/qstash",
	}
	rFull, pri, fb := initWorkerQueueRouter(fullCfg)
	defer rFull.Close()
	if pri == nil || fb == nil {
		t.Fatalf("expected deferred brokers initialized without crash when RabbitMQ is offline")
	}

	statuses := rFull.TierStatuses()
	wantOrder := []string{
		"rabbitmq_primary",
		"rabbitmq_fallback",
		"aws_sqs_fifo",
		"cloudflare_queues",
		"upstash_qstash",
	}
	if len(statuses) != len(wantOrder) {
		t.Fatalf("expected %d tiers, got %d (%+v)", len(wantOrder), len(statuses), statuses)
	}
	for i, want := range wantOrder {
		if statuses[i].Name != want {
			t.Fatalf("tier[%d] = %q, want %q", i, statuses[i].Name, want)
		}
	}

	ok, _ = buildWorkerQueueHealthCheck(rFull)()
	if !ok {
		t.Fatalf("expected healthy worker status with failover chain configured")
	}
}

func TestWorkerEnvelopeHandlerDispatchesAllTopics(t *testing.T) {
	var executedReviews atomic.Int32
	rc := consumer.NewReviewConsumer(consumer.ConsumerConfig{Concurrency: 1}, nil, func(_ context.Context, _ consumer.ReviewTaskPayload) ([]models.CodeFinding, error) {
		executedReviews.Add(1)
		return nil, nil
	})
	pool := consumer.NewWorkerPool(1, rc)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pool.Start(ctx)
	defer pool.Stop()

	handler := buildWorkerEnvelopeHandler(nil, nil, pool, rc, nil, nil, nil, nil, nil, false)

	taskBytes, _ := json.Marshal(consumer.ReviewTaskPayload{
		TaskID:            uuid.New(),
		WorkspaceID:       uuid.New(),
		RepoNamespace:     "acme/repo",
		PullRequestNumber: 12,
	})
	if err := handler(ctx, failover.Wrap(queue.ReviewTaskQueue, "", queue.ReviewTaskQueue, 5, "", 0, taskBytes)); err != nil {
		t.Fatalf("review envelope dispatch failed: %v", err)
	}
	if executedReviews.Load() != 1 {
		t.Fatalf("expected 1 review execution, got %d", executedReviews.Load())
	}

	// Billing & lifecycle & malformed review payloads must never panic
	if err := handler(ctx, failover.Wrap(queue.BillingEventQueue, "", queue.BillingEventQueue, 1, "", 0, []byte(`{"workspace_id":""}`))); err != nil {
		t.Fatalf("billing envelope failed: %v", err)
	}
	if err := handler(ctx, failover.Wrap(queue.ReviewTaskQueue, "", queue.ReviewTaskQueue, 1, "", 0, []byte(`not-json`))); err != nil {
		t.Fatalf("malformed review envelope should drop gracefully, got %v", err)
	}

	// Async review path (used by QStash push handler)
	asyncHandler := buildWorkerEnvelopeHandler(nil, nil, pool, rc, nil, nil, nil, nil, nil, true)
	if err := asyncHandler(ctx, failover.Wrap(queue.ReviewTaskQueue, "", queue.ReviewTaskQueue, 9, "", 0, taskBytes)); err != nil {
		t.Fatalf("async review envelope failed: %v", err)
	}
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) && executedReviews.Load() < 2 {
		time.Sleep(10 * time.Millisecond)
	}
	if executedReviews.Load() != 2 {
		t.Fatalf("expected async review pool execution to reach 2, got %d", executedReviews.Load())
	}
}
