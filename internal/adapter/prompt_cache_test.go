package adapter

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"claude2api/internal/config"
	"claude2api/internal/repository"
	"claude2api/internal/service"
	"github.com/gin-gonic/gin"
)

func TestSimulatedCachePrefixesAndExpiry(t *testing.T) {
	cache := newPromptCache(8)
	seed := []string{"key-1", "chat-A", "model"}
	first := json.RawMessage(`{"system":[{"type":"text","text":"Stable configured instructions here","cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":"first question"}]}`)
	next := json.RawMessage(`{"system":[{"type":"text","text":"Stable configured instructions here"}],"messages":[{"role":"user","content":"first question"},{"role":"assistant","content":"first answer"},{"role":"user","content":"second question"}],"cache_control":{"type":"ephemeral"}}`)
	now := time.Unix(1800000000, 0)
	if read, written := cache.measure(buildCachePrefixes(seed, first), 100, now); read != 0 || written <= 0 {
		t.Fatalf("首轮只记录缓存创建：读取=%d 创建=%d", read, written)
	}
	if read, written := cache.measure(buildCachePrefixes(seed, next), 100, now.Add(time.Minute)); read <= 0 || written <= 0 || read+written > 100 {
		t.Fatalf("缓存标记移动应读取旧前缀并登记新增：读取=%d 创建=%d", read, written)
	}
	if read, _ := cache.measure(buildCachePrefixes([]string{"key-2", "chat-A", "model"}, next), 100, now.Add(time.Minute)); read != 0 {
		t.Fatal("缓存不能跨接入方命中")
	}
	if read, written := cache.measure(buildCachePrefixes(seed, next), 100, now.Add(7*time.Minute)); read != 0 || written <= 0 {
		t.Fatalf("TTL 到期后应重新创建，读取=%d 创建=%d", read, written)
	}
	if read, written := cache.measure(buildCachePrefixes(seed, json.RawMessage(`{"messages":[{"role":"user","content":"no cache hint"}]}`)), 100, now); read+written != 0 {
		t.Fatal("没有缓存提示时不应编造缓存用量")
	}
}

func TestSimulatedCachePreservesMinimumNormalInput(t *testing.T) {
	cache := newPromptCache(8)
	raw := json.RawMessage(`{"messages":[{"role":"user","content":"workspace request"}],"cache_control":{"type":"ephemeral"}}`)
	prefixes := buildCachePrefixes([]string{"key", "chat", "model"}, raw)
	total := prefixes[len(prefixes)-1].tokens
	now := time.Now()
	if read, written := cache.measure(prefixes, total, now); read != 0 || written != total-2 {
		t.Fatalf("全部前缀创建时应保留 2 Token 普通输入：读取=%d 创建=%d", read, written)
	}
	if read, written := cache.measure(prefixes, total, now); read != total-2 || written != 0 {
		t.Fatalf("全部前缀命中时应保留 2 Token 普通输入：读取=%d 创建=%d", read, written)
	}
	if read, written := cache.measure(prefixes, total+1, now); read != total-1 || written != 0 {
		t.Fatalf("普通输入只剩 1 Token 时应从命中量划回 1 Token：读取=%d 创建=%d", read, written)
	}
	for _, normalInput := range []int{2, 5} {
		if read, written := cache.measure(prefixes, total+normalInput, now); read != total || written != 0 {
			t.Fatalf("已有 %d Token 普通输入时应保留原拆分：读取=%d 创建=%d", normalInput, read, written)
		}
	}
	if read, written := cache.measure(prefixes, 1, now); read+written != 0 {
		t.Fatalf("总输入只有 1 Token 时应全部留给普通输入：读取=%d 创建=%d", read, written)
	}
}

