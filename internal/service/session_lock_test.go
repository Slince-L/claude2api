package service

import (
	"context"
	"testing"
	"time"
)

// 独立请求占用账号时，持续会话必须能结束等待，不能拖住全局槽位。
func TestSessionAccountWaitCanCancel(t *testing.T) {
	account := &accountClient{}
	account.Lock()
	defer account.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	if err := lockSessionAccount(ctx, account); err == nil {
		account.Unlock()
		t.Fatal("已占用的账号锁不应被重复取得")
	}
}
