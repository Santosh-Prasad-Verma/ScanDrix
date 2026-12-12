package consumer

import (
	"context"
	"testing"

	amqp "github.com/rabbitmq/amqp091-go"
)

type spyAcknowledger struct {
	acked   int
	nacked  int
	requeue bool
}

func (s *spyAcknowledger) Ack(uint64, bool) error {
	s.acked++
	return nil
}

func (s *spyAcknowledger) Nack(_ uint64, _ bool, requeue bool) error {
	s.nacked++
	s.requeue = requeue
	return nil
}

func (s *spyAcknowledger) Reject(_ uint64, requeue bool) error {
	s.nacked++
	s.requeue = requeue
	return nil
}

func TestNotificationConsumer_HandleDeliveryDeadLettersPoisonPills(t *testing.T) {
	c := NewNotificationConsumer(nil, nil, "notifications.worker.queue")

	// 1. Malformed JSON -> immediate DLQ (requeue=false)
	ackBadJSON := &spyAcknowledger{}
	c.handleDelivery(context.Background(), amqp.Delivery{
		Acknowledger: ackBadJSON,
		DeliveryTag:  1,
		Body:         []byte("{bad-json"),
	})
	if ackBadJSON.nacked != 1 || ackBadJSON.requeue {
		t.Fatalf("expected malformed JSON nacked without requeue, got %+v", ackBadJSON)
	}

	// 2. Redelivered message -> dead-letter instead of infinite loop
	ackRedeliv := &spyAcknowledger{}
	c.handleDelivery(context.Background(), amqp.Delivery{
		Acknowledger: ackRedeliv,
		DeliveryTag:  2,
		Redelivered:  true,
		Body:         []byte(`{"event":"usage.warning"}`),
	})
	if ackRedeliv.nacked != 1 || ackRedeliv.requeue {
		t.Fatalf("expected redelivered failure dead-lettered (requeue=false), got %+v", ackRedeliv)
	}
}
