package adapter

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"claude2api/internal/repository"
	"claude2api/internal/service"

	"github.com/gin-gonic/gin"
)

// 覆盖 Messages 普通／工具、流式／非流式展示，不因隐藏思考改变采集用量。
func TestMessagesThinkingVisibility(t *testing.T) {
	old := runner
	t.Cleanup(func() { runner = old })
	for _, kind := range []string{"plain", "tool_final", "tool_call"} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%v", kind, stream), func(t *testing.T) {
				var delivered json.RawMessage
				runner = testRunner(func(_ string, prompt service.Prompt, emit func(string)) (service.CompletionResult, error) {
					if !prompt.HideThinking {
						t.Error("Messages 请求应明确隐藏思考正文")
					}
					chunks := []string{"<thi", "nk>SENSITIVE_THOUGHT", " hidden before answer</thi", "nk>", "answer"}
					if kind == "tool_final" {
						chunks = []string{"<thi", "nk>SENSITIVE_THOUGHT</think><final_", "answer>answer</final_answer>"}
					} else if kind == "tool_call" {
						chunks = []string{"<thi", "nk>SENSITIVE_THOUGHT</think><tool_ca", `lls>[{"name":"lookup","arguments":{"code":"OK"}}]</tool_calls>`}
					}
					for _, chunk := range chunks {
						emit(chunk)
					}
					return service.CompletionResult{
						StatusCode: http.StatusOK,
						Usage: &repository.UsageRecord{Success: true, TextUsage: repository.TextUsage{
							InputTokens: 321, OutputTokens: 5, ThinkingTokens: 7,
						}},
						Finish: func(assistant json.RawMessage, _ string, err error) error {
							if err != nil {
								t.Errorf("完成回调不应带错误：%v", err)
							}
							delivered = append(json.RawMessage(nil), assistant...)
							return nil
						},
					}, nil
				})
				body := map[string]any{
					"model": "claude-test", "max_tokens": 4, "stream": stream,
					"messages": []map[string]any{{"role": "user", "content": "answer"}},
				}
				if kind != "plain" {
					body["tools"] = []map[string]any{{"name": "lookup", "input_schema": map[string]any{"type": "object"}}}
				}
				raw, _ := json.Marshal(body)
				w := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(w)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(string(raw)))
				AnthropicMessages(c)
				wire := w.Body.String()
				if w.Code != http.StatusOK || strings.Contains(wire, "SENSITIVE_THOUGHT") || strings.Contains(wire, "<think>") || strings.Contains(wire, "</think>") {
					t.Fatalf("思考泄漏或请求未完成：status=%d body=%s", w.Code, wire)
				}
				if len(delivered) == 0 || strings.Contains(string(delivered), "SENSITIVE_THOUGHT") || strings.Contains(string(delivered), "<think>") {
					t.Fatalf("保存给客户端的历史包含思考：%s", delivered)
				}
				payloads := []string{wire}
				if stream {
					payloads = nil
					for _, line := range strings.Split(wire, "\n") {
						if data, ok := strings.CutPrefix(line, "data: "); ok {
							payloads = append(payloads, data)
						}
					}
					if !strings.Contains(wire, `"type":"message_stop"`) {
						t.Fatal("流式结果缺少结束事件")
					}
				}
				usage := map[string]int{}
				for _, payload := range payloads {
					var event struct {
						Usage map[string]int `json:"usage"`
					}
					if err := json.Unmarshal([]byte(payload), &event); err != nil {
						t.Fatal(err)
					}
					if event.Usage != nil {
						usage = event.Usage
					}
				}
				if usage["input_tokens"] != 321 || usage["output_tokens"] != 12 {
					t.Fatalf("隐藏展示不能漏记思考用量：%v", usage)
				}
				if kind == "tool_call" {
					if !strings.Contains(wire, `"type":"tool_use"`) || !strings.Contains(wire, "lookup") || !strings.Contains(string(delivered), `"code":"OK"`) {
						t.Fatalf("工具调用或保存结果被误删：%s / %s", wire, delivered)
					}
				} else if !strings.Contains(wire, "answer") || !strings.Contains(string(delivered), "answer") {
					t.Fatalf("最终答案被思考过滤或输出预算吞掉：%s / %s", wire, delivered)
				}
			})
		}
	}
}

// 严格解析失败时也不能把未闭合思考降级为最终答案。
func TestMessagesThinkingFallback(t *testing.T) {
	parsed := parseMessagesToolOutput("<think>SENSITIVE_THOUGHT without close")
	if strings.Contains(parsed.FinalAnswer, "SENSITIVE_THOUGHT") || parsed.Thinking != "" {
		t.Fatalf("容错降级泄漏思考：%+v", parsed)
	}
	parsed = parseMessagesToolOutput("visible before <think>SENSITIVE_THOUGHT</think> visible after")
	if parsed.FinalAnswer != "visible before  visible after" || parsed.Thinking != "" {
		t.Fatalf("容错过滤误删可见答案或泄漏思考：%+v", parsed)
	}
}
