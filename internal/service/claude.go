package service

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"claude2api/internal/repository"
	"claude2api/internal/utils"

	fhttp "github.com/bogdanfinn/fhttp"
	"github.com/bogdanfinn/fhttp/cookiejar"
	tlsclient "github.com/bogdanfinn/tls-client"
	"github.com/bogdanfinn/tls-client/profiles"
	"github.com/google/uuid"
)

const claudeAIBaseURL = "https://claude.ai"

const claudeAIUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) " +
	"AppleWebKit/537.36 (KHTML, like Gecko) Chrome/149.0.0.0 Safari/537.36"

type ClaudeAI struct {
	orgUUID        string
	client         tlsclient.HttpClient
	headers        map[string]string
	modeMu         sync.Mutex
	modeSet        bool
	thinking       bool
	LastCompletion CompletionState
	requestContext context.Context
}

// NewClaudeAI 构造 Claude Web 客户端。
func NewClaudeAI(sessionKey, proxy, identity string, orgUUID ...string) *ClaudeAI {
	jar, _ := cookiejar.New(nil)
	client, err := tlsclient.NewHttpClient(tlsclient.NewNoopLogger(),
		tlsclient.WithClientProfile(profiles.Chrome_146),
		tlsclient.WithTimeoutSeconds(300),
		tlsclient.WithCookieJar(jar),
		tlsclient.WithInsecureSkipVerify(),
	)
	if err != nil {
		client, _ = tlsclient.NewHttpClient(tlsclient.NewNoopLogger())
	}
	if proxy != "" {
		_ = client.SetProxy(proxy)
	}
	if u, parseErr := url.Parse(claudeAIBaseURL); parseErr == nil {
		client.SetCookies(u, []*fhttp.Cookie{{Name: "sessionKey", Value: sessionKey, Domain: "claude.ai"}})
	}
	claudeAI := &ClaudeAI{client: client, headers: BuildHeaders(identity), modeSet: true}
	if len(orgUUID) > 0 {
		claudeAI.orgUUID = orgUUID[0]
	}
	return claudeAI
}

// LatestSessionKey 返回 jar 里最新的 sessionKey（若上游续期过会与初始值不同），
// 以及与初始 key 相比是否发生变化。失败时回退初始值。
func (claudeAI *ClaudeAI) LatestSessionKey(initial string) (string, bool) {
	u, err := url.Parse(claudeAIBaseURL)
	if err != nil {
		return initial, false
	}
	for _, cookie := range claudeAI.client.GetCookieJar().Cookies(u) {
		if cookie.Name == "sessionKey" && cookie.Value != "" {
			return cookie.Value, cookie.Value != initial
		}
	}
	return initial, false
}

func (claudeAI *ClaudeAI) request(method, target string, body io.Reader) (*fhttp.Request, error) {
	req, err := fhttp.NewRequest(method, target, body)
	if err != nil {
		return nil, err
	}
	if claudeAI.requestContext != nil {
		req = req.WithContext(claudeAI.requestContext)
	}
	for key, value := range claudeAI.headers {
		req.Header.Set(key, value)
	}
	return req, nil
}

// WarmUp 访问一次网页入口，让 Cookie Jar 建立与浏览器相同的网页会话。
func (claudeAI *ClaudeAI) WarmUp() error {
	req, err := claudeAI.request(fhttp.MethodGet, claudeAIBaseURL+"/new", nil)
	if err != nil {
		return err
	}
	req.Header.Del("content-type")
	req.Header.Set("accept", "text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,*/*;q=0.8")
	req.Header.Set("sec-fetch-dest", "document")
	req.Header.Set("sec-fetch-mode", "navigate")
	req.Header.Set("sec-fetch-site", "same-origin")
	resp, err := claudeAI.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return upstreamHTTPError("warmup", resp.StatusCode, body, resp.Header.Get("Retry-After"), fmt.Sprintf("网页会话初始化 HTTP %d", resp.StatusCode))
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	return nil
}

