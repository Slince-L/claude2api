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

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/gin-gonic/gin"
)

// 用官方 SDK 累积真实 SSE，再与保存历史对照，覆盖块顺序、工具参数及正文空白。
func TestMessagesDeliveredContentMatchesWire(t *testing.T) {
	old := runner
	t.Cleanup(func() { runner = old })
	for _, tc := range []struct {
		name, raw string
		tools     bool
		texts     []string
	}{
		{"普通正文", "\n answer \t", false, []string{"\n answer \t"}},
		{"工具正文", "<think>internal</think><final_answer>\n answer \t</final_answer>", true, []string{"\n answer \t"}},
		{"文字及多工具", " \n准备读取。\n<think>internal</think>\n<tool_calls>[{\"name\":\"Read\",\"arguments\":{\"path\":\"a.java\"}},{\"name\":\"Search\",\"arguments\":{\"query\":\"hello\"}}]</tool_calls>", true, []string{" \n准备读取。\n", "\n"}},
	} {
		for _, streaming := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%v", tc.name, streaming), func(t *testing.T) {
				var saved json.RawMessage
				runner = testRunner(func(_ string, _ service.Prompt, emit func(string)) (service.CompletionResult, error) {
					// 分片跨过标签边界，确保持久结果不依赖回调分片方式。
					cut := len(tc.raw) / 2
					emit(tc.raw[:cut])
					emit(tc.raw[cut:])
					return service.CompletionResult{StatusCode: 200, Usage: &repository.UsageRecord{Success: true}, Finish: func(assistant json.RawMessage, _ string, err error) error {
						if err != nil {
							t.Errorf("可交付结果不应保存为失败：%v", err)
						}
						saved = append(json.RawMessage(nil), assistant...)
						return nil
					}}, nil
				})
				toolJSON := ""
				if tc.tools {
					toolJSON = `,"tools":[{"name":"Read","input_schema":{"type":"object"}},{"name":"Search","input_schema":{"type":"object"}}]`
				}
				body := fmt.Sprintf(`{"model":"test","stream":%v,"messages":[{"role":"user","content":"检查当前代码"}]%s}`, streaming, toolJSON)
				w := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(w)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
				AnthropicMessages(c)
				if w.Code != http.StatusOK {
					t.Fatalf("请求未完成：%d %s", w.Code, w.Body.String())
				}
				var stored struct {
					Role    string           `json:"role"`
					Content []map[string]any `json:"content"`
				}
				if json.Unmarshal(saved, &stored) != nil || stored.Role != "assistant" {
					t.Fatalf("未保存实际助手历史：%s", saved)
				}
				wireContent := messagesContentFromWire(t, w.Body.String(), streaming)
				if !reflect.DeepEqual(stored.Content, wireContent) {
					t.Fatalf("已交付内容与保存历史不一致：saved=%s wire=%v", saved, wireContent)
				}
				var texts, tools []string
				for _, block := range wireContent {
					if block["type"] == "text" {
						texts = append(texts, block["text"].(string))
					} else if block["type"] == "tool_use" {
						tools = append(tools, block["name"].(string))
					}
				}
				if !reflect.DeepEqual(texts, tc.texts) || tc.name == "文字及多工具" && !reflect.DeepEqual(tools, []string{"Read", "Search"}) {
					t.Fatalf("正文空白或工具顺序改变：text=%q tools=%v", texts, tools)
				}
			})
		}
	}
}

func messagesContentFromWire(t *testing.T, wire string, streaming bool) []map[string]any {
	t.Helper()
	if streaming {
		var message anthropic.Message
		for _, line := range strings.Split(wire, "\n") {
			if data, ok := strings.CutPrefix(line, "data: "); ok {
				var event anthropic.MessageStreamEventUnion
				if err := json.Unmarshal([]byte(data), &event); err != nil {
					t.Fatal(err)
				}
				if err := message.Accumulate(event); err != nil {
					t.Fatalf("SDK 无法累积实际 SSE：%v", err)
				}
			}
		}
		wire = message.RawJSON()
	}
	var message struct {
		Content []map[string]any `json:"content"`
	}
	if err := json.Unmarshal([]byte(wire), &message); err != nil {
		t.Fatal(err)
	}
	return message.Content
}

// 上游仍记得旧工具时，移除后的调用不能出现在客户端可执行的 tool_use 中。
func TestMessagesRejectsRemovedTool(t *testing.T) {
	old := runner
	t.Cleanup(func() { runner = old })
	for _, streaming := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%v", streaming), func(t *testing.T) {
			finished := false
			runner = testRunner(func(_ string, _ service.Prompt, emit func(string)) (service.CompletionResult, error) {
				emit(`<tool_calls>[{"name":"RemovedTool","arguments":{}}]</tool_calls>`)
				return service.CompletionResult{StatusCode: 200, Finish: func(_ json.RawMessage, _ string, err error) error {
					finished = true
					if err == nil || !strings.Contains(err.Error(), "未声明") {
						t.Errorf("未声明工具不能提交为成功轮次：%v", err)
					}
					return nil
				}}, nil
			})
			body := fmt.Sprintf(`{"model":"test","stream":%v,"messages":[{"role":"user","content":"继续"}],"tools":[{"name":"CurrentTool","input_schema":{"type":"object"}}]}`, streaming)
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
			AnthropicMessages(c)
			if !finished || strings.Contains(w.Body.String(), `"type":"tool_use"`) || !strings.Contains(w.Body.String(), "未声明") {
				t.Fatalf("旧工具泄漏为可执行调用或没有说明原因：%s", w.Body.String())
			}
		})
	}
}
