package repository

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// 两条分支共享已有节点；检查点只命中当前绑定代数、配置和模型，不把拒绝视作可续接结果。
func TestSessionBranchesSharePrefixAndMatchCurrentGeneration(t *testing.T) {
	sessionTestDB(t)
	session := sampleSession("branches")
	session.History = nil
	if err := SaveSession(session); err != nil {
		t.Fatal(err)
	}
	base := []json.RawMessage{
		json.RawMessage(`{"role":"user","content":"记住共同前缀"}`),
		json.RawMessage(`{"role":"assistant","content":[{"type":"text","text":"已记住"}]}`),
	}
	baseHead, err := SaveSessionHistory(session.ID, base)
	if err != nil {
		t.Fatal(err)
	}
	branchA := []json.RawMessage{json.RawMessage(`{"role":"user","content":"分支A","business_id":9007199254740993}`), json.RawMessage(`{"role":"assistant","content":"A结果"}`)}
	branchB := []json.RawMessage{json.RawMessage(`{"role":"user","content":"分支B"}`), json.RawMessage(`{"role":"assistant","content":"B结果"}`)}
	headA, err := AppendSessionHistory(session.ID, baseHead.ID, branchA)
	if err != nil {
		t.Fatal(err)
	}
	headB, err := AppendSessionHistory(session.ID, baseHead.ID, branchB)
	if err != nil {
		t.Fatal(err)
	}
	fullA := append(append([]json.RawMessage{}, base...), branchA...)
	// JSON 键序不同仍是同一个规范消息，不另建一条重复父链。
	fullA[0] = json.RawMessage(`{"content":"记住共同前缀","role":"user"}`)
	reused, err := SaveSessionHistory(session.ID, fullA)
	if err != nil || reused != headA {
		t.Fatalf("共同历史没有复用节点: %+v / %+v err=%v", reused, headA, err)
	}
	loadedA, err := LoadSessionHistory(session.ID, headA.ID)
	if err != nil || !strings.Contains(string(loadedA[2]), "9007199254740993") {
		t.Fatalf("保存消息改变了大整数业务值: %s err=%v", loadedA, err)
	}
	var nodes int64
	if err := db.Model(&SessionNode{}).Where("session_id = ?", session.ID).Count(&nodes).Error; err != nil || nodes != 6 {
		t.Fatalf("消息存储重复复制前缀: count=%d err=%v", nodes, err)
	}
	loaded, err := LoadSessionHistory(session.ID, headB.ID)
	if err != nil || len(loaded) != 4 || strings.Contains(string(loaded[2]), "分支A") || !strings.Contains(string(loaded[2]), "分支B") {
		t.Fatalf("分支历史串线: %s err=%v", loaded, err)
	}
	turns := []*SessionTurn{
		{SessionID: session.ID, Generation: 1, RequestFingerprint: "root", OutputHeadID: baseHead.ID, AssistantUUID: "assistant-root", Status: "completed", SystemHash: "system", Model: "model"},
		{SessionID: session.ID, Generation: 1, RequestFingerprint: "branch-A", InputHeadID: baseHead.ID, OutputHeadID: headA.ID, AssistantUUID: "assistant-A", Status: "completed", SystemHash: "system", Model: "model"},
		{SessionID: session.ID, Generation: 1, RequestFingerprint: "refusal", OutputHeadID: headA.ID, AssistantUUID: "assistant-refused", Status: "refused", SystemHash: "system", Model: "model"},
		{SessionID: session.ID, Generation: 1, RequestFingerprint: "trimmed", OutputHeadID: headA.ID, AssistantUUID: "assistant-detached", Status: "completed", Detached: true, SystemHash: "system", Model: "model"},
		{SessionID: session.ID, Generation: 2, RequestFingerprint: "next-generation", OutputHeadID: headA.ID, AssistantUUID: "other-account-uuid", Status: "completed", SystemHash: "system", Model: "model"},
	}
	for _, turn := range turns {
		if err := SaveSessionTurn(turn); err != nil {
			t.Fatal(err)
		}
	}
	fullA = append(fullA, json.RawMessage(`{"role":"user","content":"继续A"}`))
	matches, err := FindMatchingTurns(session.ID, 1, fullA, "system", "model")
	if err != nil || len(matches) != 2 || matches[0].AssistantUUID != "assistant-A" || matches[1].AssistantUUID != "assistant-root" || matches[0].OutputDepth != 4 {
		t.Fatalf("检查点选择遗漏最长前缀或混入其他绑定/拒绝: %+v err=%v", matches, err)
	}
	changed, err := FindMatchingTurns(session.ID, 1, fullA, "new-system", "model")
	if err != nil || len(changed) != 0 {
		t.Fatalf("新指令错误命中旧指令的检查点: %+v err=%v", changed, err)
	}
	count, err := CountSessionTurns(session.ID)
	if err != nil || count != 5 {
		t.Fatalf("旧会话接管判断丢失非完成轮次: count=%d err=%v", count, err)
	}
}

