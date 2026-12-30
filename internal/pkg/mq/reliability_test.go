package mq

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func TestConsumerStopWaitsForInFlightHandler(t *testing.T) {
	broker := NewMemoryBroker()
	defer func() { _ = broker.Close() }()
	ctx := context.Background()
	inHandler := make(chan struct{})
	release := make(chan struct{})
	ctxCanceled := make(chan struct{}, 1)
	consumer := NewConsumer(broker, ConsumerOptions{Logger: discardLogger()})
	if err := consumer.Subscribe("work", func(ctx context.Context, _ Message) error {
		close(inHandler)
		select {
		case <-ctx.Done():
			ctxCanceled <- struct{}{}
			return ctx.Err()
		case <-release:
			return nil
		}
	}); err != nil {
		t.Fatal(err)
	}
	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	go func() { _ = consumer.Start(runCtx) }()
	time.Sleep(10 * time.Millisecond)
	if err := broker.Publish(ctx, Message{Topic: "work", ID: "m1"}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-inHandler:
	case <-time.After(time.Second):
		t.Fatal("handler did not start")
	}
	consumer.mu.Lock()
	stopCh := consumer.stopCh
	consumer.mu.Unlock()
	stopCtx, cancelStop := context.WithTimeout(ctx, time.Second)
	defer cancelStop()
	stopDone := make(chan error, 1)
	go func() { stopDone <- consumer.Stop(stopCtx) }()
	select {
	case <-stopCh:
	case <-time.After(time.Second):
		t.Fatal("Stop did not signal workers")
	}
	select {
	case <-ctxCanceled:
		t.Fatal("Stop canceled in-flight handler context before it finished")
	case <-stopDone:
		t.Fatal("Stop returned before in-flight handler finished")
	default:
	}
	close(release)
	if err := <-stopDone; err != nil {
		t.Fatalf("Stop() error = %v", err)
	}
}

func TestConsumerConcurrentDedupeAndFailureRetry(t *testing.T) {
	consumer := NewConsumer(NewMemoryBroker(), ConsumerOptions{Logger: discardLogger()})
	ctx := context.Background()
	consumer.dedupeMu.Lock()
	consumer.seen["expired"] = &dedupeEntry{resolved: true, expires: time.Now().Add(-time.Minute)}
	consumer.dedupeMu.Unlock()

	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	sub := subscription{topic: "work", handler: func(context.Context, Message) error {
		calls.Add(1)
		close(started)
		<-release
		return nil
	}}
	firstDone := make(chan struct{})
	go func() {
		consumer.handle(ctx, sub, Message{ID: "dup"})
		close(firstDone)
	}()
	<-started
	// 并发重复消息等待 leader 结果，leader 成功后被跳过。
	secondDone := make(chan struct{})
	go func() {
		consumer.handle(ctx, sub, Message{ID: "dup"})
		close(secondDone)
	}()
	select {
	case <-secondDone:
		t.Fatal("concurrent duplicate returned before leader resolved")
	case <-time.After(20 * time.Millisecond):
	}
	if calls.Load() != 1 {
		t.Fatalf("handler calls = %d, want 1", calls.Load())
	}
	canceledCtx, cancelWaiter := context.WithCancel(ctx)
	cancelWaiter()
	consumer.handle(canceledCtx, sub, Message{ID: "dup"})
	if calls.Load() != 1 {
		t.Fatalf("handler calls after canceled waiter = %d, want 1", calls.Load())
	}
	close(release)
	<-firstDone
	select {
	case <-secondDone:
	case <-time.After(time.Second):
		t.Fatal("duplicate waiter did not finish after leader success")
	}
	consumer.handle(ctx, sub, Message{ID: "dup"})
	if calls.Load() != 1 {
		t.Fatalf("handler calls after completion = %d, want 1", calls.Load())
	}

	var failCalls atomic.Int32
	attempt := 0
	flaky := subscription{topic: "work", handler: func(context.Context, Message) error {
		failCalls.Add(1)
		attempt++
		if attempt == 1 {
			return errors.New("boom")
		}
		return nil
	}}
	consumer.handle(ctx, flaky, Message{ID: "retryable"})
	consumer.handle(ctx, flaky, Message{ID: "retryable"})
	if failCalls.Load() != 2 {
		t.Fatalf("flaky handler calls = %d, want 2", failCalls.Load())
	}
	emptySub := subscription{topic: "work", handler: func(context.Context, Message) error { return nil }}
	consumer.handle(ctx, emptySub, Message{})
}

