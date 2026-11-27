package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"claude2api/internal/repository"

	fhttp "github.com/bogdanfinn/fhttp"
)

// 普通请求收到真实HTTP429后换号，冷却期间不再选号，到期后恢复候选资格。
func TestStatelessCooldownExcludesAndReleasesAccount(t *testing.T) {
	fixture := newSessionFlowFixture(t)
	fixture.mode("rate_limit")
	result, _, err := runFlow(t, Prompt{Text: "普通请求", RawRequest: json.RawMessage(`{"messages":[{"role":"user","content":"普通请求"}]}`)})
	if err != nil || result.Account != "two@example.test" || result.StatusCode != http.StatusOK {
		t.Fatalf("普通请求未在429后换号完成：账号=%s 状态=%d 原因=%v", result.Account, result.StatusCode, err)
	}
	requests, _, _ := fixture.snapshot()
	if len(requests) != 2 || requests[0].Organization != "org-one" || requests[1].Organization != "org-two" {
		t.Fatalf("普通请求选号或重试次数不符：%+v", requests)
	}
	limited := repository.AccountByEmail("one@example.test")
	if limited == nil || limited.Status != "rate_limited" || limited.CooldownUntil == nil || limited.CooldownUntil.Before(time.Now().Add(100*time.Second)) || limited.Failures != 1 {
		t.Fatal("普通请求429未保存有效冷却")
	}
	for i := 0; i < 2; i++ {
		if selected := pickAPIAccount("test-model", nil); selected == nil || selected.Email != "two@example.test" {
			t.Fatal("冷却账号仍参与普通请求选号")
		}
	}
	lease := clientFor(limited, "")
	lease.Lock()
	// 同时推进持久化期限和进程内截止时间，模拟真实到期而不让测试等待两分钟。
	past := time.Now().UTC().Add(-time.Second)
	lease.blockedUntil = past
	updated := repository.UpdateAccount(limited.Email, func(account *repository.Account) { account.CooldownUntil = &past })
	lease.Unlock()
	if !updated {
		t.Fatal("无法设置到期冷却")
	}
	if err := repository.ReleaseAccountCooldowns(time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	other := repository.AccountByEmail("two@example.test")
	selected := pickAPIAccount("test-model", map[uint]bool{other.ID: true})
	if selected == nil || selected.ID != limited.ID || selected.Status != "active" || selected.CooldownUntil != nil {
		t.Fatal("冷却到期后账号未恢复候选资格")
	}
}

// 等锁前取得的账号快照不能绕过后来的429，凭据和代理变化也不能更换账号锁。
func TestAccountLeaseRechecksSnapshotAndKeepsLock(t *testing.T) {
	fixture := newSessionFlowFixture(t)
	snapshot := repository.AccountByEmail("one@example.test")
	lease := clientFor(snapshot, "")
	until := time.Now().UTC().Add(time.Hour)
	if !repository.UpdateAccount(snapshot.Email, func(account *repository.Account) {
		account.Status, account.CooldownUntil = "rate_limited", &until
	}) {
		t.Fatal("无法写入快照之后的429")
	}
	if clientFor(snapshot, "http://127.0.0.1:18888") != lease {
		t.Fatal("冷却或代理变化替换了账号锁")
	}
	lease.Lock()
	_, err := prepareAccountClient(lease, snapshot, "", "test-model", "")
	lease.Unlock()
	var completion *CompletionError
	if !errors.As(err, &completion) || completion.StatusCode != http.StatusTooManyRequests || completion.UpstreamStage != "" {
		t.Fatalf("旧快照没有被锁内资格复核拒绝：%v", err)
	}
	requests, creates, reads := fixture.snapshot()
	if len(requests) != 0 || creates != 0 || reads != 0 {
		t.Fatal("资格复核拒绝前不应访问上游")
	}
	if !repository.UpdateAccount(snapshot.Email, func(account *repository.Account) {
		account.Status, account.CooldownUntil = "active", nil
		account.OrgUUID, account.Cookies["sessionKey"] = "changed-org", "changed-session"
	}) {
		t.Fatal("无法更新登录资料")
	}
	if clientFor(repository.AccountByID(snapshot.ID), "http://127.0.0.1:18888") != lease {
		t.Fatal("凭据变化替换了账号锁")
	}
	lease.Lock()
	defer lease.Unlock()
	previousClient := lease.ClaudeAI
	current, err := prepareAccountClient(lease, snapshot, "http://127.0.0.1:18888", "test-model", "")
	if err != nil || current.OrgUUID != "changed-org" || SessionKey(current) != "changed-session" || lease.ClaudeAI == previousClient || lease.orgUUID != "changed-org" || lease.proxy != "http://127.0.0.1:18888" {
		t.Fatalf("锁内未使用最新凭据、代理和组织：%v", err)
	}
}

// 刷新登录成功可以同步组织，查询500也不能缩短此前生成429的冷却。
func TestRefreshAccountPreservesActiveCooldown(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusInternalServerError} {
		t.Run(fmt.Sprintf("查询状态%d", status), func(t *testing.T) {
			newSessionFlowFixture(t)
			account := repository.AccountByEmail("one@example.test")
			until := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
			if !repository.UpdateAccount(account.Email, func(current *repository.Account) {
				current.Status, current.CooldownUntil = "rate_limited", &until
				current.LastError, current.Failures = "此前生成429", 3
			}) {
				t.Fatal("无法写入刷新前冷却")
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/account" {
					t.Errorf("刷新访问了非账号接口：%s", r.URL.Path)
					http.NotFound(w, r)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(status)
				fmt.Fprint(w, `{"email_address":"one@example.test","memberships":[{"organization":{"uuid":"refreshed-org","analytics_subscription_plan":"claude_pro","capabilities":["claude_pro","chat"],"claude_ai_bootstrap_models_config":[{"model":"claude-sonnet-5-5"}]}}]}`)
			}))
			defer server.Close()
			lease := clientFor(account, "")
			lease.Lock()
			lease.ClaudeAI = refusalFixtureClient(t, server.URL)
			lease.orgUUID, lease.blockedUntil = account.OrgUUID, until
			lease.Unlock()
			refreshed, removed := RefreshAccount(account.Email)
			if removed || refreshed == nil || refreshed.Status != "rate_limited" || refreshed.CooldownUntil == nil || !refreshed.CooldownUntil.Equal(until) || refreshed.LastError != "此前生成429" || refreshed.Failures != 3 {
				t.Fatal("账号刷新改变了有效的额度冷却")
			}
			if status == http.StatusOK {
				if refreshed.OrgUUID != "refreshed-org" || len(refreshed.Models) != 1 || refreshed.Models[0].ID != "claude-sonnet-5-5" {
					t.Fatal("成功刷新未同步新的网页组织和模型")
				}
			} else if refreshed.OrgUUID != account.OrgUUID {
				t.Fatal("查询500不应覆盖原组织")
			}
		})
	}
}

