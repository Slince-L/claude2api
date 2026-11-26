package service

import (
	"strings"
	"testing"
)

// 原生 thinking_delta 不进入正文回调，仍采集网页 UUID 和明确完成状态。
func TestMessagesNativeThinkingVisibility(t *testing.T) {
	stream := `data: {"type":"message_start","message":{"uuid":"assistant-uuid","parent_uuid":"parent-uuid"}}

data: {"type":"content_block_start","content_block":{"type":"thinking"}}

data: {"type":"content_block_delta","delta":{"type":"thinking_delta","thinking":"SENSITIVE_THOUGHT"}}

data: {"type":"content_block_stop"}

data: {"type":"content_block_start","content_block":{"type":"text"}}

data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"answer"}}

data: {"type":"content_block_stop"}

data: {"type":"message_stop"}
`
	state := CompletionState{}
	var visible strings.Builder
	if err := parseCompletionSSEVisible(strings.NewReader(stream), func(part string) { visible.WriteString(part) }, &state, true); err != nil {
		t.Fatal(err)
	}
	if visible.String() != "answer" || !state.Completed || state.AssistantUUID != "assistant-uuid" || state.ParentUUID != "parent-uuid" {
		t.Fatalf("隐藏原生思考影响正文或会话状态：text=%q state=%+v", visible.String(), state)
	}
}