func TestConsumerDuplicateRetriesAfterLeaderDeadLetters(t *testing.T) {
	broker := NewMemoryBroker()
	defer func() { _ = broker.Close() }()
	parent := context.Background()
	deadCh, err := broker.Subscribe("dead")
	if err != nil {
		t.Fatal(err)
	}
	consumer := NewConsumer(broker, ConsumerOptions{
		MaxRetries:      0,
		DeadLetterTopic: "dead",
		Logger:          discardLogger(),
	})
	firstStarted := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	sub := subscription{topic: "work", handler: func(context.Context, Message) error {
		if calls.Add(1) == 1 {
			close(firstStarted)
			<-release
			return errors.New("leader failed")
		}
		return nil
	}}
	firstDone := make(chan struct{})
	go func() {
		consumer.handle(parent, sub, Message{ID: "same", Topic: "work"})
		close(firstDone)
	}()
	<-firstStarted
	secondDone := make(chan struct{})
	go func() {
		consumer.handle(parent, sub, Message{ID: "same", Topic: "work"})
		close(secondDone)
	}()
	select {
	case <-secondDone:
		t.Fatal("duplicate should wait for in-flight leader")
	case <-time.After(20 * time.Millisecond):
	}
	close(release)
	<-firstDone
	select {
	case <-secondDone:
	case <-time.After(time.Second):
		t.Fatal("duplicate did not retry after leader failure")
	}
	if calls.Load() != 2 {
		t.Fatalf("handler calls = %d, want 2 (leader failed, duplicate retried)", calls.Load())
	}
	select {
	case dead := <-deadCh:
		if dead.Headers["x-mq-original-topic"] != "work" {
			t.Fatalf("dead letter headers = %v", dead.Headers)
		}
	case <-time.After(time.Second):
		t.Fatal("dead letter not received")
	}
}

