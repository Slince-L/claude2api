package adapter

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"claude2api/internal/middleware"
	"claude2api/internal/repository"
	"claude2api/internal/service"
	"github.com/gin-gonic/gin"
)

// 可信网关 Key 可以声明用户身份；其余已认证请求只在接入 Key 自身范围内绑定会话。
func attachAnthropicSession(c *gin.Context, req anthropicRequest, prompt *service.Prompt) error {
	prompt.Context = c.Request.Context()
	credential := repository.APIKeyByValue(middleware.RequestAPIKey(c))
	if credential == nil {
		return nil
	}
	scope := "api-key"
	userID := "key:" + strconv.FormatInt(credential.ID, 10)
	auditKeyID := strconv.FormatInt(credential.ID, 10)
	callerKey := "local:" + auditKeyID
	trustedUser := false
	if declaredUser := strings.TrimSpace(c.GetHeader("X-Ikun-User-Id")); credential.TrustedIdentity && credential.GatewayNamespace != "" && declaredUser != "" {
		trustedUser = true
		scope, userID = credential.GatewayNamespace, declaredUser
		if upstreamKeyID := strings.TrimSpace(c.GetHeader("X-Ikun-Api-Key-Id")); upstreamKeyID != "" {
			if !validSessionPart(upstreamKeyID) {
				return fmt.Errorf("网关密钥标识格式需要检查")
			}
			auditKeyID = upstreamKeyID
			callerKey = "gateway:" + upstreamKeyID
		}
	}
	clientID := strings.TrimSpace(c.GetHeader("X-Claude-Code-Session-Id"))
	var envelope map[string]json.RawMessage
	_ = json.Unmarshal(prompt.RawRequest, &envelope)
	var metadata struct {
		UserID string `json:"user_id"`
	}
	_ = json.Unmarshal(envelope["metadata"], &metadata)
	metadataID := ""
	if strings.HasPrefix(strings.TrimSpace(metadata.UserID), "{") {
		var identity struct {
			SessionID string `json:"session_id"`
		}
		_ = json.Unmarshal([]byte(metadata.UserID), &identity)
		metadataID = strings.TrimSpace(identity.SessionID)
	} else if pos := strings.LastIndex(metadata.UserID, "_session_"); pos >= 0 {
		metadataID = strings.TrimSpace(metadata.UserID[pos+9:])
	}
	if clientID != "" && metadataID != "" && clientID != metadataID {
		return fmt.Errorf("两处会话标识不一致，请检查客户端 session 配置")
	}
	if clientID == "" {
		clientID = metadataID
	}
	if clientID == "" && credential.TrustedIdentity && !trustedUser {
		// 共享的网关 Key 缺少身份时，不按历史猜测它属于哪个用户。
		return nil
	}
	for _, id := range []string{userID, clientID} {
		if !validSessionPart(id) {
			return fmt.Errorf("用户或会话标识格式需要检查")
		}
	}
	if strings.HasPrefix(clientID, service.InferredSessionPrefix) {
		return fmt.Errorf("请使用客户端自己的会话标识")
	}
	identity, _ := json.Marshal([]string{scope, userID, callerKey})
	identitySum := sha256.Sum256(identity)
	identityScope := hex.EncodeToString(identitySum[:])
	prompt.CacheScope = identityScope
	cleanSystem, _ := flattenContent(req.System)
	var kept []string
	for _, line := range strings.Split(cleanSystem, "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), "x-anthropic-billing-header:") {
			kept = append(kept, line)
		}
	}
	cleanSystem = sanitizeSystemPrompt(strings.Join(kept, "\n"))
	var cleanTools []map[string]any
	_ = json.Unmarshal(req.Tools, &cleanTools)
	for _, tool := range cleanTools {
		delete(tool, "cache_control")
	}
	configBytes, _ := json.Marshal(struct {
		System string
		Tools  []map[string]any
	}{cleanSystem, cleanTools})
	sum := sha256.Sum256(configBytes)
	systemSum := sha256.Sum256([]byte(cleanSystem))
	prompt.Session = &service.SessionInput{Scope: scope, UserID: userID, ClientID: clientID, APIKeyID: auditKeyID, Messages: envelope["messages"], ConfigHash: hex.EncodeToString(sum[:]), SystemHash: hex.EncodeToString(systemSum[:])}
	if clientID == "" {
		prompt.Session.InferenceScope = identityScope
	}
	if len(cleanTools) == 0 {
		prompt.Session.VisibleOutput = stripThinkingTags
	}
	tools := parseTools(req.Tools)
	prompt.Session.Render = func(raw json.RawMessage) (string, error) {
		var messages []anthropicMessage
		if err := json.Unmarshal(raw, &messages); err != nil {
			return "", err
		}
		msgs, _ := normalizeAnthropicMessages(messages)
		if cleanSystem != "" {
			msgs = append([]Message{{Role: "system", Content: cleanSystem}}, msgs...)
		}
		if len(tools) > 0 {
			return buildToolPrompt(msgs, tools, true).Text + toolChoiceInstruction(req.ToolChoice) + "\nContinue with only the next assistant response.", nil
		}
		parts := []string{"No external tools are available for this turn. Return only the next assistant response as plain text."}
		for _, msg := range msgs {
			parts = append(parts, msg.Role+":\n"+msg.Content)
		}
		return strings.Join(parts, "\n\n") + "\n\nRespond to the latest user request. Return only the next assistant response.", nil
	}
	return nil
}

