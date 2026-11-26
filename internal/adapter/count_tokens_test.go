package adapter

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"claude2api/internal/config"
	"claude2api/internal/middleware"
	"claude2api/internal/repository"
	"claude2api/internal/service"
	"claude2api/internal/utils"

	"github.com/gin-gonic/gin"
)

// 计数接口使用真实临时 SQLite 和 API Key 中间件，避免被网页 NoRoute 重定向。
func TestAnthropicCountTokensContract(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.WriteFile("config.yaml", []byte("admin_password: count-only-test-password\n"), 0600); err != nil {
		t.Fatal(err)
	}
	config.Load()
	if err := repository.InitDB(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repository.CloseDB() })
	key, err := repository.CreateAPIKey("计数接口测试", "count-only-test-key")
	if err != nil {
		t.Fatal(err)
	}
	old := runner
	runner = testRunner(func(string, service.Prompt, func(string)) (service.CompletionResult, error) {
		t.Error("计数接口不能发起模型生成")
		return service.CompletionResult{}, nil
	})
	t.Cleanup(func() { runner = old })
	engine := gin.New()
	api := engine.Group("/v1", middleware.APIKey())
	api.POST("/messages/count_tokens", AnthropicCountTokens)
	body := `{"model":"claude-haiku-5-5","system":"简短回答","messages":[{"role":"user","content":"查询天气"},{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"weather","input":{"city":"上海"}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"晴天"}]}],"tools":[{"name":"weather","description":"查询城市天气","input_schema":{"type":"object","properties":{"city":{"type":"string"}}}}]}`
	request := func(payload, value string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens?beta=true", strings.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		if value != "" {
			req.Header.Set("x-api-key", value)
		}
		recorder := httptest.NewRecorder()
		engine.ServeHTTP(recorder, req)
		return recorder
	}
	t.Run("需要认证", func(t *testing.T) {
		response := request(body, "")
		if response.Code != http.StatusUnauthorized || response.Header().Get("Location") != "" {
			t.Fatalf("应拒绝未认证调用，不能重定向：%d %s", response.Code, response.Body.String())
		}
	})
	t.Run("完整逻辑请求计数", func(t *testing.T) {
		response := request(body, key.Key)
		var result struct {
			InputTokens int `json:"input_tokens"`
		}
		if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &result) != nil || result.InputTokens != utils.EstimateRequestTokens([]byte(body)) {
			t.Fatalf("计数结果或 JSON 契约不一致：%d %s", response.Code, response.Body.String())
		}
		if !strings.HasPrefix(response.Header().Get("Content-Type"), "application/json") || response.Header().Get("Location") != "" {
			t.Fatal("合法请求应返回 JSON，不能重定向到网页")
		}
		if repository.CountAPILogs() != 0 {
			t.Fatal("计数不应产生生成调用日志")
		}
		usage, err := repository.LoadUsage(0, 0, "", "model", 0, 10)
		if err != nil || usage.Summary.Requests != 0 {
			t.Fatalf("计数不应写入计费用量：%+v %v", usage.Summary, err)
		}
	})
	t.Run("请求格式提示", func(t *testing.T) {
		for _, payload := range []string{`{`, `{"messages":[{"role":"user","content":"hi"}]}`, `{"model":"claude-test","messages":[]}`, `{"model":"claude-test","messages":[{"role":"user","content":{}}]}`} {
			response := request(payload, key.Key)
			if response.Code != http.StatusBadRequest {
				t.Fatalf("格式不正确应返回400：%d %s", response.Code, response.Body.String())
			}
		}
	})
}
