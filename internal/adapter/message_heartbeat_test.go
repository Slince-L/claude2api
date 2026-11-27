package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"claude2api/internal/config"
	"claude2api/internal/repository"
	"claude2api/internal/service"

	"github.com/gin-gonic/gin"
)

// 记录器只观察实际 HTTP 字节；读快照使用自己的锁，避免把测试观察与生产写锁混在一起。
type heartbeatRecorder struct {
	header     http.Header
	mu         sync.Mutex
	body       bytes.Buffer
	pings      chan time.Time
	fragment   bool
	failPing   bool
	writeFault error
	active     atomic.Int32
	overlapped atomic.Bool
	writes     atomic.Int64
}

func newHeartbeatRecorder() *heartbeatRecorder {
	return &heartbeatRecorder{header: http.Header{}, pings: make(chan time.Time, 16)}
}

func (recorder *heartbeatRecorder) Header() http.Header { return recorder.header }
func (recorder *heartbeatRecorder) WriteHeader(int)     {}

func (recorder *heartbeatRecorder) Write(data []byte) (int, error) {
	if recorder.active.Add(1) != 1 {
		recorder.overlapped.Store(true)
	}
	defer recorder.active.Add(-1)
	recorder.writes.Add(1)
	if recorder.failPing && bytes.Contains(data, []byte("event: ping\n")) {
		return 0, recorder.writeFault
	}
	if recorder.fragment {
		for offset := 0; offset < len(data); offset += 3 {
			end := min(offset+3, len(data))
			recorder.mu.Lock()
			_, _ = recorder.body.Write(data[offset:end])
			recorder.mu.Unlock()
			runtime.Gosched()
		}
	} else {
		recorder.mu.Lock()
		_, _ = recorder.body.Write(data)
		recorder.mu.Unlock()
	}
	if bytes.Contains(data, []byte("event: ping\n")) {
		select {
		case recorder.pings <- time.Now():
		default:
		}
	}
	return len(data), nil
}

func (recorder *heartbeatRecorder) Flush() {
	if recorder.active.Add(1) != 1 {
		recorder.overlapped.Store(true)
	}
	runtime.Gosched()
	recorder.active.Add(-1)
}

func (recorder *heartbeatRecorder) wire() string {
	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	return recorder.body.String()
}

func heartbeatContext(recorder *heartbeatRecorder, ctx context.Context) *gin.Context {
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil).WithContext(ctx)
	return c
}

func waitHeartbeat(t *testing.T, recorder *heartbeatRecorder) time.Time {
	t.Helper()
	select {
	case at := <-recorder.pings:
		return at
	case <-time.After(2 * time.Second):
		t.Fatal("响应等待期间没有收到标准 ping")
		return time.Time{}
	}
}

func heartbeatTestDB(t *testing.T) {
	t.Helper()
	t.Chdir(t.TempDir())
	if err := os.WriteFile("config.yaml", []byte("admin_password: heartbeat-test-password\n"), 0600); err != nil {
		t.Fatal(err)
	}
	config.Load()
	if err := repository.InitDB(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repository.CloseDB() })
}

