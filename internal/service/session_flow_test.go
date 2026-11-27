package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"claude2api/internal/config"
	"claude2api/internal/repository"
)

type flowCompletion struct {
	Organization string
	Conversation string
	Parent       string
	Prompt       string
	Assistant    string
}

// 本地 HTTP 上游保留完整父链，既验证真实 SSE，也能在断流后提供只读消息树核对。
type sessionFlowFixture struct {
	mu            sync.Mutex
	conversations map[string]*WebConversation
	requests      []flowCompletion
	creates       int
	reads         int
	nextMode      string
}

func newSessionFlowFixture(t *testing.T) *sessionFlowFixture {
	t.Helper()
	t.Chdir(t.TempDir())
	if err := os.WriteFile("config.yaml", []byte("admin_password: flow-test-password\nretry_count: 2\ndelete_chat: false\nsession_enabled: true\n"), 0600); err != nil {
		t.Fatal(err)
	}
	config.Load()
	if err := repository.InitDB(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repository.CloseDB() })
	fixture := &sessionFlowFixture{conversations: map[string]*WebConversation{}}
	server := httptest.NewServer(http.HandlerFunc(fixture.serveHTTP))
	t.Cleanup(server.Close)
	apiIndexLock.Lock()
	oldClients, oldIndex := apiClients, apiIndex
	apiClients, apiIndex = map[string]*accountClient{}, 0
	apiIndexLock.Unlock()
	t.Cleanup(func() {
		apiIndexLock.Lock()
		apiClients, apiIndex = oldClients, oldIndex
		apiIndexLock.Unlock()
	})
	for _, name := range []string{"one", "two"} {
		account := &repository.Account{Email: name + "@example.test", OrgUUID: "org-" + name, Status: "active", SubscriptionPlan: "claude_pro", Cookies: map[string]string{"sessionKey": "fixture-session"}, Models: []repository.AccountModel{{ID: "test-model"}}}
		if err := repository.UpsertAccount(account); err != nil {
			t.Fatal(err)
		}
		client := refusalFixtureClient(t, server.URL)
		client.orgUUID = account.OrgUUID
		apiClients[account.Email] = &accountClient{ClaudeAI: client, sessionKey: "fixture-session", ready: true}
	}
	return fixture
}

func (fixture *sessionFlowFixture) serveHTTP(w http.ResponseWriter, r *http.Request) {
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) < 4 || parts[3] != "chat_conversations" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if len(parts) == 4 && r.Method == http.MethodPost {
		var body struct {
			UUID string `json:"uuid"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		fixture.creates++
		fixture.conversations[body.UUID] = &WebConversation{UUID: body.UUID, Messages: []WebMessage{}}
		_ = json.NewEncoder(w).Encode(map[string]any{"uuid": body.UUID})
		return
	}
	if len(parts) < 5 {
		http.NotFound(w, r)
		return
	}
	conversation := fixture.conversations[parts[4]]
	if r.Method == http.MethodGet {
		fixture.reads++
		if conversation == nil {
			http.NotFound(w, r)
		} else {
			_ = json.NewEncoder(w).Encode(conversation)
		}
		return
	}
	if len(parts) != 6 || parts[5] != "completion" || conversation == nil {
		http.NotFound(w, r)
		return
	}
	var body struct {
		Parent string `json:"parent_message_uuid"`
		Prompt string `json:"prompt"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	number := len(fixture.requests) + 1
	request := flowCompletion{Organization: parts[2], Conversation: parts[4], Parent: body.Parent, Prompt: body.Prompt, Assistant: fmt.Sprintf("assistant-%d", number)}
	fixture.requests = append(fixture.requests, request)
	mode := fixture.nextMode
	fixture.nextMode = ""
	if mode == "rate_limit" {
		w.Header().Set("Retry-After", "120")
		w.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprint(w, `{"error":"rate_limited"}`)
		return
	}
	humanID, answer := fmt.Sprintf("human-%d", number), fmt.Sprintf("answer-%d", number)
	if mode != "unaccepted_disconnect" {
		timestamp := time.Now().UTC().Format(time.RFC3339Nano)
		conversation.Messages = append(conversation.Messages,
			WebMessage{UUID: humanID, ParentUUID: body.Parent, Sender: "human", Text: body.Prompt},
			WebMessage{UUID: request.Assistant, ParentUUID: humanID, Sender: "assistant", Content: []WebContentBlock{{Type: "text", Text: answer, StartTimestamp: timestamp, StopTimestamp: timestamp}}, StopReason: "end_turn"},
		)
	}
	w.Header().Set("Content-Type", "text/event-stream")
	fmt.Fprintf(w, "data: {\"type\":\"message_start\",\"message\":{\"uuid\":%q,\"parent_uuid\":%q}}\n\n", request.Assistant, humanID)
	if mode == "accepted_disconnect" || mode == "unaccepted_disconnect" {
		// 网页已完成，但网络流在终止事件之前断开；后续只能核对原 chat，不得再生成。
		return
	}
	fmt.Fprintf(w, "data: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":%q}}\n\ndata: {\"type\":\"content_block_stop\"}\n\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"}}\n\ndata: {\"type\":\"message_stop\"}\n\n", answer)
}

