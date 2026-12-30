package mq

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// ConsumerOptions 配置消费者。
type ConsumerOptions struct {
	Concurrency     int
	MaxRetries      int
	RetryBackoff    time.Duration
	DeadLetterTopic string
	DedupeTTL       time.Duration
	Logger          *slog.Logger
}

type subscription struct {
	topic   string
	ch      <-chan Message
	handler Handler
}

// Consumer 实现 transport.Server，将 Broker 订阅包装为可优雅停止的消费服务。
type Consumer struct {
	broker    Broker
	publisher Publisher
	opts      ConsumerOptions
	logger    *slog.Logger

	mu       sync.Mutex
	subs     []subscription
	cancel   context.CancelFunc
	stopCh   chan struct{}
	stopOnce *sync.Once
	done     chan struct{}
	wg       sync.WaitGroup

	dedupeMu sync.Mutex
	seen     map[string]*dedupeEntry
	claimSeq uint64
}

type dedupeEntry struct {
	id       uint64
	done     chan struct{}
	resolved bool
	expires  time.Time
}

// NewConsumer 创建消费者。
func NewConsumer(broker Broker, opts ConsumerOptions) *Consumer {
	if broker == nil {
		broker = NewMemoryBroker()
	}
	if opts.Concurrency <= 0 {
		opts.Concurrency = 1
	}
	if opts.MaxRetries < 0 {
		opts.MaxRetries = 0
	}
	if opts.RetryBackoff <= 0 {
		opts.RetryBackoff = 100 * time.Millisecond
	}
	if opts.DedupeTTL <= 0 {
		opts.DedupeTTL = 5 * time.Minute
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	return &Consumer{
		broker:    broker,
		publisher: broker,
		opts:      opts,
		logger:    opts.Logger,
		seen:      make(map[string]*dedupeEntry),
	}
}

// Subscribe 注册主题处理器，必须在 Start 前调用。
func (c *Consumer) Subscribe(topic string, handler Handler) error {
	if handler == nil {
		return errors.New("mq: handler is nil")
	}
	ch, err := c.broker.Subscribe(topic)
	if err != nil {
		return err
	}
	c.mu.Lock()
	c.subs = append(c.subs, subscription{topic: topic, ch: ch, handler: handler})
	c.mu.Unlock()
	return nil
}

// Start 启动消费循环并阻塞直到上下文取消或 Stop 被调用。
func (c *Consumer) Start(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	startCtx, cancel := context.WithCancel(ctx)
	stopCh := make(chan struct{})
	stopOnce := &sync.Once{}
	c.mu.Lock()
	c.cancel = cancel
	c.stopCh = stopCh
	c.stopOnce = stopOnce
	c.done = make(chan struct{})
	done := c.done
	subs := append([]subscription(nil), c.subs...)
	c.mu.Unlock()
	defer close(done)

	for _, sub := range subs {
		for i := 0; i < c.opts.Concurrency; i++ {
			c.wg.Add(1)
			go c.consume(startCtx, stopCh, sub)
		}
	}
	select {
	case <-ctx.Done():
	case <-stopCh:
	}
	// 优雅停止时等待处理中的消息完成；ctx 取消时处理中上下文同样被取消。
	c.wg.Wait()
	cancel()
	for _, sub := range subs {
		c.broker.Unsubscribe(sub.topic, sub.ch)
	}
	return nil
}

// Stop 优雅停止消费者并等待处理中的消息完成。
func (c *Consumer) Stop(ctx context.Context) error {
	c.mu.Lock()
	cancel := c.cancel
	done := c.done
	stopCh := c.stopCh
	stopOnce := c.stopOnce
	c.mu.Unlock()
	if cancel == nil {
		return nil
	}
	if stopOnce != nil {
		stopOnce.Do(func() { close(stopCh) })
	}
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case <-done:
		cancel()
		return nil
	case <-ctx.Done():
		// 超过等待时限后取消处理中上下文，避免后台处理无限阻塞。
		cancel()
		return ctx.Err()
	}
}

