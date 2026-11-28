package service

import (
	"fmt"
	"time"

	"claude2api/internal/config"
	"claude2api/internal/repository"
)

// ImportAccount 查询待导入凭据的组织，在同一账号锁内更新登录与目录，保留已有冷却。
func ImportAccount(key string) (*repository.Account, error) {
	proxy := config.Get().Proxy
	// 已存凭据重导入时沿用已绑定出口；新凭据查询邮箱前尚无法确认账号，使用全局出口。
	for _, account := range repository.LoadAccounts() {
		if account.EgressProxyID == 0 || SessionKey(&account) != key {
			continue
		}
		var err error
		proxy, err = ResolveAccountEgress(&account)
		if err != nil {
			return nil, err
		}
		break
	}
	client, err := NewClaudeAI(key, proxy, key)
	if err != nil {
		return nil, err
	}
	defer client.client.CloseIdleConnections()
	info, err := client.GetUserInfo()
	if err != nil {
		if upstreamRateLimit(err) != nil {
			// 查询未返回邮箱时，只能将429归属到仍使用同一凭据的已知账号。
			for _, account := range repository.LoadAccounts() {
				if SessionKey(&account) != key {
					continue
				}
				lease := clientFor(&account, proxy)
				lease.Lock()
				if current := repository.AccountByID(account.ID); SessionKey(current) == key {
					if saveErr := coolAccount(current, lease, err); saveErr != nil {
						err = saveErr
					}
				}
				lease.Unlock()
			}
		}
		return nil, err
	}
	if info == nil || info.Email == "" {
		return nil, fmt.Errorf("账号查询没有返回邮箱，请核对登录凭据")
	}
	latest, _ := client.LatestSessionKey(key)
	now := time.Now().UTC()
	account := &repository.Account{Email: info.Email, OrgUUID: info.OrgUUID, Cookies: map[string]string{"sessionKey": latest}, Status: "active", SubscriptionPlan: info.SubscriptionPlan, Models: info.Models, ModelsUpdatedAt: &now}
	lease := clientFor(account, proxy)
	lease.Lock()
	defer lease.Unlock()
	// 查询可在锁外进行，但最终替换必须等待旧生成或刷新完成，避免旧续期覆盖新凭据。
	if err := repository.UpsertAccount(account); err != nil {
		return nil, fmt.Errorf("账号暂未保存，请检查数据库: %w", err)
	}
	return repository.AccountByEmail(info.Email), nil
}