// 重启不丢在途检查点，过期清理同时释放新表正文；其他会话附件引用仍能被维护任务发现。
func TestSessionBranchPendingRecoveryAndRetention(t *testing.T) {
	sessionTestDB(t)
	expired, pending := sampleSession("expired-branch"), sampleSession("pending-branch")
	expired.History, pending.History = nil, nil
	expired.ExpiresAt = time.Now().UTC().Add(-time.Hour)
	pending.State = "pending"
	for _, session := range []*ConversationSession{expired, pending} {
		if err := SaveSession(session); err != nil {
			t.Fatal(err)
		}
		message := json.RawMessage(`{"role":"user","content":[{"type":"image","source":{"type":"local_reference","path":"attachments/current.bin"}}]}`)
		head, err := SaveSessionHistory(session.ID, []json.RawMessage{message})
		if err != nil {
			t.Fatal(err)
		}
		turn := &SessionTurn{SessionID: session.ID, Generation: 1, RequestFingerprint: "in-flight", InputHeadID: head.ID, Status: "pending", ReplayOutput: "已生成片段", Usage: json.RawMessage(`{"input_tokens":11}`)}
		if err := SaveSessionTurn(turn); err != nil {
			t.Fatal(err)
		}
	}
	before, err := SessionStorageBytes()
	if err != nil || before == 0 {
		t.Fatalf("新表正文未计入容量: size=%d err=%v", before, err)
	}
	if err := PurgeSessionPayload(pending.ID); err != nil {
		t.Fatal(err)
	}
	if count, _ := CountSessionTurns(pending.ID); count != 1 {
		t.Fatal("清理任务删除了进行中轮次")
	}
	if err := RecoverPendingSessions(); err != nil {
		t.Fatal(err)
	}
	turn, err := FindSessionTurn(pending.ID, 1, "in-flight")
	if err != nil || turn == nil || turn.Status != "uncertain" || turn.InputHeadID == 0 || turn.ReplayOutput != "已生成片段" {
		t.Fatalf("重启丢失在途检查点: %+v err=%v", turn, err)
	}
	waiting, err := ListPendingSessionTurns(pending.ID, 1)
	if err != nil || len(waiting) != 1 {
		t.Fatalf("重启未把待核对轮次交给恢复流程: %+v err=%v", waiting, err)
	}
	if err := PurgeSessionPayload(expired.ID); err != nil {
		t.Fatal(err)
	}
	if count, _ := CountSessionTurns(expired.ID); count != 0 {
		t.Fatal("过期后仍保留轮次恢复资料")
	}
	var expiredNodes int64
	if err := db.Model(&SessionNode{}).Where("session_id = ?", expired.ID).Count(&expiredNodes).Error; err != nil || expiredNodes != 0 {
		t.Fatalf("过期后仍保留消息节点: count=%d err=%v", expiredNodes, err)
	}
	after, err := SessionStorageBytes()
	if err != nil || after <= 0 || after >= before {
		t.Fatalf("清理没有释放本会话存储或误删其他会话: before=%d after=%d err=%v", before, after, err)
	}
	visited := 0
	if err := WalkActiveSessionHistories(func(raw json.RawMessage) error {
		visited++
		if !strings.Contains(string(raw), "attachments/current.bin") {
			t.Fatalf("附件遍历漏读消息节点: %s", raw)
		}
		return nil
	}); err != nil || visited != 1 {
		t.Fatalf("附件遍历遗漏有效分支或保留已清理分支: visits=%d err=%v", visited, err)
	}
}
