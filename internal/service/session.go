package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"claude2api/internal/config"
	"claude2api/internal/repository"
)

type sessionGate struct {
	token chan struct{}
	users int
}

var sessionGates = struct {
	sync.Mutex
	items map[string]*sessionGate
}{items: map[string]*sessionGate{}}
var sessionSlots = make(chan struct{}, 1)
var sessionQueue = make(chan struct{}, 128)

// 同一逻辑会话串行；等待可取消，闲置锁不永久驻留内存。
func acquireSession(ctx context.Context, key string) (func(), error) {
	limit := config.Get().SessionQueueLimit
	if limit <= 0 {
		limit = 8
	}
	if len(sessionQueue) >= limit {
		return nil, fmt.Errorf("请求排队已满，请稍后重试")
	}
	select {
	case sessionQueue <- struct{}{}:
	default:
		return nil, fmt.Errorf("请求排队已满，请稍后重试")
	}
	sessionGates.Lock()
	gate := sessionGates.items[key]
	if gate == nil {
		gate = &sessionGate{token: make(chan struct{}, 1)}
		sessionGates.items[key] = gate
	}
	gate.users++
	sessionGates.Unlock()
	releaseRef := func() {
		sessionGates.Lock()
		gate.users--
		if gate.users == 0 {
			delete(sessionGates.items, key)
		}
		sessionGates.Unlock()
	}
	select {
	case gate.token <- struct{}{}:
	case <-ctx.Done():
		releaseRef()
		<-sessionQueue
		return nil, ctx.Err()
	}
	var once sync.Once
	return func() { once.Do(func() { <-gate.token; releaseRef(); <-sessionQueue }) }, nil
}

type sessionReplay struct {
	Output string                 `json:"output"`
	Usage  repository.UsageRecord `json:"usage"`
}

