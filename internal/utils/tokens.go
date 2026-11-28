package utils

import (
	"bytes"
	"encoding/json"
	"strings"
)

// TokenMeteringStrategy 标识新记录采用的本地估算规则，历史用量不按新规则回算。
const TokenMeteringStrategy = "kiro_weighted_v1"

// EstimateTokens 参考 kiro.rs 的字符权重与短文本加成，返回单段文本的估算量。
// 它不是 Claude 官方分词；短段取整数后可为零，由请求或完整输出的汇总层保底。
func EstimateTokens(text string) int {
	units := 0
	for _, r := range text {
		if isWesternRune(r) {
			units++
		} else {
			units += 4
		}
	}
	// 使用整数比例，保持原规则的阈值和向零截断，不让浮点误差改变边界。
	switch {
	case units < 400:
		return units * 15 / 40
	case units < 800:
		return units * 13 / 40
	case units < 1200:
		return units * 5 / 16
	case units < 3200:
		return units * 3 / 10
	default:
		return units / 4
	}
}

func isWesternRune(r rune) bool {
	return r <= '\u024f' ||
		(r >= '\u1e00' && r <= '\u1eff') ||
		(r >= '\u2c60' && r <= '\u2c7f') ||
		(r >= '\ua720' && r <= '\ua7ff') ||
		(r >= '\uab30' && r <= '\uab6f')
}

// EstimateRequestTokens 统计完整客户端逻辑请求，不使用网页增量提示词或恢复脚手架。
// 支持现有 Anthropic、Chat Completions 和 Responses 输入；图片及隐藏内容不作文本计数。
// 无法解析的 JSON 返回零，调用方仍负责按协议校验请求。
func EstimateRequestTokens(raw []byte) int {
	var request map[string]any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if decoder.Decode(&request) != nil || request == nil {
		return 0
	}
	total := estimateContent(request["system"]) + estimateContent(request["instructions"])
	for _, field := range []string{"messages", "input"} {
		switch messages := request[field].(type) {
		case string:
			total += EstimateTokens(messages)
		case []any:
			for _, message := range messages {
				total += estimateMessage(message)
			}
		}
	}
	if tools, ok := request["tools"].([]any); ok {
		for _, item := range tools {
			total += EstimateToolTokens(item)
		}
	}
	return max(1, total)
}

func EstimateToolTokens(item any) int {
	tool, ok := item.(map[string]any)
	if !ok {
		return 0
	}
	if function, ok := tool["function"].(map[string]any); ok {
		tool = function
	}
	total := estimateString(tool["name"]) + estimateString(tool["description"])
	if schema, ok := tool["input_schema"]; ok {
		return total + estimateJSON(schema)
	}
	return total + estimateJSON(tool["parameters"])
}

func EstimateContentTokens(value any) int { return estimateContent(value) }

func estimateMessage(value any) int {
	message, ok := value.(map[string]any)
	if !ok {
		return 0
	}
	// Responses 将工具调用及结果放在 input 顶层，而非消息 content 内。
	switch message["type"] {
	case "function_call", "function_call_output":
		return estimateContent(message)
	}
	total := estimateContent(message["content"])
	if calls, ok := message["tool_calls"].([]any); ok {
		for _, item := range calls {
			if call, ok := item.(map[string]any); ok {
				if function, ok := call["function"].(map[string]any); ok {
					total += estimateArguments(function["arguments"])
				}
			}
		}
	}
	return total
}

func estimateContent(value any) int {
	switch content := value.(type) {
	case string:
		return EstimateTokens(content)
	case []any:
		total := 0
		for _, child := range content {
			total += estimateContent(child)
		}
		return total
	case map[string]any:
		switch content["type"] {
		case "text", "input_text", "output_text":
			return estimateString(content["text"])
		case "thinking":
			return estimateString(content["thinking"])
		case "tool_use", "server_tool_use":
			return estimateJSON(content["input"])
		case "tool_result", "web_search_tool_result":
			return estimateContent(content["content"])
		case "function_call":
			return estimateArguments(content["arguments"])
		case "function_call_output":
			return estimateContent(content["output"])
		case "image", "image_url", "input_image", "redacted_thinking":
			return 0
		case "document":
			if source, ok := content["source"].(map[string]any); ok && source["type"] == "text" {
				return estimateString(source["data"])
			}
			return 0
		}
		// 工具结果允许嵌套内容；已识别的协议结构只统计其正文，不再次计算外层 JSON。
		if nested, ok := content["content"]; ok {
			return estimateContent(nested)
		}
		if text, ok := content["text"].(string); ok {
			return EstimateTokens(text)
		}
		// 结构化工具结果没有 text 包装时，以确定性 JSON 表达其业务内容。
		return estimateJSON(content)
	}
	return 0
}

func estimateString(value any) int {
	text, _ := value.(string)
	return EstimateTokens(text)
}

func estimateArguments(value any) int {
	if raw, ok := value.(string); ok {
		decoder := json.NewDecoder(strings.NewReader(raw))
		decoder.UseNumber()
		var arguments any
		if decoder.Decode(&arguments) == nil {
			return estimateJSON(arguments)
		}
		return EstimateTokens(raw)
	}
	return estimateJSON(value)
}

func estimateJSON(value any) int {
	if value == nil {
		return 0
	}
	// encoding/json 对字符串键排序，同时保留 UseNumber 读取的数字精度。
	encoded, err := json.Marshal(value)
	if err != nil {
		return 0
	}
	return EstimateTokens(string(encoded))
}
