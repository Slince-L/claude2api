package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"

	"claude2api/internal/config"
	"claude2api/internal/repository"

	fhttp "github.com/bogdanfinn/fhttp"
)

// 终止原因保留网页原值，明确拒绝不能再被归为普通空响应。
func TestCompletionStopReason(t *testing.T) {
	for _, tc := range []struct {
		name, terminal, reason string
		refused                bool
	}{
		{"增量拒绝", "data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"refusal\"}}\n\ndata: {\"type\":\"message_stop\"}\n\n", "refusal", true},
		{"终止拒绝", "data: {\"type\":\"message_stop\",\"stop_reason\":\"refusal\"}\n\n", "refusal", true},
		{"正常结束", "data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"}}\n\ndata: {\"type\":\"message_stop\"}\n\n", "end_turn", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream := "data: {\"type\":\"message_start\",\"message\":{\"uuid\":\"assistant-1\"}}\n\n" + tc.terminal
			var state CompletionState
			err := parseCompletionSSEState(strings.NewReader(stream), nil, &state)
			var refusal *UpstreamRefusalError
			if errors.As(err, &refusal) != tc.refused || (!tc.refused && err != nil) || !state.Completed || state.StopReason != tc.reason {
				t.Fatalf("终止原因或拒绝分类丢失：state=%+v err=%v", state, err)
			}
		})
	}
}

func refusalFixtureClient(t *testing.T, address string) *ClaudeAI {
	t.Helper()
	client, err := NewClaudeAI("fixture-session", "", "fixture", "fixture-org")
	if err != nil {
		t.Fatal(err)
	}
	target, err := url.Parse(address)
	if err != nil {
		t.Fatal(err)
	}
	client.client.AddPreRequestHook(func(req *fhttp.Request) error {
		req.URL.Scheme = target.Scheme
		req.URL.Host = target.Host
		req.Host = target.Host
		return nil
	})
	return client
}

func writeRefusalFixture(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/event-stream")
	fmt.Fprint(w, "data: {\"type\":\"message_start\",\"message\":{\"uuid\":\"assistant-refusal\"}}\n\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"refusal\"}}\n\ndata: {\"type\":\"message_stop\"}\n\n")
}

// 真实 HTTP/SSE 夹具确认拒绝不会进入空输出纠正，也不会伪造成功用量。
func TestRefusalDoesNotRecover(t *testing.T) {
	calls, resets := 0, 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		writeRefusalFixture(w)
	}))
	defer server.Close()
	client := refusalFixtureClient(t, server.URL)
	status, usage, err := client.SendMessage("", "conversation-1", "test-model", Prompt{
		Text:         "fixture request",
		HideThinking: true,
		OutputValid:  func(string) bool { return false },
		ResetOutput:  func() { resets++ },
	}, nil, nil, func(text string) { t.Errorf("拒绝不应产生正文：%q", text) })
	var refusal *UpstreamRefusalError
	if status != http.StatusBadRequest || !errors.As(err, &refusal) || calls != 1 || resets != 0 || usage == nil || usage.Success {
		t.Fatalf("拒绝被重试或误报成功：status=%d calls=%d resets=%d usage=%+v err=%v", status, calls, resets, usage, err)
	}
}

// 两个真实数据库账号配合本地上游夹具，覆盖有状态和独立请求的重试边界。
func TestRefusalStopsAccountRetries(t *testing.T) {
	for _, withSession := range []bool{false, true} {
		t.Run(fmt.Sprintf("session=%v", withSession), func(t *testing.T) {
			t.Chdir(t.TempDir())
			if err := os.WriteFile("config.yaml", []byte("admin_password: refusal-test-password\nretry_count: 2\ndelete_chat: false\nsession_enabled: true\n"), 0600); err != nil {
				t.Fatal(err)
			}
			config.Load()
			if err := repository.InitDB(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = repository.CloseDB() })
			calls, conversations := 0, 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.HasSuffix(r.URL.Path, "/completion"):
					calls++
					writeRefusalFixture(w)
				case strings.HasSuffix(r.URL.Path, "/chat_conversations"):
					conversations++
					var body map[string]any
					_ = json.NewDecoder(r.Body).Decode(&body)
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]any{"uuid": body["uuid"]})
				case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/chat_conversations/"):
					http.NotFound(w, r)
				default:
					t.Errorf("意外上游请求：%s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			apiIndexLock.Lock()
			oldClients, oldIndex := apiClients, apiIndex
			apiClients, apiIndex = map[string]*accountClient{}, 0
			apiIndexLock.Unlock()
			t.Cleanup(func() {
				apiIndexLock.Lock()
				apiClients, apiIndex = oldClients, oldIndex
				apiIndexLock.Unlock()
			})
			for _, email := range []string{"fixture-one@example.test", "fixture-two@example.test"} {
				account := &repository.Account{Email: email, OrgUUID: "fixture-org", Status: "active", SubscriptionPlan: "claude_pro", Cookies: map[string]string{"sessionKey": "fixture-session"}, Models: []repository.AccountModel{{ID: "test-model"}}}
				if err := repository.UpsertAccount(account); err != nil {
					t.Fatal(err)
				}
				apiClients[email] = &accountClient{ClaudeAI: refusalFixtureClient(t, server.URL), sessionKey: "fixture-session", ready: true}
			}
			messages := json.RawMessage(`[{"role":"user","content":"fixture request"}]`)
			prompt := Prompt{Text: "fixture request", RawRequest: json.RawMessage(`{"messages":` + string(messages) + `}`), HideThinking: true, OutputValid: func(string) bool { return false }}
			if withSession {
				prompt.Session = &SessionInput{Scope: "fixture", UserID: "user-1", ClientID: "session-1", Messages: messages, ConfigHash: "fixture-config"}
			}
			res, err := (Dispatcher{}).Complete("test-model", prompt, nil)
			var refusal *UpstreamRefusalError
			var completion *CompletionError
			if !errors.As(err, &refusal) || !errors.As(err, &completion) || completion.StatusCode != http.StatusBadRequest || res.StatusCode != http.StatusBadRequest || calls != 1 || conversations != 1 {
				t.Fatalf("明确拒绝没有终止重试：res=%+v calls=%d conversations=%d err=%v", res, calls, conversations, err)
			}
			for _, account := range repository.LoadAccounts() {
				if account.Failures != 0 || account.CooldownUntil != nil || account.LastError != "" {
					t.Fatalf("拒绝不应改变账号健康状态：%+v", account)
				}
			}
			if withSession {
				session, err := repository.FindSession("fixture", "user-1", "session-1")
				if err != nil || session == nil || session.State != "uncertain" || session.ConversationUUID != "" || session.AccountID != 0 || session.CandidateConversationUUID == "" || session.CandidateAccountID == 0 {
					t.Fatalf("拒绝应保留候选诊断信息，客户端成功交付前不能提交绑定：session=%+v err=%v", session, err)
				}
			}
		})
	}
}
