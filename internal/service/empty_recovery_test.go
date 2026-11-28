package service

import (
	"claude2api/internal/utils"
	"encoding/json"
	"fmt"
	fhttp "github.com/bogdanfinn/fhttp"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// 真实HTTP/SSE夹具验证纠正只发生一次、续接原UUID，且两次生成用量只汇总一次。
func TestEmptyOutputRecoveryIsBounded(t *testing.T) {
	for _, recovers := range []bool{true, false} {
		t.Run(fmt.Sprintf("recovers=%v", recovers), func(t *testing.T) {
			calls, resets := 0, 0
			first := "<think>unfinished internal text"
			answer := "ANSWER"
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				if calls == 2 && body["parent_message_uuid"] != "assistant-1" {
					t.Errorf("纠正没有续接上一轮网页消息: %v", body["parent_message_uuid"])
				}
				text := first
				if calls == 2 && recovers {
					text = answer
				}
				encoded, _ := json.Marshal(text)
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprintf(w, "data: {\"type\":\"message_start\",\"message\":{\"uuid\":\"assistant-%d\"}}\n\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":%s}}\n\ndata: {\"type\":\"content_block_stop\"}\n\ndata: {\"type\":\"message_stop\"}\n\n", calls, encoded)
			}))
			defer server.Close()
			client, err := NewClaudeAI("fixture-session", "", "fixture")
			if err != nil {
				t.Fatal(err)
			}
			target, _ := url.Parse(server.URL)
			client.client.AddPreRequestHook(func(req *fhttp.Request) error {
				req.URL.Scheme = target.Scheme
				req.URL.Host = target.Host
				req.Host = target.Host
				return nil
			})
			var output strings.Builder
			logical := json.RawMessage(`{"messages":[{"role":"user","content":"answer"}]}`)
			status, usage, err := client.SendMessage("", "conversation-1", "model", Prompt{Text: "answer", RawRequest: logical, HideThinking: true, OutputValid: func(raw string) bool { return raw == answer }, ResetOutput: func() { resets++; output.Reset() }}, nil, nil, func(text string) { output.WriteString(text) })
			if err != nil || status != 200 || calls != 2 || resets != 1 {
				t.Fatalf("纠正没有受限完成: status=%d calls=%d resets=%d err=%v", status, calls, resets, err)
			}
			expected := utils.EstimateTokens(first)
			if recovers {
				expected += utils.EstimateTokens(answer)
			} else {
				expected += utils.EstimateTokens(first)
			}
			if usage.InputTokens != utils.EstimateRequestTokens(logical) || usage.OutputTokens != expected {
				t.Fatalf("恢复用量重复或遗漏: %+v expected=%d", usage, expected)
			}
			if recovers && output.String() != answer {
				t.Fatalf("纠正后的回调仍包含首轮思考: %q", output.String())
			}
		})
	}
}
