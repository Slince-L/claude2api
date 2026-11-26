package service

import (
	"os"
	"strings"
	"testing"
)

// parent 只能使用网页 UUID，缺终止标记不能误提交为成功轮次。
func TestSessionCompletionRequiresTerminal(t *testing.T) {
	sample, err := os.ReadFile("testdata/completion.sse")
	if err != nil {
		t.Fatal(err)
	}
	state := CompletionState{}
	if err := parseCompletionSSEState(strings.NewReader(string(sample)), nil, &state); err != nil || !state.Completed || state.AssistantUUID == "" {
		t.Fatalf("完整样本没有可提交状态：%+v %v", state, err)
	}
	cut := strings.Index(string(sample), "event: message_stop")
	if cut < 0 {
		t.Fatal("样本缺少终止事件")
	}
	state = CompletionState{}
	if err := parseCompletionSSEState(strings.NewReader(string(sample[:cut])), nil, &state); err == nil || state.Completed {
		t.Fatal("中途断流被误认为完成")
	}
}
