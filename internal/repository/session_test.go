package repository

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func sessionTestDB(t *testing.T) {
	t.Helper()
	previous := db
	conn, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "session.db")), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.AutoMigrate(&Account{}, &APIKey{}, &ConversationSession{}, &SessionEvent{}, &SessionVersion{}, &SessionNode{}, &SessionTurn{}); err != nil {
		t.Fatal(err)
	}
	db = conn
	t.Cleanup(func() { sqlDB, _ := conn.DB(); _ = sqlDB.Close(); db = previous })
}

func sampleSession(user string) *ConversationSession {
	return &ConversationSession{Scope: "ikun", UserID: user, ClientSessionID: "same-client-session", Model: "claude-haiku", AccountID: 7, ConversationUUID: "web-conversation-1", ParentUUID: "assistant-1", History: json.RawMessage(`[{"role":"user","content":"hello"}]`), State: "active", LastUsedAt: time.Now().UTC(), ExpiresAt: time.Now().UTC().Add(time.Hour)}
}

// 同一会话 ID 在不同用户或网关下必须隔离，旧版本提交也不能覆盖管理员操作。
func TestSessionIdentityAndVersionCommit(t *testing.T) {
	sessionTestDB(t)
	first := sampleSession("user-A")
	second := sampleSession("user-B")
	otherGateway := sampleSession("user-A")
	otherGateway.Scope = "other-gateway"
	for _, item := range []*ConversationSession{first, second, otherGateway} {
		if err := SaveSession(item); err != nil {
			t.Fatal(err)
		}
	}
	loaded, err := FindSession("ikun", "user-A", "same-client-session")
	if err != nil || loaded.ID != first.ID || string(loaded.History) != string(first.History) {
		t.Fatalf("绑定读取不一致：%+v, %v", loaded, err)
	}
	if first.ID == second.ID || first.ID == otherGateway.ID {
		t.Fatal("跨用户或网关绑定被混用")
	}
	oldVersion := loaded.Version
	if err := MarkSessionReset(first.ID, "管理员要求重建"); err != nil {
		t.Fatal(err)
	}
	loaded.ParentUUID = "stale-assistant"
	if err := SaveSessionVersion(loaded, oldVersion); !errors.Is(err, ErrSessionVersionConflict) {
		t.Fatalf("旧轮次未被拒绝：%v", err)
	}
	loaded, _ = SessionByID(first.ID)
	if loaded.State != "needs_rebuild" || loaded.ParentUUID != "assistant-1" {
		t.Fatalf("旧轮次覆盖了重建标记：%+v", loaded)
	}
	loaded.Generation++
	loaded.ConversationUUID = "web-conversation-2"
	loaded.State = "active"
	if err := SaveSessionVersion(loaded, loaded.Version); err != nil {
		t.Fatal(err)
	}
	versions, err := ListSessionVersions(first.ID)
	if err != nil || len(versions) != 1 || versions[0].ConversationUUID != "web-conversation-1" {
		t.Fatalf("迁移前绑定未归档：%+v, %v", versions, err)
	}
	items, err := ListSessions(100)
	if err != nil || len(items) != 3 {
		t.Fatalf("列表结果不符：%v", err)
	}
	for _, item := range items {
		if len(item.History) != 0 || len(item.LastResponse) != 0 {
			t.Fatal("管理列表加载了正文")
		}
	}
	events, err := ListSessionEvents(first.ID, 50)
	if err != nil || len(events) != 1 || events[0].Kind != "reset" {
		t.Fatalf("缺少重建事件：%+v, %v", events, err)
	}
}

// 进程重启保留在途历史；清理跳过进行中会话且不会无限重复返回已清理记录。
func TestSessionRecoveryAndRetention(t *testing.T) {
	sessionTestDB(t)
	now := time.Now().UTC()
	expired := sampleSession("expired")
	expired.ExpiresAt = now.Add(-time.Hour)
	pending := sampleSession("pending")
	pending.ExpiresAt = now.Add(-time.Hour)
	pending.State = "pending"
	pending.History = nil
	pending.PendingHistory = json.RawMessage(`[{"role":"user","content":"in flight"}]`)
	for _, item := range []*ConversationSession{expired, pending} {
		if err := SaveSession(item); err != nil {
			t.Fatal(err)
		}
	}
	size, err := SessionStorageBytes()
	if err != nil || size != int64(len(expired.History)+len(pending.PendingHistory)) {
		t.Fatalf("存储统计未包含在途正文：%d, %v", size, err)
	}
	candidates, err := ListExpiredSessions(now, 20)
	if err != nil || len(candidates) != 1 || candidates[0].ID != expired.ID {
		t.Fatalf("清理选入了进行中轮次：%+v, %v", candidates, err)
	}
	if err := RecoverPendingSessions(); err != nil {
		t.Fatal(err)
	}
	recovered, _ := SessionByID(pending.ID)
	if recovered.State != "uncertain" || len(recovered.PendingHistory) == 0 {
		t.Fatal("重启后丢失未确认历史")
	}
	if err := PurgeSessionPayload(expired.ID); err != nil {
		t.Fatal(err)
	}
	purged, _ := SessionByID(expired.ID)
	if purged.State != "expired" || len(purged.History) != 0 {
		t.Fatal("到期正文未清理")
	}
	candidates, _ = ListExpiredSessions(now, 20)
	if len(candidates) != 1 || candidates[0].ID != pending.ID {
		t.Fatal("已清理的记录仍占用清理批次")
	}
	visited := 0
	if err := WalkActiveSessionHistories(func(raw json.RawMessage) error {
		visited++
		if string(raw) != string(pending.PendingHistory) {
			t.Fatal("附件清理仍扫描了已清理正文")
		}
		return nil
	}); err != nil || visited != 1 {
		t.Fatalf("逐条恢复历史遍历不符合预期：%d, %v", visited, err)
	}
}

// 可信网关设置属于接入密钥，用户的 Key 轮换可以指向同一网关范围。
func TestAPIKeyGatewayConfiguration(t *testing.T) {
	sessionTestDB(t)
	key, err := CreateAPIKey("gateway", "validation-only-key")
	if err != nil {
		t.Fatal(err)
	}
	if err := UpdateAPIKeyGateway(key.ID, "ikun", true); err != nil {
		t.Fatal(err)
	}
	loaded := APIKeyByValue(key.Key)
	if loaded == nil || loaded.GatewayNamespace != "ikun" || !loaded.TrustedIdentity {
		t.Fatal("网关身份配置没有保存")
	}
	if APIKeyByValue("other-key") != nil {
		t.Fatal("未知接入密钥通过了查询")
	}
	if err := UpdateAPIKeyGateway(key.ID+1, "ikun", true); !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("不存在的密钥被报告为配置成功：%v", err)
	}
}