func validSessionPart(id string) bool {
	return len(id) <= 255 && !strings.ContainsAny(id, "\r\n\t\x00")
}

func deliveredAssistant(prompt service.Prompt, output string) json.RawMessage {
	var request struct {
		Tools []any `json:"tools"`
	}
	_ = json.Unmarshal(prompt.RawRequest, &request)
	blocks := []map[string]any{}
	if len(request.Tools) > 0 {
		// 兼容非 Messages 调用者；Messages handler 直接提交实际发送的 blocks，不再从 raw 猜测。
		content := newMessageOutput(nil)
		parser := NewTaggedStreamParser()
		events, _ := parser.Feed(output)
		tail, _ := parser.Finish()
		for _, event := range append(events, tail...) {
			content.tagged(prompt, event)
		}
		return content.assistant()
	}
	if len(blocks) == 0 {
		if prompt.HideThinking {
			output = stripThinkingTags(output)
		}
		blocks = append(blocks, map[string]any{"type": "text", "text": output})
	}
	raw, _ := json.Marshal(map[string]any{"role": "assistant", "content": blocks})
	return raw
}

// 标签协议降级时也过滤思考，不能把整段内部输出当作最终回答。
func parseMessagesToolOutput(raw string) TaggedOutput {
	// 使用与流式同一解析器，只接收思考之外的终结内容，避免持久历史与已发工具调用不一致。
	parser := NewTaggedStreamParser()
	events, _ := parser.Feed(raw)
	tail, _ := parser.Finish()
	events = append(events, tail...)
	var visible strings.Builder
	var calls []TaggedToolCall
	for _, event := range events {
		if event.BlockType == BlockThinking {
			continue
		}
		if event.Type == EventToolCall {
			calls = append(calls, TaggedToolCall{Name: event.Name, Arguments: event.Arguments})
		}
		if event.Type == EventBlockDelta {
			visible.WriteString(event.Text)
		}
	}
	return TaggedOutput{ToolCalls: calls, FinalAnswer: visible.String(), HasFinal: len(calls) == 0}
}

func sessionToolID(prompt service.Prompt, index int) string {
	if prompt.Session == nil {
		return newAnthropicToolID()
	}
	if index < len(prompt.Session.ReplayToolIDs) && prompt.Session.ReplayToolIDs[index] != "" {
		return prompt.Session.ReplayToolIDs[index]
	}
	sum := sha256.Sum256(append(prompt.RawRequest, []byte(fmt.Sprintf("%s:%s:%s:%d", prompt.Session.Scope, prompt.Session.UserID, prompt.Session.ClientID, index))...))
	return "toolu_" + hex.EncodeToString(sum[:16])
}