// 旧限流记录可从明确错误结构、已耗尽窗口恢复期限；无时间仅补一次十分钟。
func TestNormalizeLegacyAccountCooldowns(t *testing.T) {
	newSessionFlowFixture(t)
	now := time.Now().UTC().Truncate(time.Second)
	fromError, fromUsage := now.Add(time.Hour), now.Add(2*time.Hour)
	for _, account := range []*repository.Account{
		{Email: "legacy-error@example.test", Status: "rate_limited", LastError: fmt.Sprintf(`网页账号暂时限流: {"error":{"details":{"message_limit":{"type":"exceeded_limit","resetsAt":%d}}}}`, fromError.Unix())},
		{Email: "legacy-usage@example.test", Status: "rate_limited", Usage: &repository.AccountUsage{Windows: map[string]repository.UsageWindow{
			"5h": {Status: "exceeded_limit", Utilization: 1, ResetsAt: fromUsage.Unix()},
			"7d": {Status: "within_limit", Utilization: 0.2, ResetsAt: now.Add(6 * 24 * time.Hour).Unix()},
		}}},
		{Email: "legacy-unknown@example.test", Status: "rate_limited", LastError: "未提供恢复时间"},
	} {
		if err := repository.UpsertAccount(account); err != nil {
			t.Fatal(err)
		}
	}
	before := time.Now().UTC()
	normalizeAccountCooldowns()
	after := time.Now().UTC()
	for email, want := range map[string]time.Time{"legacy-error@example.test": fromError, "legacy-usage@example.test": fromUsage} {
		account := repository.AccountByEmail(email)
		if account.CooldownUntil == nil || !account.CooldownUntil.Equal(want) || account.Status != "rate_limited" {
			t.Fatalf("旧记录未按明确恢复时间修复：%s", email)
		}
	}
	unknown := repository.AccountByEmail("legacy-unknown@example.test")
	if unknown.CooldownUntil == nil || unknown.CooldownUntil.Before(before.Add(10*time.Minute)) || unknown.CooldownUntil.After(after.Add(10*time.Minute)) {
		t.Fatal("未提供恢复时间时应使用十分钟默认冷却")
	}
	normalizeAccountCooldowns()
	if current := repository.AccountByEmail(unknown.Email); current.CooldownUntil == nil || !current.CooldownUntil.Equal(*unknown.CooldownUntil) {
		t.Fatal("重复规范化延长了已补齐的默认冷却")
	}
}

