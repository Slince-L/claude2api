package utils

import (
	"strings"
	"testing"
)

func TestEstimateTokensWeightedPolicy(t *testing.T) {
	cases := []struct {
		name string
		text string
		want int
	}{
		{"空文本", "", 0},
		{"单字符截断", "a", 0},
		{"西文", "abcdefgh", 3},
		{"混合文字", "中文abc", 4},
		{"拉丁扩展", "éǽḀⱠꜢꬰ", 2},
		{"其他文字", "한ع", 3},
		{"首阈值之前", strings.Repeat("a", 396), 148},
		{"首阈值", strings.Repeat("a", 400), 130},
		{"第二阈值", strings.Repeat("a", 800), 250},
		{"第三阈值", strings.Repeat("a", 1200), 360},
		{"最终阈值之前", strings.Repeat("a", 3196), 958},
		{"最终阈值", strings.Repeat("a", 3200), 800},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := EstimateTokens(tc.text); got != tc.want {
				t.Fatalf("估算量=%d，期望=%d", got, tc.want)
			}
		})
	}
}

func TestEstimateRequestTokensCompleteHistory(t *testing.T) {
	request := []byte(`{
		"system":"abcd",
		"messages":[
			{"role":"user","content":[{"type":"text","text":"汉字"},{"type":"image","source":{"type":"base64","data":"不应该计入的图片数据"}}]},
			{"role":"assistant","content":[{"type":"thinking","thinking":"思考"},{"type":"tool_use","id":"tool_1","name":"calc","input":{"x":1}}]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"tool_1","content":[{"type":"text","text":"结果"},{"content":[{"type":"text","text":"abcdefgh"}]}]}]}
		],
		"tools":[{"name":"calc","description":"sum","input_schema":{}}],
		"metadata":{"user_id":"不计入请求业务文本的身份"}
	}`)
	// system 1 + 用户 3 + 思考 3 + 参数 2 + 工具结果 6 + 工具定义 2。
	if got := EstimateRequestTokens(request); got != 17 {
		t.Fatalf("完整历史估算量=%d，期望=17", got)
	}
	if got := EstimateRequestTokens([]byte(`{"messages":[{"role":"user","content":"a"}]}`)); got != 1 {
		t.Fatalf("完整非空请求需要至少计为 1，实际=%d", got)
	}
}

func TestEstimateRequestTokensCanonicalToolJSON(t *testing.T) {
	first := []byte(`{"messages":[{"role":"assistant","content":[{"type":"tool_use","input":{"b":2,"a":1}}]}],"tools":[{"name":"calc","input_schema":{"type":"object","properties":{"b":{"type":"number"},"a":{"type":"number"}}}}]}`)
	second := []byte(`{"messages":[{"role":"assistant","content":[{"type":"tool_use","input":{ "a": 1, "b": 2 }}]}],"tools":[{"name":"calc","input_schema":{"properties":{"a":{"type":"number"},"b":{"type":"number"}},"type":"object"}}]}`)
	if a, b := EstimateRequestTokens(first), EstimateRequestTokens(second); a != b {
		t.Fatalf("JSON 键序或空白改变估算量：%d != %d", a, b)
	}
}

func TestEstimateRequestTokensCompatibleProtocols(t *testing.T) {
	requests := []string{
		`{"messages":[{"role":"assistant","content":"abcd","tool_calls":[{"function":{"name":"calc","arguments":"{\"x\":1}"}}]},{"role":"tool","content":"结果"}]}`,
		`{"input":[{"role":"assistant","content":[{"type":"output_text","text":"abcd"}]},{"type":"function_call","name":"calc","arguments":"{\"x\":1}"},{"type":"function_call_output","output":"结果"}]}`,
	}
	for _, request := range requests {
		// 正文 1 + 确定性参数 JSON 2 + 工具结果 3。
		if got := EstimateRequestTokens([]byte(request)); got != 6 {
			t.Fatalf("兼容协议估算量=%d，期望=6", got)
		}
	}
}
