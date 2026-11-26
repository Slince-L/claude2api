package adapter

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"claude2api/internal/service"

	"github.com/gin-gonic/gin"
)

// 拒绝在普通／工具、流式／非流式四条路径都必须作为错误终止，不能变成可续聊的助手正文。
func TestMessagesRefusalContract(t *testing.T) {
	old := runner
	t.Cleanup(func() { runner = old })
	runner = testRunner(func(string, service.Prompt, func(string)) (service.CompletionResult, error) {
		return service.CompletionResult{StatusCode: 400}, &service.CompletionError{StatusCode: 400, Err: &service.UpstreamRefusalError{}}
	})
	for _, tools := range []bool{false, true} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("tools=%v/stream=%v", tools, stream), func(t *testing.T) {
				toolJSON := ""
				if tools {
					toolJSON = `,"tools":[{"name":"Read","input_schema":{"type":"object"}}]`
				}
				body := fmt.Sprintf(`{"model":"test","stream":%v,"messages":[{"role":"user","content":"读取版本"}]%s}`, stream, toolJSON)
				w := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(w)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
				AnthropicMessages(c)
				wire := w.Body.String()
				if !strings.Contains(wire, `"type":"invalid_request_error"`) || !strings.Contains(wire, "refusal") {
					t.Fatalf("拒绝原因或协议类型丢失: %s", wire)
				}
				if strings.Contains(wire, "[错误]") || strings.Contains(wire, `"type":"message_stop"`) || strings.Contains(wire, `"stop_reason":"error"`) {
					t.Fatalf("拒绝被当成正常助手消息结束: %s", wire)
				}
				if stream && !strings.Contains(wire, "event: error\n") || !stream && w.Code != http.StatusBadRequest {
					t.Fatalf("拒绝未按流式错误或HTTP400返回: %d %s", w.Code, wire)
				}
			})
		}
	}
}
