package service

import (
	"log/slog"
	"strings"
	"time"

	"claude2api/internal/config"
	"claude2api/internal/repository"
)

// PublicAccount 是前端账号视图。
type PublicAccount struct {
	ID               uint                      `json:"id"`
	Email            string                    `json:"email"`
	OrgUUID          string                    `json:"org_uuid"`
	Status           string                    `json:"status,omitempty"`
	SubscriptionPlan string                    `json:"subscription_plan"`
	CreatedAt        time.Time                 `json:"created_at"`
	UpdatedAt        time.Time                 `json:"updated_at"`
	HasSession       bool                      `json:"has_session"`
	Usage            *repository.AccountUsage  `json:"usage"`
	UsageUpdatedAt   *time.Time                `json:"usage_updated_at"`
	Models           []repository.AccountModel `json:"models"`
	ModelsUpdatedAt  *time.Time                `json:"models_updated_at"`
	Disabled         bool                      `json:"disabled"`
	CooldownUntil    *time.Time                `json:"cooldown_until,omitempty"`
	LastError        string                    `json:"last_error,omitempty"`
	Failures         int                       `json:"failures"`
	EgressProxyID    uint                      `json:"egress_proxy_id"`
}

func SessionKey(account *repository.Account) string {
	if account == nil || account.Cookies == nil {
		return ""
	}
	return account.Cookies["sessionKey"]
}

func AccountUsable(account *repository.Account) bool {
	return SessionKey(account) != "" && !account.Disabled && account.Status != "expired" &&
		(account.CooldownUntil == nil || !account.CooldownUntil.After(time.Now().UTC()))
}

func AccountByEmail(email string) *repository.Account {
	account := repository.AccountByEmail(email)
	if !AccountUsable(account) {
		return nil
	}
	return account
}

func PublicAccountView(account *repository.Account) *PublicAccount {
	if account == nil {
		return nil
	}
	return &PublicAccount{
		ID:               account.ID,
		Email:            account.Email,
		OrgUUID:          account.OrgUUID,
		Status:           account.Status,
		SubscriptionPlan: account.SubscriptionPlan,
		CreatedAt:        account.CreatedAt,
		UpdatedAt:        account.UpdatedAt,
		HasSession:       SessionKey(account) != "",
		Usage:            account.Usage,
		UsageUpdatedAt:   account.UsageUpdatedAt,
		Models:           AccountModels(account),
		ModelsUpdatedAt:  account.ModelsUpdatedAt,
		Disabled:         account.Disabled,
		CooldownUntil:    account.CooldownUntil,
		LastError:        account.LastError,
		Failures:         account.Failures,
		EgressProxyID:    account.EgressProxyID,
	}
}

// PublicAccounts 返回前端账号列表。
func PublicAccounts() []PublicAccount {
	src := repository.LoadAccounts()
	out := make([]PublicAccount, 0, len(src))
	for i := range src {
		out = append(out, *PublicAccountView(&src[i]))
	}
	return out
}

func StartAccountStatusMonitor() {
	go func() {
		last := time.Now()
		// 分段休眠：后台改巡检间隔后能在 30 秒内生效，而不是等满上一轮。
		for {
			time.Sleep(30 * time.Second)
			interval := time.Duration(config.Get().StatusCheckIntervalSeconds) * time.Second
			if time.Since(last) < interval {
				continue
			}
			last = time.Now()
			checkAccountStatuses()
		}
	}()
}

// persistSessionKey 在上游换发 sessionKey 时把它写回数据库，
// 让续期在重启后仍然生效。只有值真的变化才写，避免无谓落盘。
func persistSessionKey(email string, client *ClaudeAI, initialKey string) {
	latest, changed := client.LatestSessionKey(initialKey)
	if !changed {
		return
	}
	if latest == "" {
		return
	}
	repository.UpdateAccount(email, func(a *repository.Account) {
		if a.Cookies == nil {
			a.Cookies = map[string]string{}
		}
		a.Cookies["sessionKey"] = latest
	})
	slog.Info("[续期] 上游换发 sessionKey，已写回数据库", "email", email)
}

