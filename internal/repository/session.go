package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ErrSessionVersionConflict 表示另一个操作已经修改会话，旧轮次不能覆盖新状态。
var ErrSessionVersionConflict = errors.New("会话版本已经变化，请重新读取后再提交")

var sessionStorageGrowth atomic.Int64

// SessionStorageGrowth 是进程内已提交的正文增量。释放空间和覆盖写入由后台全量校准。
func SessionStorageGrowth() int64 {
	return sessionStorageGrowth.Load()
}

// ConversationSession 保存逻辑会话的当前绑定和恢复资料；正文不会通过管理列表输出。
type ConversationSession struct {
	ID                        uint            `json:"id" gorm:"primaryKey"`
	Scope                     string          `json:"scope" gorm:"uniqueIndex:idx_session_identity;not null"`
	UserID                    string          `json:"user_id" gorm:"uniqueIndex:idx_session_identity;not null"`
	LastAPIKeyID              string          `json:"last_api_key_id,omitempty"`
	ClientSessionID           string          `json:"client_session_id" gorm:"uniqueIndex:idx_session_identity;not null"`
	InferenceScope            string          `json:"-" gorm:"index"`
	Generation                int             `json:"generation" gorm:"not null;default:1"`
	Version                   uint64          `json:"version" gorm:"not null;default:1"`
	Model                     string          `json:"model"`
	ConfigHash                string          `json:"config_hash"`
	AccountID                 uint            `json:"account_id" gorm:"index"`
	AccountEmail              string          `json:"account_email"`
	OrgUUID                   string          `json:"org_uuid"`
	ConversationUUID          string          `json:"conversation_uuid"`
	ParentUUID                string          `json:"parent_uuid"`
	CandidateAccountID        uint            `json:"candidate_account_id,omitempty"`
	CandidateOrgUUID          string          `json:"candidate_org_uuid,omitempty"`
	CandidateConversationUUID string          `json:"candidate_conversation_uuid,omitempty"`
	CandidateGeneration       int             `json:"candidate_generation,omitempty"`
	CandidateReason           string          `json:"candidate_reason,omitempty"`
	CandidateReady            bool            `json:"candidate_ready,omitempty"`
	History                   json.RawMessage `json:"-" gorm:"type:text;serializer:json"`
	PendingHistory            json.RawMessage `json:"-" gorm:"type:text;serializer:json"`
	LastAssistant             json.RawMessage `json:"-" gorm:"type:text;serializer:json"`
	LastResponse              json.RawMessage `json:"-" gorm:"type:text;serializer:json"`
	LastFingerprint           string          `json:"-"`
	PendingFingerprint        string          `json:"-"`
	State                     string          `json:"state" gorm:"index;not null;default:active"`
	LastError                 string          `json:"last_error,omitempty"`
	MigrationCount            int             `json:"migration_count" gorm:"not null;default:0"`
	LastUsedAt                time.Time       `json:"last_used_at" gorm:"index"`
	ExpiresAt                 time.Time       `json:"expires_at" gorm:"index"`
	CreatedAt                 time.Time       `json:"created_at"`
	UpdatedAt                 time.Time       `json:"updated_at"`
}

// Session 保留简短名称，供调度与后台调用。
type Session = ConversationSession

// SessionEvent 只保存会话操作元数据，不保存消息正文和账号凭据。
type SessionEvent struct {
	ID               uint      `json:"id" gorm:"primaryKey"`
	SessionID        uint      `json:"session_id" gorm:"index;not null"`
	Generation       int       `json:"generation"`
	Kind             string    `json:"kind"`
	Reason           string    `json:"reason"`
	FromAccountID    uint      `json:"from_account_id,omitempty"`
	ToAccountID      uint      `json:"to_account_id,omitempty"`
	OrgUUID          string    `json:"org_uuid,omitempty"`
	ConversationUUID string    `json:"conversation_uuid,omitempty"`
	CreatedAt        time.Time `json:"created_at" gorm:"index"`
}

