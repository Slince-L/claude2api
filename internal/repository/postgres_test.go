package repository

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"claude2api/internal/config"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

func TestPostgresSQLiteImportAndRuntime(t *testing.T) {
	ctx := t.Context()
	preparePostgresTest(t, ctx)
	t.Chdir(t.TempDir())
	if err := os.WriteFile("config.yaml", []byte("admin_password: db-integration-only\n"), 0600); err != nil {
		t.Fatal(err)
	}
	config.Load()
	if err := os.MkdirAll(config.DataDir(), 0700); err != nil {
		t.Fatal(err)
	}
	if err := initSQLite(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = CloseDB() })
	if err := db.Create(&EgressProxy{ID: 7, Name: "测试出口", URL: "http://proxy.example.test:8000"}).Error; err != nil {
		t.Fatal(err)
	}
	account := &Account{ID: 101, Email: "postgres-test@example.test", EgressProxyID: 7, Cookies: map[string]string{"sessionKey": "temporary-test-value"}, Status: "active", Models: []AccountModel{{ID: "test-model"}}}
	if err := db.Create(account).Error; err != nil {
		t.Fatal(err)
	}
	for _, key := range []APIKey{{ID: 41, Key: "disabled-test-key"}, {ID: 42, Key: "enabled-test-key"}} {
		if err := db.Create(&key).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Model(&APIKey{}).Where("id = ?", 41).Update("enabled", false).Error; err != nil {
		t.Fatal(err)
	}
	if err := UpdateAPIKeyGateway(42, "test-gateway", true); err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&APIKey{ID: 120, Key: "deleted-test-key"}).Error; err != nil {
		t.Fatal(err)
	}
	if DeleteAPIKey(120) != 1 {
		t.Fatal("无法创建已删除主键的迁移用例")
	}
	request := json.RawMessage(`{"messages":[{"role":"user","content":"保留正文"}]}`)
	InsertAPILog(APILog{ID: 91, CreatedAt: "2026-11-21T09:15:01Z", Request: request, Response: "测试响应"})
	zoneTime := time.Now().UTC().Truncate(24 * time.Hour).Add(19 * time.Hour)
	if err := InsertUsage(UsageRecord{ID: 61, CreatedAt: zoneTime, Success: true, Account: account.Email, Model: "test-model", Endpoint: "messages", TextUsage: TextUsage{InputTokens: 80, OutputTokens: 20, CacheReadInputTokens: 40}}); err != nil {
		t.Fatal(err)
	}
	session := sampleSession("pg-import-user")
	session.ID, session.AccountID, session.InferenceScope = 0, account.ID, "pg-import-scope"
	if err := SaveSession(session); err != nil {
		t.Fatal(err)
	}
	messages := []json.RawMessage{json.RawMessage(`{"role":"user","content":"A"}`), json.RawMessage(`{"role":"assistant","content":"reply-A"}`)}
	head, err := SaveSessionHistory(session.ID, messages)
	if err != nil {
		t.Fatal(err)
	}
	turn := &SessionTurn{SessionID: session.ID, Generation: 1, OutputHeadID: head.ID, RequestFingerprint: "request-key", Status: "completed", Model: "test-model", SystemHash: "system", AssistantUUID: "pg-assistant-A", ReplayOutput: "回复 A", Usage: json.RawMessage(`{"input_tokens":80}`)}
	if err := SaveSessionTurn(turn); err != nil {
		t.Fatal(err)
	}
	// 旧 SQLite TEXT 列可以实际存为 BLOB；迁移也要能读取未加序列化标记时写入的记录。
	if err := db.Exec("UPDATE conversation_sessions SET history = CAST(history AS BLOB) WHERE id = ?", session.ID).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("UPDATE session_nodes SET message = CAST(message AS BLOB) WHERE session_id = ?", session.ID).Error; err != nil {
		t.Fatal(err)
	}
	if err := AddSessionEvent(&SessionEvent{SessionID: session.ID, Kind: "bind", ToAccountID: account.ID}); err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&SessionVersion{SessionID: session.ID, Generation: 0, AccountID: account.ID, ConversationUUID: "previous-chat"}).Error; err != nil {
		t.Fatal(err)
	}
	beforeSize, err := SessionStorageBytes()
	if err != nil || beforeSize <= 0 {
		t.Fatalf("SQLite 正文容量不正确：%d %v", beforeSize, err)
	}
	if err := CloseDB(); err != nil {
		t.Fatal(err)
	}
	if err := InitDB(); err == nil || !strings.Contains(err.Error(), "migrate-sqlite") {
		t.Fatalf("发现未导入的旧库时应阻止 PostgreSQL 网关启动：%v", err)
	}
	// PostgreSQL TEXT 拒绝 NUL；用真实的目标库约束触发中途失败，验证不能留下已导入的账号和密钥。
	setLogResponse := func(response string) {
		t.Helper()
		if err := initSQLite(); err != nil {
			t.Fatal(err)
		}
		err := db.Model(&APILog{}).Where("id = ?", 91).Update("response", response).Error
		if closeErr := CloseDB(); err != nil || closeErr != nil {
			t.Fatal(errors.Join(err, closeErr))
		}
	}
	setLogResponse("测试\x00响应")
	if _, err := ImportSQLite(ctx, config.DBPath()); err == nil || !strings.Contains(err.Error(), "迁移 api_logs") {
		t.Fatalf("预期调用日志导入失败：%v", err)
	}
	setLogResponse("测试响应")
	before, err := os.ReadFile(config.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	tables, err := ImportSQLite(ctx, config.DBPath())
	if err != nil || len(tables) != len(databaseModels()) {
		t.Fatalf("导入不完整：%v %v", tables, err)
	}
	after, err := os.ReadFile(config.DBPath())
	if err != nil || sha256.Sum256(before) != sha256.Sum256(after) {
		t.Fatal("导入修改了 SQLite 源文件", err)
	}
	if _, err := ImportSQLite(ctx, config.DBPath()); !errors.Is(err, errSQLiteAlreadyImported) {
		t.Fatalf("重复迁移不应覆盖目标：%v", err)
	}
	if err := InitDB(); err != nil {
		t.Fatal(err)
	}
	if other, closeOther, _, err := openPostgres(ctx); err == nil {
		_ = closeOther()
		t.Fatalf("不应允许第二个网关连接同一套表：%v", other != nil)
	}
	if ValidateAPIKey("disabled-test-key") || !ValidateAPIKey("enabled-test-key") || !APIKeyByValue("enabled-test-key").TrustedIdentity {
		t.Fatal("导入后密钥启停或可信身份变化")
	}
	if next, err := CreateAPIKey("迁移后新增", "after-import-key"); err != nil || next.ID != 121 {
		t.Fatalf("迁移后的序列不能重新使用被删除的旧 ID：%d %v", next.ID, err)
	}
	loaded := AccountByID(account.ID)
	if loaded == nil || loaded.EgressProxyID != 7 || loaded.Cookies["sessionKey"] != "temporary-test-value" || len(loaded.Models) != 1 {
		t.Fatal("账号、出口和 JSON 凭据未完整保留")
	}
	if log, ok := GetAPILog(91); !ok || string(log.Request) != string(request) || log.CreatedAt != "2026-11-21T09:15:01Z" {
		t.Fatal("历史调用日志未完整保留")
	}
	if afterSize, err := SessionStorageBytes(); err != nil || afterSize != beforeSize {
		t.Fatalf("两种数据库的正文容量应一致：SQLite=%d PostgreSQL=%d %v", beforeSize, afterSize, err)
	}
	stats, err := LoadUsage(0, -480, account.Email, "model", 0, 10)
	if err != nil || stats.Summary.TotalTokens != 100 || stats.Summary.CacheReadInputTokens != 40 || len(stats.Daily) != 1 || stats.Daily[0].Name != zoneTime.Add(8*time.Hour).Format("2006-01-02") {
		t.Fatalf("用量或按用户时区分日不正确：%+v %v", stats, err)
	}
	messages = append(messages, json.RawMessage(`{"role":"user","content":"B"}`))
	if id, ambiguous, err := FindInferredSession("pg-import-scope", messages, time.Now().UTC()); err != nil || ambiguous || id != session.ClientSessionID {
		t.Fatalf("转库后不能按已完成历史续接：%s %t %v", id, ambiguous, err)
	}
	if matched, err := FindMatchingTurns(session.ID, 1, messages, "system", "test-model"); err != nil || len(matched) != 1 || matched[0].AssistantUUID != "pg-assistant-A" || matched[0].OutputHeadID != head.ID {
		t.Fatalf("转库后父节点查找不正确：%+v %v", matched, err)
	}
	if history, err := LoadSessionHistory(session.ID, head.ID); err != nil || len(history) != 2 || !strings.Contains(string(history[1]), "reply-A") {
		t.Fatal("转库后不能读出父链正文", err)
	}
	if loadedTurn, err := FindSessionTurn(session.ID, 1, "request-key"); err != nil || loadedTurn == nil || string(loadedTurn.Usage) != `{"input_tokens":80}` {
		t.Fatal("转库后不能读出轮次的用量快照", err)
	}
	checkConcurrentSessionVersion(t, session.ID)
}