// 普通等待与工具 JSON 缓冲均持续保活，心跳不进入内容、计量或首个真实输出时间；非流式没有心跳。
func TestMessageHeartbeatKeepsOutputIsolated(t *testing.T) {
	heartbeatTestDB(t)
	old := runner
	t.Cleanup(func() { runner = old })
	for _, tools := range []bool{false, true} {
		t.Run(fmt.Sprintf("tools=%v", tools), func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			recorder := newHeartbeatRecorder()
			stream := newMessageStream(heartbeatContext(recorder, ctx), "test", false)
			stop := stream.startHeartbeat(ctx, cancel, 10*time.Millisecond)
			defer stop()
			prompt := service.Prompt{Context: ctx, HideThinking: true, RawRequest: json.RawMessage(`{"messages":[{"role":"user","content":"answer"}]}`)}
			if tools {
				prompt.RawRequest = json.RawMessage(`{"messages":[{"role":"user","content":"read"}],"tools":[{"name":"Read","input_schema":{"type":"object"}}]}`)
			}
			var saved json.RawMessage
			var firstRealDelay time.Duration
			runner = testRunner(func(_ string, _ service.Prompt, emit func(string)) (service.CompletionResult, error) {
				started := time.Now()
				waitHeartbeat(t, recorder)
				waitHeartbeat(t, recorder)
				firstRealDelay = time.Since(started)
				if tools {
					emit(`<tool_calls>[{"name":"Read","arguments":{"path":"` + strings.Repeat("a", 4096))
					waitHeartbeat(t, recorder)
					if strings.Contains(recorder.wire(), `"type":"tool_use"`) {
						t.Error("JSON 尚未闭合时不应提前发出工具调用")
					}
					emit(`"}}]</tool_calls>`)
				} else {
					emit("\n answer \t")
				}
				return service.CompletionResult{StatusCode: 200, Usage: &repository.UsageRecord{Success: true, TextUsage: repository.TextUsage{InputTokens: 321, OutputTokens: 5, ThinkingTokens: 7}}, Finish: func(assistant json.RawMessage, _ string, err error) error {
					if err != nil {
						t.Errorf("正常输出不能因心跳变为失败：%v", err)
					}
					saved = append(json.RawMessage(nil), assistant...)
					return nil
				}}, nil
			})
			before := repository.CountAPILogs()
			var usage repository.TextUsage
			var err error
			delivered := func() json.RawMessage {
				stop()
				return stream.assistant()
			}
			if tools {
				_, usage, err = runTaggedStream("messages", "test", prompt, func(event TaggedStreamEvent) { stream.tagged(prompt, event) }, delivered)
			} else {
				stream.open(gin.H{"type": "text", "text": ""})
				_, usage, err = runAndCollect("messages", "test", true, prompt, func(text string) { stream.delta(gin.H{"type": "text_delta", "text": text}) }, delivered)
			}
			stop()
			if err != nil || usage.InputTokens != 321 || usage.OutputTokens != 5 || usage.ThinkingTokens != 7 {
				t.Fatalf("心跳改变了生成结果或计量：usage=%+v err=%v", usage, err)
			}
			stream.close()
			reason := "end_turn"
			if tools {
				reason = "tool_use"
			}
			stream.stop(reason, usage)
			wire := recorder.wire()
			var stored struct {
				Content []map[string]any `json:"content"`
			}
			if json.Unmarshal(saved, &stored) != nil || !reflect.DeepEqual(stored.Content, messagesContentFromWire(t, wire, true)) || strings.Contains(string(saved), `"type":"ping"`) {
				t.Fatalf("心跳污染了实际交付历史：%s", saved)
			}
			log, ok := repository.GetAPILog(int64(before + 1))
			if !ok || log.FirstTokenMs < firstRealDelay.Milliseconds()-1 || strings.Contains(log.Response, `"type":"ping"`) {
				t.Fatalf("心跳被计为首个真实输出或写入正文日志：delay=%v log=%+v", firstRealDelay, log)
			}
		})
	}
	runner = testRunner(func(_ string, _ service.Prompt, emit func(string)) (service.CompletionResult, error) {
		emit("answer")
		return service.CompletionResult{StatusCode: 200}, nil
	})
	recorder := newHeartbeatRecorder()
	c := heartbeatContext(recorder, context.Background())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"test","messages":[{"role":"user","content":"hello"}]}`))
	AnthropicMessages(c)
	if strings.Contains(recorder.wire(), "event: ping") || !json.Valid([]byte(recorder.wire())) {
		t.Fatalf("非流式响应不应被心跳改为 SSE：%s", recorder.wire())
	}
}

// 正常、协议错误和父请求取消均收回心跳；停止幂等，终止事件之后不能再写入。
func TestMessageHeartbeatStopsWithResponse(t *testing.T) {
	for _, outcome := range []string{"completed", "error", "canceled"} {
		t.Run(outcome, func(t *testing.T) {
			parent, cancelParent := context.WithCancel(context.Background())
			defer cancelParent()
			ctx, cancel := context.WithCancel(parent)
			defer cancel()
			recorder := newHeartbeatRecorder()
			c := heartbeatContext(recorder, ctx)
			stream := newMessageStream(c, "test", false)
			stop := stream.startHeartbeat(ctx, cancel, 5*time.Millisecond)
			defer stop()
			waitHeartbeat(t, recorder)
			if outcome == "canceled" {
				cancelParent()
			}
			stop()
			stop()
			switch outcome {
			case "completed":
				stream.open(gin.H{"type": "text", "text": ""})
				stream.delta(gin.H{"type": "text_delta", "text": "answer"})
				stream.close()
				stream.stop("end_turn", repository.TextUsage{})
			case "error":
				messagesErrorResponse(c, stream, &service.CompletionError{StatusCode: 409, Err: errors.New("本轮需要核对")})
			}
			writes, wire := recorder.writes.Load(), recorder.wire()
			<-time.After(15 * time.Millisecond)
			if recorder.writes.Load() != writes || recorder.wire() != wire {
				t.Fatal("心跳停止或响应结束后仍写入了 HTTP 响应")
			}
			if outcome == "completed" && !strings.HasSuffix(wire, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n") {
				t.Fatalf("正常终止后出现额外事件：%s", wire)
			}
			if outcome == "error" && (!strings.Contains(wire, "event: error\n") || strings.Contains(wire, "event: message_stop\n")) {
				t.Fatalf("协议错误被当作成功结束：%s", wire)
			}
			if outcome != "canceled" && ctx.Err() != nil {
				t.Fatal("正常停止心跳不能取消既有业务请求")
			}
		})
	}
}

// 底层故意把一帧拆成多个写片段，验证 ping、正文和 Flush 确实经同一局部锁串行。
func TestMessageHeartbeatSerializesFramesAndFlush(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	recorder := newHeartbeatRecorder()
	recorder.fragment = true
	stream := newMessageStream(heartbeatContext(recorder, ctx), "test", false)
	stop := stream.startHeartbeat(ctx, cancel, time.Millisecond)
	defer stop()
	waitHeartbeat(t, recorder)
	for index := 0; index < 8; index++ {
		stream.event("content_block_delta", gin.H{"type": "content_block_delta", "index": index, "delta": gin.H{"type": "text_delta", "text": strings.Repeat("content", 256)}})
	}
	stop()
	if recorder.overlapped.Load() {
		t.Fatal("心跳与正常事件发生并发 Write/Flush")
	}
	contentFrames := 0
	for _, frame := range strings.Split(strings.TrimSuffix(recorder.wire(), "\n\n"), "\n\n") {
		lines := strings.Split(frame, "\n")
		if len(lines) != 2 || !strings.HasPrefix(lines[0], "event: ") || !strings.HasPrefix(lines[1], "data: ") || !json.Valid([]byte(strings.TrimPrefix(lines[1], "data: "))) {
			t.Fatalf("SSE 帧被并发写入交错：%.200s", frame)
		}
		if lines[0] == "event: content_block_delta" {
			contentFrames++
		}
	}
	if contentFrames != 8 {
		t.Fatalf("正常业务事件丢失：%d", contentFrames)
	}
}

// ping 写入失败取消派生请求；即使生成器返回 nil，也不能把连接失败提交为成功交付。
func TestMessageHeartbeatWriteFailureCancelsRequest(t *testing.T) {
	heartbeatTestDB(t)
	old := runner
	t.Cleanup(func() { runner = old })
	parent, cancelParent := context.WithCancel(context.Background())
	defer cancelParent()
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	recorder := newHeartbeatRecorder()
	recorder.failPing, recorder.writeFault = true, errors.New("fixture write disconnected")
	stream := newMessageStream(heartbeatContext(recorder, ctx), "test", false)
	stop := stream.startHeartbeat(ctx, cancel, time.Millisecond)
	defer stop()
	stream.open(gin.H{"type": "text", "text": ""})
	finished := false
	runner = testRunner(func(_ string, prompt service.Prompt, emit func(string)) (service.CompletionResult, error) {
		emit("answer")
		select {
		case <-prompt.Context.Done():
		case <-time.After(2 * time.Second):
			t.Fatal("心跳写入失败没有取消生成请求")
		}
		return service.CompletionResult{StatusCode: 200, Usage: &repository.UsageRecord{Success: true}, Finish: func(_ json.RawMessage, _ string, err error) error {
			finished = true
			if !errors.Is(err, context.Canceled) {
				t.Errorf("连接失败不能提交成功：%v", err)
			}
			return nil
		}}, nil
	})
	prompt := service.Prompt{Context: ctx, HideThinking: true, RawRequest: json.RawMessage(`{"messages":[{"role":"user","content":"answer"}]}`)}
	_, _, err := runAndCollect("messages", "test", true, prompt, func(text string) { stream.delta(gin.H{"type": "text_delta", "text": text}) }, func() json.RawMessage {
		stop()
		return stream.assistant()
	})
	stop()
	if !finished || !errors.Is(err, context.Canceled) || !errors.Is(stream.writeError(), recorder.writeFault) || parent.Err() != nil {
		t.Fatalf("连接错误没有正确传到本请求或误取消父请求：finished=%v runErr=%v writeErr=%v parentErr=%v", finished, err, stream.writeError(), parent.Err())
	}
	writes := recorder.writes.Load()
	<-time.After(5 * time.Millisecond)
	if recorder.writes.Load() != writes {
		t.Fatal("写入失败后心跳仍在重试写入")
	}
}
