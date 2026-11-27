package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"claude2api/internal/config"
	"claude2api/internal/middleware"
	"claude2api/internal/repository"

	"github.com/gin-gonic/gin"
)

// 管理接口使用真实临时 SQLite，覆盖权限、正文隔离与必要状态变更。
func TestSessionAdministration(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.WriteFile("config.example.yaml", []byte("admin_password: local-session-admin\n"), 0600); err != nil {
		t.Fatal(err)
	}
	config.Load()
	if err := repository.InitDB(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repository.CloseDB() })
	account := &repository.Account{Email: "session-test@example.com", Status: "active", Cookies: map[string]string{"sessionKey": "local-session-placeholder"}}
	if err := repository.UpsertAccount(account); err != nil {
		t.Fatal(err)
	}
	session := &repository.ConversationSession{
		Scope: "test-gateway", UserID: "user-A", ClientSessionID: "chat-A", AccountID: account.ID,
		AccountEmail: account.Email, ConversationUUID: "web-chat-A", Model: "claude-haiku-test", State: "active",
		History:      json.RawMessage(`[{"role":"user","content":"private-conversation-content"}]`),
		LastResponse: json.RawMessage(`{"content":"private-response-content"}`),
		LastUsedAt:   time.Now().UTC(), ExpiresAt: time.Now().UTC().Add(time.Hour),
	}
	if err := repository.SaveSession(session); err != nil {
		t.Fatal(err)
	}
	checkpoint, err := repository.SaveSessionHistory(session.ID, []json.RawMessage{json.RawMessage(`{"role":"assistant","content":"private-checkpoint-content"}`)})
	if err != nil {
		t.Fatal(err)
	}
	if err := repository.SaveSessionTurn(&repository.SessionTurn{SessionID: session.ID, Generation: session.Generation, OutputHeadID: checkpoint.ID, AssistantUUID: "web-assistant-A", Status: "completed", ReplayOutput: "private-replay-content"}); err != nil {
		t.Fatal(err)
	}
	key, err := repository.CreateAPIKey("test-key", "local-bridge-key")
	if err != nil {
		t.Fatal(err)
	}
	router := gin.New()
	admin := router.Group("/api", middleware.AdminAuth())
	admin.GET("/sessions", AdminSessions)
	admin.GET("/sessions/:id", AdminSessionDetail)
	admin.POST("/sessions/:id/reset", AdminSessionReset)
	admin.POST("/sessions/:id/close", AdminSessionClose)
	admin.POST("/accounts/state", AdminAccountState)
	admin.POST("/keys/:id/gateway", AdminKeyGateway)
	request := func(method, path, body string, authorized bool) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if authorized {
			req.Header.Set("Authorization", "Bearer local-session-admin")
		}
		response := httptest.NewRecorder()
		router.ServeHTTP(response, req)
		return response
	}
	if response := request(http.MethodGet, "/api/sessions", "", false); response.Code != http.StatusUnauthorized {
		t.Fatalf("未登录不能读取会话列表，得到 %d", response.Code)
	}
	for _, path := range []string{"/api/sessions", "/api/sessions/1"} {
		response := request(http.MethodGet, path, "", true)
		if response.Code != http.StatusOK || strings.Contains(response.Body.String(), "private-") || strings.Contains(response.Body.String(), "local-bridge-key") {
			t.Fatalf("会话管理应只返回元数据：%d %s", response.Code, response.Body.String())
		}
		if path == "/api/sessions/1" && !strings.Contains(response.Body.String(), `"checkpoint_count":1`) {
			t.Fatalf("详情缺少当前绑定的续聊检查点数量：%s", response.Body.String())
		}
	}
	for _, action := range []struct{ path, state string }{{"reset", "needs_rebuild"}, {"close", "closed"}} {
		response := request(http.MethodPost, "/api/sessions/1/"+action.path, `{}`, true)
		updated, err := repository.SessionByID(session.ID)
		if response.Code != http.StatusOK || err != nil || updated.State != action.state || string(updated.History) != string(session.History) || updated.AccountID != account.ID || updated.ConversationUUID != "web-chat-A" {
			t.Fatalf("后台操作不能丢失恢复历史：%d %+v %v", response.Code, updated, err)
		}
	}
	if response := request(http.MethodPost, "/api/sessions/1/reset", `{}`, true); response.Code != http.StatusConflict {
		t.Fatalf("已结束的session不能通过核对操作重新启用：%d %s", response.Code, response.Body.String())
	}
	response := request(http.MethodPost, "/api/accounts/state", `{"email":"session-test@example.com","disabled":true}`, true)
	if response.Code != http.StatusOK || !repository.AccountByEmail(account.Email).Disabled {
		t.Fatalf("暂停账号未持久保存：%d %s", response.Code, response.Body.String())
	}
	response = request(http.MethodPost, "/api/keys/1/gateway", `{"gateway_namespace":"ikun-test","trusted_identity":true}`, true)
	storedKey := repository.APIKeyByValue(key.Key)
	if response.Code != http.StatusOK || storedKey == nil || storedKey.GatewayNamespace != "ikun-test" || !storedKey.TrustedIdentity {
		t.Fatalf("网关身份配置未保存：%d %+v", response.Code, storedKey)
	}
}
