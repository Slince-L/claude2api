package adapter

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"unicode"
)

// 标签工具协议（tagged tool protocol）：claude.ai 网页端只能输出纯文本，
// 因此让模型只输出一套强约束标签 DSL，服务端再解析为协议无关的中间语义，
// 最后由各协议 handler 输出成 OpenAI / Anthropic 的 tool_calls / tool_use。
//
// 模型输出契约：
//
//	<think>...</think>
//	<tool_calls>[{"name":"Read","arguments":{"path":"..."}}]</tool_calls>
//
// 或：
//
//	<think>...</think>
//	<final_answer>给用户的最终回复</final_answer>

const taggedToolPromptParallel = `Write the AI assistant's next response using only the following XML-like tags:

- <tool_calls>[{"name":"ToolName","arguments":{...}}]</tool_calls>
- <final_answer>...</final_answer>

Rules:
- Output exactly one terminal block: either <tool_calls> or <final_answer>.
- Never output <think>, internal reasoning, or an unfinished plan. Complete the next external tool call or final answer in this turn.
- Do not output any text outside these tags.
- In <tool_calls>, the content must be a valid JSON array. Each item must be an object with keys "name" and "arguments".
- If you need only one tool, still use <tool_calls> with an array of length 1.
- In string values inside <tool_calls>, you must escape quotes, backslashes, and newlines exactly as JSON requires.
- After </tool_calls> or </final_answer>, stop immediately.
- Never generate Observation, tool results, or a second terminal block in the same response.
- Never output <observation>; the system will provide tool results in the next turn.
`

const taggedToolPromptSingle = `Write the AI assistant's next response using only the following XML-like tags:

- <tool_call>{"name":"ToolName","arguments":{...}}</tool_call>
- <final_answer>...</final_answer>

Rules:
- Output exactly one terminal block: either <tool_call> or <final_answer>.
- Never output <think>, internal reasoning, or an unfinished plan. Complete the next external tool call or final answer in this turn.
- Do not output any text outside these tags.
- In <tool_call>, the content must be a valid JSON object with keys "name" and "arguments".
- In string values inside <tool_call>, you must escape quotes, backslashes, and newlines exactly as JSON requires.
- After </tool_call> or </final_answer>, stop immediately.
- Never generate Observation, tool results, or a second terminal block in the same response.
- Never output <observation>; the system will provide tool results in the next turn.
`

// TaggedToolCall 是解析出的单次工具调用。
type TaggedToolCall struct {
	Name      string
	Arguments map[string]any
}

// TaggedOutput 是模型一轮响应的解析结果。
type TaggedOutput struct {
	Thinking    string
	ToolCalls   []TaggedToolCall
	FinalAnswer string
	HasFinal    bool
}

// IsToolCall 表示本轮是工具调用。
func (o TaggedOutput) IsToolCall() bool { return len(o.ToolCalls) > 0 }

// IsFinalAnswer 表示本轮是最终回答。
func (o TaggedOutput) IsFinalAnswer() bool { return o.HasFinal }