func TestPostgresOwnerLossDisablesOldPool(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	preparePostgresTest(t, ctx)
	old, closeOld, lost, err := openPostgres(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer closeOld()
	ownerScope := os.Getenv("CLAUDE2API_DATABASE_URL")
	conn, err := pgx.Connect(ctx, ownerScope)
	if err != nil {
		t.Fatal("无法连接 PostgreSQL 测试 schema")
	}
	defer conn.Close(ctx)
	var stopped bool
	// 只终止当前隔离测试 schema 的独占连接，保留查询池模拟独占连接单独中断。
	err = conn.QueryRow(ctx, `SELECT pg_terminate_backend(pid, 3000) FROM pg_locks
		WHERE locktype = 'advisory' AND database = (SELECT oid FROM pg_database WHERE datname = current_database())
		  AND classid::bigint = (hashtext('claude2api-owner')::bigint & 4294967295)
		  AND objid::bigint = (hashtext(current_schema())::bigint & 4294967295)
		  AND objsubid = 2 AND granted`).Scan(&stopped)
	if err != nil || !stopped {
		t.Fatalf("未能断开独占连接：%v", err)
	}
	select {
	case <-lost:
	case <-ctx.Done():
		t.Fatal("旧网关未发现独占连接失效")
	}
	if err := old.WithContext(ctx).Exec("SELECT 1").Error; !errors.Is(err, errPostgresOwnerLost) {
		t.Fatalf("旧查询连接不能在失去锁后继续执行：%v", err)
	}
	fresh, closeFresh, _, err := openPostgres(ctx)
	if err != nil {
		t.Fatalf("新网关未能重新取得独占锁：%v", err)
	}
	defer closeFresh()
	if err := fresh.WithContext(ctx).Exec("SELECT 1").Error; err != nil {
		t.Fatal(err)
	}
}

func preparePostgresTest(t *testing.T, ctx context.Context) {
	t.Helper()
	raw := os.Getenv("CLAUDE2API_TEST_POSTGRES_URL")
	if raw == "" {
		t.Skip("需要设置 CLAUDE2API_TEST_POSTGRES_URL 才运行 PostgreSQL 集成验证")
	}
	conn, err := pgx.Connect(ctx, raw)
	if err != nil {
		t.Fatal("无法连接 PostgreSQL 测试库，请检查测试环境")
	}
	name := "claude2api_test_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	identifier := pgx.Identifier{name}.Sanitize()
	if _, err := conn.Exec(ctx, "CREATE SCHEMA "+identifier); err != nil {
		_ = conn.Close(ctx)
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		defer conn.Close(cleanup)
		if _, err := conn.Exec(cleanup, "DROP SCHEMA "+identifier+" CASCADE"); err != nil {
			t.Error(err)
		}
	})
	parsed, err := url.Parse(raw)
	if err != nil {
		t.Fatal("PostgreSQL 测试连接必须是 URL")
	}
	values := parsed.Query()
	values.Set("search_path", name)
	parsed.RawQuery = values.Encode()
	t.Setenv("CLAUDE2API_DATABASE_URL", parsed.String())
	t.Setenv("CLAUDE2API_DATABASE_PASSWORD_FILE", "")
}