func TestConsumerStopDoesNotDrainBufferedMessages(t *testing.T) {
	broker := NewMemoryBroker()
	defer func() { _ = broker.Close() }()
	parent := context.Background()
	inHandler := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	consumer := NewConsumer(broker, ConsumerOptions{Concurrency: 1, Logger: discardLogger()})
	if err := consumer.Subscribe("work", func(context.Context, Message) error {
		if calls.Add(1) == 1 {
			close(inHandler)
			<-release
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	runCtx, cancelRun := context.WithCancel(parent)
	defer cancelRun()
	go func() { _ = consumer.Start(runCtx) }()
	time.Sleep(10 * time.Millisecond)
	if err := broker.Publish(parent, Message{Topic: "work", ID: "m1"}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-inHandler:
	case <-time.After(time.Second):
		t.Fatal("handler did not start")
	}
	for _, id := range []string{"m2", "m3", "m4"} {
		if err := broker.Publish(parent, Message{Topic: "work", ID: id}); err != nil {
			t.Fatal(err)
		}
	}
	consumer.mu.Lock()
	stopCh := consumer.stopCh
	consumer.mu.Unlock()
	stopCtx, cancelStop := context.WithTimeout(parent, time.Second)
	defer cancelStop()
	stopDone := make(chan error, 1)
	go func() { stopDone <- consumer.Stop(stopCtx) }()
	select {
	case <-stopCh:
	case <-time.After(time.Second):
		t.Fatal("Stop did not signal workers")
	}
	close(release)
	if err := <-stopDone; err != nil {
		t.Fatalf("Stop() error = %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("handler calls = %d, want 1 (buffered messages must not be drained)", calls.Load())
	}
}

func TestConsumerConsumeStopsBeforeReadyChannel(t *testing.T) {
	consumer := NewConsumer(NewMemoryBroker(), ConsumerOptions{Logger: discardLogger()})
	stopCh := make(chan struct{})
	close(stopCh)
	ch := make(chan Message, 1)
	var calls atomic.Int32
	ch <- Message{ID: "buffered"}
	consumer.wg.Add(1)
	consumer.consume(context.Background(), stopCh, subscription{
		topic:   "work",
		ch:      ch,
		handler: func(context.Context, Message) error { calls.Add(1); return nil },
	})
	if calls.Load() != 0 {
		t.Fatalf("handler calls = %d, want 0", calls.Load())
	}
}

func TestConsumerStopsOnContextCancel(t *testing.T) {
	consumer := NewConsumer(NewMemoryBroker(), ConsumerOptions{Logger: discardLogger()})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	consumer.wg.Add(1)
	consumer.consume(ctx, make(chan struct{}), subscription{topic: "work", ch: make(chan Message)})

	// 阻塞在第二个 select 时 ctx 取消（消息通道未就绪）。
	consumer.wg.Add(1)
	runCtx, cancelRun := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		consumer.consume(runCtx, make(chan struct{}), subscription{topic: "work", ch: make(chan Message)})
		close(done)
	}()
	time.Sleep(10 * time.Millisecond)
	cancelRun()
	waitForWaiter(t, done)

	// 阻塞在第二个 select 时 stopCh 关闭。
	consumer.wg.Add(1)
	stopCh := make(chan struct{})
	done = make(chan struct{})
	go func() {
		consumer.consume(context.Background(), stopCh, subscription{topic: "work", ch: make(chan Message)})
		close(done)
	}()
	time.Sleep(10 * time.Millisecond)
	close(stopCh)
	waitForWaiter(t, done)
}

func waitForWaiter(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("consumer worker did not stop")
	}
}

func TestNewMessageIDUnique(t *testing.T) {
	seen := make(map[string]struct{})
	for range 100 {
		id := newMessageID()
		if _, ok := seen[id]; ok {
			t.Fatalf("duplicate message id %q", id)
		}
		seen[id] = struct{}{}
	}
}

func TestConsumerClaimToken(t *testing.T) {
	ctx := context.Background()
	consumer := NewConsumer(nil, ConsumerOptions{DedupeTTL: time.Minute, Logger: discardLogger()})
	first, ok, err := consumer.claim(ctx, Message{ID: "m"})
	if err != nil || !ok || first == 0 {
		t.Fatalf("first claim = %d, %v, %v", first, ok, err)
	}
	consumer.finish(Message{ID: "m"}, first, true)
	if _, ok, err := consumer.claim(ctx, Message{ID: "m"}); err != nil || ok {
		t.Fatalf("completed duplicate claim = %v, %v; want skipped", ok, err)
	}
	// 等待中的重复消息在 ctx 取消时返回错误，不阻塞停机。
	first, ok, err = consumer.claim(ctx, Message{ID: "wait"})
	if err != nil || !ok {
		t.Fatalf("claim(wait) = %d, %v, %v", first, ok, err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, ok, err := consumer.claim(canceled, Message{ID: "wait"}); ok || !errors.Is(err, context.Canceled) {
		t.Fatalf("waiting claim canceled = %v, %v", ok, err)
	}
	consumer.finish(Message{ID: "wait"}, first, false)

	// 旧 claim 不能覆盖/删除新 claim 的状态。
	old, ok, err := consumer.claim(ctx, Message{ID: "dup-token"})
	if err != nil || !ok || old == 0 {
		t.Fatalf("claim(dup-token) = %d, %v, %v", old, ok, err)
	}
	consumer.dedupeMu.Lock()
	second := old + 1
	consumer.seen["m"] = &dedupeEntry{id: second, done: make(chan struct{})}
	consumer.dedupeMu.Unlock()
	consumer.finish(Message{ID: "m"}, old, true)
	consumer.finish(Message{ID: "m"}, old, false)
	consumer.finish(Message{ID: "missing"}, old, false)
	consumer.dedupeMu.Lock()
	entry := consumer.seen["m"]
	consumer.dedupeMu.Unlock()
	if entry.id != second || entry.resolved {
		t.Fatalf("new claim was overwritten: %+v", entry)
	}
	consumer.finish(Message{ID: "m"}, second, true)
	consumer.finish(Message{ID: "m"}, second, false)
	consumer.dedupeMu.Lock()
	entry = consumer.seen["m"]
	consumer.dedupeMu.Unlock()
	if !entry.resolved {
		t.Fatal("resolved claim was modified")
	}
}