// FormatToolsForPrompt 把 OpenAI / Anthropic 风格的 tools 转成可读文本列表。
func FormatToolsForPrompt(tools []map[string]any) string {
	if len(tools) == 0 {
		return ""
	}
	lines := make([]string, 0, len(tools))
	for _, tool := range tools {
		fn := tool
		if t, _ := tool["type"].(string); t == "function" {
			if f, ok := tool["function"].(map[string]any); ok {
				fn = f
			}
		}
		name, _ := fn["name"].(string)
		if name == "" {
			continue
		}
		description, _ := fn["description"].(string)
		if description == "" {
			if s, ok := fn["summary"].(string); ok {
				description = s
			}
		}
		params := mapField(fn, "parameters")
		if params == nil {
			params = mapField(fn, "input_schema")
		}
		var argsDesc string
		if params != nil {
			props := mapField(params, "properties")
			required := map[string]bool{}
			if reqList, ok := params["required"].([]any); ok {
				for _, r := range reqList {
					if s, ok := r.(string); ok {
						required[s] = true
					}
				}
			}
			if props != nil {
				argParts := make([]string, 0, len(props))
				for key, v := range props {
					vm, ok := v.(map[string]any)
					if !ok {
						continue
					}
					typ, _ := vm["type"].(string)
					if typ == "" {
						typ = "any"
					}
					part := fmt.Sprintf("%s: %s", key, typ)
					if required[key] {
						part += " (required)"
					}
					argParts = append(argParts, part)
				}
				argsDesc = strings.Join(argParts, ", ")
			}
		}
		suffix := ""
		// 工具描述按字符截断；字节切片会截坏中文，JSON发送时替换坏字节，导致网页prompt与恢复哈希不一致。
		descriptionRunes := []rune(description)
		if len(descriptionRunes) > 200 {
			description = string(descriptionRunes[:200])
			suffix = "..."
		}
		lines = append(lines, fmt.Sprintf("- %s(%s): %s%s", name, argsDesc, description, suffix))
	}
	return strings.Join(lines, "\n")
}

// mapField 取一个可能是 map 的字段。
func mapField(m map[string]any, key string) map[string]any {
	if v, ok := m[key].(map[string]any); ok {
		return v
	}
	return nil
}

// FormatTaggedPrompt 构造标签协议的系统前缀。
func FormatTaggedPrompt(tools []map[string]any, allowParallel bool) string {
	toolsText := FormatToolsForPrompt(tools)
	base := taggedToolPromptParallel
	if !allowParallel {
		base = taggedToolPromptSingle
	}
	if toolsText != "" {
		return base + "\n\n---\n\n## Available tools\n\n" + toolsText + "\n"
	}
	return base
}

// parseToolCallItem 校验并转换单个工具调用。
func parseToolCallItem(payload any) (TaggedToolCall, error) {
	obj, ok := payload.(map[string]any)
	if !ok {
		return TaggedToolCall{}, fmt.Errorf("tool call payload must be an object")
	}
	name, _ := obj["name"].(string)
	if strings.TrimSpace(name) == "" {
		return TaggedToolCall{}, fmt.Errorf("tool_call.name must be a non-empty string")
	}
	args, ok := obj["arguments"].(map[string]any)
	if !ok {
		// 容错：模型偶尔把 arguments 整个序列化成字符串，解一层再用。
		if raw, isStr := obj["arguments"].(string); isStr {
			var parsed map[string]any
			if err := json.Unmarshal([]byte(raw), &parsed); err == nil {
				args = parsed
				ok = true
			}
		}
	}
	if !ok {
		// 容错：完全缺省 arguments 视为空参调用，而不是拒绝整轮输出。
		if _, exists := obj["arguments"]; !exists {
			args, ok = map[string]any{}, true
		}
	}
	if !ok {
		return TaggedToolCall{}, fmt.Errorf("tool_call.arguments must be an object")
	}
	return TaggedToolCall{Name: strings.TrimSpace(name), Arguments: args}, nil
}

// decodeToolJSON 解析工具 JSON；直接解析失败时先做一次常见毛病修复再试。
// 两次都失败才返回错误，由上层降级为纯文本。
func decodeToolJSON(rawJSON string) (any, error) {
	var payload any
	if err := json.Unmarshal([]byte(rawJSON), &payload); err == nil {
		return payload, nil
	}
	var repaired any
	if err := json.Unmarshal([]byte(repairToolJSON(rawJSON)), &repaired); err == nil {
		return repaired, nil
	}
	return nil, fmt.Errorf("invalid json")
}

