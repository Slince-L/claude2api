package adapter

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"claude2api/internal/repository"
	"claude2api/internal/service"
)

type ToolCall struct {
	ID        string
	Name      string
	Arguments string
}

func buildToolPrompt(messages []Message, tools []map[string]any, parallel bool) service.Prompt {
	// 持续网页会话会保留旧目录，本轮目录必须明确替换先前可用工具，不能累加。
	parts := []string{FormatTaggedPrompt(tools, parallel) + "\nThe tool list above is the complete set available for this turn and replaces every earlier tool list. Call only tools declared in this current list."}
	for _, message := range messages {
		switch message.Role {
		case "system":
			if message.Content != "" {
				parts = append(parts, "System："+message.Content)
			}
		case "user":
			if message.Content != "" {
				parts = append(parts, "**User**: "+message.Content)
			}
		case "assistant":
			parts = appendAssistant(parts, message, parallel)
		case "tool":
			result, _ := json.Marshal(message.Content)
			parts = append(parts, fmt.Sprintf("Verbatim JSON-string result from tool call_id=%s:\n<tool_result_json>%s</tool_result_json>", message.ToolCallID, result))
		}
	}
	return service.Prompt{Text: strings.Join(parts, "\n\n")}
}

func toolChoiceInstruction(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var choice any
	if json.Unmarshal(raw, &choice) != nil {
		return ""
	}
	if value, ok := choice.(string); ok {
		switch value {
		case "none":
			return "\n\nTool choice: do NOT emit <tool_calls> for this turn. Answer with <final_answer> only."
		case "required", "any":
			return "\n\nTool choice: you MUST call at least one tool in this turn. Emit <tool_calls> (not <final_answer>)."
		}
	}
	if value, ok := choice.(map[string]any); ok {
		switch value["type"] {
		case "none":
			return "\n\nTool choice: do NOT emit <tool_calls> for this turn. Answer with <final_answer> only."
		case "required", "any":
			return "\n\nTool choice: you MUST call at least one tool in this turn. Emit <tool_calls> (not <final_answer>)."
		}
		name, _ := value["name"].(string)
		if fn, ok := value["function"].(map[string]any); ok {
			name, _ = fn["name"].(string)
		}
		if name != "" {
			return "\n\nTool choice: you MUST call the tool named \"" + name + "\" in this turn. Emit <tool_calls> containing that tool (not <final_answer>)."
		}
	}
	return ""
}

func appendAssistant(parts []string, message Message, parallel bool) []string {
	if len(message.ToolCalls) == 0 {
		if message.Content != "" {
			return append(parts, "**Assistant**:\n\n"+message.Content)
		}
		return parts
	}
	if message.Content != "" {
		parts = append(parts, "**Assistant**:\n\n"+message.Content)
	}
	ids := make([]string, 0, len(message.ToolCalls))
	payloads := make([]map[string]any, 0, len(message.ToolCalls))
	for _, call := range message.ToolCalls {
		if call.ID != "" {
			ids = append(ids, call.ID)
		}
		payloads = append(payloads, map[string]any{"name": call.Name, "arguments": decodeArgs(call.Arguments)})
	}
	label := "**Assistant**:"
	if len(ids) == 1 {
		label = fmt.Sprintf("**Assistant(Call ID: %s)**:", ids[0])
	} else if len(ids) > 1 {
		label = "**Assistant(Call IDs: " + strings.Join(ids, ", ") + ")**:"
	}
	payload, tag := mustJSON(payloads), "tool_calls"
	if len(payloads) == 1 && !parallel {
		payload, tag = mustJSON(payloads[0]), "tool_call"
	}
	return append(parts, label+"\n\n<"+tag+">"+string(payload)+"</"+tag+">")
}

func decodeArgs(arguments string) any {
	arguments = strings.TrimSpace(arguments)
	if arguments == "" {
		return map[string]any{}
	}
	var value any
	if json.Unmarshal([]byte(arguments), &value) != nil {
		return map[string]any{"raw": arguments}
	}
	return value
}

func mustJSON(value any) []byte { data, _ := json.Marshal(value); return data }

func formatOpenAITaggedAnswer(parsed TaggedOutput) string {
	parts := []string{}
	if parsed.Thinking != "" {
		parts = append(parts, "<think>"+parsed.Thinking+"</think>")
	}
	if parsed.FinalAnswer != "" {
		parts = append(parts, parsed.FinalAnswer)
	}
	return strings.Join(parts, "\n\n")
}

