package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"claude2api/internal/config"
	"claude2api/internal/repository"
	"claude2api/internal/utils"
	"github.com/google/uuid"
)

const webRootUUID = "00000000-0000-4000-8000-000000000000"

// completeSession 将稳定绑定与轮次恢复分开；只有真实账号不可用或原 chat 丢失才替换绑定。
func completeSession(model string, prompt Prompt, onText func(string)) (res CompletionResult, runErr error) {
	releaseAccountCooldowns()
	settings, input := config.Get(), prompt.Session
	leaveQueue, err := admitSession(settings)
	if err != nil {
		return res, sessionError(429, "%v", err)
	}
	ctx := prompt.Context
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(settings.RequestTimeout)*time.Second)
	defer func() {
		if res.Finish == nil {
			cancel()
			leaveQueue()
		}
	}()
	releaseCapacity, err := reserveSessionCapacity(ctx, int64(len(prompt.RawRequest))*2)
	if err != nil {
		return res, err
	}
	defer func() {
		if res.Finish == nil {
			releaseCapacity()
		}
	}()
	incoming, err := normalizeSessionHistory(input.Messages, prompt.Images, input.Scope+":"+input.UserID)
	if err != nil {
		return res, sessionError(400, "%v", err)
	}
	if input.InferenceScope != "" {
		clientID, ambiguous, err := repository.FindInferredSession(input.InferenceScope, incoming, time.Now().UTC())
		if err != nil {
			return res, err
		}
		if ambiguous {
			return res, sessionError(409, "这段历史同时对应多个聊天，请让客户端提交会话标识，或新建聊天继续")
		}
		if clientID == "" {
			clientID = InferredSessionPrefix + uuid.NewString()
		}
		input.ClientID = clientID
	}
	waitCtx, stopWaiting := context.WithTimeout(ctx, time.Duration(settings.SessionQueueTimeout)*time.Second)
	release, err := acquireSession(waitCtx, sessionLockKey(input.Scope, input.UserID, input.ClientID))
	stopWaiting()
	if err != nil {
		return res, sessionError(429, "会话等待超时，请稍后重试: %v", err)
	}
	input.Release = func() { release(); cancel(); leaveQueue(); releaseCapacity() }
	defer func() {
		if res.Finish == nil {
			input.Release()
		}
	}()
	fingerprint := sessionRequestFingerprint(model, prompt, incoming)
	session, err := repository.FindSession(input.Scope, input.UserID, input.ClientID)
	if err != nil {
		return res, err
	}
	if session == nil {
		session = &repository.ConversationSession{Scope: input.Scope, UserID: input.UserID, ClientSessionID: input.ClientID, InferenceScope: input.InferenceScope, State: "new", Generation: 1}
	}
	if session.State == "closed" {
		return res, sessionError(409, "此会话已由管理员结束，请新建客户端会话")
	}
	needsCheck := session.State == "needs_rebuild"
	expired := session.ID != 0 && (session.State == "expired" || !session.ExpiresAt.After(time.Now()))
	session.LastAPIKeyID = input.APIKeyID
	session.LastUsedAt = time.Now().UTC()
	session.ExpiresAt = session.LastUsedAt.Add(time.Duration(settings.SessionRetentionHours) * time.Hour)
	if err = saveCurrentSession(session); err != nil {
		return res, err
	}
	if !expired {
		if err = seedLegacySession(session, input); err != nil {
			return res, err
		}
	}
	tried := map[uint]bool{}
	forceReplacement := expired
	replacementReason := "new_session"
	if expired {
		replacementReason = "expired_rebound"
	}
	var releaseAttempt func()
	endAttempt := func() {
		if releaseAttempt != nil {
			releaseAttempt()
			releaseAttempt = nil
		}
	}
	defer endAttempt()
	for attempt := 0; attempt <= settings.RetryCount; attempt++ {
		account, candidate, selectErr := selectBoundAccount(session, model, tried, forceReplacement, replacementReason)
		if selectErr != nil {
			return res, selectErr
		}
		generation, convID := session.Generation, session.ConversationUUID
		if candidate {
			generation, convID = session.CandidateGeneration, session.CandidateConversationUUID
		}
		res.Account = account.Email
		lease := clientFor(account, settings.Proxy)
		accountCtx, stopAccount := context.WithTimeout(ctx, time.Duration(settings.SessionQueueTimeout)*time.Second)
		releaseGeneration, slotErr := lease.acquireGeneration(accountCtx)
		stopAccount()
		if slotErr != nil {
			return res, sessionError(429, "账号繁忙，请稍后重试: %v", slotErr)
		}
		releaseAttempt = releaseGeneration
		slotCtx, stopSlot := context.WithTimeout(ctx, time.Duration(settings.SessionQueueTimeout)*time.Second)
		releaseSlot, slotErr := sessionSlots.acquire(slotCtx)
		stopSlot()
		if slotErr != nil {
			return res, sessionError(429, "上游排队超时，请重试")
		}
		releaseAttempt = func() { releaseSlot(); releaseGeneration() }
		// 等全局槽位时不能持账号锁，否则在途生成无法重新加锁并归还槽位。
		lockCtx, stopLock := context.WithTimeout(ctx, time.Duration(settings.SessionQueueTimeout)*time.Second)
		lockErr := lockSessionAccount(lockCtx, lease)
		stopLock()
		if lockErr != nil {
			return res, sessionError(429, "账号繁忙，请稍后重试: %v", lockErr)
		}
		releaseAttempt = func() { lease.Unlock(); releaseSlot(); releaseGeneration() }
		orgUUID := session.OrgUUID
		if candidate {
			orgUUID = session.CandidateOrgUUID
			if orgUUID == "" {
				return res, failBoundRequest(session, errors.New("旧候选缺少组织记录，请保留会话并核对候选所属组织"), 409)
			}
		}
		account, runErr = prepareAccountClient(lease, account, settings.Proxy, model, orgUUID)
		if runErr != nil {
			return res, failBoundRequest(session, runErr, 429)
		}
		client := lease.ClaudeAI
		client.requestContext = ctx
		status := 0
		createdChat := false
		if !lease.ready {
			runErr = client.WarmUp()
			if runErr == nil {
				lease.ready = true
			}
		}
		if runErr == nil && account.OrgUUID == "" {
			_, runErr = client.GetUserInfo()
		}
		if runErr == nil && candidate && !session.CandidateReady {
			// 候选 UUID 已持久化；创建结果未知时始终核对同一个 ID，不能连续制造新 chat。
			var found *WebConversation
			found, runErr = client.GetConversation(convID)
			var missing *ConversationMissingError
			if errors.As(runErr, &missing) {
				_, runErr = client.CreateConversationWithID(strings.TrimSuffix(model, "-thinking"), strings.HasSuffix(model, "-thinking"), convID)
				createdChat = runErr == nil
			}
			if runErr == nil {
				_ = found
				session.CandidateReady = true
				runErr = saveCurrentSession(session)
			}
		}
		if runErr == nil && needsCheck && !candidate {
			_, runErr = client.GetConversation(convID)
			if runErr == nil {
				needsCheck = false
				_ = sessionEvent(session, "chat_recovered", "已核对原网页会话，账号和 chat 保持不变", account.ID, account.ID)
			}
		}
		var turn *repository.SessionTurn
		var output strings.Builder
		if runErr == nil {
			turn, runErr = repository.FindSessionTurn(session.ID, generation, fingerprint)
		}
		if runErr == nil && turn != nil && (turn.Status == "pending" || turn.Status == "uncertain") {
			status, res.Usage, runErr = recoverSessionTurn(client, convID, turn, prompt)
		}
		if runErr == nil && turn != nil && turn.Status == "completed" && input.VisibleOutput == nil {
			// 重试可以变更流式开关等非业务字段；工具 ID 以首次交付时保存的为准。
			input.ReplayToolIDs, runErr = deliveredSessionToolIDs(turn)
		}
		if runErr == nil && turn != nil && (turn.Status == "completed" || turn.Status == "generated") {
			_ = json.Unmarshal(turn.Usage, &res.Usage)
			res.StatusCode = 200
			res.Replayed = turn.Status == "completed"
			res.ReplayOutput = turn.ReplayOutput
			output.WriteString(turn.ReplayOutput)
			if onText != nil {
				onText(turn.ReplayOutput)
			}
		} else if runErr == nil {
			checkpoint, routeErr := selectSessionParent(session.ID, generation, incoming, input, model)
			if routeErr != nil {
				runErr = routeErr
			} else {
				parent, offset, headID, route := webRootUUID, 0, uint(0), "branch_created"
				if checkpoint != nil {
					parent, offset, headID, route = checkpoint.AssistantUUID, checkpoint.OutputDepth, checkpoint.OutputHeadID, "continue"
				}
				text := prompt.Text
				if input.Render != nil {
					text, runErr = input.Render(marshalHistory(incoming[offset:]))
				}
				var images, files []string
				if runErr == nil {
					images, runErr = historyImages(incoming[offset:])
				}
				if runErr == nil && len(images) > 0 {
					files, runErr = client.UploadFile(images)
				}
				if runErr == nil {
					head, headErr := repository.AppendSessionHistory(session.ID, headID, incoming[offset:])
					runErr = headErr
					if runErr == nil {
						turn = &repository.SessionTurn{SessionID: session.ID, Generation: generation, RequestFingerprint: fingerprint, InputHeadID: head.ID, ParentUUID: parent, SystemHash: input.SystemHash, Model: model, PromptHash: webPromptHash(text), Status: "pending"}
						runErr = repository.SaveSessionTurn(turn)
					}
					if runErr == nil {
						session.State = "pending"
						runErr = saveCurrentSession(session)
					}
					if runErr == nil {
						slog.Debug("[会话] 网页转发", "binding_id", session.ID, "route", route, "matched_messages", offset, "new_messages", len(incoming)-offset, "prompt_bytes", len(text), "new_chat", createdChat)
						request := prompt
						request.Context = ctx
						request.Text = text
						request.ParentUUID = parent
						request.ResetOutput = func() {
							output.Reset()
							if prompt.ResetOutput != nil {
								prompt.ResetOutput()
							}
						}
						var state CompletionState
						status, res.Usage, state, runErr = lease.sendAccountMessage(account.Email, convID, strings.TrimSuffix(model, "-thinking"), request, nil, files, func(text string) {
							output.WriteString(text)
							if onText != nil {
								onText(text)
							}
						})
						turn.HumanUUID, turn.AssistantUUID, turn.StopReason = state.HumanUUID, state.AssistantUUID, state.StopReason
						turn.ReplayOutput = output.String()
						turn.Usage, _ = json.Marshal(res.Usage)
						if runErr == nil && (!state.Completed || state.AssistantUUID == "") {
							runErr = errors.New("网页消息状态尚未完整确认，请重试核对原 chat")
						}
						turn.Status = "generated"
						if runErr != nil {
							turn.Status = "uncertain"
							turn.LastError = runErr.Error()
							if status == 401 || status == 429 {
								// 明确未接受的 HTTP 响应不能污染下一候选的恢复检查点。
								turn.Status = "not_accepted"
							}
							var refusal *UpstreamRefusalError
							if errors.As(runErr, &refusal) {
								turn.Status = "refused"
							}
						}
						if saveErr := repository.SaveSessionTurn(turn); saveErr != nil {
							// 轮次保存失败不能掩盖真实上游限流，否则账号不会进入冷却。
							if upstreamRateLimit(runErr) == nil {
								runErr = saveErr
							} else {
								slog.Error("[会话] 上游限流后的轮次暂未保存", "session_id", session.ID, "turn_id", turn.ID)
							}
						}
						if runErr == nil && route == "branch_created" && !candidate {
							_ = sessionEvent(session, route, "客户端历史或指令采用原 chat 内隔离分支", account.ID, account.ID)
						}
					}
				}
			}
		}
		if runErr == nil {
			if res.Usage != nil && res.Usage.Account == "" {
				res.Usage.Account = account.Email
			}
			lease.persistGenerationKey(account, client)
			endAttempt()
			res.StatusCode = 200
			res.Finish = sessionFinish(session, turn, account, candidate, input, model, res.Usage, output.String())
			return res, nil
		}
		// 先持久登记上游429再解锁，等待该账号的请求才能看到最新冷却。
		limited := upstreamRateLimit(runErr)
		if limited != nil {
			if saveErr := coolAccount(account, lease, runErr); saveErr != nil {
				return res, failBoundRequest(session, saveErr, 503)
			}
		}
		if status == 0 {
			var completion *CompletionError
			if errors.As(runErr, &completion) {
				status = completion.StatusCode
			}
		}
		res.StatusCode = status
		var missing *ConversationMissingError
		if errors.As(runErr, &missing) || (status == 404 || status == 410) {
			// completion 的 404 也必须只读确认，不能把其他资源问题当成 chat 已丢失。
			if !errors.As(runErr, &missing) {
				// 保持同一账号锁与原组织，查到限流时先登记冷却再释放槽位。
				_, checkErr := client.GetConversation(convID)
				if upstreamRateLimit(checkErr) != nil {
					if saveErr := coolAccount(account, lease, checkErr); saveErr != nil {
						return res, failBoundRequest(session, saveErr, 503)
					}
					return res, failBoundRequest(session, checkErr, 429)
				}
				if !errors.As(checkErr, &missing) {
					return res, failBoundRequest(session, runErr, status)
				}
			}
			if output.Len() == 0 && !candidate {
				endAttempt()
				forceReplacement = true
				replacementReason = "chat_recreated"
				runErr = nil
				continue
			}
		}
		canMigrate := status == 401 || strings.Contains(runErr.Error(), "account_session_invalid")
		if limited != nil {
			// 查询/上传等阶段的限流不会触发本轮迁移，即使错误文案包含其他失败原因。
			canMigrate = limited.UpstreamStage == "completion"
		}
		if canMigrate && output.Len() == 0 {
			if limited == nil {
				markSessionAccountFailure(account, status, runErr)
			}
			endAttempt()
			if limited != nil {
				_ = sessionEvent(session, "account_rate_limited", "网页生成上游返回 429，原账号进入冷却并暂停调度", account.ID, 0)
			} else {
				_ = sessionEvent(session, "account_unavailable", "原账号登录已失效，准备在可用账号恢复会话", account.ID, 0)
			}
			tried[account.ID] = true
			if candidate {
				// 首次绑定或迁移候选也可能限流；保留该 chat 的清理引用，再选其他账号。
				if err := repository.AddSessionEvent(&repository.SessionEvent{SessionID: session.ID, Generation: session.CandidateGeneration, Kind: "candidate_discarded", Reason: "候选账号登录失效或限流，未替换正式绑定", ToAccountID: account.ID, OrgUUID: session.CandidateOrgUUID, ConversationUUID: convID}); err != nil {
					return res, failBoundRequest(session, err, 502)
				}
				session.CandidateAccountID = 0
				session.CandidateOrgUUID = ""
				session.CandidateConversationUUID = ""
				session.CandidateGeneration = 0
				session.CandidateReason = ""
				session.CandidateReady = false
				if err := saveCurrentSession(session); err != nil {
					return res, err
				}
			}
			forceReplacement = true
			replacementReason = "account_migrated"
			runErr = nil
			continue
		}
		return res, failBoundRequest(session, runErr, status)
	}
	return res, failBoundRequest(session, errors.New("可用重试次数已用完，原绑定和恢复资料已保留"), 502)
}