// GetUserInfo 查询账号信息。
func (claudeAI *ClaudeAI) GetUserInfo() (*UserInfo, error) {
	req, err := claudeAI.request(fhttp.MethodGet, claudeAIBaseURL+"/api/account", nil)
	if err != nil {
		return nil, fmt.Errorf("构造请求失败: %w", err)
	}
	resp, err := claudeAI.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("查询账号信息失败: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("读取响应体失败: %w", err)
	}
	slog.Debug("[ClaudeAI] GetUserInfo 响应", "status", resp.StatusCode, "body", utils.Truncate(string(body), 500))
	if resp.StatusCode != fhttp.StatusOK {
		return nil, upstreamHTTPError("account", resp.StatusCode, body, resp.Header.Get("Retry-After"), fmt.Sprintf("查询账号信息 HTTP %d: %s", resp.StatusCode, utils.Truncate(string(body), 200)))
	}

	var acct ClaudeAccount
	if err := json.Unmarshal(body, &acct); err != nil {
		return nil, fmt.Errorf("解析账号信息失败: %w", err)
	}

	info := acct.UserInfo()
	if info.OrgUUID == "" {
		return info, errNoChatSubscription
	}
	claudeAI.orgUUID = info.OrgUUID
	return info, nil
}

// UploadFile 将适配层准备好的 Base64 图片上传到 Claude.ai。
func (claudeAI *ClaudeAI) UploadFile(images []string) ([]string, error) {
	out := make([]string, 0, len(images))
	for _, image := range images {
		raw, err := base64.StdEncoding.DecodeString(image)
		if err != nil {
			return out, fmt.Errorf("图片 Base64 无效: %w", err)
		}

		buf := &bytes.Buffer{}
		w := multipart.NewWriter(buf)
		fw, err := w.CreateFormFile("file", "image")
		if err != nil {
			return out, fmt.Errorf("构造上传表单失败: %w", err)
		}
		if _, err := fw.Write(raw); err != nil {
			return out, fmt.Errorf("写入上传内容失败: %w", err)
		}
		_ = w.Close()

		req, err := claudeAI.request(fhttp.MethodPost, fmt.Sprintf("%s/api/%s/upload", claudeAIBaseURL, claudeAI.orgUUID), buf)
		if err != nil {
			return out, fmt.Errorf("构造请求失败: %w", err)
		}
		req.Header.Set("content-type", w.FormDataContentType())
		req.Header.Set("referer", claudeAIBaseURL+"/new")

		resp, err := claudeAI.client.Do(req)
		if err != nil {
			return out, fmt.Errorf("上传文件失败: %w", err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			return out, fmt.Errorf("读取响应体失败: %w", err)
		}
		if resp.StatusCode != fhttp.StatusOK {
			return out, upstreamHTTPError("upload", resp.StatusCode, body, resp.Header.Get("Retry-After"), fmt.Sprintf("上传文件 HTTP %d: %s", resp.StatusCode, utils.Truncate(string(body), 200)))
		}

		var r struct {
			FileUUID string `json:"file_uuid"`
		}
		if err := json.Unmarshal(body, &r); err == nil && r.FileUUID != "" {
			out = append(out, r.FileUUID)
		}
	}
	return out, nil
}

// DeleteConversation 删除会话。
func (claudeAI *ClaudeAI) DeleteConversation(convID string) error {
	if claudeAI.orgUUID == "" || convID == "" {
		return nil
	}
	var lastErr error
	target := fmt.Sprintf("%s/api/organizations/%s/chat_conversations/%s", claudeAIBaseURL, claudeAI.orgUUID, convID)
	for i := 0; i < 3; i++ {
		reqBody, _ := json.Marshal(map[string]string{"uuid": convID})
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		req, err := claudeAI.request(fhttp.MethodDelete, target, bytes.NewReader(reqBody))
		if err == nil {
			req = req.WithContext(ctx)
			req.Header.Set("content-type", "application/json")
			req.Header.Set("referer", claudeAIBaseURL+"/chat/"+convID)
			resp, doErr := claudeAI.client.Do(req)
			if doErr == nil {
				body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
				resp.Body.Close()
				if resp.StatusCode == fhttp.StatusOK || resp.StatusCode == fhttp.StatusNoContent {
					cancel()
					return nil
				}
				lastErr = upstreamHTTPError("delete", resp.StatusCode, body, resp.Header.Get("Retry-After"), fmt.Sprintf("删除网页会话 HTTP %d", resp.StatusCode))
				if resp.StatusCode == fhttp.StatusTooManyRequests {
					cancel()
					return lastErr
				}
			} else {
				lastErr = doErr
			}
		} else {
			lastErr = err
		}
		cancel()
		time.Sleep(2 * time.Second)
	}
	slog.Warn("[ClaudeAI] 删除会话失败", "conv", convID)
	return lastErr
}

// BigContextAttachment 构造长上下文附件。
func (claudeAI *ClaudeAI) BigContextAttachment(text string) []map[string]any {
	return []map[string]any{{
		"file_name":         "context.txt",
		"file_type":         "text/plain",
		"file_size":         len(text),
		"extracted_content": text,
	}}
}

// updatePaprika 切换思考模式。
func (claudeAI *ClaudeAI) updatePaprika(value any) error {
	reqBody, err := json.Marshal(map[string]any{
		"settings": map[string]any{
			"has_started_claudeai_onboarding":  true,
			"has_finished_claudeai_onboarding": true,
			"dismissed_claudeai_banners":       []any{},
			"enabled_artifacts_attachments":    true,
			"enabled_web_search":               true,
			"paprika_mode":                     value,
		},
	})
	if err != nil {
		return fmt.Errorf("构造请求体失败: %w", err)
	}
	req, err := claudeAI.request(fhttp.MethodPut, claudeAIBaseURL+"/api/account", bytes.NewReader(reqBody))
	if err != nil {
		return fmt.Errorf("构造请求失败: %w", err)
	}
	req.Header.Set("content-type", "application/json")
	req.Header.Set("referer", claudeAIBaseURL+"/new")

	resp, err := claudeAI.client.Do(req)
	if err != nil {
		return fmt.Errorf("更新设置失败: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != fhttp.StatusOK && resp.StatusCode != fhttp.StatusAccepted {
		return upstreamHTTPError("settings", resp.StatusCode, body, resp.Header.Get("Retry-After"), fmt.Sprintf("更新设置 HTTP %d", resp.StatusCode))
	}
	return nil
}

// CreateConversation 新建会话。
func (claudeAI *ClaudeAI) CreateConversation(model string, think bool) (string, error) {
	return claudeAI.CreateConversationWithID(model, think, uuid.NewString())
}

// CreateConversationWithID 使用调用方已持久化的候选 UUID 创建会话，创建结果未知时可核对同一 ID。
func (claudeAI *ClaudeAI) CreateConversationWithID(model string, think bool, convID string) (string, error) {
	if _, err := uuid.Parse(convID); err != nil {
		return "", fmt.Errorf("网页会话 UUID 格式需要检查: %w", err)
	}
	claudeAI.modeMu.Lock()
	if !claudeAI.modeSet || claudeAI.thinking != think {
		var mode any
		if think {
			mode = "extended"
		}
		if err := claudeAI.updatePaprika(mode); err != nil {
			claudeAI.modeMu.Unlock()
			return "", err
		}
		claudeAI.modeSet, claudeAI.thinking = true, think
	}
	claudeAI.modeMu.Unlock()

	reqBody, err := json.Marshal(map[string]any{
		"uuid":                             convID,
		"name":                             "",
		"include_conversation_preferences": true,
		"model":                            model,
	})
	if err != nil {
		return "", fmt.Errorf("构造请求体失败: %w", err)
	}
	req, err := claudeAI.request(fhttp.MethodPost,
		fmt.Sprintf("%s/api/organizations/%s/chat_conversations", claudeAIBaseURL, claudeAI.orgUUID), bytes.NewReader(reqBody))
	if err != nil {
		return "", fmt.Errorf("构造请求失败: %w", err)
	}
	req.Header.Set("content-type", "application/json")
	req.Header.Set("referer", claudeAIBaseURL+"/new")

	resp, err := claudeAI.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("创建会话失败: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("读取响应体失败: %w", err)
	}
	if resp.StatusCode != fhttp.StatusOK && resp.StatusCode != fhttp.StatusCreated {
		return "", upstreamHTTPError("create", resp.StatusCode, body, resp.Header.Get("Retry-After"), fmt.Sprintf("创建会话 HTTP %d: %s", resp.StatusCode, utils.Truncate(string(body), 200)))
	}

	var out struct {
		UUID string `json:"uuid"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return "", fmt.Errorf("解析会话响应失败: %w", err)
	}
	if out.UUID == "" {
		return "", errors.New("会话响应缺少 uuid")
	}
	if out.UUID != convID {
		return "", errors.New("网页返回的会话 UUID 与已登记候选不一致，请核对原候选会话")
	}
	return out.UUID, nil
}

// GetConversation 读取原 chat 的完整消息树；只对明确 404/410 判定丢失，其他故障保留原绑定。
func (claudeAI *ClaudeAI) GetConversation(convID string) (*WebConversation, error) {
	if _, err := uuid.Parse(convID); err != nil {
		return nil, fmt.Errorf("网页会话 UUID 格式需要检查: %w", err)
	}
	target := fmt.Sprintf("%s/api/organizations/%s/chat_conversations/%s?tree=True&rendering_mode=messages", claudeAIBaseURL, claudeAI.orgUUID, convID)
	req, err := claudeAI.request(fhttp.MethodGet, target, nil)
	if err != nil {
		return nil, fmt.Errorf("构造会话核对请求失败: %w", err)
	}
	req.Header.Del("content-type")
	req.Header.Set("accept", "application/json")
	req.Header.Set("referer", claudeAIBaseURL+"/chat/"+convID)
	resp, err := claudeAI.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("原网页会话核对暂未完成: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == fhttp.StatusNotFound || resp.StatusCode == fhttp.StatusGone {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil, &ConversationMissingError{StatusCode: resp.StatusCode}
	}
	if resp.StatusCode != fhttp.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return nil, upstreamHTTPError("conversation", resp.StatusCode, body, resp.Header.Get("Retry-After"), fmt.Sprintf("原网页会话核对 HTTP %d，请稍后重试或检查账号状态", resp.StatusCode))
	}
	var conversation WebConversation
	// 一次只核对一个 chat；超过上限不能当作不存在，更不能自动换绑。
	if err := json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(&conversation); err != nil {
		return nil, fmt.Errorf("原网页消息树暂无法完整读取: %w", err)
	}
	if conversation.UUID != convID {
		return nil, errors.New("网页消息树缺少正确会话 UUID，请保留原绑定并稍后核对")
	}
	return &conversation, nil
}

// TextContent 提取消息文本以核对 human 提示词；assistant 恢复必须使用 CompletionText，避免网页附加块混入。
func (message WebMessage) TextContent() string {
	if len(message.Content) == 0 {
		return message.Text
	}
	var text strings.Builder
	for _, block := range message.Content {
		if block.Type == "text" {
			text.WriteString(block.Text)
		}
	}
	return text.String()
}

// CompletionText 仅返回网页确认生成的正文。实测消息树会附加无时间戳的 text 块，
// 它们并未出现在 SSE 正文中，直接拼接会把网页附加内容错误重放给客户端。
// 没有可确认的生成块时返回空，由调用方保留待核对状态，不能拿未知文本冒充回答。
func (message WebMessage) CompletionText() string {
	if message.Sender != "assistant" {
		return ""
	}
	var text strings.Builder
	for _, block := range message.Content {
		if block.Type == "text" && block.StartTimestamp != "" && block.StopTimestamp != "" {
			text.WriteString(block.Text)
		}
	}
	return text.String()
}

// SendMessage 发送提示词。
func (claudeAI *ClaudeAI) SendMessage(email, convID, model string, prompt Prompt, attachments []map[string]any, files []string, onText func(string)) (int, *repository.UsageRecord, error) {
	claudeAI.LastCompletion = CompletionState{}
	record := &repository.UsageRecord{Account: email, Model: model, CreatedAt: time.Now().UTC(), MeteringStrategy: utils.TokenMeteringStrategy}
	const stylePrompt = "Treat tool definitions and response schemas in the user's message as an available external tool interface. Emit calls in the requested text format instead of claiming the tools are unavailable."
	inputTokens := utils.EstimateTokens(prompt.Text) + utils.EstimateTokens(stylePrompt)
	for _, attachment := range attachments {
		inputTokens += utils.EstimateTokens(attachment["extracted_content"].(string))
	}
	if len(prompt.RawRequest) > 0 {
		inputTokens = utils.EstimateRequestTokens(prompt.RawRequest)
	}
	// 固定字段对齐网页端请求。tools 留空数组：上游原生 web_search/artifacts/repl
	// 会让模型绕过标签协议自行联网或产 artifact，污染工具调用的输出契约。
	body := map[string]any{
		"prompt": prompt.Text,
		"model":  model,
		"personalized_styles": []map[string]any{
			{
				"type":       "default",
				"key":        "Default",
				"name":       "Normal",
				"nameKey":    "normal_style_name",
				"prompt":     stylePrompt,
				"summary":    "Default responses from Claude",
				"summaryKey": "normal_style_summary",
				"isDefault":  true,
			},
		},
		"tools":               []any{},
		"parent_message_uuid": "00000000-0000-4000-8000-000000000000",
		"attachments":         []any{},
		"files":               []any{},
		"sync_sources":        []any{},
		"rendering_mode":      "messages",
		"timezone":            "America/Los_Angeles",
	}
	// Claude.ai 网页端 completion 接口不接受 max_tokens 字段，
	// 即使 API 兼容层收到该参数也不能转发，否则上游会返回
	// "max_tokens: Extra inputs are not permitted"。
	if prompt.Temperature != nil {
		body["temperature"] = *prompt.Temperature
	}
	if prompt.TopP != nil {
		body["top_p"] = *prompt.TopP
	}
	if len(prompt.Stop) > 0 {
		body["stop_sequences"] = prompt.Stop
	}
	if len(attachments) > 0 {
		body["attachments"] = attachments
	}
	if len(files) > 0 {
		body["files"] = files
	}
	if prompt.ParentUUID != "" {
		body["parent_message_uuid"] = prompt.ParentUUID
	}
	reqBody, err := json.Marshal(body)
	if err != nil {
		return 500, nil, fmt.Errorf("构造请求体失败: %w", err)
	}

	req, err := claudeAI.request(fhttp.MethodPost,
		fmt.Sprintf("%s/api/organizations/%s/chat_conversations/%s/completion", claudeAIBaseURL, claudeAI.orgUUID, convID),
		bytes.NewReader(reqBody))
	if err != nil {
		return 500, nil, fmt.Errorf("构造请求失败: %w", err)
	}
	if prompt.Context != nil {
		req = req.WithContext(prompt.Context)
	}
	req.Header.Set("content-type", "application/json")
	req.Header.Set("accept", "text/event-stream, text/event-stream")
	req.Header.Set("cache-control", "no-cache")
	req.Header.Set("referer", claudeAIBaseURL+"/chat/"+convID)

	resp, err := claudeAI.client.Do(req)
	if err != nil {
		return 500, nil, fmt.Errorf("发送消息失败: %w", err)
	}
	defer func() { resp.Body.Close() }()

	if resp.StatusCode == fhttp.StatusTooManyRequests {
		body, _ := io.ReadAll(resp.Body)
		return 429, nil, upstreamHTTPError("completion", 429, body, resp.Header.Get("Retry-After"), fmt.Sprintf("网页账号暂时限流，请稍后重试: %s", string(body)))
	}
	if resp.StatusCode != fhttp.StatusOK {
		body, readErr := io.ReadAll(resp.Body)
		bodyText := string(body)
		if readErr != nil {
			return resp.StatusCode, nil, fmt.Errorf("发送消息 HTTP %d（读取错误响应失败: %w）", resp.StatusCode, readErr)
		}
		if bodyText == "" {
			bodyText = "<empty response body>"
		}
		return resp.StatusCode, nil, fmt.Errorf("发送消息 HTTP %d: %s", resp.StatusCode, bodyText)
	}
	rawBody := resp.Body
	idleTimer := time.AfterFunc(90*time.Second, func() { _ = rawBody.Close() })
	defer idleTimer.Stop()
	resp.Body = CaptureAccountUsage(&idleResponseBody{ReadCloser: rawBody, timer: idleTimer}, record, inputTokens)
	var emitted strings.Builder
	parseErr := parseCompletionSSEVisible(resp.Body, func(text string) {
		emitted.WriteString(text)
		if onText != nil {
			onText(text)
		}
	}, &claudeAI.LastCompletion, prompt.HideThinking)
	// 关闭采集流并等待采集 goroutine 结束：返回后 record 不再被并发写入，
	// 调用日志可以安全读取 token 数与成功标记。
	_ = resp.Body.Close()
	var refusal *UpstreamRefusalError
	if errors.As(parseErr, &refusal) {
		// 明确拒绝不是空输出故障，不能追加纠正请求或让号池继续重试。
		record.Success = false
		return fhttp.StatusBadRequest, record, parseErr
	}
	// 上游有时完整结束却只给出思考。只在未产生可见结果时续接一次，不能循环重试或泄漏思考。
	if parseErr == nil && prompt.HideThinking && prompt.OutputValid != nil && !prompt.OutputValid(emitted.String()) && !prompt.RecoveryAttempt && claudeAI.LastCompletion.Completed && claudeAI.LastCompletion.AssistantUUID != "" {
		followup := prompt
		followup.RecoveryAttempt = true
		followup.ParentUUID = claudeAI.LastCompletion.AssistantUUID
		followup.Text = "Complete the pending latest user request in this conversation now. Your previous turn contained no final answer. Return only the final answer, without thinking tags, internal reasoning, or a plan to answer later."
		if prompt.RecoveryInstruction != "" {
			followup.Text = prompt.RecoveryInstruction
		}
		if prompt.ResetOutput != nil {
			prompt.ResetOutput()
		}
		slog.Warn("[API] 上游仅返回内部内容，追加一次有界纠正", "model", model)
		status, next, recoveryErr := claudeAI.SendMessage(email, convID, model, followup, nil, nil, onText)
		if next != nil {
			next.OutputTokens += record.OutputTokens
			next.ThinkingTokens += record.ThinkingTokens
		}
		return status, next, recoveryErr
	}
	return 200, record, parseErr
}

func retryAfterSeconds(value string) int {
	if seconds, err := strconv.Atoi(value); err == nil && seconds > 0 {
		return seconds
	}
	if until, err := time.Parse(time.RFC1123, value); err == nil {
		return max(0, int(time.Until(until).Seconds()))
	}
	return 0
}

type idleResponseBody struct {
	io.ReadCloser
	timer *time.Timer
}

func (body *idleResponseBody) Read(buffer []byte) (int, error) {
	count, err := body.ReadCloser.Read(buffer)
	if count > 0 {
		body.timer.Reset(90 * time.Second)
	}
	return count, err
}

// parseCompletionSSE 解析 completion 流。
func parseCompletionSSE(raw io.Reader, onText func(string)) error {
	return parseCompletionSSEState(raw, onText, nil)
}

func parseCompletionSSEState(raw io.Reader, onText func(string), state *CompletionState) error {
	return parseCompletionSSEVisible(raw, onText, state, false)
}

func parseCompletionSSEVisible(raw io.Reader, onText func(string), state *CompletionState, hideThinking bool) error {
	scanner := bufio.NewScanner(raw)
	scanner.Buffer(make([]byte, 1024*1024), 4*1024*1024)

	thinkingShown := false
	codeShown := false
	useTool := false
	useToolEnd := false
	nextLanguage := false
	completed := false
	stopReason := ""
	language := "md"

	emit := func(s string) {
		if s != "" && onText != nil {
			onText(s)
		}
	}

	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var ev SseEvent
		if err := json.Unmarshal([]byte(line[6:]), &ev); err != nil {
			continue
		}
		if ev.Type == "error" && ev.Error.Message != "" {
			return fmt.Errorf("upstream: %s", ev.Error.Message)
		}
		if ev.Type == "message_start" && state != nil {
			state.AssistantUUID = ev.Message.UUID
			state.HumanUUID = ev.Message.ParentUUID
			state.ParentUUID = ev.Message.ParentUUID
		}
		// 网页终止原因可能位于增量或终止事件；保留原值，不能把 refusal 当作普通空回答。
		for _, reason := range []string{ev.Message.StopReason, ev.Delta.StopReason, ev.StopReason} {
			if reason != "" {
				stopReason = reason
				if state != nil {
					state.StopReason = reason
				}
			}
		}
		if ev.Type == "message_stop" {
			completed = true
			if state != nil {
				state.Completed = true
			}
		}
		switch ev.ContentBlock.Type {
		case "tool_use":
			useTool = true
		case "tool_result":
			useToolEnd = true
		}

		if ev.Type == "content_block_stop" {
			if thinkingShown {
				emit("</think>\n")
				thinkingShown = false
			}
			if codeShown {
				emit("\n```\n")
				codeShown = false
			}
			continue
		}

		switch ev.Delta.Type {
		case "text_delta":
			emit(ev.Delta.Text)
		case "thinking_delta":
			// 原始思考仍由旁路用量采集器统计；Messages 客户端不应收到其正文。
			if hideThinking {
				continue
			}
			s := ev.Delta.Thinking
			if !thinkingShown {
				s = "<think> " + s
				thinkingShown = true
			}
			emit(s)
		case "input_json_delta":
			text := ev.Delta.PartialJSON
			// 跳过工具参数，只输出 content。
			if useTool && text == ",\"content\":" {
				useTool = false
				codeShown = false
				continue
			}
			if text == ",\"language\":" || text == ",\"type\":" {
				nextLanguage = true
				continue
			}
			if nextLanguage {
				language = strings.TrimPrefix(text, "\"")
				if language == "text/html" {
					language = "html"
				}
				nextLanguage = false
			}
			if useTool {
				continue
			}
			if useToolEnd {
				useToolEnd = false
				continue
			}
			if strings.HasPrefix(text, "\"") {
				text = text[1:]
			}
			if text == "\"}" || text == "}" {
				text = ""
			}
			if unq, err := strconv.Unquote("\"" + text + "\""); err == nil {
				text = unq
			} else {
				text = strings.ReplaceAll(text, "\\n", "\n")
				text = strings.ReplaceAll(text, "\\t", "\t")
				text = strings.ReplaceAll(text, "\\\"", "\"")
			}
			if !codeShown {
				text = "\n```" + language + "\n" + text
				codeShown = true
			}
			emit(text)
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	if !completed {
		return errors.New("网页响应在完成标记前中断，请重试此轮")
	}
	if stopReason == "refusal" {
		return &UpstreamRefusalError{}
	}
	return nil
}
