package logger

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var (
	remoteCloseTimeout = 2 * time.Second
	remoteCancelWait   = 500 * time.Millisecond
)

type remoteWriter struct {
	endpoint  string
	headers   map[string]string
	client    *http.Client
	lines     chan []byte
	done      chan struct{}
	ctx       context.Context
	cancel    context.CancelFunc
	once      sync.Once
	mu        sync.RWMutex
	closed    bool
	statsMu   sync.Mutex
	finalized bool
	pending   atomic.Int64
	unsent    atomic.Int64
}

func newRemoteWriter(opts RemoteOptions) *remoteWriter {
	endpoint := opts.Endpoint
	if !strings.Contains(endpoint, "://") {
		if opts.Insecure {
			endpoint = "http://" + endpoint
		} else {
			endpoint = "https://" + endpoint
		}
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	ctx, cancel := context.WithCancel(context.Background())
	w := &remoteWriter{
		endpoint: endpoint,
		headers:  opts.Headers,
		client:   &http.Client{Timeout: timeout},
		lines:    make(chan []byte, 1024),
		done:     make(chan struct{}),
		ctx:      ctx,
		cancel:   cancel,
	}
	go w.run()
	return w
}

// Write 将日志行非阻塞地放入投递队列，队列满时丢弃。
func (w *remoteWriter) Write(p []byte) (int, error) {
	line := bytes.TrimSpace(p)
	if len(line) == 0 {
		return len(p), nil
	}
	copied := append([]byte(nil), line...)
	w.mu.RLock()
	defer w.mu.RUnlock()
	if w.closed {
		return len(p), nil
	}
	w.pending.Add(1)
	select {
	case w.lines <- copied:
	default:
		// 队列满时丢弃，避免阻塞业务日志调用。
		w.pending.Add(-1)
	}
	return len(p), nil
}

func (w *remoteWriter) run() {
	defer close(w.done)
	for {
		select {
		case <-w.ctx.Done():
			w.countUnsent()
			return
		case line, ok := <-w.lines:
			if !ok {
				w.countUnsent()
				return
			}
			if err := w.send(line); err != nil {
				if w.ctx.Err() != nil {
					// 关闭超时取消后，在途及排队日志都未发送。
					w.countUnsent()
					return
				}
				w.finishLine(false)
				continue
			}
			w.finishLine(true)
		}
	}
}

func (w *remoteWriter) finishLine(sent bool) {
	w.statsMu.Lock()
	defer w.statsMu.Unlock()
	if w.finalized {
		return
	}
	w.pending.Add(-1)
	if !sent {
		w.unsent.Add(1)
	}
}

func (w *remoteWriter) countUnsent() {
	w.statsMu.Lock()
	defer w.statsMu.Unlock()
	if w.finalized {
		return
	}
	if n := w.pending.Swap(0); n > 0 {
		w.unsent.Add(n)
	}
}

func (w *remoteWriter) finalizeUnsent() {
	w.statsMu.Lock()
	defer w.statsMu.Unlock()
	w.finalized = true
	if n := w.pending.Swap(0); n > 0 {
		w.unsent.Add(n)
	}
}

func (w *remoteWriter) send(line []byte) error {
	data := append(append([]byte(nil), line...), '\n')
	req, err := http.NewRequestWithContext(w.ctx, http.MethodPost, w.endpoint, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-ndjson")
	for k, v := range w.headers {
		req.Header.Set(k, v)
	}
	resp, err := w.client.Do(req)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	closeErr := resp.Body.Close()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return fmt.Errorf("logger: remote endpoint returned status %d", resp.StatusCode)
	}
	return closeErr
}

// Close 关闭投递队列并在有界时间内排空；超时后取消在途请求并记录未发送数量。
func (w *remoteWriter) Close() error {
	w.once.Do(func() {
		w.mu.Lock()
		w.closed = true
		close(w.lines)
		w.mu.Unlock()

		drained := false
		timer := time.NewTimer(remoteCloseTimeout)
		defer timer.Stop()
		select {
		case <-w.done:
			drained = true
		case <-timer.C:
			w.cancel()
			cancelTimer := time.NewTimer(remoteCancelWait)
			defer cancelTimer.Stop()
			select {
			case <-w.done:
			case <-cancelTimer.C:
			}
		}
		w.cancel()
		w.client.CloseIdleConnections()
		w.finalizeUnsent()

		unsent := w.unsent.Load()
		if !drained || unsent > 0 {
			slog.Warn("logger: remote writer closed with unsent log lines",
				slog.Int64("unsent", unsent),
				slog.Bool("drained", drained),
			)
		}
	})
	return nil
}
