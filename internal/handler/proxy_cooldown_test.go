package handler

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"claude2api/internal/config"
	"claude2api/internal/repository"
)

// proxyCooldownTransport 保留反代的真实主站目标，以本地HTTP服务验证完整请求及响应处理。
type proxyCooldownTransport struct{ target *url.URL }

func (transport proxyCooldownTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	local := request.Clone(request.Context())
	local.URL.Scheme, local.URL.Host = transport.target.Scheme, transport.target.Host
	response, err := http.DefaultTransport.RoundTrip(local)
	if response != nil {
		response.Request = request
	}
	return response, err
}

// 镜像与兼容API共享持久冷却；第一次真实429完整透传，随后镜像请求不再触达上游。
func TestMirrorRateLimitStopsFollowingRequests(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.WriteFile("config.yaml", []byte("admin_password: mirror-cooldown-admin\ndelete_chat: false\n"), 0600); err != nil {
		t.Fatal(err)
	}
	config.Load()
	if err := repository.InitDB(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repository.CloseDB() })
	account := &repository.Account{Email: "mirror-cooldown@example.test", OrgUUID: "mirror-org", Status: "active", SubscriptionPlan: "claude_pro", Cookies: map[string]string{"sessionKey": "mirror-session"}}
	if err := repository.UpsertAccount(account); err != nil {
		t.Fatal(err)
	}
	reset := time.Now().UTC().Add(30 * time.Minute).Truncate(time.Second)
	body := fmt.Sprintf(`{"error":{"details":{"message_limit":{"type":"exceeded_limit","resetsAt":%d}}}}`, reset.Unix())
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/api/account" || !strings.Contains(r.Header.Get("Cookie"), "sessionKey=mirror-session") {
			t.Error("镜像没有使用所选账号向目标接口转发")
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(upstream.Close)
	target, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	originalProxy := newProxy
	newProxy = buildReverseProxy()
	newProxy.Transport = proxyCooldownTransport{target}
	t.Cleanup(func() { newProxy = originalProxy })
	request := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "http://mirror.example.test/api/account", nil)
		req.Header.Set("Authorization", "Bearer mirror-cooldown-admin")
		req.AddCookie(&http.Cookie{Name: "pool_acct", Value: account.Email})
		response := httptest.NewRecorder()
		ServeReverseProxy(response, req, true)
		return response
	}
	first := request()
	if first.Code != http.StatusTooManyRequests || first.Body.String() != body || calls.Load() != 1 {
		t.Fatalf("上游429没有完整透传：状态=%d 次数=%d 正文=%s", first.Code, calls.Load(), first.Body.String())
	}
	limited := repository.AccountByEmail(account.Email)
	if limited == nil || limited.Status != "rate_limited" || limited.CooldownUntil == nil || !limited.CooldownUntil.Equal(reset) || limited.Failures != 1 {
		t.Fatal("镜像上游429未写入与API共用的账号冷却")
	}
	second := request()
	if second.Code != http.StatusTooManyRequests || calls.Load() != 1 {
		t.Fatalf("冷却期间仍触发上游：状态=%d 次数=%d", second.Code, calls.Load())
	}
}
