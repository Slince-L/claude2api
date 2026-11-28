package service

import (
	"claude2api/internal/config"
	"claude2api/internal/repository"
)

// WithAccountRequest 在稳定账号锁内复核并执行镜像请求；回调返回真实上游429时先登记冷却再释放锁。
func WithAccountRequest(email string, run func(*repository.Account) error) error {
	releaseAccountCooldowns()
	account := repository.AccountByEmail(email)
	if !AccountUsable(account) {
		return sessionError(429, "账号正在冷却或暂不可用，请等待恢复")
	}
	proxy := config.Get().Proxy
	lease := clientFor(account, proxy)
	lease.Lock()
	defer lease.Unlock()
	// 镜像传输层按当前账号选择出口，这里只复核资格，不创建生成请求的客户端。
	current, err := checkLockedAccount(lease, account.ID, "")
	if err != nil {
		return err
	}
	err = run(current)
	if upstreamRateLimit(err) != nil {
		if saveErr := coolAccount(current, lease, err); saveErr != nil {
			return &CompletionError{StatusCode: 503, Err: saveErr}
		}
	}
	return err
}

// AccountRateLimitError 将镜像实际收到的429正文及 Retry-After 转为共用冷却信息，本地拒绝不能调用此入口。
func AccountRateLimitError(body []byte, retryAfter string) error {
	return upstreamHTTPError("mirror", 429, body, retryAfter, "网页镜像上游返回429，账号暂时进入冷却")
}
