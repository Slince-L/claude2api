package adapter

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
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

	attach := func(key, headerSession, metadataSession, userID string) (*service.SessionInput, error) {
		envelope := map[string]any{"messages": []map[string]any{{"role": "user", "content": "hello"}}}
		if metadataSession != "" {
			identity, _ := json.Marshal(map[string]string{"device_id": "test-client", "session_id": metadataSession})
			envelope["metadata"] = map[string]string{"user_id": string(identity)}
		}
		raw, _ := json.Marshal(envelope)
		context, _ := gin.CreateTestContext(httptest.NewRecorder())
		context.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
		context.Request.Header.Set("x-api-key", key)
		context.Request.Header.Set("X-Ikun-User-Id", userID)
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

	first, err := attach(trusted.Key, "conversation-A", "conversation-A", "user-42")
	if err != nil || first == nil || first.Scope != "ikun-test" || first.UserID != "user-42" || first.ClientID != "conversation-A" {
		t.Fatalf("可信请求未建立正确会话身份：session=%+v err=%v", first, err)
	}
	second, err := attach(rotated.Key, "", "conversation-A", "user-42")
	if err != nil || second == nil || first.Scope != second.Scope || first.UserID != second.UserID || first.ClientID != second.ClientID {
		t.Fatalf("Key 轮换或 metadata 回退改变了逻辑会话：session=%+v err=%v", second, err)
	}
	ordinarySession, err := attach(ordinary.Key, "conversation-A", "conversation-A", "user-42")
	if err != nil || ordinarySession == nil || ordinarySession.Scope != "api-key" || ordinarySession.UserID != "key:"+strconv.FormatInt(ordinary.ID, 10) || ordinarySession.APIKeyID != strconv.FormatInt(ordinary.ID, 10) {
		t.Fatalf("普通 Key 应忽略自报用户头，在认证 Key 范围内隔离：session=%+v err=%v", ordinarySession, err)
	}
	fallback, err := attach(trusted.Key, "", "conversation-A", "")
	if err != nil || fallback == nil || fallback.Scope != "api-key" || fallback.UserID != "key:"+strconv.FormatInt(trusted.ID, 10) || fallback.APIKeyID != strconv.FormatInt(trusted.ID, 10) {
		t.Fatalf("缺少可信用户头时应按认证 Key 绑定：session=%+v err=%v", fallback, err)
	}
	if fallback.UserID == ordinarySession.UserID || fallback.Scope == first.Scope && fallback.UserID == first.UserID {
		t.Fatal("不同 Key 或可信用户不能串到相同会话范围")
	}
	implicit, err := attach(trusted.Key, "", "", "user-42")
	if err != nil || implicit == nil || implicit.ClientID != "" || implicit.InferenceScope == "" {
		t.Fatal("缺少会话 ID 时应在已认证用户范围内按已交付历史续接")
	}
	otherKey, err := attach(rotated.Key, "", "", "user-42")
	if err != nil || otherKey == nil || otherKey.InferenceScope == implicit.InferenceScope {
		t.Fatal("无会话 ID 的历史不能跨不同接入 Key 续接")
	}
	if session, err := attach(trusted.Key, "", "", ""); err != nil || session != nil {
		t.Fatal("共享网关 Key 缺少可验证用户时，不应自动关联历史")
	}
	if _, err := attach(trusted.Key, "conversation-A", "conversation-B", "user-42"); err == nil {
		t.Fatal("请求头与 metadata 的会话 ID 冲突必须被拒绝")
	}
	if session, err := attach("unregistered-key", "conversation-A", "conversation-A", "user-42"); err != nil || session != nil {
		t.Fatal("未认证的 Key 不能建立会话身份")
	}

	// 工具列表仍进入请求指纹，但只有 system 摘要决定是否需要从根恢复，增量渲染使用本轮配置。
	configured := func(system, tools string) *service.SessionInput {
		req := anthropicRequest{System: json.RawMessage(system), Tools: json.RawMessage(tools), Messages: []anthropicMessage{{Role: "user", Content: json.RawMessage(`"旧完整历史"`)}}}
		raw, _ := json.Marshal(req)
		context, _ := gin.CreateTestContext(httptest.NewRecorder())
		context.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
		context.Request.Header.Set("x-api-key", trusted.Key)
		context.Request.Header.Set("X-Claude-Code-Session-Id", "configuration-session")
		prompt := service.Prompt{RawRequest: raw}
		if err := attachAnthropicSession(context, req, &prompt); err != nil || prompt.Session == nil {
			t.Fatalf("未建立配置测试会话：%v", err)
		}
		return prompt.Session
	}
	initial := configured(`"按当前规则回答"`, `[{"name":"OldTool","input_schema":{"type":"object"}}]`)
	toolsChanged := configured(`"按当前规则回答"`, `[{"name":"CurrentTool","input_schema":{"type":"object"}}]`)
	systemChanged := configured(`"改用新规则回答"`, `[{"name":"CurrentTool","input_schema":{"type":"object"}}]`)
	if initial.ConfigHash == toolsChanged.ConfigHash || initial.SystemHash != toolsChanged.SystemHash || toolsChanged.SystemHash == systemChanged.SystemHash {
		t.Fatal("system 与 tools 配置变化未分别跟踪")
	}
	rendered, err := toolsChanged.Render(json.RawMessage(`[{"role":"user","content":"本轮增量"}]`))
	if err != nil || !strings.Contains(rendered, "按当前规则回答") || !strings.Contains(rendered, "CurrentTool") || !strings.Contains(rendered, "本轮增量") || strings.Contains(rendered, "OldTool") || strings.Contains(rendered, "旧完整历史") {
		t.Fatalf("增量渲染没有使用当前 system/tools：%q %v", rendered, err)
	}
}
