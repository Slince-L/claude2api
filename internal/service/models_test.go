package service

import (
	"encoding/json"
	"os"
	"testing"

	"claude2api/internal/repository"
)

func TestCapturedFreeAccountIsNotPaidChat(t *testing.T) {
	body, err := os.ReadFile("testdata/account_models.json")
	if err != nil {
		t.Fatal(err)
	}
	var account ClaudeAccount
	if err := json.Unmarshal(body, &account); err != nil {
		t.Fatal(err)
	}
	info := account.UserInfo()
	if info.OrgUUID != "" || info.SubscriptionPlan != "" || len(info.Models) != 0 {
		t.Fatalf("免费账号不能开放付费网页组织或模型：%+v", info)
	}
	stored := &repository.Account{SubscriptionPlan: info.SubscriptionPlan, Models: info.Models}
	if len(PublicAccountView(stored).Models) != 0 || AccountSupportsModel(stored, "claude-sonnet-4-6") {
		t.Fatal("免费账号的通用模型目录不能作为调度权限")
	}
}

func TestPaidChatPlanNames(t *testing.T) {
	for _, plan := range []string{"claude_pro", "pro", "claude_max", "max", "claude_ultra", "ultra", " Pro "} {
		if !PaidChatPlan(plan) {
			t.Errorf("未识别明确付费档位 %q", plan)
		}
	}
	for _, plan := range []string{"", "claude_free", "api_individual", "claude_team", "claude_enterprise", "claude_pro_trial", "professional", "claude_max_5x", "max-20x", "ultra-preview"} {
		if PaidChatPlan(plan) {
			t.Errorf("不应推断未确认档位 %q", plan)
		}
	}
}

func TestUserInfoSelectsPaidChatOrganization(t *testing.T) {
	organization := func(id, plan string, capabilities ...string) map[string]any {
		return map[string]any{
			"uuid": id, "analytics_subscription_plan": plan, "capabilities": capabilities,
			"claude_ai_bootstrap_models_config": []map[string]any{
				{"model": "claude-sonnet-5-5", "name": "Sonnet", "paprika_modes": []string{"extended"}, "hard_limit": 950000},
				{"model": "claude-haiku-5-5", "name": "Haiku", "hard_limit": 190000},
				{"model": "claude-opus-4-5-20251101", "inactive": true},
			},
		}
	}
	apiOrganization := organization("api-org", "api_individual", "api", "api_individual")
	// Pro 已有真实组织证据；Max、Ultra 仅验证明确字段的解析规则，不代表已完成真实账号验收。
	tests := []struct {
		name          string
		organizations []map[string]any
		wantOrg       string
		wantPlan      string
	}{
		{name: "API组织排前", organizations: []map[string]any{apiOrganization, organization("pro-org", "claude_pro", "claude_pro", "chat")}, wantOrg: "pro-org", wantPlan: "claude_pro"},
		{name: "Max网页组织", organizations: []map[string]any{organization("max-org", "claude_max", "chat")}, wantOrg: "max-org", wantPlan: "claude_max"},
		{name: "Ultra网页组织", organizations: []map[string]any{organization("ultra-org", "claude_ultra", "chat")}, wantOrg: "ultra-org", wantPlan: "claude_ultra"},
		{name: "付费但无chat能力", organizations: []map[string]any{organization("pro-org", "claude_pro", "api")}},
		{name: "免费组织有chat", organizations: []map[string]any{organization("free-org", "claude_free", "chat")}},
		{name: "组织标识缺失", organizations: []map[string]any{organization("", "claude_pro", "chat")}},
		{name: "只有API组织", organizations: []map[string]any{apiOrganization}},
		{name: "没有组织"},
		{name: "多匹配保留首个合格组织", organizations: []map[string]any{apiOrganization, organization("pro-org", "claude_pro", "chat"), organization("max-org", "claude_max", "chat")}, wantOrg: "pro-org", wantPlan: "claude_pro"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			memberships := make([]map[string]any, 0, len(test.organizations))
			for _, org := range test.organizations {
				memberships = append(memberships, map[string]any{"organization": org})
			}
			body, err := json.Marshal(map[string]any{"email_address": "account@example.test", "memberships": memberships})
			if err != nil {
				t.Fatal(err)
			}
			var account ClaudeAccount
			if err := json.Unmarshal(body, &account); err != nil {
				t.Fatal(err)
			}
			info := account.UserInfo()
			if info.Email != "account@example.test" || info.OrgUUID != test.wantOrg || info.SubscriptionPlan != test.wantPlan {
				t.Fatalf("组织选择与预期不符：%+v", info)
			}
			if test.wantOrg == "" {
				if len(info.Models) != 0 {
					t.Fatal("无合格组织时不应开放通用模型目录")
				}
				return
			}
			if len(info.Models) != 2 || info.Models[0].ID != "claude-sonnet-5-5" || !info.Models[0].Thinking || info.Models[0].ContextWindow != 950000 || info.Models[1].Thinking {
				t.Fatalf("模型目录应来自选中组织并排除停用模型：%+v", info.Models)
			}
			stored := &repository.Account{SubscriptionPlan: info.SubscriptionPlan, Models: info.Models}
			if !AccountSupportsModel(stored, "claude-sonnet-5-5-thinking") || AccountSupportsModel(stored, "claude-haiku-5-5-thinking") || AccountSupportsModel(stored, "claude-opus-4-5-20251101") {
				t.Fatal("模型思考能力或停用状态筛选不符")
			}
		})
	}
}