func deliveredSessionToolIDs(turn *repository.SessionTurn) ([]string, error) {
	if turn.OutputHeadID == 0 {
		return nil, nil
	}
	raw, err := repository.LoadSessionMessage(turn.SessionID, turn.OutputHeadID)
	if err != nil {
		return nil, err
	}
	var message struct {
		Content []struct {
			Type string `json:"type"`
			ID   string `json:"id"`
		} `json:"content"`
	}
	if err := json.Unmarshal(raw, &message); err != nil {
		return nil, err
	}
	var ids []string
	for _, block := range message.Content {
		if block.Type == "tool_use" {
			ids = append(ids, block.ID)
		}
	}
	return ids, nil
}

func sessionRequestFingerprint(model string, prompt Prompt, incoming []json.RawMessage) string {
	var parameters map[string]json.RawMessage
	_ = json.Unmarshal(prompt.RawRequest, &parameters)
	controls := map[string]json.RawMessage{}
	for _, name := range []string{"max_tokens", "stop_sequences", "temperature", "top_p", "top_k", "tool_choice", "thinking", "output_config"} {
		if value, ok := parameters[name]; ok {
			controls[name] = value
		}
	}
	data, _ := json.Marshal(controls)
	return hashSession(append(append([]byte(model+prompt.Session.ConfigHash+"messages-blocks-v2"), data...), marshalHistory(incoming)...))
}

