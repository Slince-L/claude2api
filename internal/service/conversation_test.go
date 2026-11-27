package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

// 创建必须使用已登记 UUID；读取消息树保留父关系和终止原因，正文不能重复拼接。
func TestConversationCandidateAndTree(t *testing.T) {
	const conversationID = "d884277b-3540-4624-9c8c-e5115b30ca49"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["uuid"] != conversationID {
				t.Errorf("候选 UUID 被重新生成：%v", body["uuid"])
			}
			fmt.Fprintf(w, `{"uuid":%q}`, conversationID)
			return
		}
		if r.URL.Query().Get("tree") != "True" || r.URL.Query().Get("rendering_mode") != "messages" {
			t.Errorf("未读取完整消息树：%s", r.URL)
		}
		fmt.Fprintf(w, `{"uuid":%q,"chat_messages":[{"uuid":"human-1","parent_message_uuid":"root","sender":"human","text":"duplicate","content":[{"type":"text","text":"prompt"}]},{"uuid":"assistant-1","parent_message_uuid":"human-1","sender":"assistant","content":[{"type":"thinking","text":"hidden"},{"type":"text","text":"web-added-note"},{"type":"text","text":"answer","start_timestamp":"2026-11-27T00:00:00Z","stop_timestamp":"2026-11-27T00:00:01Z"}],"stop_reason":"end_turn"}]}`, conversationID)
	}))
	defer server.Close()
	client := refusalFixtureClient(t, server.URL)
	if id, err := client.CreateConversationWithID("test-model", false, conversationID); err != nil || id != conversationID {
		t.Fatalf("候选会话创建未正确返回：%q %v", id, err)
	}
	conversation, err := client.GetConversation(conversationID)
	if err != nil || len(conversation.Messages) != 2 {
		t.Fatalf("消息树未完整读取：%+v %v", conversation, err)
	}
	if conversation.Messages[0].TextContent() != "prompt" || conversation.Messages[1].CompletionText() != "answer" || conversation.Messages[1].ParentUUID != "human-1" || conversation.Messages[1].StopReason != "end_turn" {
		t.Fatalf("恢复所需内容或父关系丢失：%+v", conversation.Messages)
	}
	if (WebMessage{Sender: "assistant", Content: []WebContentBlock{{Type: "text", Text: "unknown"}}}).CompletionText() != "" {
		t.Fatal("没有生成时间戳的附加文字不能被猜成可恢复答案")
	}
}

// 只有网页明确返回不存在才能换 chat；权限问题不能伪装成缺失。
func TestConversationMissingClassification(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusForbidden} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
			defer server.Close()
			_, err := refusalFixtureClient(t, server.URL).GetConversation("d884277b-3540-4624-9c8c-e5115b30ca49")
			var missing *ConversationMissingError
			if err == nil || errors.As(err, &missing) != (status == http.StatusNotFound) {
				t.Fatalf("错误分类会造成无依据换绑：status=%d err=%v", status, err)
			}
		})
	}
}
