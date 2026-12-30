package mq

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"
)

func TestMemoryBrokerBranches(t *testing.T) {
	broker := NewMemoryBroker()
	ctx := context.Background()
	if err := broker.Publish(nil, Message{Topic: "t", Payload: []byte("x")}); !errors.Is(err, ErrNoSubscriber) { //nolint:staticcheck
		t.Fatalf("Publish(nil ctx, no subscriber) error = %v, want ErrNoSubscriber", err)
	}
	// unsubscribe non-matching channel is a no-op
	other := make(chan Message)
	broker.Unsubscribe("t", other)
	// close twice is idempotent
	if err := broker.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if err := broker.Close(); err != nil {
		t.Fatalf("Close(second) error = %v", err)
	}

	// Publish returns ErrSubscriberFull when subscriber buffer is full
	broker2 := NewMemoryBroker()
	if _, err := broker2.Subscribe("full"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < subscriberBuffer; i++ {
		if err := broker2.Publish(ctx, Message{Topic: "full"}); err != nil {
			t.Fatalf("fill publish %d error = %v", i, err)
		}
	}
	if err := broker2.Publish(ctx, Message{Topic: "full"}); !errors.Is(err, ErrSubscriberFull) {
		t.Fatalf("Publish(full) error = %v, want ErrSubscriberFull", err)
	}
	_ = broker2.Close()

	// direct subscriber state branches
	sub := &memorySub{ch: make(chan Message, 1)}
	if sub.trySend(Message{}) != sendOK {
		t.Fatal("trySend(open) != sendOK")
	}
	if sub.trySend(Message{}) != sendFull {
		t.Fatal("trySend(full) != sendFull")
	}
	sub.close()
	sub.close()
	if sub.trySend(Message{}) != sendClosed {
		t.Fatal("trySend(closed) != sendClosed")
	}

	carrier := messageCarrier{}
	carrier.Set("a", "b")
	if carrier.Get("a") != "b" || len(carrier.Keys()) != 1 {
		t.Fatalf("messageCarrier = %v", carrier)
	}
}

func TestConsumerBranches(t *testing.T) {
	ctx := context.Background()
	// defaults
	c := NewConsumer(nil, ConsumerOptions{MaxRetries: -1, Concurrency: 0, RetryBackoff: 0, DedupeTTL: 0})
	if c.opts.Concurrency != 1 || c.opts.MaxRetries != 0 || c.opts.Logger == nil {
		t.Fatalf("defaults not applied: %+v", c.opts)
	}
	// Start(nil) and Stop
	started := make(chan struct{})
	noCtxConsumer := NewConsumer(nil, ConsumerOptions{Logger: discardLogger()})
	done := make(chan error, 1)
	go func() {
		close(started)
		done <- noCtxConsumer.Start(nil) //nolint:staticcheck
	}()
	<-started
	time.Sleep(10 * time.Millisecond)
	stopCtx, stopCancel := context.WithTimeout(ctx, time.Second)
	defer stopCancel()
	if err := noCtxConsumer.Stop(stopCtx); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}
	<-done

	// Stop(nil) while running converts nil context and succeeds
	stopNilConsumer := NewConsumer(NewMemoryBroker(), ConsumerOptions{Logger: discardLogger()})
	go func() { _ = stopNilConsumer.Start(context.Background()) }()
	time.Sleep(10 * time.Millisecond)
	if err := stopNilConsumer.Stop(nil); err != nil { //nolint:staticcheck
		t.Fatalf("Stop(nil) error = %v", err)
	}

	// Subscribe on closed broker returns error
	closedBroker := NewMemoryBroker()
	_ = closedBroker.Close()
	closedConsumer := NewConsumer(closedBroker, ConsumerOptions{Logger: discardLogger()})
	if err := closedConsumer.Subscribe("t", func(context.Context, Message) error { return nil }); err == nil {
		t.Fatal("Subscribe(closed broker) error = nil")
	}

	// Channel closed while consuming
	broker := NewMemoryBroker()
	consumer := NewConsumer(broker, ConsumerOptions{Logger: discardLogger()})
	var handled chan struct{} = make(chan struct{}, 1)
	if err := consumer.Subscribe("t", func(context.Context, Message) error {
		handled <- struct{}{}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	runCtx, cancelRun := context.WithCancel(ctx)
	go func() { _ = consumer.Start(runCtx) }()
	time.Sleep(10 * time.Millisecond)
	_ = broker.Publish(ctx, Message{Topic: "t"})
	<-handled
	_ = broker.Close()
	time.Sleep(20 * time.Millisecond)
	cancelRun()
	_ = consumer.Stop(ctx)

	// Stop timeout while a handler is still running
	timeoutBroker := NewMemoryBroker()
	defer func() { _ = timeoutBroker.Close() }()
	unblock := make(chan struct{})
	inHandler := make(chan struct{}, 1)
	timeoutConsumer := NewConsumer(timeoutBroker, ConsumerOptions{Logger: discardLogger()})
	if err := timeoutConsumer.Subscribe("slow", func(context.Context, Message) error {
		inHandler <- struct{}{}
		<-unblock
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	ctx2, cancel2 := context.WithCancel(ctx)
	go func() { _ = timeoutConsumer.Start(ctx2) }()
	time.Sleep(10 * time.Millisecond)
	_ = timeoutBroker.Publish(ctx2, Message{Topic: "slow"})
	<-inHandler
	canceledCtx, cancel3 := context.WithCancel(ctx)
	cancel3()
	if err := timeoutConsumer.Stop(canceledCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Stop(canceled) = %v", err)
	}
	close(unblock)
	cancel2()
	time.Sleep(20 * time.Millisecond)

	// handle with nil Headers, retry canceled during backoff
	retryBroker := NewMemoryBroker()
	retryConsumer := NewConsumer(retryBroker, ConsumerOptions{
		MaxRetries:   2,
		RetryBackoff: time.Millisecond,
		Logger:       discardLogger(),
	})
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	sub := subscription{topic: "t", handler: func(context.Context, Message) error { return errors.New("fail") }}
	retryConsumer.handle(canceled, sub, Message{})
	// deadLetter empty topic and publish failure
	retryConsumer.deadLetter(ctx, "t", Message{Headers: map[string]string{}}, errors.New("x"))
	retryConsumer.opts.DeadLetterTopic = "dead"
	closed := NewMemoryBroker()
	_ = closed.Close()
	retryConsumer.publisher = closed
	retryConsumer.deadLetter(ctx, "t", Message{Headers: map[string]string{}}, errors.New("x"))
	retryConsumer.publisher = retryBroker
	retryConsumer.deadLetter(ctx, "t", Message{Headers: map[string]string{}}, errors.New("x"))
	// duplicate helpers: expired resolved entries are purged on claim;
	// empty dedupe key is accepted and finish is a no-op.
	dedupeConsumer := NewConsumer(nil, ConsumerOptions{Logger: discardLogger()})
	dedupeConsumer.dedupeMu.Lock()
	dedupeConsumer.seen["expired"] = &dedupeEntry{resolved: true, expires: time.Now().Add(-time.Minute)}
	dedupeConsumer.dedupeMu.Unlock()
	if _, claimed, err := dedupeConsumer.claim(ctx, Message{Key: "expired"}); err != nil || !claimed {
		t.Fatalf("claim(expired) = %v, %v; want claimed", claimed, err)
	}
	if _, claimed, err := dedupeConsumer.claim(ctx, Message{}); err != nil || !claimed {
		t.Fatalf("claim(empty key) = %v, %v; want claimed", claimed, err)
	}
	dedupeConsumer.finish(Message{}, 0, true)
	_ = slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestMemoryBrokerConcurrentUnsubscribe(t *testing.T) {
	broker := NewMemoryBroker()
	ch, err := broker.Subscribe("topic")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for i := 0; i < subscriberBuffer; i++ {
		if err := broker.Publish(ctx, Message{Topic: "topic"}); err != nil {
			t.Fatalf("fill publish %d error = %v", i, err)
		}
	}
	if err := broker.Publish(ctx, Message{Topic: "topic"}); !errors.Is(err, ErrSubscriberFull) {
		t.Fatalf("Publish(full) error = %v, want ErrSubscriberFull", err)
	}
	// Unsubscribe must not be blocked by a full slow subscriber.
	unsubDone := make(chan struct{})
	go func() {
		broker.Unsubscribe("topic", ch)
		close(unsubDone)
	}()
	select {
	case <-unsubDone:
	case <-time.After(time.Second):
		t.Fatal("unsubscribe blocked by full subscriber")
	}
	deadline := time.After(time.Second)
	for {
		select {
		case _, ok := <-ch:
			if !ok {
				return
			}
		case <-deadline:
			t.Fatal("channel was not closed")
		}
	}
}

func TestMemoryBrokerBackpressureIsolation(t *testing.T) {
	broker := NewMemoryBroker()
	defer func() { _ = broker.Close() }()
	ctx := context.Background()
	slow, err := broker.Subscribe("topic")
	if err != nil {
		t.Fatal(err)
	}
	fast, err := broker.Subscribe("topic")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < subscriberBuffer; i++ {
		if err := broker.Publish(ctx, Message{Topic: "topic", Payload: []byte("burst")}); err != nil {
			t.Fatalf("fill publish %d error = %v", i, err)
		}
	}
	// Drain the fast subscriber so only slow is full for the next publish.
	for i := 0; i < subscriberBuffer; i++ {
		<-fast
	}
	err = broker.Publish(ctx, Message{Topic: "topic", Payload: []byte("last")})
	if !errors.Is(err, ErrSubscriberFull) {
		t.Fatalf("Publish() error = %v, want ErrSubscriberFull", err)
	}
	select {
	case msg := <-fast:
		if string(msg.Payload) != "last" {
			t.Fatalf("fast subscriber got %q", msg.Payload)
		}
	default:
		t.Fatal("healthy subscriber did not receive message")
	}
	// Unsubscribe non-matching channel is a no-op.
	other := make(chan Message)
	broker.Unsubscribe("topic", other)
	broker.Unsubscribe("missing", slow)
}

func TestConsumerHandlerPanicDeadLetters(t *testing.T) {
	broker := NewMemoryBroker()
	defer func() { _ = broker.Close() }()
	deadCh, err := broker.Subscribe("dead")
	if err != nil {
		t.Fatal(err)
	}
	consumer := NewConsumer(broker, ConsumerOptions{
		MaxRetries:      0,
		DeadLetterTopic: "dead",
		Logger:          discardLogger(),
	})
	sub := subscription{topic: "work", handler: func(context.Context, Message) error {
		panic("handler boom")
	}}
	consumer.handle(context.Background(), sub, Message{Topic: "work"})
	select {
	case dead := <-deadCh:
		if dead.Headers["x-mq-error"] == "" {
			t.Fatal("dead letter missing error header")
		}
	case <-time.After(time.Second):
		t.Fatal("panicking handler was not dead-lettered")
	}
}

type flakyPublisher struct {
	failUntil int
	calls     int
	lastMsg   Message
	err       error
}

func (p *flakyPublisher) Publish(_ context.Context, msg Message) error {
	p.calls++
	p.lastMsg = msg
	if p.calls <= p.failUntil {
		return p.err
	}
	return nil
}

func TestConsumerStopUnsubscribes(t *testing.T) {
	broker := NewMemoryBroker()
	defer func() { _ = broker.Close() }()
	consumer := NewConsumer(broker, ConsumerOptions{Logger: discardLogger()})
	if err := consumer.Subscribe("work", func(context.Context, Message) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if got := brokerSubCount(broker, "work"); got != 1 {
		t.Fatalf("subs before start = %d, want 1", got)
	}
	runCtx, cancelRun := context.WithCancel(context.Background())
	defer cancelRun()
	go func() { _ = consumer.Start(runCtx) }()
	time.Sleep(10 * time.Millisecond)
	stopCtx, cancelStop := context.WithTimeout(context.Background(), time.Second)
	defer cancelStop()
	if err := consumer.Stop(stopCtx); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}
	if got := brokerSubCount(broker, "work"); got != 0 {
		t.Fatalf("subs after stop = %d, want 0", got)
	}
	if err := broker.Publish(context.Background(), Message{Topic: "work"}); !errors.Is(err, ErrNoSubscriber) {
		t.Fatalf("Publish after stop error = %v, want ErrNoSubscriber", err)
	}

	// Context cancellation path also unsubscribes.
	consumer2 := NewConsumer(broker, ConsumerOptions{Logger: discardLogger()})
	if err := consumer2.Subscribe("work2", func(context.Context, Message) error { return nil }); err != nil {
		t.Fatal(err)
	}
	runCtx2, cancelRun2 := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- consumer2.Start(runCtx2) }()
	time.Sleep(10 * time.Millisecond)
	cancelRun2()
	if err := <-done; err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	if got := brokerSubCount(broker, "work2"); got != 0 {
		t.Fatalf("subs after ctx cancel = %d, want 0", got)
	}
}

func brokerSubCount(b *MemoryBroker, topic string) int {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return len(b.subs[topic])
}

func TestConsumerDeadLetterRetryAndFailure(t *testing.T) {
	ctx := context.Background()
	pubErr := errors.New("publish failed")
	consumer := NewConsumer(NewMemoryBroker(), ConsumerOptions{
		DeadLetterTopic: "dead",
		RetryBackoff:    time.Millisecond,
		Logger:          discardLogger(),
	})
	pub := &flakyPublisher{failUntil: 2, err: pubErr}
	consumer.publisher = pub
	if err := consumer.deadLetter(ctx, "work", Message{ID: "m1", Headers: map[string]string{}}, errors.New("boom")); err != nil {
		t.Fatalf("deadLetter() error = %v", err)
	}
	if pub.calls != 3 {
		t.Fatalf("publish calls = %d, want 3", pub.calls)
	}
	if pub.lastMsg.Topic != "dead" || pub.lastMsg.Headers["x-mq-original-topic"] != "work" || pub.lastMsg.Headers["x-mq-error"] != "boom" {
		t.Fatalf("dead letter = %+v", pub.lastMsg)
	}

	// Exhausted retries return the last error.
	alwaysFail := &flakyPublisher{failUntil: 10, err: pubErr}
	consumer.publisher = alwaysFail
	if err := consumer.deadLetter(ctx, "work", Message{Headers: map[string]string{}}, errors.New("boom")); !errors.Is(err, pubErr) {
		t.Fatalf("deadLetter(exhausted) error = %v", err)
	}
	if alwaysFail.calls != deadLetterAttempts {
		t.Fatalf("exhausted publish calls = %d, want %d", alwaysFail.calls, deadLetterAttempts)
	}

	// Cancellation during retry backoff returns joined context error.
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	alwaysFail.calls = 0
	consumer.publisher = alwaysFail
	if err := consumer.deadLetter(canceled, "work", Message{Headers: map[string]string{}}, errors.New("boom")); !errors.Is(err, context.Canceled) || !errors.Is(err, pubErr) {
		t.Fatalf("deadLetter(canceled) error = %v", err)
	}

	// handle surfaces dead-letter failure instead of silently dropping it.
	alwaysFail.calls = 0
	consumer.opts.MaxRetries = 0
	consumer.handle(ctx, subscription{
		topic:   "work",
		handler: func(context.Context, Message) error { return errors.New("handler failed") },
	}, Message{ID: "m2", Topic: "work"})
	if alwaysFail.calls != deadLetterAttempts {
		t.Fatalf("handle dead-letter publish calls = %d, want %d", alwaysFail.calls, deadLetterAttempts)
	}
}
