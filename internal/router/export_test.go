package router

import (
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"

	"claude2api/internal/config"
	"claude2api/internal/middleware"
	"claude2api/internal/repository"

	"github.com/gin-gonic/gin"
)

// TestAccountExport 验证真实管理路由的二次密码校验、导出内容及只读边界。
func TestAccountExport(t *testing.T) {
	t.Chdir(t.TempDir())
	const password = "export-test-admin"
	if err := os.WriteFile("config.example.yaml", []byte("admin_password: "+password+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	config.Load()
	if err := repository.InitDB(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := repository.CloseDB(); err != nil {
			t.Error(err)
		}
	})
	poolKey, err := repository.CreateAPIKey("导出权限测试", "export-test-pool")
	if err != nil {
		t.Fatal(err)
	}
	gin.SetMode(gin.TestMode)
	router := NewMainEngine()
	request := func(method, path, credential, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if credential != "" {
			req.AddCookie(&http.Cookie{Name: middleware.AuthCookieName, Value: credential})
		}
		response := httptest.NewRecorder()
		router.ServeHTTP(response, req)
		return response
	}
	if response := request(http.MethodPost, "/api/accounts/export", password, `{"password":"export-test-admin"}`); response.Code != http.StatusBadRequest {
		t.Fatalf("空账号池应提示没有可导出的凭据，得到 %d", response.Code)
	}
	for _, account := range []repository.Account{
		{Email: "active@example.test", Status: "active", Cookies: map[string]string{"sessionKey": "export-active"}},
		{Email: "expired@example.test", Status: "expired", Cookies: map[string]string{"sessionKey": "export-expired"}},
		{Email: "paused@example.test", Status: "active", Disabled: true, Cookies: map[string]string{"sessionKey": "export-paused"}},
		{Email: "cooldown@example.test", Status: "rate_limited", Cookies: map[string]string{"sessionKey": "export-cooldown"}},
		{Email: "empty@example.test", Status: "unknown"},
	} {
		if err := repository.UpsertAccount(&account); err != nil {
			t.Fatal(err)
		}
	}
	before := repository.LoadAccounts()
	for _, test := range []struct {
		name, credential, body string
		status                 int
	}{
		{"未登录", "", `{"password":"export-test-admin"}`, http.StatusUnauthorized},
		{"号池凭据", poolKey.Key, `{"password":"export-test-admin"}`, http.StatusUnauthorized},
		{"只有管理登录态", password, `{}`, http.StatusForbidden},
		{"空白密码", password, `{"password":"  "}`, http.StatusForbidden},
		{"密码不匹配", password, `{"password":"incorrect"}`, http.StatusForbidden},
		{"用号池密钥代替密码", password, `{"password":"export-test-pool"}`, http.StatusForbidden},
		{"请求格式不完整", password, `{`, http.StatusBadRequest},
		{"正确密码", password, `{"password":"export-test-admin"}`, http.StatusOK},
	} {
		t.Run(test.name, func(t *testing.T) {
			response := request(http.MethodPost, "/api/accounts/export", test.credential, test.body)
			if response.Code != test.status {
				t.Fatalf("预期状态 %d，得到 %d", test.status, response.Code)
			}
			if test.status != http.StatusOK {
				if strings.Contains(response.Body.String(), "export-active") || response.Header().Get("Content-Disposition") != "" {
					t.Fatal("校验未通过时不应返回凭据或下载响应头")
				}
				return
			}
			if response.Body.String() != "active@example.test——export-active\nexpired@example.test——export-expired\npaused@example.test——export-paused\ncooldown@example.test——export-cooldown\n" {
				t.Fatal("应按账号顺序以“邮箱——sessionKey”格式导出，包括暂停和失效账号")
			}
			if response.Header().Get("Cache-Control") != "no-store" || response.Header().Get("Content-Type") != "text/plain; charset=utf-8" || response.Header().Get("Content-Disposition") != `attachment; filename="sessionKeys.txt"` {
				t.Fatal("导出必须返回禁止缓存的 TXT 附件")
			}
		})
	}
	response := request(http.MethodGet, "/api/accounts", password, "")
	if response.Code != http.StatusOK || strings.Contains(response.Body.String(), "export-active") || strings.Contains(response.Body.String(), "sessionKey") {
		t.Fatal("普通账号列表应保持可用且不泄露 sessionKey")
	}
	if !reflect.DeepEqual(before, repository.LoadAccounts()) {
		t.Fatal("导出不应修改任何账号记录")
	}
}