// webPromptHash 对 JSON 真正传输的文本计算摘要。编码器会替换无效 UTF-8，
// 不能用编码前的字节摘要核对网页中的提示，避免误判已接受轮次为不存在。
func webPromptHash(text string) string {
	encoded, _ := json.Marshal(text)
	var transported string
	_ = json.Unmarshal(encoded, &transported)
	return hashSession([]byte(transported))
}

func sessionError(status int, format string, args ...any) error {
	return &CompletionError{StatusCode: status, Err: fmt.Errorf(format, args...)}
}

func sessionEvent(session *repository.ConversationSession, kind, reason string, from, to uint) error {
	return repository.AddSessionEvent(&repository.SessionEvent{SessionID: session.ID, Generation: session.Generation, Kind: kind, Reason: reason, FromAccountID: from, ToAccountID: to, ConversationUUID: session.ConversationUUID})
}

// selectBoundAccount 的选号只与首次绑定、到期或真实不可用有关，与历史是否相同无关。
func selectBoundAccount(session *repository.ConversationSession, model string, tried map[uint]bool, replace bool, reason string) (*repository.Account, bool, error) {
	if session.CandidateConversationUUID != "" {
		a := repository.AccountByID(session.CandidateAccountID)
		if a == nil || !AccountUsable(a) {
			return nil, true, sessionError(429, "候选账号暂不可用，原绑定已保留，请稍后重试")
		}
		if !AccountSupportsModel(a, model) {
			return nil, true, sessionError(400, "候选绑定账号不支持模型 %s，请选择支持的模型", model)
		}
		return a, true, nil
	}
	bound := repository.AccountByID(session.AccountID)
	if session.ConversationUUID != "" && !replace {
		if bound != nil && AccountUsable(bound) {
			if !AccountSupportsModel(bound, model) {
				return nil, false, sessionError(400, "原绑定账号不支持模型 %s，请选择该账号支持的模型", model)
			}
			return bound, false, nil
		}
		if bound != nil && !bound.Disabled && bound.Status != "expired" && bound.Status != "rate_limited" && SessionKey(bound) != "" {
			return nil, false, sessionError(429, "原账号暂时等待恢复，请稍后重试；绑定保持不变")
		}
		reason = "account_migrated"
		if bound != nil {
			tried[bound.ID] = true
		}
	}
	account := bound
	if reason != "chat_recreated" || account == nil || !AccountUsable(account) {
		account = pickSessionAccount(model, tried)
	}
	if account == nil {
		return nil, false, sessionError(429, "暂时没有可用账号，原绑定和历史已保留，请等待账号恢复")
	}
	if session.ConversationUUID == "" && reason != "expired_rebound" {
		reason = "new_session"
	}
	session.CandidateAccountID = account.ID
	session.CandidateOrgUUID = account.OrgUUID
	session.CandidateConversationUUID = uuid.NewString()
	session.CandidateGeneration = session.Generation + 1
	if session.ConversationUUID == "" && session.Generation <= 1 {
		session.CandidateGeneration = 1
	}
	session.CandidateReason = reason
	session.CandidateReady = false
	if err := saveCurrentSession(session); err != nil {
		return nil, true, err
	}
	return account, true, nil
}