func completeSession(model string, prompt Prompt, onText func(string)) (res CompletionResult, runErr error) {
	settings := config.Get()
	input := prompt.Session
	ctx := prompt.Context
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(settings.RequestTimeout)*time.Second)
	waitCtx, waitCancel := context.WithTimeout(ctx, time.Duration(settings.SessionQueueTimeout)*time.Second)
	release, err := acquireSession(waitCtx, input.Scope+":"+input.UserID+":"+input.ClientID)
	waitCancel()
	if err != nil {
		cancel()
		return res, &CompletionError{StatusCode: 429, Err: fmt.Errorf("会话等待超时，请稍后重试: %w", err)}
	}
	var once sync.Once
	unlock := func() { once.Do(func() { release(); cancel() }) }
	input.Release = unlock
	defer func() {
		if res.Finish == nil {
			unlock()
		}
	}()
	if err := checkSessionCapacity(int64(len(prompt.RawRequest)) * 2); err != nil {
		return res, err
	}
	incoming, err := normalizeSessionHistory(input.Messages, prompt.Images, input.Scope+":"+input.UserID)
	if err != nil {
		return res, err
	}
	var generationParameters map[string]json.RawMessage
	_ = json.Unmarshal(prompt.RawRequest, &generationParameters)
	controls := map[string]json.RawMessage{}
	for _, name := range []string{"max_tokens", "stop_sequences", "temperature", "top_p", "top_k", "tool_choice", "thinking", "output_config"} {
		if value, ok := generationParameters[name]; ok {
			controls[name] = value
		}
	}
	parameters, _ := json.Marshal(controls)
	visibilityVersion := ""
	if prompt.HideThinking {
		visibilityVersion = "messages-answer-only-v1"
	}
	// 升级展示策略后不重放旧版可见历史，已有会话按客户端实际历史恢复一次。
	fingerprint := hashSession(append(append([]byte(model+input.ConfigHash+visibilityVersion), parameters...), marshalHistory(incoming)...))
	session, err := repository.FindSession(input.Scope, input.UserID, input.ClientID)
	if err != nil {
		return res, err
	}
	if session == nil {
		session = &repository.ConversationSession{Scope: input.Scope, UserID: input.UserID, ClientSessionID: input.ClientID, State: "new"}
	}
	session.LastAPIKeyID = input.APIKeyID
	if (session.State == "active" || session.State == "needs_rebuild") && session.LastFingerprint == fingerprint && len(session.LastResponse) > 0 {
		var cached sessionReplay
		if json.Unmarshal(session.LastResponse, &cached) == nil {
			session.LastUsedAt = time.Now().UTC()
			session.ExpiresAt = session.LastUsedAt.Add(time.Duration(settings.SessionRetentionHours) * time.Hour)
			if err := repository.SaveSessionVersion(session, session.Version); err != nil {
				return res, err
			}
			if onText != nil {
				onText(cached.Output)
			}
			res = CompletionResult{Account: cached.Usage.Account, StatusCode: 200, Usage: &cached.Usage, Replayed: true, ReplayOutput: cached.Output}
			return res, nil
		}
	}
	var history []json.RawMessage
	_ = json.Unmarshal(session.History, &history)
	expected := append([]json.RawMessage{}, history...)
	if len(session.LastAssistant) > 0 {
		expected = append(expected, session.LastAssistant)
	}
	newMessages := incoming
	reason := "new_session"
	canContinue := session.State == "active" && session.Model == model && session.ConfigHash == input.ConfigHash && session.ExpiresAt.After(time.Now()) && session.ParentUUID != "" && historyPrefix(expected, incoming)
	if canContinue {
		newMessages = incoming[len(expected):]
		reason = "continue"
		if len(newMessages) == 0 {
			return res, fmt.Errorf("本轮没有新增消息，请补充问题或重试上一轮")
		}
	}
	if !canContinue && session.ID > 0 {
		reason = "history_rebuild"
		if session.Model != model {
			reason = "model_changed"
		} else if session.State != "active" {
			reason = session.State
		}
		if len(incoming) < 2 && len(expected) > 1 {
			return res, fmt.Errorf("此会话需要恢复，请携带完整历史重试，或创建新的客户端会话")
		}
	}
	slotCtx, slotCancel := context.WithTimeout(ctx, time.Duration(settings.SessionQueueTimeout)*time.Second)
	defer slotCancel()
	select {
	case sessionSlots <- struct{}{}:
	case <-slotCtx.Done():
		return res, fmt.Errorf("上游排队超时，请重试")
	}
	defer func() { <-sessionSlots }()
	session.PendingFingerprint = fingerprint
	session.PendingHistory = marshalHistory(incoming)
	session.LastUsedAt = time.Now().UTC()
	session.ExpiresAt = session.LastUsedAt.Add(time.Duration(settings.SessionRetentionHours) * time.Hour)
	oldAccountID := session.AccountID
	if !canContinue {
		session.ConversationUUID = ""
		session.ParentUUID = ""
		session.Generation++
	}
	session.State = "pending"
	if err = saveCurrentSession(session); err != nil {
		return res, err
	}
	tried := map[uint]bool{}
	var rawOutput strings.Builder
	for attempt := 0; attempt <= settings.RetryCount; attempt++ {
		runErr = nil
		var account *repository.Account
		if attempt == 0 && canContinue {
			for _, a := range repository.LoadAccounts() {
				if a.ID == session.AccountID && AccountUsable(&a) && AccountSupportsModel(&a, model) {
					copy := a
					account = &copy
					break
				}
			}
		}
		if account == nil {
			account = pickSessionAccount(model, tried)
		}
		if account == nil {
			runErr = errors.New("暂时没有可用账号，历史已保留，请稍后重试")
			break
		}
		tried[account.ID] = true
		if account.ID != session.AccountID || attempt > 0 {
			if oldAccountID != 0 && account.ID != oldAccountID {
				reason = "account_migrated"
			}
			if session.ConversationUUID != "" {
				session.Generation++
				reason = "account_migrated"
			}
			session.ConversationUUID = ""
			session.ParentUUID = ""
			newMessages = incoming
		}
		lease := clientFor(account, settings.Proxy)
		lockCtx, stopWaiting := context.WithTimeout(ctx, time.Duration(settings.SessionQueueTimeout)*time.Second)
		if err := lockSessionAccount(lockCtx, lease); err != nil {
			stopWaiting()
			runErr = fmt.Errorf("账号繁忙，请稍后重试: %w", err)
			break
		}
		stopWaiting()
		client := lease.ClaudeAI
		client.requestContext = ctx
		session.AccountID = account.ID
		session.AccountEmail = account.Email
		session.OrgUUID = account.OrgUUID
		session.Model = model
		session.ConfigHash = input.ConfigHash
		if !lease.ready {
			runErr = client.WarmUp()
			if runErr == nil {
				lease.ready = true
			}
		}
		if runErr == nil && account.OrgUUID == "" {
			_, runErr = client.GetUserInfo()
		}
		if runErr == nil && session.ConversationUUID == "" {
			session.ConversationUUID, runErr = client.CreateConversation(strings.TrimSuffix(model, "-thinking"), strings.HasSuffix(model, "-thinking"))
		}
		if runErr != nil {
			lease.Unlock()
			markSessionAccountFailure(account, 0, runErr)
			session.ConversationUUID = ""
			session.ParentUUID = ""
			continue
		}
		if err = saveCurrentSession(session); err != nil {
			lease.Unlock()
			return res, err
		}
		turn := prompt
		turn.Context = ctx
		turn.ParentUUID = session.ParentUUID
		turn.ResetOutput = func() {
			rawOutput.Reset()
			if prompt.ResetOutput != nil {
				prompt.ResetOutput()
			}
		}
		if input.Render != nil {
			turn.Text, runErr = input.Render(marshalHistory(newMessages))
		}
		if runErr == nil {
			turn.Images, runErr = historyImages(newMessages)
		}
		var files []string
		if runErr == nil && len(turn.Images) > 0 {
			files, runErr = client.UploadFile(turn.Images)
		}
		if runErr == nil {
			res.StatusCode, res.Usage, runErr = client.SendMessage(account.Email, session.ConversationUUID, strings.TrimSuffix(model, "-thinking"), turn, nil, files, func(text string) {
				rawOutput.WriteString(text)
				if onText != nil {
					onText(text)
				}
			})
		}
		res.Account = account.Email
		state := client.LastCompletion
		if runErr == nil && (!state.Completed || state.AssistantUUID == "") {
			runErr = errors.New("网页未返回完整的消息状态，请重试此轮")
		}
		if runErr == nil {
			session.ParentUUID = state.AssistantUUID
			persistSessionKey(account.Email, client, SessionKey(account))
			lease.Unlock()
			break
		}
		lease.Unlock()
		var refusal *UpstreamRefusalError
		if errors.As(runErr, &refusal) {
			// 拒绝与账号可用性无关，不标记冷却，也不迁移到其他账号再次提交。
			break
		}
		markSessionAccountFailure(account, res.StatusCode, runErr)
		if rawOutput.Len() > 0 {
			break
		}
		if res.StatusCode == 0 || res.StatusCode >= 500 {
			break
		}
		session.ConversationUUID = ""
		session.ParentUUID = ""
		newMessages = incoming
	}
	if runErr != nil {
		session.State = "uncertain"
		session.LastError = runErr.Error()
		_ = saveCurrentSession(session)
		_ = repository.AddSessionEvent(&repository.SessionEvent{SessionID: session.ID, Kind: "request_failed", Reason: session.LastError})
		var refusal *UpstreamRefusalError
		if errors.As(runErr, &refusal) {
			return res, &CompletionError{StatusCode: 400, Err: runErr}
		}
		return res, &CompletionError{StatusCode: 502, Err: runErr}
	}
	// 协议层构造好已交付历史后再提交；这样截断、工具转换与网页历史分别可追踪。
	res.Finish = func(assistant json.RawMessage, deliveredOutput string, deliveryErr error) error {
		defer unlock()
		if deliveryErr != nil {
			session.State = "uncertain"
			session.LastError = deliveryErr.Error()
			return repository.SaveSessionVersion(session, session.Version)
		}
		session.State = "active"
		session.History = marshalHistory(incoming)
		session.PendingHistory = nil
		session.LastAssistant = assistant
		session.LastFingerprint = fingerprint
		session.PendingFingerprint = ""
		session.LastError = ""
		session.LastUsedAt = time.Now().UTC()
		comparableOutput := rawOutput.String()
		if input.VisibleOutput != nil {
			comparableOutput = input.VisibleOutput(comparableOutput)
		}
		if deliveredOutput != comparableOutput {
			session.State = "needs_rebuild"
			session.LastError = "客户端输出被裁剪，下轮按已交付历史恢复"
		}
		if res.Usage != nil {
			cached, _ := json.Marshal(sessionReplay{Output: deliveredOutput, Usage: *res.Usage})
			session.LastResponse = cached
		}
		if reason == "account_migrated" {
			session.MigrationCount++
		}
		if err := repository.SaveSessionVersion(session, session.Version); err != nil {
			return err
		}
		if reason != "continue" {
			_ = repository.AddSessionEvent(&repository.SessionEvent{SessionID: session.ID, Generation: session.Generation, FromAccountID: oldAccountID, ToAccountID: session.AccountID, ConversationUUID: session.ConversationUUID, Kind: reason, Reason: fmt.Sprintf("网页会话版本 %d，账号 %d → %d", session.Generation, oldAccountID, session.AccountID)})
		}
		return nil
	}
	return res, nil
}

