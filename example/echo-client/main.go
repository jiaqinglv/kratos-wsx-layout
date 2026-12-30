// echo-client 是使用 github.com/jiaqinglv/wsx/connect 的 RPC 客户端示例：
// 连接 echo-server 或主模板服务，发送 AUTH、二进制消息与文本事件，
// 并等待服务端回显后打印结果。任何一个环节失败都会以非零状态码退出。
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"time"

	ws "github.com/jiaqinglv/wsx"
	wsconnect "github.com/jiaqinglv/wsx/connect"
)

func main() {
	url := flag.String("url", "ws://127.0.0.1:18080/ws", "WebSocket 连接地址")
	token := flag.String("token", "demo-token", "AUTH 帧携带的 token")
	timeout := flag.Duration("timeout", 5*time.Second, "连接与等待回显的总超时时间")
	flag.Parse()

	if err := run(*url, *token, *timeout); err != nil {
		fmt.Fprintf(os.Stderr, "echo-client failed: %v\n", err)
		os.Exit(1)
	}
}

func run(url, token string, timeout time.Duration) error {
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))

	// 构造客户端（仅拨号，不启动读循环/心跳）。
	client, err := wsconnect.NewWebSocketClientWithContext(context.Background(), &wsconnect.ClientConfig{
		ID:             2001,
		Name:           "wsx-echo-client",
		ConnectUrl:     url,
		HeartbeatTime:  30 * time.Second,
		WriteTimeout:   timeout,
		ConnectTimeout: timeout,
		Logger:         logger,
	}, nil)
	if err != nil {
		return fmt.Errorf("connect %s: %w", url, err)
	}
	defer func() { _ = client.Close() }()

	// 接收二进制回显与事件回显，带缓冲避免回调阻塞读循环。
	type binaryEcho struct {
		msgType uint32
		payload string
	}
	binaryCh := make(chan binaryEcho, 1)
	eventCh := make(chan string, 1)

	client.SetOnBinaryMessage(func(messageType uint32, _ *wsconnect.ClientConnect, message *[]byte) error {
		payload := ""
		if message != nil {
			payload = string(*message)
		}
		select {
		case binaryCh <- binaryEcho{msgType: messageType, payload: payload}:
		default:
		}
		return nil
	})
	client.On("echo", func(data *[]byte) error {
		payload := ""
		if data != nil {
			payload = string(*data)
		}
		select {
		case eventCh <- payload:
		default:
		}
		return nil
	})

	// 设置完回调后再启动读循环与心跳。
	if err := client.Start(); err != nil {
		return fmt.Errorf("start client: %w", err)
	}

	// 发送 AUTH 消息。
	authPayload, err := json.Marshal(ws.ClientAuthMessage{
		ClientType: ws.PC_WEB,
		ID:         client.GetID(),
		Timestamp:  time.Now().Unix(),
		Token:      token,
	})
	if err != nil {
		return fmt.Errorf("marshal auth message: %w", err)
	}
	if err := client.SendAuthData(&authPayload); err != nil {
		return fmt.Errorf("send auth: %w", err)
	}

	// 发送一条客户端自定义类型的二进制消息。
	const messageType = uint32(100)
	if err := client.SendData(ws.ClientMessageType(messageType), map[string]string{"hello": "wsx"}); err != nil {
		return fmt.Errorf("send binary message: %w", err)
	}

	// 发送一条名为 echo 的文本事件。
	textPayload, err := json.Marshal(ws.EventMessage{EventName: "echo", Data: []byte("hello-text")})
	if err != nil {
		return fmt.Errorf("marshal event message: %w", err)
	}
	if err := client.SendText(&textPayload); err != nil {
		return fmt.Errorf("send text event: %w", err)
	}

	// 在超时内等待两条回显都到达。
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	var (
		gotBinary *binaryEcho
		gotEvent  *string
	)
	for gotBinary == nil || gotEvent == nil {
		select {
		case b := <-binaryCh:
			gotBinary = &b
		case e := <-eventCh:
			gotEvent = &e
		case <-timer.C:
			return fmt.Errorf("timed out after %s waiting for echo responses (binary=%v event=%v)", timeout, gotBinary != nil, gotEvent != nil)
		}
	}

	fmt.Printf("binary echo: type=%d payload=%s\n", gotBinary.msgType, gotBinary.payload)
	fmt.Printf("event echo:  event=echo payload=%s\n", *gotEvent)

	if err := client.Close(); err != nil {
		return fmt.Errorf("close client: %w", err)
	}
	return nil
}
