package service

import (
	"encoding/json"
	"testing"
)

func TestSessionHistoryPrefixIgnoresCacheHints(t *testing.T) {
	history := []json.RawMessage{
		json.RawMessage(`{"role":"user","content":[{"type":"text","text":"请记住我的口令","cache_control":{"type":"ephemeral"}}]}`),
		json.RawMessage(`{"role":"assistant","content":"已记住"}`),
	}
	incoming := []json.RawMessage{
		json.RawMessage(`{"role":"user","content":"请记住我的口令"}`),
		json.RawMessage(`{"role":"assistant","content":[{"type":"text","text":"已记住","cache_control":{"type":"ephemeral"}}]}`),
		json.RawMessage(`{"role":"user","content":"口令是什么？"}`),
	}
	if !historyPrefix(history, incoming) {
		t.Fatal("字符串/文本块表示和缓存提示的变化不应导致历史重建")
	}
}

func TestSessionHistoryToolSemanticsPreserveBusinessFields(t *testing.T) {
	history := []json.RawMessage{json.RawMessage(`{"role":"assistant","content":[{"type":"tool_use","id":"old-tool-id","name":"lookup","input":{"id":42,"cache_control":"用户业务值"}}]}`)}
	incoming := []json.RawMessage{
		json.RawMessage(`{"content":[{"input":{"cache_control":"用户业务值","id":42},"name":"lookup","id":"new-wire-id","type":"tool_use"}],"role":"assistant"}`),
		json.RawMessage(`{"role":"user","content":[{"type":"tool_result","tool_use_id":"new-wire-id","content":"找到了"}]}`),
	}
	if !historyPrefix(history, incoming) {
		t.Fatal("工具内容一致时，桥接协议 ID 和 JSON 键序不应影响前缀")
	}
	for _, changed := range []string{
		`{"role":"assistant","content":[{"type":"tool_use","name":"lookup","input":{"id":43,"cache_control":"用户业务值"}}]}`,
		`{"role":"assistant","content":[{"type":"tool_use","name":"lookup","input":{"id":42,"cache_control":"不同业务值"}}]}`,
	} {
		if historyPrefix(history, []json.RawMessage{json.RawMessage(changed)}) {
			t.Fatal("工具参数里的业务 id 或 cache_control 发生变化时必须重建历史")
		}
	}
}

func TestSessionHistoryPrefixRejectsEditedOrShortenedHistory(t *testing.T) {
	history := []json.RawMessage{
		json.RawMessage(`{"role":"user","content":"first"}`),
		json.RawMessage(`{"role":"assistant","content":"answer"}`),
	}
	if historyPrefix(history, history[:1]) {
		t.Fatal("压缩后短历史不能被误认为原历史的追加")
	}
	if historyPrefix(history, []json.RawMessage{history[1], history[0]}) {
		t.Fatal("历史顺序改变不能继续原父节点")
	}
}
