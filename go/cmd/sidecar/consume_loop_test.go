package main

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// fakeAcknowledger records what consumeLoop did with each message.
type fakeAcknowledger struct {
	mu      sync.Mutex
	acked   []uint64
	nacked  []uint64
	requeue []bool
}

func (f *fakeAcknowledger) Ack(tag uint64, _ bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.acked = append(f.acked, tag)
	return nil
}

func (f *fakeAcknowledger) Nack(tag uint64, _ bool, requeue bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nacked = append(f.nacked, tag)
	f.requeue = append(f.requeue, requeue)
	return nil
}

func (f *fakeAcknowledger) Reject(tag uint64, requeue bool) error {
	return f.Nack(tag, false, requeue)
}

func delivery(ack *fakeAcknowledger, tag uint64) amqp.Delivery {
	return amqp.Delivery{Acknowledger: ack, DeliveryTag: tag, Type: "requestApproval"}
}

func TestConsumeLoopAcksForwardedMessages(t *testing.T) {
	ack := &fakeAcknowledger{}
	messages := make(chan amqp.Delivery, 2)
	messages <- delivery(ack, 1)
	messages <- delivery(ack, 2)
	close(messages)

	if err := consumeLoop(context.Background(), messages, func(amqp.Delivery) error { return nil }); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(ack.acked) != 2 || len(ack.nacked) != 0 {
		t.Errorf("acked %v, nacked %v; want 2 acks", ack.acked, ack.nacked)
	}
}

func TestConsumeLoopRequeuesWhenTheStreamIsClosed(t *testing.T) {
	ack := &fakeAcknowledger{}
	messages := make(chan amqp.Delivery, 1)
	messages <- delivery(ack, 7)

	closed := status.Error(codes.Unavailable, "transport is closing")
	err := consumeLoop(context.Background(), messages, func(amqp.Delivery) error { return closed })
	if !errors.Is(err, closed) {
		t.Fatalf("error = %v, want the stream error", err)
	}
	if len(ack.nacked) != 1 || !ack.requeue[0] || len(ack.acked) != 0 {
		t.Errorf("nacked %v requeue %v acked %v; want one requeued nack", ack.nacked, ack.requeue, ack.acked)
	}
}

func TestConsumeLoopDropsMessagesThatFailForOtherReasons(t *testing.T) {
	ack := &fakeAcknowledger{}
	messages := make(chan amqp.Delivery, 1)
	messages <- delivery(ack, 3)

	err := consumeLoop(context.Background(), messages, func(amqp.Delivery) error {
		return handlerError(errors.New("bad message"))
	})
	if status.Code(err) != codes.Internal {
		t.Fatalf("error = %v, want Internal", err)
	}
	if len(ack.nacked) != 1 || ack.requeue[0] {
		t.Errorf("nacked %v requeue %v; want one dropped message", ack.nacked, ack.requeue)
	}
}

func TestConsumeLoopStopsWhenTheStreamEnds(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	messages := make(chan amqp.Delivery) // never sends, as on an idle queue
	done := make(chan error, 1)

	go func() { done <- consumeLoop(ctx, messages, func(amqp.Delivery) error { return nil }) }()
	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("consumeLoop did not stop after the stream ended")
	}
}

func TestHandlerErrorKeepsStatusCodes(t *testing.T) {
	if status.Code(handlerError(status.Error(codes.Unavailable, "x"))) != codes.Unavailable {
		t.Error("a status error must keep its code")
	}
	if status.Code(handlerError(errors.New("x"))) != codes.Internal {
		t.Error("a plain error must become Internal")
	}
}