func selectSessionParent(sessionID uint, generation int, messages []json.RawMessage, input *SessionInput, model string) (*repository.SessionTurn, error) {
	matches, err := repository.FindMatchingTurns(sessionID, generation, messages, input.SystemHash, model)
	if err != nil {
		return nil, err
	}
	if len(matches) == 0 {
		return nil, nil
	}
	best := matches[0]
	for _, match := range matches[1:] {
		if match.OutputDepth == best.OutputDepth && match.AssistantUUID != best.AssistantUUID {
			return nil, sessionError(409, "历史对应多个网页分支，请明确选择分支或新建客户端会话")
		}
	}
	if best.OutputDepth >= len(messages) {
		return nil, sessionError(409, "本轮没有新增消息，请继续提问或重试原请求")
	}
	return &best, nil
}

func seedLegacySession(session *repository.ConversationSession, input *SessionInput) error {
	if session.ConversationUUID == "" || session.ParentUUID == "" || session.ConfigHash != input.ConfigHash || len(session.History) == 0 || len(session.LastAssistant) == 0 {
		return nil
	}
	count, err := repository.CountSessionTurns(session.ID)
	if err != nil || count > 0 {
		return err
	}
	var history []json.RawMessage
	if json.Unmarshal(session.History, &history) != nil {
		return nil
	}
	in, err := repository.SaveSessionHistory(session.ID, history)
	if err != nil {
		return err
	}
	out, err := repository.AppendSessionHistory(session.ID, in.ID, []json.RawMessage{session.LastAssistant})
	if err != nil {
		return err
	}
	turn := repository.SessionTurn{SessionID: session.ID, Generation: session.Generation, RequestFingerprint: "legacy:" + session.LastFingerprint, InputHeadID: in.ID, OutputHeadID: out.ID, AssistantUUID: session.ParentUUID, Model: session.Model, SystemHash: input.SystemHash, Status: "completed"}
	return repository.SaveSessionTurn(&turn)
}