// repairToolJSON 修复模型输出的常见 JSON 毛病：代码围栏、尾逗号、智能引号。
// 修不好时原样返回，由调用方降级处理。
func repairToolJSON(raw string) string {
	s := strings.TrimSpace(raw)
	// 剥掉 ```json ... ``` 或 ``` ... ``` 围栏。
	if strings.HasPrefix(s, "```") {
		if _, rest, ok := strings.Cut(s, "\n"); ok {
			s = strings.TrimSpace(rest)
		}
		if idx := strings.LastIndex(s, "```"); idx >= 0 {
			s = strings.TrimSpace(s[:idx])
		}
	}
	// 智能引号 → ASCII 引号（部分模型会输出排版引号）。
	s = strings.NewReplacer("“", `"`, "”", `"`, "‘", "'", "’", "'").Replace(s)
	// 尾逗号：},] 或 }] 或 },} 前的多余逗号。
	s = tailCommaRe.ReplaceAllString(s, "$1$2")
	return s
}

// tailCommaRe 匹配 },] / },} / }] 前的尾逗号。
var tailCommaRe = regexp.MustCompile(`,\s*([\]}])`)

// parseToolCallBlock parses the single-object form <tool_call>{...}</tool_call>.
func parseToolCallBlock(rawJSON string) ([]TaggedToolCall, error) {
	payload, err := decodeToolJSON(rawJSON)
	if err != nil {
		return nil, fmt.Errorf("invalid tool_call json: %w", err)
	}
	tc, err := parseToolCallItem(payload)
	if err != nil {
		return nil, err
	}
	return []TaggedToolCall{tc}, nil
}

// parseToolCallsBlock 解析数组形式 <tool_calls>[...]</tool_calls>。
func parseToolCallsBlock(rawJSON string) ([]TaggedToolCall, error) {
	payload, err := decodeToolJSON(rawJSON)
	if err != nil {
		return nil, fmt.Errorf("invalid tool_calls json: %w", err)
	}
	return parseToolItems(payload)
}

func parseToolItems(payload any) ([]TaggedToolCall, error) {
	arr, ok := payload.([]any)
	if !ok {
		return nil, fmt.Errorf("tool_calls payload must be an array")
	}
	if len(arr) == 0 {
		return nil, fmt.Errorf("tool_calls payload must not be empty")
	}
	out := make([]TaggedToolCall, 0, len(arr))
	for _, item := range arr {
		tc, err := parseToolCallItem(item)
		if err != nil {
			return nil, err
		}
		out = append(out, tc)
	}
	return out, nil
}

// ParseTaggedOutput 严格解析上游模型输出的标签协议文本（非流式）。
func ParseTaggedOutput(text string) (TaggedOutput, error) {
	content := strings.TrimSpace(text)
	if content == "" {
		return TaggedOutput{}, fmt.Errorf("empty tagged output")
	}
	n := len(content)

	skipWS := func(pos int) int {
		for pos < n && isSpace(content[pos]) {
			pos++
		}
		return pos
	}
	readBlock := func(pos int, tag string) (string, int, error) {
		open := "<" + tag + ">"
		closeTag := "</" + tag + ">"
		if !strings.HasPrefix(content[pos:], open) {
			return "", pos, fmt.Errorf("expected %s", open)
		}
		start := pos + len(open)
		end := strings.Index(content[start:], closeTag)
		if end < 0 {
			return "", pos, fmt.Errorf("missing %s", closeTag)
		}
		return content[start : start+end], start + end + len(closeTag), nil
	}

	pos := skipWS(0)
	var thinkingBlocks []string
	var toolCalls []TaggedToolCall
	var finalAnswer string
	hasFinal := false

	for pos < n {
		switch {
		case strings.HasPrefix(content[pos:], "<think>"):
			raw, next, err := readBlock(pos, "think")
			if err != nil {
				return TaggedOutput{}, err
			}
			if t := strings.TrimSpace(raw); t != "" {
				thinkingBlocks = append(thinkingBlocks, t)
			}
			pos = skipWS(next)
		case strings.HasPrefix(content[pos:], "<tool_calls>"):
			raw, _, err := readBlock(pos, "tool_calls")
			if err != nil {
				return TaggedOutput{}, err
			}
			toolCalls, err = parseToolCallsBlock(strings.TrimSpace(raw))
			if err != nil {
				return TaggedOutput{}, err
			}
			pos = n
		case strings.HasPrefix(content[pos:], "<tool_call>"):
			raw, _, err := readBlock(pos, "tool_call")
			if err != nil {
				return TaggedOutput{}, err
			}
			toolCalls, err = parseToolCallBlock(strings.TrimSpace(raw))
			if err != nil {
				return TaggedOutput{}, err
			}
			pos = n
		case strings.HasPrefix(content[pos:], "<final_answer>"):
			raw, _, err := readBlock(pos, "final_answer")
			if err != nil {
				return TaggedOutput{}, err
			}
			finalAnswer = strings.TrimSpace(raw)
			hasFinal = true
			pos = n
		case isSpace(content[pos]):
			pos++
		default:
			return TaggedOutput{}, fmt.Errorf("text outside tags is not allowed")
		}
	}

	if len(toolCalls) == 0 && !hasFinal {
		return TaggedOutput{}, fmt.Errorf("expected <tool_calls>, <tool_call>, or <final_answer>")
	}
	return TaggedOutput{
		Thinking:    strings.Join(thinkingBlocks, "\n\n"),
		ToolCalls:   toolCalls,
		FinalAnswer: finalAnswer,
		HasFinal:    hasFinal,
	}, nil
}

