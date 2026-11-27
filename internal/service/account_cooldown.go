package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"claude2api/internal/repository"
)

var errNoChatSubscription = errors.New("未找到可用于网页聊天的 Pro、Max 或 Ultra 订阅组织，请核对账号订阅")

// upstreamHTTPError 保留上游请求阶段；只有真实429能够触发账号冷却。
func upstreamHTTPError(stage string, status int, body []byte, retryAfter, message string) *CompletionError {
	err := &CompletionError{StatusCode: status, UpstreamStage: stage, Err: errors.New(message)}
	if status == 429 {
		err.RetryAt = rateLimitUntil(body, retryAfter, time.Now().UTC())
		err.RetryAfterSeconds = retryAfterSeconds(retryAfter)
	}
	return err
}

func upstreamRateLimit(err error) *CompletionError {
	var upstream *CompletionError
	if errors.As(err, &upstream) && upstream.StatusCode == 429 && upstream.UpstreamStage != "" {
		return upstream
	}
	return nil
}

// coolAccount 必须在账号锁内调用，先禁止本进程分配，再落盘，最后才能解锁。
func coolAccount(account *repository.Account, lease *accountClient, err error) error {
	upstream := upstreamRateLimit(err)
	if upstream == nil {
		return nil
	}
	until := upstream.RetryAt
	if until.IsZero() {
		until = time.Now().UTC().Add(defaultRateLimitCooldown)
	}
	if until.After(lease.blockedUntil) {
		lease.blockedUntil = until
	}
	lease.ready = false
	if !repository.UpdateAccount(account.Email, func(a *repository.Account) {
		if a.CooldownUntil != nil && a.CooldownUntil.After(until) {
			until = *a.CooldownUntil
		}
		if a.Status != "expired" {
			a.Status = "rate_limited"
		}
		a.CooldownUntil = &until
		a.LastError = err.Error()
		a.Failures++
	}) {
		return fmt.Errorf("账号冷却尚未保存，本进程已暂停分配该账号，请检查数据库: %w", err)
	}
	lease.blockedUntil = until
	slog.Warn("[账号冷却] 上游429，暂停分配", "account_id", account.ID, "stage", upstream.UpstreamStage, "until", until)
	return nil
}

// releaseAccountCooldowns 使用数据库条件更新，不能用旧快照覆盖新的冷却期限。
func releaseAccountCooldowns() {
	if err := repository.ReleaseAccountCooldowns(time.Now().UTC()); err != nil {
		slog.Error("[账号冷却] 到期释放暂未完成", "err", err)
	}
}

// normalizeAccountCooldowns 仅修复旧版限流但缺少截止时间的记录，不在每次查询时延长。
func normalizeAccountCooldowns() {
	now := time.Now().UTC()
	for _, account := range repository.LoadAccounts() {
		if account.Status != "rate_limited" || account.CooldownUntil != nil {
			continue
		}
		// 旧错误在固定前缀后保存了完整JSON；仅兼容合法JSON，不扫描任意错误文案猜时间。
		var until time.Time
		if start := strings.IndexByte(account.LastError, '{'); start >= 0 {
			raw := []byte(account.LastError[start:])
			if json.Valid(raw) {
				until = explicitRateLimitReset(raw, time.Unix(0, 0))
			}
		}
		if account.Usage != nil {
			raw, _ := json.Marshal(account.Usage)
			if captured := explicitRateLimitReset(raw, time.Unix(0, 0)); captured.After(until) {
				until = captured
			}
		}
		if until.IsZero() {
			until = now.Add(defaultRateLimitCooldown)
		}
		repository.UpdateAccount(account.Email, func(a *repository.Account) {
			if a.Status == "rate_limited" && a.CooldownUntil == nil {
				a.CooldownUntil = &until
			}
		})
	}
	releaseAccountCooldowns()
}