// sessionFinish 接收协议层实际交付的消息块；网页生成成功和客户端交付完成分别提交。
func sessionFinish(session *repository.ConversationSession, turn *repository.SessionTurn, account *repository.Account, candidate bool, input *SessionInput, model string, usage *repository.UsageRecord, raw string) func(json.RawMessage, string, error) error {
	return func(assistant json.RawMessage, _ string, deliveryErr error) error {
		defer input.Release()
		if turn.Status == "completed" {
			// 重放不改写交付检查点；仅补交尚未晋升的候选绑定。
			if !candidate || deliveryErr != nil {
				return nil
			}
		} else {
			if deliveryErr != nil {
				return failBoundRequest(session, deliveryErr, 502)
			}
			out, err := repository.AppendSessionHistory(session.ID, turn.InputHeadID, []json.RawMessage{assistant})
			if err != nil {
				return err
			}
			turn.OutputHeadID = out.ID
			turn.Status = "completed"
			if input.VisibleOutput != nil {
				var message struct {
					Content []struct {
						Type string `json:"type"`
						Text string `json:"text"`
					} `json:"content"`
				}
				if err := json.Unmarshal(assistant, &message); err != nil {
					return err
				}
				var visible strings.Builder
				for _, block := range message.Content {
					if block.Type == "text" {
						visible.WriteString(block.Text)
					}
				}
				// 裁剪后的历史仍可重放，但不能把网页未交付的尾部带入下一轮；在原 chat 内另起分支。
				turn.Detached = visible.String() != input.VisibleOutput(raw)
			}
			turn.LastError = ""
			turn.ReplayOutput = raw
			turn.Usage, _ = json.Marshal(usage)
			if err := repository.SaveSessionTurn(turn); err != nil {
				return err
			}
		}
		oldAccount := session.AccountID
		reason := "continue"
		if candidate {
			reason = session.CandidateReason
			session.AccountID = account.ID
			session.AccountEmail = account.Email
			session.OrgUUID = account.OrgUUID
			session.ConversationUUID = session.CandidateConversationUUID
			session.Generation = session.CandidateGeneration
			if oldAccount != 0 && oldAccount != account.ID && reason == "account_migrated" {
				session.MigrationCount++
			}
			session.CandidateAccountID = 0
			session.CandidateOrgUUID = ""
			session.CandidateConversationUUID = ""
			session.CandidateGeneration = 0
			session.CandidateReason = ""
			session.CandidateReady = false
		}
		session.Model = model
		session.ConfigHash = input.ConfigHash
		session.ParentUUID = turn.AssistantUUID
		session.State = "active"
		session.LastError = ""
		// 新的节点父链承载历史，旧格式只用于升级接管，避免继续重复保存整段历史。
		session.History = nil
		session.PendingHistory = nil
		session.LastAssistant = nil
		session.LastResponse = nil
		session.LastFingerprint = turn.RequestFingerprint
		session.PendingFingerprint = ""
		if err := saveCurrentSession(session); err != nil {
			return err
		}
		if reason != "continue" {
			return sessionEvent(session, reason, fmt.Sprintf("绑定代数 %d，账号 %d → %d", session.Generation, oldAccount, account.ID), oldAccount, account.ID)
		}
		return nil
	}
}