// ParseTaggedOutputTolerant 是 ParseTaggedOutput 的容错版本：当上游模型不遵守
// 标签协议（纯文本、缺失闭合标签、标签外夹带文字等）导致严格解析失败时，
// 直接把整段原始输出降级成一次普通的最终回答，而不是报错中断请求。
func ParseTaggedOutputTolerant(text string) TaggedOutput {
	if parsed, err := ParseTaggedOutput(text); err == nil {
		return parsed
	}
	return TaggedOutput{
		FinalAnswer: strings.TrimSpace(text),
		HasFinal:    true,
	}
}

func isSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r' || b == '\v' || b == '\f'
}

type TaggedBlockType string

const (
	BlockThinking TaggedBlockType = "thinking"
	BlockText     TaggedBlockType = "text"
)

type TaggedEventType string

const (
	EventMessageStart TaggedEventType = "message_start"
	EventBlockStart   TaggedEventType = "block_start"
	EventBlockDelta   TaggedEventType = "block_delta"
	EventBlockEnd     TaggedEventType = "block_end"
	EventToolCall     TaggedEventType = "tool_call"
)

type TaggedStreamEvent struct {
	Type      TaggedEventType
	BlockType TaggedBlockType
	Text      string
	Name      string
	Arguments map[string]any
}

var taggedKnownTags = []string{
	"<think>", "</think>",
	"<tool_call>", "</tool_call>",
	"<tool_calls>", "</tool_calls>",
	"<final_answer>", "</final_answer>",
}

func isKnownTag(s string) bool {
	for _, tag := range taggedKnownTags {
		if s == tag {
			return true
		}
	}
	return false
}

func isTagPrefix(s string) bool {
	for _, tag := range taggedKnownTags {
		if strings.HasPrefix(tag, s) {
			return true
		}
	}
	return false
}

type TaggedStreamParser struct {
	messageStarted bool
	terminalClosed bool
	pendingTag     bool
	tagBuf         strings.Builder
	textMode       TaggedBlockType
	openBlock      TaggedBlockType
	textBuf        strings.Builder
	inFinal        bool
	inToolJSON     bool
	toolTag        string
	toolBuf        strings.Builder
	toolDecoder    func(string, bool) ([]TaggedToolCall, error)
	toolErr        error
	toolTerminal   bool
	toolQuoted     bool
	toolEscape     bool
	finalText      bool
}