// SessionVersion 保存被替换的网页绑定，便于迁移追踪及后续网页清理。
type SessionVersion struct {
	ID               uint      `json:"id" gorm:"primaryKey"`
	SessionID        uint      `json:"session_id" gorm:"uniqueIndex:idx_session_generation;not null"`
	Generation       int       `json:"generation" gorm:"uniqueIndex:idx_session_generation;not null"`
	AccountID        uint      `json:"account_id"`
	OrgUUID          string    `json:"org_uuid"`
	ConversationUUID string    `json:"conversation_uuid"`
	ParentUUID       string    `json:"parent_uuid"`
	Model            string    `json:"model"`
	CreatedAt        time.Time `json:"created_at"`
}

// FindSession 按可信网关、用户和客户端会话查询；未建立绑定时返回 nil。
func FindSession(scope, userID, clientSessionID string) (*ConversationSession, error) {
	var session ConversationSession
	err := db.Where("scope = ? AND user_id = ? AND client_session_id = ?", scope, userID, clientSessionID).First(&session).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	return &session, err
}

// SessionByID 读取当前绑定及恢复资料，返回结果仍隐藏 JSON 正文字段。
func SessionByID(id uint) (*ConversationSession, error) {
	var session ConversationSession
	err := db.First(&session, id).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	return &session, err
}

// SaveSession 保存会话；调用者须已持有本会话锁，网络请求不得放进数据库事务。
func SaveSession(session *ConversationSession) error {
	if session == nil {
		return errors.New("缺少需要保存的会话")
	}
	return saveSession(session, nil)
}

// SaveSessionVersion 使用预期版本提交，防止后台操作或旧请求覆盖最新会话。
func SaveSessionVersion(session *ConversationSession, expected uint64) error {
	if session == nil || session.ID == 0 {
		return errors.New("会话尚未建立，不能提交已有版本")
	}
	return saveSession(session, &expected)
}

func saveSession(session *ConversationSession, expected *uint64) error {
	var growth int64
	err := db.Transaction(func(tx *gorm.DB) error {
		return saveSessionTx(tx, session, expected, &growth)
	})
	if err == nil {
		sessionStorageGrowth.Add(growth)
	}
	return err
}

func (session *ConversationSession) payloadSize() int64 {
	return int64(len(session.History) + len(session.PendingHistory) + len(session.LastAssistant) + len(session.LastResponse))
}

func saveSessionTx(tx *gorm.DB, session *ConversationSession, expected *uint64, growth *int64) error {
	if session.ID == 0 {
		if session.Generation <= 0 {
			session.Generation = 1
		}
		if session.Version == 0 {
			session.Version = 1
		}
		if session.State == "" {
			session.State = "active"
		}
		*growth = session.payloadSize()
		return tx.Create(session).Error
	}
	var previous ConversationSession
	if err := lockRowForUpdate(tx).First(&previous, session.ID).Error; err != nil {
		return err
	}
	if expected != nil && previous.Version != *expected {
		return ErrSessionVersionConflict
	}
	if session.Generation > previous.Generation && previous.ConversationUUID != "" {
		version := SessionVersion{SessionID: previous.ID, Generation: previous.Generation, AccountID: previous.AccountID, OrgUUID: previous.OrgUUID, ConversationUUID: previous.ConversationUUID, ParentUUID: previous.ParentUUID, Model: previous.Model}
		if err := tx.Where("session_id = ? AND generation = ?", previous.ID, previous.Generation).FirstOrCreate(&version).Error; err != nil {
			return err
		}
	}
	session.Version = previous.Version + 1
	*growth = max(0, session.payloadSize()-previous.payloadSize())
	return tx.Save(session).Error
}

// ListSessions 仅加载列表元数据，避免把历史正文放进管理页和内存。
func ListSessions(limit int) ([]ConversationSession, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	result := []ConversationSession{}
	err := db.Omit("History", "PendingHistory", "LastAssistant", "LastResponse").Order("last_used_at DESC, id DESC").Limit(limit).Find(&result).Error
	return result, err
}

// AddSessionEvent 记录一条后台可见事件。
func AddSessionEvent(event *SessionEvent) error {
	if event == nil || event.SessionID == 0 {
		return errors.New("缺少事件所属会话")
	}
	return db.Create(event).Error
}