func (fixture *sessionFlowFixture) mode(mode string) {
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	fixture.nextMode = mode
}

func (fixture *sessionFlowFixture) snapshot() ([]flowCompletion, int, int) {
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	return append([]flowCompletion(nil), fixture.requests...), fixture.creates, fixture.reads
}

func flowPrompt(clientID, system, tools string, messages []json.RawMessage) Prompt {
	raw := marshalHistory(messages)
	input := &SessionInput{Scope: "fixture", UserID: "user", ClientID: clientID, Messages: raw, ConfigHash: system + ":" + tools, SystemHash: system}
	input.Render = func(increment json.RawMessage) (string, error) {
		return system + "\n" + tools + "\n" + string(increment), nil
	}
	return Prompt{RawRequest: json.RawMessage(`{"messages":` + string(raw) + `}`), HideThinking: true, Session: input}
}

func flowUser(text string) json.RawMessage {
	raw, _ := json.Marshal(map[string]any{"role": "user", "content": text})
	return raw
}

func flowAssistant(text string) json.RawMessage {
	raw, _ := json.Marshal(map[string]any{"role": "assistant", "content": []map[string]any{{"type": "text", "text": text}}})
	return raw
}

func runFlow(t *testing.T, prompt Prompt) (CompletionResult, string, error) {
	t.Helper()
	var output strings.Builder
	result, err := (Dispatcher{}).Complete("test-model", prompt, func(text string) { output.WriteString(text) })
	if result.Finish != nil {
		t.Cleanup(prompt.Session.Release)
	}
	return result, output.String(), err
}

func finishFlow(t *testing.T, result CompletionResult, output string, assistant json.RawMessage) {
	t.Helper()
	if result.Finish == nil {
		t.Fatal("成功生成没有交付提交回调")
	}
	if err := result.Finish(assistant, output, nil); err != nil {
		t.Fatalf("提交交付结果失败：%v", err)
	}
}

func loadFlowSession(t *testing.T, clientID string) *repository.ConversationSession {
	t.Helper()
	session, err := repository.FindSession("fixture", "user", clientID)
	if err != nil || session == nil {
		t.Fatalf("读取会话失败：%+v %v", session, err)
	}
	return session
}