func lockSessionAccount(ctx context.Context, account *accountClient) error {
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		if account.TryLock() {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func saveCurrentSession(session *repository.ConversationSession) error {
	if session.ID == 0 {
		return repository.SaveSession(session)
	}
	return repository.SaveSessionVersion(session, session.Version)
}

func pickSessionAccount(model string, excluded map[uint]bool) *repository.Account {
	count := len(repository.LoadAccounts())
	for i := 0; i < count; i++ {
		account := pickAPIAccount(model)
		if account != nil && !excluded[account.ID] {
			return account
		}
	}
	return nil
}

func markSessionAccountFailure(account *repository.Account, status int, err error) {
	message := err.Error()
	lower := strings.ToLower(message)
	repository.UpdateAccount(account.Email, func(a *repository.Account) {
		a.LastError = message
		a.Failures++
		if status == 401 || strings.Contains(lower, "account_session_invalid") || strings.Contains(lower, "http 401") {
			a.Status = "expired"
			return
		}
		until := time.Now().UTC().Add(30 * time.Second)
		if status == 429 {
			duration := time.Minute
			var upstream *CompletionError
			if errors.As(err, &upstream) && upstream.RetryAfterSeconds > 0 {
				duration = time.Duration(upstream.RetryAfterSeconds) * time.Second
			}
			until = time.Now().UTC().Add(duration)
		}
		a.CooldownUntil = &until
	})
}