// ListSessionEvents 返回指定会话最近的操作记录。
func ListSessionEvents(sessionID uint, limit int) ([]SessionEvent, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	result := []SessionEvent{}
	err := db.Where("session_id = ?", sessionID).Order("id DESC").Limit(limit).Find(&result).Error
	return result, err
}

// MarkSessionReset 保留恢复资料，将会话标记为下轮重建。
func MarkSessionReset(id uint, reason string) error {
	return setSessionState(id, "needs_rebuild", "reset", reason)
}

// CloseSession 结束当前绑定，仍保留历史供审计及保留期内恢复。
func CloseSession(id uint, reason string) error {
	return setSessionState(id, "closed", "closed", reason)
}

func setSessionState(id uint, state, kind, reason string) error {
	return db.Transaction(func(tx *gorm.DB) error {
		var session ConversationSession
		if err := lockRowForUpdate(tx).First(&session, id).Error; err != nil {
			return err
		}
		if err := tx.Model(&session).Updates(map[string]any{"state": state, "last_error": reason, "version": session.Version + 1}).Error; err != nil {
			return err
		}
		return tx.Create(&SessionEvent{SessionID: id, Generation: session.Generation, Kind: kind, Reason: reason, FromAccountID: session.AccountID, ConversationUUID: session.ConversationUUID}).Error
	})
}

// CountActiveByAccount 统计仍可能续接的绑定，不把关闭和过期会话算作活跃。
func CountActiveByAccount(accountID uint) (int64, error) {
	var count int64
	err := db.Model(&ConversationSession{}).Where("account_id = ? AND state NOT IN ? AND expires_at > ?", accountID, []string{"closed", "expired"}, time.Now().UTC()).Count(&count).Error
	return count, err
}

// ListExpiredSessions 供有界清理任务读取候选，进行中的轮次不会被列入。
func ListExpiredSessions(now time.Time, limit int) ([]ConversationSession, error) {
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	result := []ConversationSession{}
	err := db.Where("expires_at <= ? AND state NOT IN ?", now, []string{"pending", "expired"}).Order("expires_at ASC").Limit(limit).Find(&result).Error
	return result, err
}

// PurgeSessionPayload 清除已到期的正文，保留有限绑定元数据供网页删除重试。
func PurgeSessionPayload(id uint) error {
	return db.Transaction(func(tx *gorm.DB) error {
		result := tx.Model(&ConversationSession{}).Where("id = ? AND state <> ?", id, "pending").Updates(map[string]any{
			"state": "expired", "history": nil, "pending_history": nil, "last_assistant": nil, "last_response": nil,
			"last_fingerprint": "", "pending_fingerprint": "",
			"candidate_account_id": 0, "candidate_conversation_uuid": "", "candidate_generation": 0,
			"candidate_reason": "", "candidate_ready": false, "candidate_org_uuid": "",
		})
		if result.Error != nil || result.RowsAffected == 0 {
			return result.Error
		}
		// 轮次只保留在恢复期内，避免清空旧字段后分支正文和重放结果仍留在新表中。
		if err := tx.Where("session_id = ?", id).Delete(&SessionTurn{}).Error; err != nil {
			return err
		}
		return tx.Where("session_id = ?", id).Delete(&SessionNode{}).Error
	})
}

// RecoverPendingSessions 在服务启动时把未确认的轮次转为不确定，不能盲目重发。
func RecoverPendingSessions() error {
	return db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&ConversationSession{}).Where("state = ?", "pending").Updates(map[string]any{"state": "uncertain", "last_error": "服务重启时上一轮尚未确认完成"}).Error; err != nil {
			return err
		}
		return tx.Model(&SessionTurn{}).Where("status = ?", "pending").Updates(map[string]any{"status": "uncertain", "last_error": "服务重启时上一轮尚未确认完成"}).Error
	})
}

func lockRowForUpdate(tx *gorm.DB) *gorm.DB {
	if tx.Dialector.Name() == "postgres" {
		return tx.Clauses(clause.Locking{Strength: "UPDATE"})
	}
	return tx
}