func NewTaggedStreamParser() *TaggedStreamParser {
	return &TaggedStreamParser{textMode: BlockText}
}

func (p *TaggedStreamParser) Feed(chunk string) ([]TaggedStreamEvent, error) {
	var events []TaggedStreamEvent
	for _, char := range chunk {
		p.onChar(&events, char)
		if p.toolErr != nil {
			return nil, p.toolErr
		}
	}
	p.flushText(&events)
	return events, nil
}

func (p *TaggedStreamParser) Finish() ([]TaggedStreamEvent, error) {
	var events []TaggedStreamEvent
	if p.toolErr != nil {
		return nil, p.toolErr
	}
	if !p.terminalClosed {
		if p.toolDecoder != nil && (p.inToolJSON || (p.pendingTag && !p.inFinal && p.textMode != BlockThinking && isToolTagFragment(p.tagBuf.String()))) {
			return nil, fmt.Errorf("上游工具调用未完整结束")
		}
		if p.pendingTag {
			p.emitRaw(&events, p.tagBuf.String())
			p.pendingTag = false
			p.tagBuf.Reset()
		}
		if p.inToolJSON {
			p.appendText(&events, "<"+p.toolTag+">"+p.toolBuf.String())
			p.inToolJSON = false
		}
	}
	p.flushText(&events)
	p.closeBlock(&events)
	p.ensureStarted(&events)
	return events, nil
}

func (p *TaggedStreamParser) onChar(events *[]TaggedStreamEvent, char rune) {
	if p.terminalClosed {
		if p.toolTerminal && !unicode.IsSpace(char) {
			p.toolErr = fmt.Errorf("上游工具调用后含有额外内容")
		}
		return
	}
	// 工具参数里的标签是字面文本，例如写文件工具的代码内容。
	if p.toolDecoder != nil && p.inToolJSON && !p.pendingTag && (p.toolQuoted || char == '"') {
		p.toolBuf.WriteRune(char)
		switch {
		case p.toolEscape:
			p.toolEscape = false
		case char == '\\':
			p.toolEscape = true
		case char == '"':
			p.toolQuoted = !p.toolQuoted
		}
		return
	}
	if p.pendingTag {
		p.tagBuf.WriteRune(char)
		value := p.tagBuf.String()
		if isKnownTag(value) {
			p.pendingTag = false
			p.tagBuf.Reset()
			p.handleTag(events, value)
			return
		}
		if isTagPrefix(value) {
			return
		}
		if p.toolDecoder != nil && !p.inToolJSON && !p.inFinal && p.textMode != BlockThinking && isToolTagFragment(value) {
			p.toolErr = fmt.Errorf("上游工具调用标签格式不正确")
			return
		}
		if char == '<' {
			p.emitRaw(events, value[:len(value)-1])
			p.tagBuf.Reset()
			p.tagBuf.WriteByte('<')
			return
		}
		p.emitRaw(events, value)
		p.pendingTag = false
		p.tagBuf.Reset()
		return
	}
	if char == '<' {
		p.pendingTag = true
		p.tagBuf.Reset()
		p.tagBuf.WriteByte('<')
		return
	}
	p.emitRaw(events, string(char))
}

func isToolTagFragment(value string) bool {
	return strings.HasPrefix(value, "<tool_call") || strings.HasPrefix(value, "</tool_call")
}

func (p *TaggedStreamParser) emitRaw(events *[]TaggedStreamEvent, text string) {
	if text == "" {
		return
	}
	if p.inToolJSON {
		p.toolBuf.WriteString(text)
		return
	}
	p.appendText(events, text)
}