// 同一 session 的配置更新、工具循环和历史分支复用账号/chat；交付前仅保存候选，第二 session 独立。
func TestSessionFlowStableBindingAndBranches(t *testing.T) {
	fixture := newSessionFlowFixture(t)
	history := []json.RawMessage{flowUser("开始读取")}
	first, text, err := runFlow(t, flowPrompt("A", "system-v1", "Read", history))
	if err != nil {
		t.Fatal(err)
	}
	pending := loadFlowSession(t, "A")
	if pending.AccountID != 0 || pending.ConversationUUID != "" || pending.CandidateConversationUUID == "" {
		t.Fatalf("交付完成前错误提交了绑定：%+v", pending)
	}
	// 这里模拟 adapter 实际发送的有序 blocks，包括前后空白及工具调用。
	mixed := json.RawMessage(`{"role":"assistant","content":[{"type":"text","text":" \n准备读取。\n"},{"type":"tool_use","id":"toolu-read","name":"Read","input":{"path":"a.java"}}]}`)
	finishFlow(t, first, text, mixed)
	bound := loadFlowSession(t, "A")
	if bound.Generation != 1 || bound.MigrationCount != 0 || bound.CandidateConversationUUID != "" {
		t.Fatalf("首次交付没有提交单一绑定：%+v", bound)
	}
	history = append(history, mixed, json.RawMessage(`{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu-read","content":"文件内容"}]}`))
	second, text, err := runFlow(t, flowPrompt("A", "system-v1", "Read,Search", history))
	if err != nil {
		t.Fatal(err)
	}
	secondAnswer := flowAssistant(text)
	finishFlow(t, second, text, secondAnswer)
	history = append(history, secondAnswer, flowUser("新规则继续"))
	third, text, err := runFlow(t, flowPrompt("A", "system-v2", "Search", history))
	if err != nil {
		t.Fatal(err)
	}
	finishFlow(t, third, text, flowAssistant(text))
	// 回到旧 system 与已知祖先，应续接该分支，不能使用最新分支的尾节点。
	fork := []json.RawMessage{history[0], mixed, flowUser("从读取步骤另问")}
	fourth, text, err := runFlow(t, flowPrompt("A", "system-v1", "Read", fork))
	if err != nil {
		t.Fatal(err)
	}
	finishFlow(t, fourth, text, flowAssistant(text))
	other, text, err := runFlow(t, flowPrompt("B", "system-v1", "Read", []json.RawMessage{flowUser("另一会话")}))
	if err != nil {
		t.Fatal(err)
	}
	finishFlow(t, other, text, flowAssistant(text))
	requests, creates, _ := fixture.snapshot()
	if len(requests) != 5 || creates != 2 || requests[1].Parent != requests[0].Assistant || requests[2].Parent != webRootUUID || requests[3].Parent != requests[0].Assistant || requests[4].Conversation == bound.ConversationUUID {
		t.Fatalf("工具续聊、指令分支或独立会话路由不正确：requests=%+v creates=%d", requests, creates)
	}
	for _, request := range requests[:4] {
		if request.Conversation != bound.ConversationUUID || request.Organization != bound.OrgUUID {
			t.Fatalf("普通分支变更不应迁移账号/chat：%+v", request)
		}
	}
	if !strings.Contains(requests[1].Prompt, "Read,Search") || strings.Contains(requests[1].Prompt, "开始读取") {
		t.Fatalf("工具更新没有使用当前配置与增量历史：%s", requests[1].Prompt)
	}
	current := loadFlowSession(t, "A")
	if current.Generation != 1 || current.MigrationCount != 0 {
		t.Fatalf("正常对话错误增长了重建或迁移计数：%+v", current)
	}
}

func TestCompletedToolReplayPreservesDeliveredCheckpoint(t *testing.T) {
	fixture := newSessionFlowFixture(t)
	history := []json.RawMessage{flowUser("请读取文件")}
	initial := flowPrompt("replay-tools", "system", "read", history)
	result, text, err := runFlow(t, initial)
	if err != nil {
		t.Fatal(err)
	}
	delivered := json.RawMessage(`{"role":"assistant","content":[{"type":"tool_use","id":"toolu_first_delivery","name":"read","input":{}}]}`)
	finishFlow(t, result, text, delivered)
	retry := flowPrompt("replay-tools", "system", "read", history)
	result, text, err = runFlow(t, retry)
	if err != nil || !result.Replayed || len(retry.Session.ReplayToolIDs) != 1 || retry.Session.ReplayToolIDs[0] != "toolu_first_delivery" {
		t.Fatalf("重试需要复用首次交付的工具标识：%v，%v", retry.Session.ReplayToolIDs, err)
	}
	finishFlow(t, result, text, flowAssistant("重放不能覆盖原检查点"))
	history = append(history, delivered, json.RawMessage(`{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_first_delivery","content":"文件结果"}]}`))
	result, text, err = runFlow(t, flowPrompt("replay-tools", "system", "read", history))
	if err != nil {
		t.Fatal(err)
	}
	finishFlow(t, result, text, flowAssistant(text))
	requests, creates, _ := fixture.snapshot()
	if len(requests) != 2 || creates != 1 || requests[1].Parent != requests[0].Assistant {
		t.Fatalf("重放后的工具结果应该从原检查点续接：%+v", requests)
	}
}