// SessionStorageBytes 统计恢复正文占用，只用于启动和后台校准，不在逐轮请求中扫描。
func SessionStorageBytes() (int64, error) {
	return SessionStorageBytesContext(context.Background())
}

func SessionStorageBytesContext(ctx context.Context) (int64, error) {
	length := payloadLengthSQL
	query := `SELECT
		(SELECT COALESCE(SUM(` + length("history") + "+" + length("pending_history") + "+" + length("last_assistant") + "+" + length("last_response") + `), 0) FROM conversation_sessions) +
		(SELECT COALESCE(SUM(` + length("message") + `), 0) FROM session_nodes) +
		(SELECT COALESCE(SUM(` + length("replay_output") + "+" + length("usage") + `), 0) FROM session_turns)`
	var bytes int64
	if err := db.WithContext(ctx).Raw(query).Scan(&bytes).Error; err != nil {
		return 0, fmt.Errorf("统计会话存储失败: %w", err)
	}
	return bytes, nil
}

func payloadLengthSQL(column string) string {
	if DatabaseDriver() == "postgres" {
		return "COALESCE(octet_length(" + column + "), 0)"
	}
	return "COALESCE(length(CAST(" + column + " AS BLOB)), 0)"
}

// ListSessionVersions 读取历史网页绑定，供到期清理逐个处理。
func ListSessionVersions(sessionID uint) ([]SessionVersion, error) {
	result := []SessionVersion{}
	err := db.Where("session_id = ?", sessionID).Order("generation ASC").Find(&result).Error
	return result, err
}

// ListDiscardedSessionChats 从候选放弃事件读取待清理网页 chat，不额外建立一套绑定版本。
func ListDiscardedSessionChats(sessionID uint) ([]SessionVersion, error) {
	var events []SessionEvent
	err := db.Select("generation", "to_account_id", "org_uuid", "conversation_uuid", "created_at").Where("session_id = ? AND kind = ? AND to_account_id <> 0 AND conversation_uuid <> ?", sessionID, "candidate_discarded", "").Order("id ASC").Find(&events).Error
	if err != nil {
		return nil, err
	}
	result := []SessionVersion{}
	seen := map[string]bool{}
	for _, event := range events {
		identity := fmt.Sprintf("%d:%s", event.ToAccountID, event.ConversationUUID)
		if seen[identity] {
			continue
		}
		seen[identity] = true
		result = append(result, SessionVersion{SessionID: sessionID, Generation: event.Generation, AccountID: event.ToAccountID, OrgUUID: event.OrgUUID, ConversationUUID: event.ConversationUUID, CreatedAt: event.CreatedAt})
	}
	return result, nil
}

// WalkActiveSessionHistories 逐条读取尚未清理的恢复历史，供附件引用清理使用。
// 回调同步执行且不应再次访问数据库，避免单连接 SQLite 等待自身释放游标。
func WalkActiveSessionHistories(visit func(json.RawMessage) error) error {
	if err := walkLegacySessionHistories(visit); err != nil {
		return err
	}
	// 新节点按单条消息遍历；附件扫描递归处理JSON，不需要复制整条父链。
	rows, err := db.Table("session_nodes").Select("session_nodes.message").Joins("JOIN conversation_sessions ON conversation_sessions.id = session_nodes.session_id").Where("conversation_sessions.state <> ?", "expired").Rows()
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var message []byte
		if err := rows.Scan(&message); err != nil {
			return err
		}
		if len(message) > 0 {
			if err := visit(json.RawMessage(message)); err != nil {
				return err
			}
		}
	}
	return rows.Err()
}

func walkLegacySessionHistories(visit func(json.RawMessage) error) error {
	rows, err := db.Model(&ConversationSession{}).Select("history", "pending_history").Where("state <> ?", "expired").Rows()
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var history, pending []byte
		if err := rows.Scan(&history, &pending); err != nil {
			return err
		}
		for _, raw := range [][]byte{history, pending} {
			if len(raw) > 0 {
				if err := visit(json.RawMessage(raw)); err != nil {
					return err
				}
			}
		}
	}
	return rows.Err()
}