// parseTools 把 json 原文解析为 []map[string]any。
func parseTools(raw json.RawMessage) []map[string]any {
	if len(raw) == 0 {
		return nil
	}
	var tools []map[string]any
	if err := json.Unmarshal(raw, &tools); err != nil {
		return nil
	}
	return tools
}

// allowParallel 从 parallel_tool_calls 判断是否允许并行工具调用，默认 true。
func allowParallel(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return true
	}
	var b bool
	if err := json.Unmarshal(raw, &b); err != nil {
		return true
	}
	return b
}

func parseStops(raw json.RawMessage) []string {
	var stops []string
	if json.Unmarshal(raw, &stops) == nil {
		return stops
	}
	var stop string
	_ = json.Unmarshal(raw, &stop)
	if stop != "" {
		return []string{stop}
	}
	return nil
}

// newToolCallID 生成 OpenAI 风格工具调用 id。
func newToolCallID() string {
	return "call_" + shortID()
}

// newAnthropicToolID 生成 Anthropic 风格工具调用 id。
func newAnthropicToolID() string {
	return "toolu_" + shortID()
}

// argsJSON 把工具参数序列化为紧凑 JSON 字符串。
func argsJSON(args map[string]any) string {
	if args == nil {
		return "{}"
	}
	b, err := json.Marshal(args)
	if err != nil {
		return "{}"
	}
	return string(b)
}

// runTaggedStream 消费 Runner 的文本回调，逐分片喂给标签流式解析器，
// 把中间事件交给 onEvent 处理。返回 completion 结果与错误。
func runTaggedStream(endpoint, model string, prompt service.Prompt, onEvent func(TaggedStreamEvent), delivery ...func() json.RawMessage) (string, repository.TextUsage, error) {
	return runTaggedOutput(endpoint, model, true, prompt, onEvent, delivery...)
}

func runTaggedOutput(endpoint, model string, streaming bool, prompt service.Prompt, onEvent func(TaggedStreamEvent), delivery ...func() json.RawMessage) (string, repository.TextUsage, error) {
	parser := NewTaggedStreamParser()
	isMessages := endpoint == "messages"
	start := time.Now()
	firstTokenMs := int64(0)
	firstSeen := false
	var output strings.Builder
	var parseErr error
	var pending []TaggedStreamEvent
	var finished, hasOutput bool
	if isMessages {
		var request struct {
			Tools json.RawMessage `json:"tools"`
		}
		_ = json.Unmarshal(prompt.RawRequest, &request)
		allowedTools := map[string]map[string]any{}
		for _, tool := range parseTools(request.Tools) {
			fn := tool
			if nested, ok := tool["function"].(map[string]any); ok {
				fn = nested
			}
			if name, ok := fn["name"].(string); ok {
				schema := mapField(fn, "input_schema")
				if schema == nil {
					schema = mapField(fn, "parameters")
				}
				allowedTools[name] = schema
			}
		}
		parser.toolDecoder = func(raw string, single bool) ([]TaggedToolCall, error) {
			return decodeMessagesToolBatch(raw, single, allowedTools)
		}
	}
	emit := func(events []TaggedStreamEvent) {
		for _, event := range events {
			if !isMessages {
				onEvent(event)
			} else if event.BlockType != BlockThinking {
				hasOutput = hasOutput || event.Type == EventToolCall || (event.Type == EventBlockDelta && strings.TrimSpace(event.Text) != "")
				pending = append(pending, event)
			}
		}
	}
	flush := func() {
		for _, event := range pending {
			onEvent(event)
		}
		pending = nil
	}
	finish := func() {
		if finished || parseErr != nil {
			return
		}
		finished = true
		var events []TaggedStreamEvent
		events, parseErr = parser.Finish()
		emit(events)
		if isMessages && parseErr == nil && !hasOutput {
			parseErr = fmt.Errorf("模型本轮没有返回正文，请重试")
		}
	}
	if isMessages {
		prompt.RecoveryInstruction = "Complete the pending latest user request. The previous output was empty or had an invalid tool call. Return exactly one terminal block: <tool_calls>[{\"name\":\"declared tool name\",\"arguments\":{}}]</tool_calls> when a tool is needed, or <final_answer>the answer</final_answer>. Use valid JSON, only declared tools, and all required arguments. Do not output thinking or fabricate tool results."
		prompt.OutputValid = func(string) bool {
			// 上游完整结束才判断是否纠正；与发送端复用同一个解析结果。
			finish()
			return parseErr == nil
		}
		prompt.ResetOutput = func() {
			decoder := parser.toolDecoder
			output.Reset()
			parser = NewTaggedStreamParser()
			parser.toolDecoder = decoder
			pending, parseErr = nil, nil
			finished, hasOutput = false, false
			firstSeen = false
		}
	}
	res, err := runner.Complete(model, prompt, func(t string) {
		if t != "" && !firstSeen {
			firstSeen = true
			firstTokenMs = time.Since(start).Milliseconds()
		}
		output.WriteString(t)
		if parseErr != nil {
			return
		}
		var events []TaggedStreamEvent
		events, parseErr = parser.Feed(t)
		emit(events)
		// 显式正文可以立即流出；工具和未分类前缀等到整轮验证完再发。
		if isMessages && parseErr == nil && parser.finalText {
			flush()
		}
	})
	raw := output.String()
	if err == nil {
		finish()
		err = parseErr
		if isMessages && err == nil && prompt.Context != nil {
			err = prompt.Context.Err()
		}
		if isMessages && err == nil {
			flush()
		}
	}
	usage, finishErr := logCompletion(endpoint, model, streaming, prompt, raw, res, err, start, firstTokenMs, delivery...)
	if err == nil {
		err = finishErr
	}
	return raw, usage, err
}