func TestImplicitSessionAddsOnlyNewTurn(t *testing.T) {
	fixture := newSessionFlowFixture(t)
	run := func(scope, visible string, messages ...json.RawMessage) (string, string) {
		t.Helper()
		prompt := flowPrompt("", "system-v1", "", messages)
		prompt.Session.InferenceScope = scope
		result, text, err := runFlow(t, prompt)
		if err != nil {
			t.Fatal(err)
		}
		if visible == "" {
			visible = text
		}
		finishFlow(t, result, text, flowAssistant(visible))
		return prompt.Session.ClientID, visible
	}
	firstID, firstAnswer := run("verified-owner-one", "", flowUser("消息 A 原文"))
	secondID, _ := run("verified-owner-one", "", flowUser("消息 A 原文"), flowAssistant(firstAnswer), flowUser("消息 B 新增"))
	requests, creates, _ := fixture.snapshot()
	if firstID != secondID || creates != 1 || len(requests) != 2 || requests[0].Conversation != requests[1].Conversation || requests[1].Parent != requests[0].Assistant {
		t.Fatalf("两轮未复用同一个网页 chat：建 chat=%d，请求=%+v", creates, requests)
	}
	if !strings.Contains(requests[1].Prompt, "消息 B 新增") || strings.Contains(requests[1].Prompt, "消息 A 原文") || strings.Contains(requests[1].Prompt, firstAnswer) {
		t.Fatalf("第二轮没有只发送新增输入：%s", requests[1].Prompt)
	}
	if id, _ := run("verified-owner-two", "", flowUser("消息 A 原文"), flowAssistant(firstAnswer), flowUser("消息 B 新增")); id == firstID {
		t.Fatal("不同调用者不能复用历史对应的网页 chat")
	}
	if id, _ := run("verified-owner-one", firstAnswer, flowUser("消息 A 原文")); id == firstID {
		t.Fatal("相同首句不得合并两个独立聊天")
	}
	ambiguous := flowPrompt("", "system-v1", "", []json.RawMessage{flowUser("消息 A 原文"), flowAssistant(firstAnswer), flowUser("第三条另问")})
	ambiguous.Session.InferenceScope = "verified-owner-one"
	_, _, err := runFlow(t, ambiguous)
	var status *CompletionError
	if !errors.As(err, &status) || status.StatusCode != http.StatusConflict {
		t.Fatalf("无法消歧时应提示，而不是随意选择 chat：%v", err)
	}
	if _, creates, _ := fixture.snapshot(); creates != 3 {
		t.Fatalf("有歧义的请求不应操作网页：建 chat=%d", creates)
	}
}

// 输出裁剪不能把网页未交付尾部带入下一轮；重放保持幂等，下轮在原 chat 内隔离。
func TestSessionFlowClippedOutputKeepsChat(t *testing.T) {
	fixture := newSessionFlowFixture(t)
	history := []json.RawMessage{flowUser("请回答")}
	prompt := flowPrompt("clipped", "system", "", history)
	prompt.Session.VisibleOutput = func(text string) string { return text }
	first, raw, err := runFlow(t, prompt)
	if err != nil {
		t.Fatal(err)
	}
	clipped := flowAssistant("已交付的短回答")
	finishFlow(t, first, raw, clipped)
	bound := loadFlowSession(t, "clipped")
	history = append(history, clipped, flowUser("继续"))
	second, text, err := runFlow(t, flowPrompt("clipped", "system", "", history))
	if err != nil {
		t.Fatal(err)
	}
	finishFlow(t, second, text, flowAssistant(text))
	requests, creates, _ := fixture.snapshot()
	if creates != 1 || requests[1].Conversation != bound.ConversationUUID || requests[1].Parent != webRootUUID {
		t.Fatalf("裁剪应在原 chat 内同步客户端历史，不能续用完整网页回答或换 chat: %+v", requests)
	}
}