func (p *TaggedStreamParser) handleTag(events *[]TaggedStreamEvent, tag string) {
	if p.inFinal && tag != "</final_answer>" {
		p.appendText(events, tag)
		return
	}
	if p.inToolJSON && tag != "</"+p.toolTag+">" {
		p.toolBuf.WriteString(tag)
		return
	}
	if p.textMode == BlockThinking && tag != "</think>" {
		p.appendText(events, tag)
		return
	}
	switch tag {
	case "<think>":
		p.closeBlock(events)
		p.textMode = BlockThinking
	case "</think>":
		p.closeBlock(events)
		p.textMode = BlockText
	case "<final_answer>":
		p.closeBlock(events)
		p.textMode = BlockText
		p.inFinal = true
	case "</final_answer>":
		if p.inFinal {
			p.closeBlock(events)
			p.inFinal = false
			p.terminalClosed = true
		} else {
			p.appendText(events, tag)
		}
	case "<tool_call>", "<tool_calls>":
		p.closeBlock(events)
		p.inToolJSON = true
		p.toolTag = strings.Trim(tag, "<>")
		p.toolBuf.Reset()
	case "</tool_call>":
		if p.inToolJSON {
			p.finishToolJSON(events, true)
		} else if p.toolDecoder != nil {
			p.toolErr = fmt.Errorf("上游工具调用缺少开始标签")
		} else {
			p.appendText(events, tag)
		}
	case "</tool_calls>":
		if p.inToolJSON {
			p.finishToolJSON(events, false)
		} else if p.toolDecoder != nil {
			p.toolErr = fmt.Errorf("上游工具调用缺少开始标签")
		} else {
			p.appendText(events, tag)
		}
	}
}

func (p *TaggedStreamParser) finishToolJSON(events *[]TaggedStreamEvent, single bool) {
	raw := strings.TrimSpace(p.toolBuf.String())
	openTag := "<" + p.toolTag + ">"
	closeTag := "</" + p.toolTag + ">"
	p.inToolJSON = false
	p.toolBuf.Reset()
	var calls []TaggedToolCall
	var err error
	if p.toolDecoder != nil {
		calls, err = p.toolDecoder(raw, single)
		if err != nil {
			p.toolErr = err
			return
		}
		p.toolTerminal = true
	} else if single {
		calls, err = parseToolCallBlock(raw)
	} else {
		calls, err = parseToolCallsBlock(raw)
	}
	if err != nil {
		p.appendText(events, openTag+raw+closeTag)
		return
	}
	p.ensureStarted(events)
	p.terminalClosed = true
	for _, call := range calls {
		*events = append(*events, TaggedStreamEvent{Type: EventToolCall, Name: call.Name, Arguments: call.Arguments})
	}
}

func (p *TaggedStreamParser) ensureStarted(events *[]TaggedStreamEvent) {
	if p.messageStarted {
		return
	}
	p.messageStarted = true
	*events = append(*events, TaggedStreamEvent{Type: EventMessageStart})
}

func (p *TaggedStreamParser) appendText(events *[]TaggedStreamEvent, text string) {
	if p.toolDecoder != nil && p.inFinal && !p.finalText && strings.TrimSpace(text) != "" {
		p.finalText = true
	}
	p.ensureStarted(events)
	if p.openBlock != p.textMode {
		p.flushText(events)
		p.closeBlock(events)
		*events = append(*events, TaggedStreamEvent{Type: EventBlockStart, BlockType: p.textMode})
		p.openBlock = p.textMode
	}
	p.textBuf.WriteString(text)
}

func (p *TaggedStreamParser) flushText(events *[]TaggedStreamEvent) {
	if p.textBuf.Len() == 0 || p.openBlock == "" {
		return
	}
	*events = append(*events, TaggedStreamEvent{Type: EventBlockDelta, BlockType: p.openBlock, Text: p.textBuf.String()})
	p.textBuf.Reset()
}

func (p *TaggedStreamParser) closeBlock(events *[]TaggedStreamEvent) {
	if p.openBlock == "" {
		return
	}
	p.flushText(events)
	*events = append(*events, TaggedStreamEvent{Type: EventBlockEnd, BlockType: p.openBlock})
	p.openBlock = ""
}