// decodeMessagesToolBatch 只修补数组最后的对象闭合符，然后校验整批调用。
func decodeMessagesToolBatch(raw string, single bool, tools map[string]map[string]any) ([]TaggedToolCall, error) {
	var payload any
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		var syntax *json.SyntaxError
		// 必须是最后一个 ] 触发的错误，且只插入一个 } 就能通过标准解析。
		if single || !strings.HasSuffix(raw, "}]") || !errors.As(err, &syntax) || syntax.Offset != int64(len(raw)) ||
			json.Unmarshal([]byte(raw[:len(raw)-1]+"}]"), &payload) != nil {
			return nil, fmt.Errorf("上游工具调用的 JSON 格式不正确")
		}
	}
	var calls []TaggedToolCall
	if single {
		call, err := parseToolCallItem(payload)
		if err != nil {
			return nil, fmt.Errorf("上游工具调用缺少名称或参数结构不正确")
		}
		calls = []TaggedToolCall{call}
	} else {
		var err error
		calls, err = parseToolItems(payload)
		if err != nil {
			return nil, fmt.Errorf("上游工具调用列表为空或结构不正确")
		}
	}
	for _, call := range calls {
		schema, ok := tools[call.Name]
		if !ok {
			return nil, fmt.Errorf("上游返回了本轮未声明的工具")
		}
		if call.Arguments == nil || !matchesToolSchema(call.Arguments, schema) {
			return nil, fmt.Errorf("上游工具调用的参数缺失或类型不正确：%s", call.Name)
		}
	}
	return calls, nil
}

// matchesToolSchema 检查工具声明的必填字段和 JSON 类型，包括对象属性及数组元素。
func matchesToolSchema(value any, schema map[string]any) bool {
	if typ, ok := schema["type"].(string); ok && !matchesToolType(value, typ) {
		return false
	}
	if types, ok := schema["type"].([]any); ok {
		matched := false
		for _, typ := range types {
			if name, ok := typ.(string); ok && matchesToolType(value, name) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	switch value := value.(type) {
	case map[string]any:
		if required, ok := schema["required"].([]any); ok {
			for _, field := range required {
				if name, ok := field.(string); ok {
					if _, exists := value[name]; !exists {
						return false
					}
				}
			}
		}
		if props := mapField(schema, "properties"); props != nil {
			for name, arg := range value {
				if child := mapField(props, name); child != nil && !matchesToolSchema(arg, child) {
					return false
				}
			}
		}
	case []any:
		if items := mapField(schema, "items"); items != nil {
			for _, item := range value {
				if !matchesToolSchema(item, items) {
					return false
				}
			}
		}
	}
	return true
}

func matchesToolType(value any, typ string) bool {
	switch typ {
	case "object":
		_, ok := value.(map[string]any)
		return ok
	case "array":
		_, ok := value.([]any)
		return ok
	case "string":
		_, ok := value.(string)
		return ok
	case "boolean":
		_, ok := value.(bool)
		return ok
	case "integer", "number":
		number, ok := value.(float64)
		return ok && (typ == "number" || math.Trunc(number) == number)
	case "null":
		return value == nil
	default:
		return true
	}
}
