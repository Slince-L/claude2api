package repository

import (
	"testing"
	"time"
)

// 同邮箱重导入可更新登录资料，但不能绕过生成429或管理员暂停。
func TestUpsertAccountPreservesCooldown(t *testing.T) {
	sessionTestDB(t)
	now := time.Now().UTC().Truncate(time.Second)
	until := now.Add(time.Hour)
	account := &Account{
		Email: "limited@example.test", OrgUUID: "old-org", Cookies: map[string]string{"sessionKey": "old-session"},
		Status: "rate_limited", Disabled: true, CooldownUntil: &until, LastError: "网页生成返回429", Failures: 3,
		SubscriptionPlan: "claude_pro", Models: []AccountModel{{ID: "claude-sonnet-4-6"}},
	}
	if err := UpsertAccount(account); err != nil {
		t.Fatal(err)
	}
	if err := UpsertAccount(&Account{
		Email: account.Email, OrgUUID: "new-org", Cookies: map[string]string{"sessionKey": "new-session"}, Status: "active",
		SubscriptionPlan: "claude_max", Models: []AccountModel{{ID: "claude-sonnet-5-5", Thinking: true}}, ModelsUpdatedAt: &now,
	}); err != nil {
		t.Fatal(err)
	}
	updated := AccountByEmail(account.Email)
	if updated == nil {
		t.Fatal("重导入后账号未找到")
	}
	if updated.ID != account.ID || updated.Status != "rate_limited" || !updated.Disabled || updated.CooldownUntil == nil || !updated.CooldownUntil.Equal(until) || updated.LastError != account.LastError || updated.Failures != 3 {
		t.Fatal("重导入覆盖了原账号身份、暂停标记或限流状态")
	}
	if updated.Cookies["sessionKey"] != "new-session" || updated.OrgUUID != "new-org" || updated.SubscriptionPlan != "claude_max" || len(updated.Models) != 1 || updated.Models[0].ID != "claude-sonnet-5-5" || !updated.Models[0].Thinking || updated.ModelsUpdatedAt == nil || !updated.ModelsUpdatedAt.Equal(now) {
		t.Fatal("重导入未完整更新凭据、组织或模型资料")
	}
}

// 到期释放只恢复明确到期的限流账号，不复活暂停、失效或恢复时间未知的账号。
func TestReleaseAccountCooldownsOnlyExpiredLimits(t *testing.T) {
	sessionTestDB(t)
	now := time.Now().UTC().Truncate(time.Second)
	past, future := now.Add(-time.Minute), now.Add(time.Hour)
	tests := []struct {
		email    string
		status   string
		disabled bool
		until    *time.Time
		release  bool
	}{
		{email: "due@example.test", status: "rate_limited", until: &past, release: true},
		{email: "boundary@example.test", status: "rate_limited", until: &now, release: true},
		{email: "future@example.test", status: "rate_limited", until: &future},
		{email: "paused@example.test", status: "rate_limited", disabled: true, until: &past},
		{email: "expired@example.test", status: "expired", until: &past},
		{email: "query-error@example.test", status: "error", until: &past},
		{email: "unknown-reset@example.test", status: "rate_limited"},
	}
	for _, test := range tests {
		if err := UpsertAccount(&Account{Email: test.email, Status: test.status, Disabled: test.disabled, CooldownUntil: test.until, LastError: "原状态原因", Failures: 2}); err != nil {
			t.Fatal(err)
		}
	}
	if err := ReleaseAccountCooldowns(now); err != nil {
		t.Fatal(err)
	}
	for _, test := range tests {
		t.Run(test.email, func(t *testing.T) {
			account := AccountByEmail(test.email)
			if account == nil {
				t.Fatal("冷却释放后账号未找到")
			}
			if test.release {
				if account.Status != "active" || account.CooldownUntil != nil || account.LastError != "" || account.Failures != 0 {
					t.Fatal("到期限流未恢复并清除对应原因")
				}
				return
			}
			if account.Status != test.status || account.Disabled != test.disabled || account.LastError != "原状态原因" || account.Failures != 2 {
				t.Fatal("释放冷却改变了不应恢复的账号状态")
			}
			if (account.CooldownUntil == nil) != (test.until == nil) || (test.until != nil && !account.CooldownUntil.Equal(*test.until)) {
				t.Fatal("释放冷却改变了尚未到期或需保留的期限")
			}
		})
	}
}

// 模拟读取旧快照后生成请求延长冷却，释放必须按数据库当前期限判断。
func TestReleaseAccountCooldownsPreservesExtendedDeadline(t *testing.T) {
	sessionTestDB(t)
	now := time.Now().UTC().Truncate(time.Second)
	past, extended := now.Add(-time.Minute), now.Add(2*time.Hour)
	email := "extended@example.test"
	if err := UpsertAccount(&Account{Email: email, Status: "rate_limited", CooldownUntil: &past}); err != nil {
		t.Fatal(err)
	}
	snapshot := AccountByEmail(email)
	if snapshot == nil || snapshot.CooldownUntil == nil || snapshot.CooldownUntil.After(now) {
		t.Fatal("未得到可模拟旧到期记录的快照")
	}
	if !UpdateAccount(email, func(account *Account) {
		account.CooldownUntil = &extended
		account.LastError = "后来生成再次返回429"
		account.Failures = 4
	}) {
		t.Fatal("未能写入后来延长的冷却")
	}
	if err := ReleaseAccountCooldowns(now); err != nil {
		t.Fatal(err)
	}
	account := AccountByEmail(email)
	if account == nil || account.Status != "rate_limited" || account.CooldownUntil == nil || !account.CooldownUntil.Equal(extended) || account.LastError != "后来生成再次返回429" || account.Failures != 4 {
		t.Fatal("旧快照释放覆盖了后来更晚的冷却期限")
	}
}
