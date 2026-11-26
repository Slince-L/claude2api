package adapter

import (
	"claude2api/internal/service"
	"encoding/json"
	"strings"
	"testing"
)

// 用户实测中的未完成思考不能被猜成工具；标签外文字和真正工具的持久结果应与流式一致。
func TestMessagesTerminalOutputAgreement(t *testing.T) {
	for _, raw := range []string{"<think>\n", "<think>only internal text", "<think>example <tool_calls>[{\"name\":\"Read\",\"arguments\":{}}]</tool_calls></think>"} {
		parsed := parseMessagesToolOutput(raw)
		if parsed.IsToolCall() || parsed.FinalAnswer != "" {
			t.Fatalf("思考内内容不能作为实际终结结果: %+v", parsed)
		}
	}
	raw := `准备读取。<think>internal only</think><tool_calls>[{"name":"Read","arguments":{"path":"a.java"}}]</tool_calls>`
	parsed := parseMessagesToolOutput(raw)
	if !parsed.IsToolCall() || parsed.ToolCalls[0].Name != "Read" {
		t.Fatalf("流解析支持的真实调用未保留: %+v", parsed)
	}
	prompt := service.Prompt{HideThinking: true, RawRequest: json.RawMessage(`{"tools":[{"name":"Read"}]}`)}
	assistant := deliveredAssistant(prompt, raw)
	if !strings.Contains(string(assistant), `"type":"tool_use"`) || strings.Contains(string(assistant), "internal only") {
		t.Fatalf("保存历史与可见工具不一致: %s", assistant)
	}
	if strings.Contains(FormatTaggedPrompt([]map[string]any{{"name": "Read"}}, true), "<think>...</think>") {
		t.Fatal("工具提示不应继续要求输出文本思考")
	}
}