// 真正限流只惩罚原账号一次；新账号生成成功后，仍须完成交付才替换正式绑定。
func TestSessionFlowMigrationCommitsAfterDelivery(t *testing.T) {
	t.Run("已有绑定限流后迁移", func(t *testing.T) {
		fixture := newSessionFlowFixture(t)
		history := []json.RawMessage{flowUser("第一轮")}
		first, text, err := runFlow(t, flowPrompt("A", "system", "tools", history))
		if err != nil {
			t.Fatal(err)
		}
		answer := flowAssistant(text)
		finishFlow(t, first, text, answer)
		old := loadFlowSession(t, "A")
		history = append(history, answer, flowUser("限流后的下一轮"))
		fixture.mode("rate_limit")
		next, text, err := runFlow(t, flowPrompt("A", "system", "tools", history))
		if err != nil {
			t.Fatal(err)
		}
		pending := loadFlowSession(t, "A")
		if pending.AccountID != old.AccountID || pending.ConversationUUID != old.ConversationUUID || pending.CandidateAccountID == old.AccountID || pending.CandidateConversationUUID == "" || pending.MigrationCount != 0 {
			t.Fatalf("候选生成成功前后都不能提前覆写旧绑定：old=%+v pending=%+v", old, pending)
		}
		limited := repository.AccountByID(old.AccountID)
		if limited.Failures != 1 || limited.Status != "rate_limited" || limited.CooldownUntil == nil || limited.CooldownUntil.Before(time.Now().Add(100*time.Second)) {
			t.Fatalf("原账号限流没有按上游时间冷却一次：%+v", limited)
		}
		finishFlow(t, next, text, flowAssistant(text))
		current := loadFlowSession(t, "A")
		requests, creates, _ := fixture.snapshot()
		if len(requests) != 3 || creates != 2 || current.AccountID == old.AccountID || current.ConversationUUID == old.ConversationUUID || current.MigrationCount != 1 || current.Generation != 2 || current.CandidateConversationUUID != "" {
			t.Fatalf("迁移没有只提交一次：session=%+v requests=%+v creates=%d", current, requests, creates)
		}
		versions, err := repository.ListSessionVersions(current.ID)
		if err != nil || len(versions) != 1 || versions[0].ConversationUUID != old.ConversationUUID {
			t.Fatalf("迁移旧绑定未归档：%+v %v", versions, err)
		}
	})
	t.Run("首次候选限流后绑定", func(t *testing.T) {
		fixture := newSessionFlowFixture(t)
		fixture.mode("rate_limit")
		result, text, err := runFlow(t, flowPrompt("initial", "system", "tools", []json.RawMessage{flowUser("首次候选限流")}))
		if err != nil {
			t.Fatalf("首次候选明确限流后没有继续其他账号：%v", err)
		}
		pending := loadFlowSession(t, "initial")
		requests, creates, _ := fixture.snapshot()
		if len(requests) != 2 || creates != 2 || requests[0].Organization == requests[1].Organization || pending.AccountID != 0 || pending.ConversationUUID != "" || pending.MigrationCount != 0 || pending.CandidateGeneration != 1 {
			t.Fatalf("首次限流候选错误提交或错误计算迁移：session=%+v requests=%+v creates=%d", pending, requests, creates)
		}
		limited := repository.AccountByEmail("one@example.test")
		if limited.Failures != 1 || limited.Status != "rate_limited" || limited.CooldownUntil == nil || limited.CooldownUntil.Before(time.Now().Add(100*time.Second)) {
			t.Fatalf("限流候选没有立即冷却一次：%+v", limited)
		}
		finishFlow(t, result, text, flowAssistant(text))
		current := loadFlowSession(t, "initial")
		if current.Generation != 1 || current.MigrationCount != 0 || current.AccountID == limited.ID || current.ConversationUUID != requests[1].Conversation || current.CandidateConversationUUID != "" {
			t.Fatalf("首次正式绑定不应计为迁移或增加代数：%+v", current)
		}
		events, err := repository.ListSessionEvents(current.ID, 20)
		if err != nil {
			t.Fatal(err)
		}
		discarded := 0
		for _, event := range events {
			if event.Kind == "candidate_discarded" {
				discarded++
				if event.ToAccountID != limited.ID || event.ConversationUUID != requests[0].Conversation {
					t.Fatalf("限流候选的清理引用丢失：%+v", event)
				}
			}
		}
		if discarded != 1 {
			t.Fatalf("应保留一个被舍弃候选的清理引用：%+v", events)
		}
	})
}

