package mq

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

var messageSeq atomic.Uint64

// ErrSubscriberFull 表示某个订阅者的有界队列已满，消息未投递给该订阅者。
// Publish 采用非阻塞背压策略：不会阻塞发布方、Unsubscribe 或 Close；其他
// 订阅者仍会收到消息，调用方可通过 errors.Is 识别并自行决定重试或降级。
var ErrSubscriberFull = errors.New("mq: subscriber queue is full")

// ErrNoSubscriber 表示主题当前没有可用订阅者，消息未被任何人接收。
// 调用方（包括死信投递）可通过 errors.Is 识别投递失败，避免静默丢失。
var ErrNoSubscriber = errors.New("mq: topic has no subscribers")

const subscriberBuffer = 256

type memorySub struct {
	ch     chan Message
	mu     sync.RWMutex
	closed bool
}

type sendResult int

const (
	sendOK sendResult = iota
	sendClosed
	sendFull
)

func (s *memorySub) trySend(msg Message) sendResult {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return sendClosed
	}
	select {
	case s.ch <- msg:
		return sendOK
	default:
		return sendFull
	}
}

func (s *memorySub) close() {
	s.mu.Lock()
	if !s.closed {
		s.closed = true
		close(s.ch)
	}
	s.mu.Unlock()
}

// MemoryBroker 是进程内 Broker，用于开发、测试及作为适配器参考实现。
// 每个订阅者拥有独立有界缓冲队列，慢消费者只影响自身投递。
type MemoryBroker struct {
	mu     sync.RWMutex
	subs   map[string]map[*memorySub]struct{}
	closed bool
}

// NewMemoryBroker 创建内存 Broker。
func NewMemoryBroker() *MemoryBroker {
	return &MemoryBroker{subs: make(map[string]map[*memorySub]struct{})}
}

// Publish 注入 trace 上下文后广播消息到主题订阅者。
// 若某个订阅者队列已满，Publish 不会等待，而是跳过该订阅者并返回包装
// ErrSubscriberFull 的错误；其余订阅者仍正常接收。订阅者已取消订阅时会被
// 静默跳过，不会向已关闭 channel 发送。
func (b *MemoryBroker) Publish(ctx context.Context, msg Message) error {
	if ctx == nil {
		ctx = context.Background()
	}
	msg = msg.Clone()
	if msg.ID == "" {
		msg.ID = newMessageID()
	}
	if msg.Timestamp.IsZero() {
		msg.Timestamp = time.Now()
	}
	ctx, span := otel.Tracer("kratos-layout/mq").Start(ctx, "mq.publish "+msg.Topic,
		trace.WithSpanKind(trace.SpanKindProducer),
		trace.WithAttributes(
			attribute.String("messaging.system", "memory"),
			attribute.String("messaging.destination.name", msg.Topic),
			attribute.String("messaging.message.id", msg.ID),
		),
	)
	defer span.End()
	otel.GetTextMapPropagator().Inject(ctx, messageCarrier(msg.Headers))

	b.mu.RLock()
	if b.closed {
		b.mu.RUnlock()
		return errors.New("mq: broker is closed")
	}
	subscribers := make([]*memorySub, 0, len(b.subs[msg.Topic]))
	for sub := range b.subs[msg.Topic] {
		subscribers = append(subscribers, sub)
	}
	b.mu.RUnlock()

	if len(subscribers) == 0 {
		return fmt.Errorf("%w: topic %q", ErrNoSubscriber, msg.Topic)
	}
	var errsList []error
	delivered := 0
	for _, sub := range subscribers {
		switch sub.trySend(msg.Clone()) {
		case sendOK:
			delivered++
		case sendFull:
			errsList = append(errsList, fmt.Errorf("%w: topic %q", ErrSubscriberFull, msg.Topic))
		}
	}
	if delivered == 0 && len(errsList) == 0 {
		return fmt.Errorf("%w: topic %q", ErrNoSubscriber, msg.Topic)
	}
	return errors.Join(errsList...)
}

// Subscribe 订阅主题。
func (b *MemoryBroker) Subscribe(topic string) (<-chan Message, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return nil, errors.New("mq: broker is closed")
	}
	sub := &memorySub{ch: make(chan Message, subscriberBuffer)}
	if b.subs[topic] == nil {
		b.subs[topic] = make(map[*memorySub]struct{})
	}
	b.subs[topic][sub] = struct{}{}
	return sub.ch, nil
}

// Unsubscribe 取消订阅并关闭对应 channel。不等待慢消费者，也不会被阻塞中的
// Publish 拖住。
func (b *MemoryBroker) Unsubscribe(topic string, ch <-chan Message) {
	b.mu.Lock()
	var target *memorySub
	for sub := range b.subs[topic] {
		if (<-chan Message)(sub.ch) == ch {
			target = sub
			delete(b.subs[topic], sub)
			break
		}
	}
	if len(b.subs[topic]) == 0 {
		delete(b.subs, topic)
	}
	b.mu.Unlock()
	if target != nil {
		target.close()
	}
}

// Close 关闭 Broker。
func (b *MemoryBroker) Close() error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil
	}
	b.closed = true
	var all []*memorySub
	for topic, subs := range b.subs {
		for sub := range subs {
			all = append(all, sub)
		}
		delete(b.subs, topic)
	}
	b.mu.Unlock()
	for _, sub := range all {
		sub.close()
	}
	return nil
}

func newMessageID() string {
	return time.Now().Format("20060102150405.000000000") + "-" + strconv.FormatUint(messageSeq.Add(1), 10)
}

type messageCarrier map[string]string

// Get 实现 propagation.TextMapCarrier。
func (c messageCarrier) Get(key string) string { return c[key] }

// Set 写入 trace propagation 头。
func (c messageCarrier) Set(key, value string) { c[key] = value }

// Keys 返回 carrier 中的全部键。
func (c messageCarrier) Keys() []string {
	keys := make([]string, 0, len(c))
	for k := range c {
		keys = append(keys, k)
	}
	return keys
}

var _ propagation.TextMapCarrier = messageCarrier(nil)
