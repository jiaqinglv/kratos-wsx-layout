// Package mq 提供与具体消息队列解耦的封装：统一消息模型、可替换 Broker、
// 消费者 transport.Server、重试/死信、幂等去重与 trace 透传。
package mq

import (
	"context"
	"time"
)

// Message 是统一消息模型。
type Message struct {
	ID        string
	Topic     string
	Key       string
	Payload   []byte
	Headers   map[string]string
	Timestamp time.Time
}

// Clone 深拷贝消息。
func (m Message) Clone() Message {
	copied := m
	copied.Payload = append([]byte(nil), m.Payload...)
	copied.Headers = make(map[string]string, len(m.Headers))
	for k, v := range m.Headers {
		copied.Headers[k] = v
	}
	return copied
}

// Handler 处理消息，返回错误时触发重试与死信流程。
type Handler func(ctx context.Context, msg Message) error

// Publisher 发布消息。
type Publisher interface {
	Publish(ctx context.Context, msg Message) error
}

// Broker 是可订阅的发布者。
type Broker interface {
	Publisher
	Subscribe(topic string) (<-chan Message, error)
	Unsubscribe(topic string, ch <-chan Message)
}

// Subscription 抽象 Broker 订阅句柄。
type Subscription interface {
	Messages() <-chan Message
	Close() error
}
