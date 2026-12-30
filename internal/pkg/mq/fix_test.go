package mq

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestMemoryBrokerNoSubscriberAndClosedSubscriber(t *testing.T) {
	broker := NewMemoryBroker()
	defer func() { _ = broker.Close() }()
	ctx := context.Background()
	if err := broker.Publish(ctx, Message{Topic: "nobody"}); !errors.Is(err, ErrNoSubscriber) {
		t.Fatalf("Publish(no subscriber) error = %v, want ErrNoSubscriber", err)
	}
	// Subscriber closed between snapshot and send is treated as undeliverable.
	sub := &memorySub{ch: make(chan Message, 1)}
	sub.close()
	broker.mu.Lock()
	broker.subs["stale"] = map[*memorySub]struct{}{sub: {}}
	broker.mu.Unlock()
	if err := broker.Publish(ctx, Message{Topic: "stale"}); !errors.Is(err, ErrNoSubscriber) {
		t.Fatalf("Publish(closed subscriber) error = %v, want ErrNoSubscriber", err)
	}
}

func TestConsumerDedupePrefersKeyAndScopesTopic(t *testing.T) {
	consumer := NewConsumer(NewMemoryBroker(), ConsumerOptions{Logger: discardLogger()})
	ctx := context.Background()

	first, ok, err := consumer.claimForTopic(ctx, "topic-a", Message{ID: "id-1", Key: "biz-key"})
	if err != nil || !ok || first == 0 {
		t.Fatalf("first claim = %d, %v, %v", first, ok, err)
	}
	consumer.finishForTopic("topic-a", Message{ID: "id-1", Key: "biz-key"}, first, true)
	// Same business key with a different ID on same topic is duplicate.
	if _, ok, err := consumer.claimForTopic(ctx, "topic-a", Message{ID: "id-2", Key: "biz-key"}); err != nil || ok {
		t.Fatalf("same key claim = %v, %v; want duplicate", ok, err)
	}
	// Same key on a different topic is independent.
	if _, ok, err := consumer.claimForTopic(ctx, "topic-b", Message{ID: "id-1", Key: "biz-key"}); err != nil || !ok {
		t.Fatalf("other topic claim = %v, %v; want claimed", ok, err)
	}
	// Different business key with same ID on same topic is independent (Key preferred).
	if _, ok, err := consumer.claimForTopic(ctx, "topic-a", Message{ID: "id-1", Key: "other-key"}); err != nil || !ok {
		t.Fatalf("different key claim = %v, %v; want claimed", ok, err)
	}
	if _, ok, err := consumer.claimForTopic(ctx, "topic-a", Message{ID: "id-1", Key: "biz-key"}); err != nil || ok {
		t.Fatalf("completed key claim = %v, %v; want duplicate", ok, err)
	}

	// Dead letter without subscriber returns error instead of silent success.
	dl := NewConsumer(NewMemoryBroker(), ConsumerOptions{
		DeadLetterTopic: "dead",
		RetryBackoff:    time.Millisecond,
		Logger:          discardLogger(),
	})
	if err := dl.deadLetter(ctx, "work", Message{ID: "m", Topic: "work"}, errors.New("boom")); !errors.Is(err, ErrNoSubscriber) {
		t.Fatalf("deadLetter(no subscriber) error = %v, want ErrNoSubscriber", err)
	}
}

func TestDeadLetterDedupeScopedByOriginalTopic(t *testing.T) {
	broker := NewMemoryBroker()
	defer func() { _ = broker.Close() }()
	deadCh, err := broker.Subscribe("dead")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	pub := NewConsumer(broker, ConsumerOptions{
		DeadLetterTopic: "dead",
		RetryBackoff:    time.Millisecond,
		Logger:          discardLogger(),
	})
	if err := pub.deadLetter(ctx, "topic-a", Message{
		Topic: "topic-a", ID: "a1", Key: "shared", Payload: []byte("a"),
	}, errors.New("boom")); err != nil {
		t.Fatalf("deadLetter(a) error = %v", err)
	}
	deadA := <-deadCh
	if deadA.Key != "shared" || deadA.Headers[originalTopicHeader] != "topic-a" {
		t.Fatalf("dead letter a = %+v", deadA)
	}
	if err := pub.deadLetter(ctx, "topic-b", Message{
		Topic: "topic-b", ID: "b1", Key: "shared", Payload: []byte("b"),
	}, errors.New("boom")); err != nil {
		t.Fatalf("deadLetter(b) error = %v", err)
	}
	deadB := <-deadCh
	if deadB.Key != "shared" || deadB.Headers[originalTopicHeader] != "topic-b" {
		t.Fatalf("dead letter b = %+v", deadB)
	}

	consumer := NewConsumer(broker, ConsumerOptions{Logger: discardLogger()})
	var handled []string
	sub := subscription{topic: "dead", handler: func(_ context.Context, msg Message) error {
		handled = append(handled, msg.Key+":"+string(msg.Payload))
		return nil
	}}
	consumer.handle(ctx, sub, deadA)
	consumer.handle(ctx, sub, deadB)
	if len(handled) != 2 || handled[0] != "shared:a" || handled[1] != "shared:b" {
		t.Fatalf("handled = %v, want both original topics", handled)
	}
	// Duplicate dead letter from the same original topic and key is still deduped.
	consumer.handle(ctx, sub, deadA)
	if len(handled) != 2 {
		t.Fatalf("duplicate dead letter was processed: %v", handled)
	}
}