func TestMessagesSimulatedCacheAppliesMinimumToSavedUsage(t *testing.T) {
	usage := repository.TextUsage{
		InputTokens: 100, OutputTokens: 5, CacheCreationInputTokens: 9, CacheReadInputTokens: 90,
		CacheUsageSource: "simulated",
	}
	wire := anthropicUsage(usage, true)
	if wire["input_tokens"] != 2 || wire["cache_creation_input_tokens"] != 8 || wire["cache_read_input_tokens"] != 90 || wire["output_tokens"] != 5 {
		t.Fatalf("旧快照应优先从缓存创建划回 1 Token：%v", wire)
	}
	wire = anthropicUsage(repository.TextUsage{InputTokens: 1}, false)
	if wire["input_tokens"] != 1 {
		t.Fatalf("关闭模拟缓存时应保留普通输入估算：%v", wire)
	}
}

func TestMessagesSimulatedCacheUsesSameWireAndLogTotals(t *testing.T) {
	heartbeatTestDB(t)
	config.Update(map[string]any{"simulate_prompt_cache": true})
	t.Cleanup(func() { config.Update(map[string]any{"simulate_prompt_cache": false}) })
	key, err := repository.CreateAPIKey("计量测试", "cache-metering-test")
	if err != nil {
		t.Fatal(err)
	}
	oldRunner, oldCache := runner, simulatedPromptCache
	t.Cleanup(func() { runner, simulatedPromptCache = oldRunner, oldCache })
	simulatedPromptCache = newPromptCache(16)
	runner = testRunner(func(_ string, _ service.Prompt, emit func(string)) (service.CompletionResult, error) {
		emit("测试输出")
		return service.CompletionResult{StatusCode: 200, Usage: &repository.UsageRecord{Success: true, TextUsage: repository.TextUsage{InputTokens: 60, OutputTokens: 5}}}, nil
	})
	request := func(stream bool) (map[string]int, http.Header) {
		t.Helper()
		body := `{"model":"test-model","system":[{"type":"text","text":"Stable system prompt with enough text","cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":"first question"}]}`
		if stream {
			body = `{"stream":true,` + body[1:]
		}
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
		c.Request.Header.Set("x-api-key", key.Key)
		c.Request.Header.Set("X-Claude-Code-Session-Id", "cache-wire-test")
		AnthropicMessages(c)
		if w.Code != http.StatusOK {
			t.Fatal(w.Code, w.Body.String())
		}
		if stream {
			for _, line := range strings.Split(w.Body.String(), "\n") {
				if strings.HasPrefix(line, "data: ") {
					var event struct {
						Type  string         `json:"type"`
						Usage map[string]int `json:"usage"`
					}
					if json.Unmarshal([]byte(line[6:]), &event) == nil && event.Type == "message_delta" {
						return event.Usage, w.Header()
					}
				}
			}
			t.Fatal("未收到流式用量")
		}
		var message struct {
			Usage map[string]int `json:"usage"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &message); err != nil {
			t.Fatal(err)
		}
		return message.Usage, w.Header()
	}
	first, firstHeaders := request(false)
	second, secondHeaders := request(true)
	for _, usage := range []map[string]int{first, second} {
		if usage["input_tokens"]+usage["cache_read_input_tokens"]+usage["cache_creation_input_tokens"] != 60 || usage["output_tokens"] != 5 {
			t.Fatalf("使用量拆分重复计数：%v", usage)
		}
	}
	if first["cache_creation_input_tokens"] <= 0 || first["cache_read_input_tokens"] != 0 || second["cache_read_input_tokens"] != first["cache_creation_input_tokens"] || second["cache_creation_input_tokens"] != 0 {
		t.Fatalf("缓存读取和创建不正确：首轮=%v 次轮=%v", first, second)
	}
	if firstHeaders.Get("X-Claude2API-Cache-Usage") != "simulated" || secondHeaders.Get("X-Claude2API-Cache-Usage") != "simulated" {
		t.Fatal("兼容字段必须明确标记模拟来源")
	}
	stats, err := repository.LoadUsage(1, 0, "", "model", 0, 10)
	if err != nil || stats.Summary.InputTokens != 120 || stats.Summary.TotalTokens != 130 || stats.Summary.CacheReadInputTokens != int64(second["cache_read_input_tokens"]) {
		t.Fatalf("后台不能把拆分再加到合计：%+v %v", stats.Summary, err)
	}
}