func (c *Consumer) consume(ctx context.Context, stopCh <-chan struct{}, sub subscription) {
	defer c.wg.Done()
	for {
		// 停机优先：先非阻塞检查停止信号，再接收消息。否则 select 会在
		// stopCh 与消息通道同时就绪时随机选择，继续消费缓冲区的额外消息。
		// 已经在途的 handler 不会因停止信号被取消，Start 会等待其返回。
		select {
		case <-ctx.Done():
			return
		case <-stopCh:
			return
		default:
		}
		select {
		case <-ctx.Done():
			return
		case <-stopCh:
			return
		case msg, ok := <-sub.ch:
			if !ok {
				return
			}
			c.handle(ctx, sub, msg)
		}
	}
}

func (c *Consumer) handle(ctx context.Context, sub subscription, msg Message) {
	if msg.Headers == nil {
		msg.Headers = map[string]string{}
	}
	ctx = otel.GetTextMapPropagator().Extract(ctx, messageCarrier(msg.Headers))
	ctx, span := otel.Tracer("kratos-layout/mq").Start(ctx, "mq.process "+sub.topic,
		trace.WithSpanKind(trace.SpanKindConsumer),
		trace.WithAttributes(
			attribute.String("messaging.system", "memory"),
			attribute.String("messaging.destination.name", sub.topic),
			attribute.String("messaging.message.id", msg.ID),
		),
	)
	defer span.End()

	claimID, claimed, err := c.claimForTopic(ctx, sub.topic, msg)
	if err != nil {
		c.logger.Debug("mq duplicate wait canceled",
			slog.String("topic", sub.topic),
			slog.String("id", msg.ID),
			slog.Any("error", err),
		)
		return
	}
	if !claimed {
		c.logger.Debug("mq duplicate message skipped", slog.String("topic", sub.topic), slog.String("id", msg.ID))
		return
	}
	completed := false
	defer func() {
		if !completed {
			c.finishForTopic(sub.topic, msg, claimID, false)
		}
	}()

	var lastErr error
	for attempt := 0; attempt <= c.opts.MaxRetries; attempt++ {
		if attempt > 0 {
			delay := c.opts.RetryBackoff << (attempt - 1)
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
		if err := c.invokeHandler(ctx, sub.handler, msg); err != nil {
			lastErr = err
			continue
		}
		completed = true
		c.finishForTopic(sub.topic, msg, claimID, true)
		return
	}
	if lastErr != nil {
		span.RecordError(lastErr)
		c.logger.Error("mq message failed",
			slog.String("topic", sub.topic),
			slog.String("id", msg.ID),
			slog.Any("error", lastErr),
		)
		if err := c.deadLetter(ctx, sub.topic, msg, lastErr); err != nil {
			c.logger.Error("mq dead letter lost",
				slog.String("topic", sub.topic),
				slog.String("id", msg.ID),
				slog.Any("error", err),
			)
		}
	}
}

func (c *Consumer) invokeHandler(ctx context.Context, handler Handler, msg Message) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("mq: handler panicked: %v", p)
		}
	}()
	return handler(ctx, msg)
}

const deadLetterAttempts = 3

// deadLetter 将失败消息发布到死信主题。发布失败时按 RetryBackoff 重试，
// 仍失败则返回最后一次错误（并由调用方记录），避免静默丢失。
func (c *Consumer) deadLetter(ctx context.Context, topic string, msg Message, cause error) error {
	if c.opts.DeadLetterTopic == "" {
		return nil
	}
	dead := msg.Clone()
	dead.Topic = c.opts.DeadLetterTopic
	dead.ID = ""
	dead.Headers[originalTopicHeader] = topic
	dead.Headers["x-mq-error"] = cause.Error()
	var lastErr error
	for attempt := 0; attempt < deadLetterAttempts; attempt++ {
		if attempt > 0 {
			delay := c.opts.RetryBackoff << (attempt - 1)
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return errors.Join(lastErr, ctx.Err())
			case <-timer.C:
			}
		}
		if err := c.publisher.Publish(ctx, dead); err == nil {
			return nil
		} else {
			lastErr = err
			c.logger.Warn("mq dead letter publish failed",
				slog.String("topic", c.opts.DeadLetterTopic),
				slog.String("original_topic", topic),
				slog.String("id", msg.ID),
				slog.Int("attempt", attempt+1),
				slog.Any("error", err),
			)
		}
	}
	return lastErr
}

