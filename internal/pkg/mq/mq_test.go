package mq

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestMemoryBrokerPublishSubscribe(t *testing.T) {
	broker := NewMemoryBroker()
	ctx := context.Background()
	ch, err := broker.Subscribe("topic")
	if err != nil {
		t.Fatalf("Subscribe() error = %v", err)
	}
	otel.SetTextMapPropagator(propagation.TraceContext{})
	traceID := trace.TraceID{1, 2, 3}
	spanCtx := trace.NewSpanContext(trace.SpanContextConfig{TraceID: traceID, SpanID: trace.SpanID{1}, TraceFlags: trace.FlagsSampled})
	pubCtx := trace.ContextWithSpanContext(ctx, spanCtx)
	if err := broker.Publish(pubCtx, Message{Topic: "topic", Payload: []byte("hi"), Headers: map[string]string{"k": "v"}}); err != nil {
		t.Fatalf("Publish() error = %v", err)
	}
	select {
	case msg := <-ch:
		if string(msg.Payload) != "hi" || msg.ID == "" || msg.Headers["k"] != "v" {
			t.Fatalf("unexpected message: %+v", msg)
		}
		if msg.Headers["traceparent"] == "" {
			t.Fatal("traceparent header not injected")
		}
	case <-time.After(time.Second):
		t.Fatal("message not received")
	}
	broker.Unsubscribe("topic", ch)
	if _, ok := <-ch; ok {
		t.Fatal("channel should be closed after unsubscribe")
	}
	if err := broker.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if _, err := broker.Subscribe("x"); err == nil {
		t.Fatal("Subscribe after Close error = nil")
	}
	if err := broker.Publish(ctx, Message{Topic: "x"}); err == nil {
		t.Fatal("Publish after Close error = nil")
	}
	_ = broker.Close()
}

func TestConsumerRetriesAndDeadLetter(t *testing.T) {
	broker := NewMemoryBroker()
	defer func() { _ = broker.Close() }()
	deadCh, err := broker.Subscribe("dead")
	if err != nil {
		t.Fatalf("Subscribe(dead) error = %v", err)
	}
	consumer := NewConsumer(broker, ConsumerOptions{
		Concurrency:     1,
		MaxRetries:      1,
		RetryBackoff:    time.Millisecond,
		DeadLetterTopic: "dead",
		Logger:          discardLogger(),
	})
	var attempts atomic.Int32
	done := make(chan struct{}, 1)
	if err := consumer.Subscribe("work", func(ctx context.Context, msg Message) error {
		if attempts.Add(1) == 1 {
			return errors.New("first fails")
		}
		done <- struct{}{}
		return nil
	}); err != nil {
		t.Fatalf("Subscribe() error = %v", err)
	}
	if err := consumer.Subscribe("work", nil); err == nil {
		t.Fatal("Subscribe(nil handler) error = nil")
	}
	failConsumer := NewConsumer(broker, ConsumerOptions{
		Concurrency:     1,
		MaxRetries:      0,
		RetryBackoff:    time.Millisecond,
		DeadLetterTopic: "dead",
		Logger:          discardLogger(),
	})
	if err := failConsumer.Subscribe("bad", func(context.Context, Message) error { return errors.New("always") }); err != nil {
		t.Fatalf("Subscribe(bad) error = %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = consumer.Start(ctx) }()
	go func() { _ = failConsumer.Start(ctx) }()
	time.Sleep(20 * time.Millisecond)

	if err := broker.Publish(ctx, Message{ID: "m1", Topic: "work", Payload: []byte("x")}); err != nil {
		t.Fatalf("Publish(work) error = %v", err)
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("message not processed after retry")
	}
	if attempts.Load() != 2 {
		t.Fatalf("attempts = %d, want 2", attempts.Load())
	}
	// duplicate same message id should be skipped
	if err := broker.Publish(ctx, Message{ID: "m1", Topic: "work", Payload: []byte("x")}); err != nil {
		t.Fatalf("Publish(dup) error = %v", err)
	}
	time.Sleep(30 * time.Millisecond)
	if attempts.Load() != 2 {
		t.Fatalf("duplicate was processed, attempts = %d", attempts.Load())
	}

	if err := broker.Publish(ctx, Message{ID: "bad1", Topic: "bad", Payload: []byte("y")}); err != nil {
		t.Fatalf("Publish(bad) error = %v", err)
	}
	select {
	case dead := <-deadCh:
		if dead.Headers["x-mq-original-topic"] != "bad" || dead.Headers["x-mq-error"] == "" {
			t.Fatalf("dead letter headers = %v", dead.Headers)
		}
	case <-time.After(time.Second):
		t.Fatal("dead letter not received")
	}

	stopCtx, stopCancel := context.WithTimeout(context.Background(), time.Second)
	defer stopCancel()
	if err := consumer.Stop(stopCtx); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}
	if err := failConsumer.Stop(stopCtx); err != nil {
		t.Fatalf("Stop(fail) error = %v", err)
	}
	if err := NewConsumer(broker, ConsumerOptions{}).Stop(context.Background()); err != nil {
		t.Fatalf("Stop before Start error = %v", err)
	}
}
