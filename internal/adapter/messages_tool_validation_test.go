package adapter

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"claude2api/internal/repository"
	"claude2api/internal/service"

	"github.com/gin-gonic/gin"
)

// 对照客户端和会话结果，确保坏批次不会提前交付工具或触发多次纠正。
func TestMessagesToolBatchValidation(t *testing.T) {
	const bash = `{"name":"Bash","arguments":{"command":"printf \"值,] </tool_calls> C:\\tmp\"","run_in_background":true}}`
	const good = "<tool_calls>[" + bash + "]</tool_calls>"
	const command = `printf "值,] </tool_calls> C:\tmp"`
	const request = `{"model":"test","stream":%v,"messages":[{"role":"user","content":"继续"}],"tools":[{"name":"Plan","input_schema":{"type":"object","properties":{"steps":{"type":"array","items":{"type":"object","required":["index"],"properties":{"index":{"type":"integer"}}}}}}},{"name":"Bash","input_schema":{"type":"object","required":["command"],"properties":{"command":{"type":"string"},"run_in_background":{"type":"boolean"}}}}]}`
	tests := []struct {
		name, initial, correction string
		wantTools                 []string
		retry, wantError          bool
	}{
		{"单括号当场修复", `准备执行。<tool_calls>[{"name":"Plan","arguments":{}},` + strings.TrimSuffix(bash, "}") + "]</tool_calls>", "", []string{"Plan", "Bash"}, false, false},
		{"正常参数不变", good, "", []string{"Bash"}, false, false},
		{"单调用兼容", "<tool_call>" + bash + "</tool_call>", "", []string{"Bash"}, false, false},
		{"参数缺失后成功", `<tool_calls>[{"name":"Plan","arguments":{}},{"name":"Bash","arguments":{}}]</tool_calls>`, good, []string{"Bash"}, true, false},
		{"参数类型不符后成功", `稍等。<tool_calls>[{"name":"Bash","arguments":{"command":false}}]</tool_calls>`, good, []string{"Bash"}, true, false},
		{"嵌套参数类型不符", `<tool_calls>[{"name":"Plan","arguments":{"steps":[{"index":"1"}]}}]</tool_calls>`, good, []string{"Bash"}, true, false},
		{"未声明工具整批拒绝", "<tool_calls>[" + bash + `,{"name":"OldTool","arguments":{}}]</tool_calls>`, "<tool_calls>[]</tool_calls>", nil, true, true},
		{"后续坏块整轮拒绝", good + "<tool_call>{", "<tool_call>{", nil, true, true},
		{"未闭合和截断不猜补", "<tool_calls>[" + bash, `<tool_calls>[{"name":"Bash","arguments":{"command":"unfinished`, nil, true, true},
		{"多处坏格式不猜补", `<tool_calls>[{"name":"Bash","arguments":{"command":"echo ok",}]</tool_calls>`, "<tool_calls>[]</tool_calls>", nil, true, true},
	}
	old := runner
	t.Cleanup(func() { runner = old })
	for _, tc := range tests {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%v", tc.name, stream), func(t *testing.T) {
				w := httptest.NewRecorder()
				retried, finished := false, false
				runner = testRunner(func(_ string, prompt service.Prompt, emit func(string)) (service.CompletionResult, error) {
					feed := func(raw string) {
						// 按字符分片，覆盖标签、引号、反斜杠及中文边界。
						for _, char := range raw {
							emit(string(char))
						}
						if strings.Contains(w.Body.String(), "content_block_start") {
							t.Fatal("整轮校验前已发送可见块")
						}
					}
					feed(tc.initial)
					if !prompt.OutputValid(tc.initial) {
						retried = true
						prompt.ResetOutput()
						feed(tc.correction)
					}
					return service.CompletionResult{StatusCode: 200, Usage: &repository.UsageRecord{Success: true}, Finish: func(assistant json.RawMessage, _ string, err error) error {
						finished = true
						if (err != nil) != tc.wantError || (tc.wantError && strings.Contains(string(assistant), "tool_use")) {
							t.Errorf("会话提交状态不符：err=%v assistant=%s", err, assistant)
						}
						return nil
					}}, nil
				})
				c, _ := gin.CreateTestContext(w)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(fmt.Sprintf(request, stream)))
				AnthropicMessages(c)
				wire := w.Body.String()
				if !finished || retried != tc.retry || strings.Contains(wire, "稍等。") {
					t.Fatalf("纠正次数、会话状态或旧输出有误：retry=%v finish=%v wire=%s", retried, finished, wire)
				}
				if tc.wantError {
					if strings.Contains(wire, "tool_use") || strings.Contains(wire, "text_delta") ||
						(stream && (!strings.Contains(wire, "event: error") || strings.Contains(wire, "event: message_stop"))) ||
						(!stream && (w.Code != http.StatusBadGateway || !strings.Contains(wire, "api_error"))) {
						t.Fatalf("坏工具调用未以协议错误结束：%d %s", w.Code, wire)
					}
					return
				}
				if w.Code != http.StatusOK || !strings.Contains(wire, `"stop_reason":"tool_use"`) {
					t.Fatalf("没有交付工具终止信号：%d %s", w.Code, wire)
				}
				var names []string
				for _, block := range messagesContentFromWire(t, wire, stream) {
					if block["type"] == "tool_use" {
						name := block["name"].(string)
						names = append(names, name)
						if name == "Bash" && !reflect.DeepEqual(block["input"], map[string]any{"command": command, "run_in_background": true}) {
							t.Fatalf("工具参数被改写：%v", block["input"])
						}
					} else if strings.Contains(fmt.Sprint(block["text"]), "<tool_call") {
						t.Fatalf("原始工具标签被作为正文交付：%v", block)
					}
				}
				if !reflect.DeepEqual(names, tc.wantTools) {
					t.Fatalf("调用列表不符：got=%v want=%v", names, tc.wantTools)
				}
			})
		}
	}
}

// 明确标记的正文不等上游结束，字面工具标签也不会被执行。
func TestMessagesExplicitAnswerStillStreams(t *testing.T) {
	old := runner
	t.Cleanup(func() { runner = old })
	w := httptest.NewRecorder()
	runner = testRunner(func(_ string, prompt service.Prompt, emit func(string)) (service.CompletionResult, error) {
		first := "<final_answer>这是正文。"
		last := "示例：<tool_calls>[]</tool_calls></final_answer>"
		emit(first)
		if !strings.Contains(w.Body.String(), "这是正文。") {
			t.Fatal("已识别的正文应该立即发送")
		}
		emit(last)
		if !prompt.OutputValid(first + last) {
			t.Fatal("正文引用标签误触发了纠正")
		}
		return service.CompletionResult{StatusCode: 200}, nil
	})
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"test","stream":true,"messages":[{"role":"user","content":"解释"}],"tools":[{"name":"Bash"}]}`))
	AnthropicMessages(c)
	content := messagesContentFromWire(t, w.Body.String(), true)
	if len(content) != 1 || content[0]["text"] != "这是正文。示例：<tool_calls>[]</tool_calls>" {
		t.Fatalf("合法正文未原样输出：%v", content)
	}
}