// 断流不能制造新 chat 或重复生成；相同请求先核对原消息树，完成后再成为可续接检查点。
func TestSessionFlowRecoversUncertainTurn(t *testing.T) {
	fixture := newSessionFlowFixture(t)
	history := []json.RawMessage{flowUser("第一轮")}
	first, text, err := runFlow(t, flowPrompt("A", "system", "tools", history))
	if err != nil {
		t.Fatal(err)
	}
	answer := flowAssistant(text)
	finishFlow(t, first, text, answer)
	old := loadFlowSession(t, "A")
	history = append(history, answer, flowUser("断流轮次"))
	fixture.mode("accepted_disconnect")
	interruptedPrompt := flowPrompt("A", "system", "tools", history)
	render := interruptedPrompt.Session.Render
	interruptedPrompt.Session.Render = func(raw json.RawMessage) (string, error) {
		text, err := render(raw)
		// 模拟旧工具描述截断留下的坏字节；网页保存的是 JSON 编码后的替换字符。
		return text + "\xff\xfe", err
	}
	if _, _, err := runFlow(t, interruptedPrompt); err == nil {
		t.Fatal("缺少终止事件的网络流不能提交为成功")
	}
	afterFailure := loadFlowSession(t, "A")
	if afterFailure.AccountID != old.AccountID || afterFailure.ConversationUUID != old.ConversationUUID || afterFailure.CandidateConversationUUID != "" {
		t.Fatalf("网络故障改动了账号/chat绑定：%+v", afterFailure)
	}
	pending, err := repository.ListPendingSessionTurns(old.ID, old.Generation)
	if err != nil || len(pending) != 1 || pending[0].Status != "uncertain" {
		t.Fatalf("断流检查点丢失：%+v %v", pending, err)
	}
	requestsBefore, createsBefore, readsBefore := fixture.snapshot()
	recovered, text, err := runFlow(t, flowPrompt("A", "system", "tools", history))
	if err != nil || text != "answer-2" {
		t.Fatalf("未从原 chat 恢复已生成结果：text=%q err=%v", text, err)
	}
	finishFlow(t, recovered, text, flowAssistant(text))
	requestsAfter, createsAfter, readsAfter := fixture.snapshot()
	if len(requestsAfter) != len(requestsBefore) || createsAfter != createsBefore || readsAfter != readsBefore+1 {
		t.Fatalf("恢复错误触发生成或换 chat：before=%d/%d/%d after=%d/%d/%d", len(requestsBefore), createsBefore, readsBefore, len(requestsAfter), createsAfter, readsAfter)
	}
	replayed, text, err := runFlow(t, flowPrompt("A", "system", "tools", history))
	if err != nil || !replayed.Replayed || text != "answer-2" {
		t.Fatalf("完成请求没有按检查点重放：result=%+v text=%q err=%v", replayed, text, err)
	}
	finishFlow(t, replayed, text, flowAssistant(text))
	account := repository.AccountByID(old.AccountID)
	if account.Failures != 0 || account.CooldownUntil != nil {
		t.Fatalf("网络不确定不能惩罚账号：%+v", account)
	}
	turns, err := repository.ListPendingSessionTurns(old.ID, old.Generation)
	if err != nil || len(turns) != 0 {
		t.Fatalf("恢复交付后仍残留不确定轮次：%+v %v", turns, err)
	}
	// 网页未找到 human 也不能断言请求未接受，返回待核对并禁止自动重复提交。
	history = append(history, flowAssistant(text), flowUser("暂未确认是否接受"))
	fixture.mode("unaccepted_disconnect")
	if _, _, err := runFlow(t, flowPrompt("A", "system", "tools", history)); err == nil {
		t.Fatal("结果不确定的网络故障不能当作正常完成")
	}
	beforeUnknown, beforeCreates, _ := fixture.snapshot()
	_, _, err = runFlow(t, flowPrompt("A", "system", "tools", history))
	afterUnknown, afterCreates, _ := fixture.snapshot()
	if err == nil || !strings.Contains(err.Error(), "无法断定请求未接受") || len(afterUnknown) != len(beforeUnknown) || afterCreates != beforeCreates {
		t.Fatalf("未确认接受的请求被重复提交：before=%d after=%d err=%v", len(beforeUnknown), len(afterUnknown), err)
	}
}
