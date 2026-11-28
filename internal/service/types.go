package service

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"claude2api/internal/repository"
)

// UserInfo 是账号信息。
type UserInfo struct {
	Email            string
	OrgUUID          string
	SubscriptionPlan string
	Models           []repository.AccountModel
}

type ClaudeAccount struct {
	EmailAddress string `json:"email_address"`
	Memberships  []struct {
		Organization struct {
			UUID             string   `json:"uuid"`
			SubscriptionPlan string   `json:"analytics_subscription_plan"`
			Capabilities     []string `json:"capabilities"`
			Models           []struct {
				ID           string   `json:"model"`
				Name         string   `json:"name"`
				Inactive     bool     `json:"inactive"`
				PaprikaModes []string `json:"paprika_modes"`
				HardLimit    int      `json:"hard_limit"`
			} `json:"claude_ai_bootstrap_models_config"`
		} `json:"organization"`
	} `json:"memberships"`
}

// PaidChatPlan 判断套餐名是否为支持的个人付费档位，不推断未核实的名称变体。
func PaidChatPlan(plan string) bool {
	switch strings.ToLower(strings.TrimSpace(plan)) {
	case "claude_pro", "pro", "claude_max", "max", "claude_ultra", "ultra":
		return true
	default:
		return false
	}
}

// UserInfo 按返回顺序选择首个付费且具有 chat 能力的组织；无匹配时不开放组织和模型。
func (account ClaudeAccount) UserInfo() *UserInfo {
	info := &UserInfo{Email: account.EmailAddress, Models: []repository.AccountModel{}}
	for _, membership := range account.Memberships {
		organization := membership.Organization
		// API 专用组织也提供模型目录，必须同时核对套餐、chat 能力和组织标识。
		if strings.TrimSpace(organization.UUID) == "" || !PaidChatPlan(organization.SubscriptionPlan) || !slices.Contains(organization.Capabilities, "chat") {
			continue
		}
		info.OrgUUID = organization.UUID
		info.SubscriptionPlan = organization.SubscriptionPlan
		for _, model := range organization.Models {
			if !model.Inactive {
				info.Models = append(info.Models, repository.AccountModel{ID: model.ID, Name: model.Name, Thinking: slices.Contains(model.PaprikaModes, "extended"), ContextWindow: model.HardLimit})
			}
		}
		break
	}
	return info
}

// SseEvent 是 completion SSE 事件。
type SseEvent struct {
	Type       string `json:"type"`
	StopReason string `json:"stop_reason"`
	Message    struct {
		UUID       string `json:"uuid"`
		ParentUUID string `json:"parent_uuid"`
		StopReason string `json:"stop_reason"`
	} `json:"message"`
	ContentBlock struct {
		Type string `json:"type"`
	} `json:"content_block"`
	Delta struct {
		Type        string `json:"type"`
		Text        string `json:"text"`
		Thinking    string `json:"thinking"`
		PartialJSON string `json:"partial_json"`
		StopReason  string `json:"stop_reason"`
	} `json:"delta"`
	Error struct {
		Message string `json:"message"`
	} `json:"error"`
}

// Prompt 是协议适配层交给上游实现的输入。
type Prompt struct {
	Text                string
	Images              []string
	RawRequest          json.RawMessage
	CacheScope          string
	SimulatePromptCache bool
	ForceInline         bool
	MaxTokens           int
	Temperature         *float64
	TopP                *float64
	Stop                []string
	Context             context.Context
	ParentUUID          string
	Session             *SessionInput
	HideThinking        bool
	OutputValid         func(string) bool
	ResetOutput         func()
	RecoveryAttempt     bool
	RecoveryInstruction string
}

type CompletionResult struct {
	Account      string
	StatusCode   int
	Usage        *repository.UsageRecord
	Finish       func(json.RawMessage, string, error) error
	ReplayOutput string
	Replayed     bool
}

// SessionInput 保存请求的可信范围和完整逻辑历史，实际转发文本可仅包含新增轮次。
type SessionInput struct {
	Scope          string
	UserID         string
	ClientID       string
	APIKeyID       string
	InferenceScope string
	Messages       json.RawMessage
	ConfigHash     string
	SystemHash     string
	Release        func()
	Render         func(json.RawMessage) (string, error)
	VisibleOutput  func(string) string
	ReplayToolIDs  []string
}

// CompletionState 只在明确终止后允许成为下一轮的网页父消息。
type CompletionState struct {
	AssistantUUID string
	HumanUUID     string
	ParentUUID    string
	StopReason    string
	Completed     bool
}

// WebConversation 是网页消息树；每条消息保留真实父节点，供原 chat 恢复核对。
type WebConversation struct {
	UUID     string       `json:"uuid"`
	Messages []WebMessage `json:"chat_messages"`
}

type WebMessage struct {
	UUID       string            `json:"uuid"`
	ParentUUID string            `json:"parent_message_uuid"`
	Sender     string            `json:"sender"`
	Text       string            `json:"text"`
	Content    []WebContentBlock `json:"content"`
	StopReason string            `json:"stop_reason"`
}

type WebContentBlock struct {
	Type           string `json:"type"`
	Text           string `json:"text"`
	StartTimestamp string `json:"start_timestamp"`
	StopTimestamp  string `json:"stop_timestamp"`
}

// ConversationMissingError 只表示网页已明确确认该 chat 不存在，不包含鉴权或网络故障。
type ConversationMissingError struct {
	StatusCode int
}

func (e *ConversationMissingError) Error() string {
	return "原网页会话已不存在，需要在原账号恢复历史"
}

// UpstreamRefusalError 表示上游明确拒绝本轮输入，不能按账号故障换号重试。
type UpstreamRefusalError struct{}

func (*UpstreamRefusalError) Error() string {
	return "上游网页模型拒绝了本轮请求（stop_reason=refusal），请检查本轮输入与工具上下文"
}

type CompletionError struct {
	StatusCode        int
	Err               error
	RetryAfterSeconds int
	UpstreamStage     string
	RetryAt           time.Time
}

func (e *CompletionError) Error() string { return e.Err.Error() }
func (e *CompletionError) Unwrap() error { return e.Err }
