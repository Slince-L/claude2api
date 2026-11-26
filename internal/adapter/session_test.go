package adapter

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"claude2api/internal/config"
	"claude2api/internal/repository"
	"claude2api/internal/service"
	"github.com/gin-gonic/gin"
)

func TestAttachAnthropicSessionTrustedIdentity(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.WriteFile("config.yaml", []byte("admin_password: test-only-password\nsession_enabled: true\n"), 0600); err != nil {
		t.Fatal(err)
	}
	config.Load()
	if err := repository.InitDB(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repository.CloseDB() })
	trusted, err := repository.CreateAPIKey("网关测试一", "trusted-test-one")
	if err != nil {
		t.Fatal(err)
	}
	rotated, err := repository.CreateAPIKey("网关测试二", "trusted-test-two")
	if err != nil {
		t.Fatal(err)
	}
	ordinary, err := repository.CreateAPIKey("普通测试", "ordinary-test")
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []repository.APIKey{trusted, rotated} {
		if err := repository.UpdateAPIKeyGateway(key.ID, "ikun-test", true); err != nil {
			t.Fatal(err)
		}
	}

	attach := func(key, headerSession, metadataSession string) (*service.SessionInput, error) {
		envelope := map[string]any{"messages": []map[string]any{{"role": "user", "content": "hello"}}}
		if metadataSession != "" {
			identity, _ := json.Marshal(map[string]string{"device_id": "test-client", "session_id": metadataSession})
			envelope["metadata"] = map[string]string{"user_id": string(identity)}
		}
		raw, _ := json.Marshal(envelope)
		context, _ := gin.CreateTestContext(httptest.NewRecorder())
		context.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
		context.Request.Header.Set("x-api-key", key)
		context.Request.Header.Set("X-Ikun-User-Id", "user-42")
		auditKeyID := "17"
		if key == rotated.Key {
			auditKeyID = "18"
		}
		context.Request.Header.Set("X-Ikun-Api-Key-Id", auditKeyID)
		context.Request.Header.Set("X-Claude-Code-Session-Id", headerSession)
		prompt := service.Prompt{RawRequest: raw}
		err := attachAnthropicSession(context, anthropicRequest{}, &prompt)
		return prompt.Session, err
	}

	first, err := attach(trusted.Key, "conversation-A", "conversation-A")
	if err != nil || first == nil || first.Scope != "ikun-test" || first.UserID != "user-42" || first.ClientID != "conversation-A" {
		t.Fatalf("可信请求未建立正确会话身份：session=%+v err=%v", first, err)
	}
	second, err := attach(rotated.Key, "", "conversation-A")
	if err != nil || second == nil || first.Scope != second.Scope || first.UserID != second.UserID || first.ClientID != second.ClientID {
		t.Fatalf("Key 轮换或 metadata 回退改变了逻辑会话：session=%+v err=%v", second, err)
	}
	if session, err := attach(ordinary.Key, "conversation-A", "conversation-A"); err != nil || session != nil {
		t.Fatal("普通 Key 不能借声明用户头进入有状态会话")
	}
	if session, err := attach(trusted.Key, "", ""); err != nil || session != nil {
		t.Fatal("缺少会话 ID 应继续使用独立请求模式")
	}
	if _, err := attach(trusted.Key, "conversation-A", "conversation-B"); err == nil {
		t.Fatal("请求头与 metadata 的会话 ID 冲突必须被拒绝")
	}
}
