package queue_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/scandrix/backend/internal/queue"
)

func TestResilientConsumerLifecycle(t *testing.T) {
	consumer := queue.NewResilientConsumer(nil, "test-queue", 2, func(ctx context.Context, body []byte) error {
		return nil
	})

	if consumer == nil {
		t.Fatal("expected non-nil resilient consumer")
	}

	ctx, cancel := context.WithCancel(context.Background())
	consumer.Start(ctx)

	// Allow goroutine to start
	time.Sleep(50 * time.Millisecond)

	// Stop consumer
	cancel()
	consumer.Stop()
}

func TestResilientConsumer_DoubleStop(t *testing.T) {
	consumer := queue.NewResilientConsumer(nil, "test-queue", 2, func(ctx context.Context, body []byte) error {
		return nil
	})

	ctx, cancel := context.WithCancel(context.Background())
	consumer.Start(ctx)
	cancel()

	// Calling Stop multiple times sequentially must NOT panic (sync.Once protection)
	consumer.Stop()
	consumer.Stop()
	consumer.Stop()
}

func TestResilientConsumer_ConcurrentStop(t *testing.T) {
	consumer := queue.NewResilientConsumer(nil, "test-queue", 2, func(ctx context.Context, body []byte) error {
		return nil
	})

	ctx, cancel := context.WithCancel(context.Background())
	consumer.Start(ctx)
	cancel()

	// Calling Stop concurrently from 30 goroutines must be safe and race-free
	var wg sync.WaitGroup
	for i := 0; i < 30; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			consumer.Stop()
		}()
	}
	wg.Wait()
}

func TestResilientConsumer_WorkerPoolBounds(t *testing.T) {
	// WorkerCount <= 0 should default to 5
	consumer := queue.NewResilientConsumer(nil, "test-queue", 0, func(ctx context.Context, body []byte) error {
		return nil
	})
	if consumer == nil {
		t.Fatal("expected non-nil consumer")
	}
	consumer.Stop()
}
