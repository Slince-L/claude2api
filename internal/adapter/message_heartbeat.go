package adapter

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"claude2api/internal/service"
)

const messageHeartbeatInterval = 15 * time.Second

// event 串行写出完整帧及Flush。心跳只触碰传输状态，不访问内容块、工具索引或计量。
func (stream *messageStream) event(name string, payload any) {
	stream.writeMu.Lock()
	if stream.firstWriteErr != nil {
		stream.writeMu.Unlock()
		return
	}
	err := stream.sseWriter.write("event: "+name+"\ndata: ", payload)
	var cancel context.CancelFunc
	if err != nil {
		stream.firstWriteErr = err
		cancel = stream.cancelWrite
	} else if name == "ping" {
		stream.pingCount++
		stream.lastPingAt = time.Now()
	} else {
		stream.lastEventAt = time.Now()
	}
	stream.writeMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (stream *messageStream) writeError() error {
	stream.writeMu.Lock()
	defer stream.writeMu.Unlock()
	return stream.firstWriteErr
}

// startHeartbeat 启动本请求的静默ping，返回幂等停止函数；停止等待不持有写锁。
func (stream *messageStream) startHeartbeat(ctx context.Context, cancel context.CancelFunc, interval time.Duration) func() {
	stream.writeMu.Lock()
	stream.cancelWrite = cancel
	failed := stream.firstWriteErr != nil
	stream.writeMu.Unlock()
	if failed {
		cancel()
	}
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		defer close(done)
		for {
			select {
			case <-ctx.Done():
				return
			case <-stop:
				return
			case <-ticker.C:
				// ticker和结束同时就绪时，再检查一次，避免结束后仍开始发送ping。
				select {
				case <-ctx.Done():
					return
				case <-stop:
					return
				default:
				}
				stream.pingWhenSilent(interval)
				if stream.writeError() != nil {
					return
				}
			}
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() { close(stop) })
		<-done
	}
}

// pingWhenSilent 与正文共用写锁检查静默时间，正文刚写出时不额外发送保活。
func (stream *messageStream) pingWhenSilent(interval time.Duration) {
	stream.writeMu.Lock()
	if stream.firstWriteErr != nil || time.Since(stream.lastEventAt) < interval {
		stream.writeMu.Unlock()
		return
	}
	err := stream.sseWriter.write("event: ping\ndata: ", map[string]string{"type": "ping"})
	var cancel context.CancelFunc
	if err != nil {
		stream.firstWriteErr = err
		cancel = stream.cancelWrite
	} else {
		stream.pingCount++
		stream.lastPingAt = time.Now()
	}
	stream.writeMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// logFailure 只记录传输诊断。无法区分用户手动停止和网络中断时，保留来源未知。
func (stream *messageStream) logFailure(parent context.Context, prompt service.Prompt, requestID string, generationErr error) {
	stream.writeMu.Lock()
	writeErr, count := stream.firstWriteErr, stream.pingCount
	lastEvent, lastPing := stream.lastEventAt, stream.lastPingAt
	stream.writeMu.Unlock()
	if generationErr == nil && writeErr == nil {
		return
	}
	source := "generation_error"
	switch {
	case writeErr != nil:
		source = "response_write_failed"
	case errors.Is(parent.Err(), context.Canceled):
		source = "downstream_canceled"
	case errors.Is(generationErr, context.DeadlineExceeded):
		source = "request_deadline"
	case errors.Is(generationErr, context.Canceled):
		source = "context_canceled_unknown"
	}
	sessionID := ""
	if prompt.Session != nil {
		sessionID = prompt.Session.ClientID
	}
	slog.Warn("[Messages] 流未完整结束", "source", source, "request_id", requestID,
		"session_id", sessionID, "duration_ms", time.Since(stream.startedAt).Milliseconds(),
		"ping_count", count, "last_event_at", lastEvent, "last_ping_at", lastPing,
		"request_context_error", parent.Err(), "write_error", writeErr, "generation_error", generationErr)
}
