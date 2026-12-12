package main

import (
	"context"
	"testing"
)

func TestWorkerOutboxPublisher_FailsWhenRepoNilAndNoQueue(t *testing.T) {
	pub := &workerOutboxPublisher{}
	err := pub.PublishOutbox(context.Background(), "notification.exchange", "notification.alert", []byte(`{}`))
	if err == nil {
		t.Fatal("expected explicit error when queue publish is unavailable and outbox repo is nil")
	}
}