func failBoundRequest(session *repository.ConversationSession, err error, status int) error {
	session.LastError = err.Error()
	// 某轮不确定不能清空整个 chat；其他正常分支仍由各自检查点独立处理。
	session.State = "active"
	if session.ConversationUUID == "" {
		session.State = "uncertain"
	}
	_ = saveCurrentSession(session)
	_ = sessionEvent(session, "request_failed", session.LastError, session.AccountID, session.AccountID)
	var refusal *UpstreamRefusalError
	if errors.As(err, &refusal) {
		status = 400
	}
	var upstream *CompletionError
	if errors.As(err, &upstream) && upstream.StatusCode >= 400 {
		status = upstream.StatusCode
	}
	if status < 400 {
		status = 502
	}
	return &CompletionError{StatusCode: status, Err: err}
}

// recoverSessionTurn 只在原 chat 中核对同一父节点与确切提示摘要，不猜最新消息，不执行历史工具。
func recoverSessionTurn(client *ClaudeAI, convID string, turn *repository.SessionTurn, prompt Prompt) (int, *repository.UsageRecord, error) {
	conversation, err := client.GetConversation(convID)
	if err != nil {
		return 0, nil, err
	}
	humans := []WebMessage{}
	for _, message := range conversation.Messages {
		if message.Sender == "human" && message.ParentUUID == turn.ParentUUID && hashSession([]byte(message.TextContent())) == turn.PromptHash {
			humans = append(humans, message)
		}
	}
	if len(humans) == 0 {
		return 409, nil, sessionError(409, "原 chat 暂未出现可确认的上一轮，无法断定请求未接受，请稍后核对；未重复发送")
	}
	if len(humans) > 1 {
		return 409, nil, sessionError(409, "原 chat 有多个相同待核对轮次，请在后台核对；未重新生成")
	}
	results := []WebMessage{}
	for _, message := range conversation.Messages {
		if message.Sender == "assistant" && message.ParentUUID == humans[0].UUID {
			results = append(results, message)
		}
	}
	if len(results) != 1 || results[0].StopReason == "" {
		return 409, nil, sessionError(409, "原 chat 的上一轮尚未确认完整，请稍后重试核对")
	}
	message := results[0]
	turn.HumanUUID = humans[0].UUID
	turn.AssistantUUID = message.UUID
	turn.StopReason = message.StopReason
	if message.StopReason == "refusal" {
		turn.Status = "refused"
		_ = repository.SaveSessionTurn(turn)
		return 400, nil, &UpstreamRefusalError{}
	}
	for _, child := range conversation.Messages {
		if child.Sender == "human" && child.ParentUUID == message.UUID {
			return 409, nil, sessionError(409, "原轮次后存在纠正或后续消息，请核对完整结果；未重复生成")
		}
	}
	text := message.CompletionText()
	if strings.TrimSpace(text) == "" {
		return 409, nil, sessionError(409, "原 chat 上一轮没有可恢复的完整正文，请核对后继续")
	}
	usage := &repository.UsageRecord{Model: turn.Model, CreatedAt: time.Now().UTC(), Success: true, MeteringStrategy: utils.TokenMeteringStrategy, TextUsage: repository.TextUsage{InputTokens: utils.EstimateRequestTokens(prompt.RawRequest), OutputTokens: utils.EstimateTokens(text)}}
	turn.Status = "generated"
	turn.ReplayOutput = text
	turn.Usage, _ = json.Marshal(usage)
	return 200, usage, repository.SaveSessionTurn(turn)
}
