package adapter

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"claude2api/internal/utils"

	"github.com/gin-gonic/gin"
)

// AnthropicCountTokens 返回与 Messages 用量口径一致的本地输入估算。
// 只读取请求，不调用网页模型、不创建会话，也不写入调用或计费用量。
func AnthropicCountTokens(c *gin.Context) {
	var request anthropicRequest
	raw, err := bindRequest(c, &request)
	if err != nil {
		apiError(c, http.StatusBadRequest, "请求需要是合法的 JSON 对象")
		return
	}
	if strings.TrimSpace(request.Model) == "" {
		apiError(c, http.StatusBadRequest, "请提供需要计数的 model")
		return
	}
	if len(request.Messages) == 0 {
		apiError(c, http.StatusBadRequest, "messages 至少需要一条消息")
		return
	}
	for index, message := range request.Messages {
		if message.Role != "user" && message.Role != "assistant" {
			apiError(c, http.StatusBadRequest, fmt.Sprintf("messages[%d].role 需要是 user 或 assistant", index))
			return
		}
		var text string
		if json.Unmarshal(message.Content, &text) == nil && strings.TrimSpace(text) != "" {
			continue
		}
		var blocks []json.RawMessage
		if json.Unmarshal(message.Content, &blocks) != nil || len(blocks) == 0 {
			apiError(c, http.StatusBadRequest, fmt.Sprintf("messages[%d].content 需要是非空文本或内容块数组", index))
			return
		}
		for _, block := range blocks {
			var content map[string]json.RawMessage
			var kind string
			if json.Unmarshal(block, &content) != nil || json.Unmarshal(content["type"], &kind) != nil || strings.TrimSpace(kind) == "" {
				apiError(c, http.StatusBadRequest, fmt.Sprintf("messages[%d] 的内容块需要提供 type", index))
				return
			}
		}
	}
	c.JSON(http.StatusOK, gin.H{"input_tokens": utils.EstimateRequestTokens(raw)})
}