func checkConcurrentSessionVersion(t *testing.T, id uint) {
	t.Helper()
	row, err := SessionByID(id)
	if err != nil || row == nil {
		t.Fatal("找不到已迁移会话", err)
	}
	var wg sync.WaitGroup
	results := make(chan error, 2)
	for _, model := range []string{"model-a", "model-b"} {
		wg.Go(func() {
			candidate := *row
			candidate.Model = model
			results <- SaveSessionVersion(&candidate, row.Version)
		})
	}
	wg.Wait()
	close(results)
	committed, conflicts := 0, 0
	for err := range results {
		switch {
		case err == nil:
			committed++
		case errors.Is(err, ErrSessionVersionConflict):
			conflicts++
		default:
			t.Fatal(err)
		}
	}
	if committed != 1 || conflicts != 1 {
		t.Fatalf("两个并发保存不应覆盖彼此：成功=%d 冲突=%d", committed, conflicts)
	}
}

func TestImportMissingSQLiteSource(t *testing.T) {
	_, err := importSQLite(t.Context(), nil, filepath.Join(t.TempDir(), "missing.db"))
	if err == nil || !strings.Contains(err.Error(), "找不到") {
		t.Fatalf("不存在的源库必须拒绝，禁止自动创建空文件：%v", err)
	}
}