const originalTopicHeader = "x-mq-original-topic"

// dedupeKey 优先使用业务 Key，缺省时退回 Message.ID，并加入主题作用域，
// 避免不同主题使用相同业务 Key/ID 时互相吞掉消息。死信消息同时带上原主题
// 作用域，避免不同原主题的同 Key 消息在 DLQ 主题中误判为重复。
func dedupeKey(topic string, msg Message) string {
	base := msg.Key
	if base == "" {
		base = msg.ID
	}
	if base == "" {
		return ""
	}
	scope := topic
	if original := msg.Headers[originalTopicHeader]; original != "" {
		scope = strconv.Itoa(len(scope)) + ":" + scope + ":" +
			strconv.Itoa(len(original)) + ":" + original
	}
	if scope == "" {
		return base
	}
	return strconv.Itoa(len(scope)) + ":" + scope + ":" +
		strconv.Itoa(len(base)) + ":" + base
}

// claim 原子检查并占用去重 key，确保并发消费者不会同时处理同一条消息。
// 若同一 key 正在处理中，调用方等待 leader 的结果：leader 成功后跳过重复
// 消息，leader 失败（释放 claim）后由等待者之一重新接管并重试/死信处理，
// 避免重复消息被 channel 消费后因 leader 死信而静默丢失。
func (c *Consumer) claim(ctx context.Context, msg Message) (uint64, bool, error) {
	return c.claimForTopic(ctx, msg.Topic, msg)
}

func (c *Consumer) claimForTopic(ctx context.Context, topic string, msg Message) (uint64, bool, error) {
	key := dedupeKey(topic, msg)
	if key == "" {
		return 0, true, nil
	}
	for {
		now := time.Now()
		c.dedupeMu.Lock()
		c.cleanupLocked(now)
		if entry, ok := c.seen[key]; ok {
			if entry.resolved {
				c.dedupeMu.Unlock()
				return 0, false, nil
			}
			done := entry.done
			c.dedupeMu.Unlock()
			select {
			case <-ctx.Done():
				return 0, false, ctx.Err()
			case <-done:
				continue
			}
		}
		c.claimSeq++
		entry := &dedupeEntry{id: c.claimSeq, done: make(chan struct{})}
		c.seen[key] = entry
		c.dedupeMu.Unlock()
		return entry.id, true, nil
	}
}

func (c *Consumer) cleanupLocked(now time.Time) {
	for key, entry := range c.seen {
		if entry.resolved && !entry.expires.After(now) {
			delete(c.seen, key)
		}
	}
}

// finish 释放去重 claim。成功时在 DedupeTTL 内记住 key；失败时删除 claim 并
// 唤醒等待中的重复消息，使其可以重新接管处理。
func (c *Consumer) finish(msg Message, claimID uint64, success bool) {
	c.finishForTopic(msg.Topic, msg, claimID, success)
}

func (c *Consumer) finishForTopic(topic string, msg Message, claimID uint64, success bool) {
	key := dedupeKey(topic, msg)
	if key == "" {
		return
	}
	c.dedupeMu.Lock()
	defer c.dedupeMu.Unlock()
	entry, ok := c.seen[key]
	if !ok || entry.id != claimID || entry.resolved {
		return
	}
	if success {
		entry.resolved = true
		entry.expires = time.Now().Add(c.opts.DedupeTTL)
	} else {
		delete(c.seen, key)
	}
	close(entry.done)
}