func RefreshAccount(email string) (*repository.Account, bool) {
	account := repository.AccountByEmail(email)
	sessionKey := SessionKey(account)
	if sessionKey == "" {
		return nil, false
	}

	var info *UserInfo
	proxy, err := ResolveAccountEgress(account)
	if err == nil {
		var client *ClaudeAI
		client, err = NewClaudeAI(sessionKey, proxy, email)
		if err == nil {
			defer client.client.CloseIdleConnections()
			info, err = client.GetUserInfo()
			persistSessionKey(account.Email, client, sessionKey)
		}
	}
	if repository.AccountByEmail(account.Email) == nil {
		return nil, false
	}
	if err != nil || info == nil || info.Email == "" {
		if err != nil && strings.Contains(err.Error(), "account_session_invalid") {
			if config.Get().RemoveInvalidAccount {
				repository.DeleteAccount(account.Email)
				slog.Warn("[账号刷新] 会话失效，已移除账号", "email", account.Email)
				return nil, true
			}
			repository.UpdateAccount(account.Email, func(a *repository.Account) {
				a.Status, a.LastError = "expired", "登录已失效，请重新导入 sessionKey"
				a.CooldownUntil = nil
				a.Failures++
			})
			return repository.AccountByEmail(account.Email), false
		}
		repository.UpdateAccount(account.Email, func(a *repository.Account) {
			a.Status, a.LastError = "error", "账号查询暂未完成，请稍后重试"
			until := time.Now().UTC().Add(30 * time.Second)
			a.CooldownUntil = &until
			a.Failures++
		})
		slog.Warn("[账号刷新] 查询失败，保留账号", "email", account.Email, "err", err)
		return repository.AccountByEmail(account.Email), false
	}

	repository.UpdateAccount(account.Email, func(a *repository.Account) {
		a.Email, a.OrgUUID = info.Email, info.OrgUUID
		// 登录查询不能证明生成额度已恢复；限流标记留到真正生成成功再解除。
		if a.Status != "rate_limited" {
			a.Status = "active"
			a.LastError, a.Failures = "", 0
		}
		// 手工验证登录成功不代表限流窗口已经恢复，保留仍有效的冷却。
		if a.CooldownUntil != nil && !a.CooldownUntil.After(time.Now().UTC()) {
			a.CooldownUntil = nil
		}
		a.SubscriptionPlan = info.SubscriptionPlan
		now := time.Now().UTC()
		a.Models, a.ModelsUpdatedAt = info.Models, &now
	})
	return repository.AccountByEmail(info.Email), false
}

// AccountModels 按套餐筛选目录；Free 仅开放 Sonnet 和 Haiku。
func AccountModels(account *repository.Account) []repository.AccountModel {
	models := []repository.AccountModel{}
	if account.SubscriptionPlan == "" {
		return models
	}
	for _, model := range account.Models {
		if account.SubscriptionPlan == "claude_free" && !strings.HasPrefix(model.ID, "claude-sonnet-") && !strings.HasPrefix(model.ID, "claude-haiku-") {
			continue
		}
		models = append(models, model)
	}
	return models
}

func AccountSupportsModel(account *repository.Account, model string) bool {
	base := strings.TrimSuffix(model, "-thinking")
	for _, available := range AccountModels(account) {
		if available.ID == base && (base == model || available.Thinking) {
			return true
		}
	}
	return false
}

// checkAccountStatuses 定期巡检全部账号：更新状态并同步上游换发的 sessionKey。
// 巡检本身走 /api/account，每次都会带 jar 完成握手，相当于周期性续期触发器。
func checkAccountStatuses() {
	for _, account := range repository.LoadAccounts() {
		if SessionKey(&account) == "" {
			continue
		}
		RefreshAccount(account.Email)
	}
}
