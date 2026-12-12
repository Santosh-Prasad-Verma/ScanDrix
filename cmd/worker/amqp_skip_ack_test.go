package main

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/scandrix/backend/internal/queue/consumer"
)

type spyAcknowledger struct {
	acks  atomic.Int32
	nacks atomic.Int32
}

func (s *spyAcknowledger) Ack(tag uint64, multiple bool) error {
	s.acks.Add(1)
	return nil
}

func (s *spyAcknowledger) Nack(tag uint64, multiple, requeue bool) error {
	s.nacks.Add(1)
	return nil
}

func (s *spyAcknowledger) Reject(tag uint64, requeue bool) error {
	return nil
}

func TestCompleteAMQPReviewDelivery_AcksSkippedAndPreventsPrefetchLeak(t *testing.T) {
	ack := &spyAcknowledger{}
	delivery := amqp.Delivery{
		Acknowledger: ack,
		DeliveryTag:  42,
	}
	task := consumer.ReviewTaskPayload{TaskID: uuid.New()}

	completeAMQPReviewDelivery(context.Background(), nil, nil, delivery, task, consumer.TaskExecutionResult{
		TaskID:   task.TaskID,
		Status:   consumer.TaskStatusSkipped,
		ErrorMsg: "plan entitlement gated",
	})

	if ack.acks.Load() != 1 || ack.nacks.Load() != 0 {
		t.Fatalf("expected 1 Ack and 0 Nacks on TaskStatusSkipped, got acks=%d nacks=%d", ack.acks.Load(), ack.nacks.Load())
	}
}
