package service

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

// 后台删chat也不能在明确429后连续重试，恢复信息须传给持锁调用方登记冷却。
func TestDeleteConversationRateLimitStopsRetries(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Retry-After", "600")
		w.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprint(w, `{"error":{"type":"rate_limit_error"}}`)
	}))
	defer server.Close()
	err := refusalFixtureClient(t, server.URL).DeleteConversation("cleanup-chat")
	limited := upstreamRateLimit(err)
	if calls != 1 || limited == nil || limited.UpstreamStage != "delete" || limited.RetryAt.IsZero() {
		t.Fatalf("删除限流被重试或丢失恢复信息：calls=%d err=%v", calls, err)
	}
}
