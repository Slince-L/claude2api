package service

import (
	"testing"
	"time"

	"claude2api/internal/repository"
)

// 暂停、失效和有效冷却不得进入选号；冷却到期后允许重新探测。
func TestAccountUsableRuntimeState(t *testing.T) {
	account := &repository.Account{ID: 7, OrgUUID: "test-org", SubscriptionPlan: "claude_pro", Cookies: map[string]string{"sessionKey": "test-key"}, Status: "active"}
	if !AccountUsable(account) {
		t.Fatal("正常账号应可用")
	}
	account.Disabled = true
	if AccountUsable(account) {
		t.Fatal("暂停账号仍可选号")
	}
	account.Disabled = false
	future := time.Now().Add(time.Minute)
	account.CooldownUntil = &future
	if AccountUsable(account) {
		t.Fatal("冷却账号仍可选号")
	}
	past := time.Now().Add(-time.Minute)
	account.CooldownUntil = &past
	if !AccountUsable(account) {
		t.Fatal("冷却到期后未恢复候选资格")
	}
	account.Status = "expired"
	if AccountUsable(account) {
		t.Fatal("失效账号仍可选号")
	}
	view := PublicAccountView(account)
	if view.ID != 7 || view.CooldownUntil == nil {
		t.Fatal("后台状态缺少运行时字段")
	}
}
