package router

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"claude2api/internal/config"
	"claude2api/internal/repository"
	"claude2api/internal/service"
)

func TestEgressAdministration(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.WriteFile("config.yaml", []byte("admin_password: egress-test-admin\nproxy: http://global.example.test:8080\n"), 0600); err != nil {
		t.Fatal(err)
	}
	config.Load()
	if err := repository.InitDB(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repository.CloseDB() })
	account := repository.Account{Email: "egress-account@example.test"}
	if err := repository.UpsertAccount(&account); err != nil {
		t.Fatal(err)
	}
	engine := NewMainEngine()
	call := func(method, path, body string, status int, admin bool) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if admin {
			req.Header.Set("Authorization", "Bearer egress-test-admin")
		}
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, req)
		if w.Code != status {
			t.Fatalf("%s %s：状态 = %d，期望 %d：%s", method, path, w.Code, status, w.Body.String())
		}
		return w
	}
	call(http.MethodGet, "/api/egress", "", http.StatusUnauthorized, false)
	call(http.MethodPost, "/api/egress", `{"name":"拒绝带路径","url":"http://proxy.example.test:8080/unexpected"}`, http.StatusBadRequest, true)
	secretURL := "socks5://test-private-user:test-private-secret@proxy.example.test:1080"
	created := call(http.MethodPost, "/api/egress", fmt.Sprintf(`{"name":"测试出口","url":%q}`, secretURL), http.StatusOK, true)
	var proxy struct {
		ID uint `json:"id"`
	}
	if err := json.Unmarshal(created.Body.Bytes(), &proxy); err != nil || proxy.ID == 0 {
		t.Fatalf("未返回出口 ID：%v", err)
	}
	path := fmt.Sprintf("/api/egress/%d", proxy.ID)
	call(http.MethodPut, "/api/accounts/egress", fmt.Sprintf(`{"account_id":%d,"egress_proxy_id":%d}`, account.ID, proxy.ID), http.StatusOK, true)
	list := call(http.MethodGet, "/api/egress", "", http.StatusOK, true).Body.String()
	if !strings.Contains(list, `"account_count":1`) || !strings.Contains(list, "socks5://proxy.example.test:1080") || strings.Contains(list, "test-private-") {
		t.Fatalf("出口列表绑定数不正确或泄露了代理凭据：%s", list)
	}
	if found := repository.AccountByID(account.ID); found == nil || found.EgressProxyID != proxy.ID {
		t.Fatal("账号绑定未持久化")
	}
	call(http.MethodPut, path, `{"name":"新名称"}`, http.StatusOK, true)
	if url, err := service.ResolveAccountEgress(repository.AccountByID(account.ID)); err != nil || url != secretURL {
		t.Fatal("仅修改名称时应保留原地址和凭据", err)
	}
	call(http.MethodDelete, path, "", http.StatusConflict, true)
	call(http.MethodPut, "/api/accounts/egress", fmt.Sprintf(`{"account_id":%d,"egress_proxy_id":0}`, account.ID), http.StatusOK, true)
	call(http.MethodDelete, path, "", http.StatusNoContent, true)
	if url, err := service.ResolveAccountEgress(repository.AccountByID(account.ID)); err != nil || url != "http://global.example.test:8080" {
		t.Fatal("解绑后应继承全局出口", err)
	}
	if _, err := service.ResolveAccountEgress(&repository.Account{EgressProxyID: proxy.ID}); err == nil {
		t.Fatal("明确配置的出口丢失时不能退回直连或全局代理")
	}
}