// 账号默认组织更新后，原绑定和已持久化候选仍使用各自的组织快照。
func TestAccountOrganizationSnapshotsRemainIsolated(t *testing.T) {
	newSessionFlowFixture(t)
	account := repository.AccountByEmail("one@example.test")
	other := repository.AccountByEmail("two@example.test")
	lease := clientFor(account, "")
	if !repository.UpdateAccount(account.Email, func(current *repository.Account) { current.OrgUUID = "new-default-org" }) {
		t.Fatal("无法更新默认组织")
	}
	lease.Lock()
	bound, err := prepareAccountClient(lease, account, "", "test-model", "org-one")
	lease.Unlock()
	if err != nil || bound.OrgUUID != "org-one" || repository.AccountByID(account.ID).OrgUUID != "new-default-org" {
		t.Fatalf("原绑定组织被默认组织更新覆盖：%v", err)
	}
	session := &repository.ConversationSession{Scope: "fixture", UserID: "user", ClientSessionID: "organization-snapshot", State: "new", Generation: 1}
	selected, candidate, err := selectBoundAccount(session, "test-model", map[uint]bool{other.ID: true}, false, "new_session")
	if err != nil || !candidate || selected.ID != account.ID || session.CandidateOrgUUID != "new-default-org" {
		t.Fatalf("候选未保存创建时组织：%v", err)
	}
	if !repository.UpdateAccount(account.Email, func(current *repository.Account) { current.OrgUUID = "latest-default-org" }) {
		t.Fatal("无法再次更新默认组织")
	}
	saved, err := repository.SessionByID(session.ID)
	if err != nil || saved.CandidateOrgUUID != "new-default-org" {
		t.Fatalf("候选组织未持久化：%v", err)
	}
	lease.Lock()
	defer lease.Unlock()
	current, err := prepareAccountClient(lease, selected, "", "test-model", saved.CandidateOrgUUID)
	if err != nil || current.OrgUUID != "new-default-org" || lease.orgUUID != "new-default-org" || repository.AccountByID(account.ID).OrgUUID != "latest-default-org" {
		t.Fatalf("已保存候选组织与后来的默认组织串用：%v", err)
	}
}

// completion 的404必须二次核对；核对返回真实429时登记冷却并保留原绑定，不按chat丢失迁移。
func TestSessionMissingCheckRateLimitPreservesBinding(t *testing.T) {
	fixture := newSessionFlowFixture(t)
	history := []json.RawMessage{flowUser("建立原绑定")}
	first, text, err := runFlow(t, flowPrompt("missing-check-limit", "system", "", history))
	if err != nil {
		t.Fatal(err)
	}
	answer := flowAssistant(text)
	finishFlow(t, first, text, answer)
	bound := loadFlowSession(t, "missing-check-limit")
	requests := make(chan string, 8)
	conversationPath := fmt.Sprintf("/api/organizations/%s/chat_conversations/%s", bound.OrgUUID, bound.ConversationUUID)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.Method
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == conversationPath+"/completion":
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"error":{"type":"not_found_error","message":"需要核对原chat"}}`)
		case r.Method == http.MethodGet && r.URL.Path == conversationPath:
			w.Header().Set("Retry-After", "120")
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprint(w, `{"error":{"type":"rate_limit_error","message":"核对暂时限流"}}`)
		default:
			t.Errorf("核对路径发生意外请求：%s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	target, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	account := repository.AccountByID(bound.AccountID)
	lease := clientFor(account, "")
	lease.Lock()
	lease.client.AddPreRequestHook(func(request *fhttp.Request) error {
		request.URL.Scheme, request.URL.Host, request.Host = target.Scheme, target.Host, target.Host
		return nil
	})
	lease.Unlock()
	history = append(history, answer, flowUser("继续原会话"))
	result, output, err := runFlow(t, flowPrompt("missing-check-limit", "system", "", history))
	var completion *CompletionError
	if !errors.As(err, &completion) || completion.StatusCode != http.StatusTooManyRequests || result.Finish != nil || output != "" {
		t.Fatalf("二次核对429未作为本轮错误返回：%v", err)
	}
	if len(requests) != 2 {
		t.Fatalf("预期仅completion及原chat核对两次请求，实际%d次", len(requests))
	}
	if <-requests != http.MethodPost || <-requests != http.MethodGet {
		t.Fatal("原chat二次核对的请求顺序不符")
	}
	limited := repository.AccountByID(bound.AccountID)
	if limited.Status != "rate_limited" || limited.CooldownUntil == nil || limited.CooldownUntil.Before(time.Now().Add(100*time.Second)) || limited.Failures != 1 {
		t.Fatal("二次核对的真实429未登记账号冷却")
	}
	current := loadFlowSession(t, "missing-check-limit")
	if current.AccountID != bound.AccountID || current.OrgUUID != bound.OrgUUID || current.ConversationUUID != bound.ConversationUUID || current.Generation != bound.Generation || current.MigrationCount != bound.MigrationCount || current.CandidateAccountID != 0 || current.CandidateConversationUUID != "" {
		t.Fatal("核对429错误迁移了原绑定或创建了新候选")
	}
	completed, creates, _ := fixture.snapshot()
	if len(completed) != 1 || creates != 1 {
		t.Fatal("核对429后不应换号或新建chat")
	}
}
