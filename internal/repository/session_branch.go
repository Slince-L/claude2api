package repository

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"time"

	"gorm.io/gorm"
)

// SessionNode 保存一条规范消息及父链，共用前缀不会按每轮重复保存。
type SessionNode struct {
	ID        uint            `json:"id" gorm:"primaryKey"`
	SessionID uint            `json:"session_id" gorm:"uniqueIndex:idx_session_node_message;index;not null"`
	ParentID  uint            `json:"parent_id" gorm:"uniqueIndex:idx_session_node_message;not null"`
	Depth     int             `json:"depth"`
	Message   json.RawMessage `json:"-" gorm:"type:text"`
	Hash      string          `json:"hash" gorm:"uniqueIndex:idx_session_node_message;not null"`
	ChainHash string          `json:"chain_hash" gorm:"index"`
	CreatedAt time.Time       `json:"created_at"`
}

// SessionHistoryHead 是一条消息父链的边界；ID 为零表示根节点。
type SessionHistoryHead struct {
	ID        uint
	Depth     int
	ChainHash string
}

// SessionTurn 只保存本轮检查点和重放结果，不复制整段输入历史。
// 网页 UUID 必须结合 Generation 使用，不能跨账号迁移代数续接。
type SessionTurn struct {
	ID                 uint            `json:"id" gorm:"primaryKey"`
	SessionID          uint            `json:"session_id" gorm:"index:idx_session_turn_request;index:idx_session_turn_match;not null"`
	Generation         int             `json:"generation" gorm:"index:idx_session_turn_request;index:idx_session_turn_match;not null"`
	RequestFingerprint string          `json:"-" gorm:"index:idx_session_turn_request"`
	InputHeadID        uint            `json:"input_head_id"`
	InputDepth         int             `json:"input_depth"`
	InputChainHash     string          `json:"-"`
	OutputHeadID       uint            `json:"output_head_id"`
	OutputDepth        int             `json:"output_depth"`
	OutputChainHash    string          `json:"-" gorm:"index:idx_session_turn_match"`
	ParentUUID         string          `json:"parent_uuid"`
	HumanUUID          string          `json:"human_uuid"`
	AssistantUUID      string          `json:"assistant_uuid"`
	SystemHash         string          `json:"-"`
	Model              string          `json:"model"`
	Status             string          `json:"status" gorm:"index"`
	Detached           bool            `json:"detached" gorm:"not null;default:false"`
	PromptHash         string          `json:"-"`
	ReplayOutput       string          `json:"-" gorm:"type:text"`
	Usage              json.RawMessage `json:"-" gorm:"type:text"`
	StopReason         string          `json:"stop_reason"`
	LastError          string          `json:"last_error"`
	CreatedAt          time.Time       `json:"created_at"`
	UpdatedAt          time.Time       `json:"updated_at"`
}

// SaveSessionHistory 保存从根节点起的规范消息，返回最后节点；调用方负责业务语义归一化。
func SaveSessionHistory(sessionID uint, messages []json.RawMessage) (SessionHistoryHead, error) {
	return AppendSessionHistory(sessionID, 0, messages)
}

// AppendSessionHistory 在已存在父节点后保存新增消息，共同父链只写一次。
func AppendSessionHistory(sessionID, parentID uint, messages []json.RawMessage) (head SessionHistoryHead, err error) {
	if sessionID == 0 {
		return head, errors.New("缺少消息所属会话")
	}
	err = db.Transaction(func(tx *gorm.DB) error {
		if parentID != 0 {
			var parent SessionNode
			if err := tx.Where("id = ? AND session_id = ?", parentID, sessionID).First(&parent).Error; err != nil {
				return fmt.Errorf("读取消息父节点失败: %w", err)
			}
			head = SessionHistoryHead{ID: parent.ID, Depth: parent.Depth, ChainHash: parent.ChainHash}
		}
		for _, message := range messages {
			canonical, hash, err := sessionMessageHash(message)
			if err != nil {
				return err
			}
			node := SessionNode{SessionID: sessionID, ParentID: head.ID, Depth: head.Depth + 1, Message: canonical, Hash: hash, ChainHash: sessionDigest(head.ChainHash + ":" + hash)}
			if err := tx.Where("session_id = ? AND parent_id = ? AND hash = ?", sessionID, head.ID, hash).FirstOrCreate(&node).Error; err != nil {
				return err
			}
			head = SessionHistoryHead{ID: node.ID, Depth: node.Depth, ChainHash: node.ChainHash}
		}
		return nil
	})
	return head, err
}

// LoadSessionHistory 沿父链加载一个分支的规范消息，不读取其他分支。
func LoadSessionHistory(sessionID, headID uint) ([]json.RawMessage, error) {
	messages := []json.RawMessage{}
	for headID != 0 {
		var node SessionNode
		if err := db.Where("id = ? AND session_id = ?", headID, sessionID).First(&node).Error; err != nil {
			return nil, fmt.Errorf("读取分支历史失败: %w", err)
		}
		messages = append(messages, node.Message)
		headID = node.ParentID
	}
	for left, right := 0, len(messages)-1; left < right; left, right = left+1, right-1 {
		messages[left], messages[right] = messages[right], messages[left]
	}
	return messages, nil
}

// SaveSessionTurn 新建或更新轮次，并从同一会话的消息节点取得检查点摘要。
func SaveSessionTurn(turn *SessionTurn) error {
	if turn == nil || turn.SessionID == 0 || turn.Generation <= 0 {
		return errors.New("缺少轮次所属会话或绑定代数")
	}
	return db.Transaction(func(tx *gorm.DB) error {
		for _, boundary := range []struct {
			id    uint
			depth *int
			hash  *string
		}{{turn.InputHeadID, &turn.InputDepth, &turn.InputChainHash}, {turn.OutputHeadID, &turn.OutputDepth, &turn.OutputChainHash}} {
			*boundary.depth, *boundary.hash = 0, ""
			if boundary.id == 0 {
				continue
			}
			var node SessionNode
			if err := tx.Select("depth", "chain_hash").Where("id = ? AND session_id = ?", boundary.id, turn.SessionID).First(&node).Error; err != nil {
				return fmt.Errorf("轮次消息边界不存在: %w", err)
			}
			*boundary.depth, *boundary.hash = node.Depth, node.ChainHash
		}
		if turn.ID != 0 {
			var existing SessionTurn
			if err := tx.Select("id").Where("id = ? AND session_id = ? AND generation = ?", turn.ID, turn.SessionID, turn.Generation).First(&existing).Error; err != nil {
				return fmt.Errorf("轮次所属绑定不一致: %w", err)
			}
		}
		return tx.Save(turn).Error
	})
}

// FindSessionTurn 读取指定绑定代数中同指纹的最近轮次，状态由调用方决定重放或核对。
func FindSessionTurn(sessionID uint, generation int, fingerprint string) (*SessionTurn, error) {
	var turn SessionTurn
	err := db.Where("session_id = ? AND generation = ? AND request_fingerprint = ?", sessionID, generation, fingerprint).Order("id DESC").First(&turn).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	return &turn, err
}

// FindMatchingTurns 返回本轮历史前缀命中的已完成检查点，优先最长前缀但保留同长候选供调用方消歧。
func FindMatchingTurns(sessionID uint, generation int, messages []json.RawMessage, systemHash, model string) ([]SessionTurn, error) {
	prefixes := map[string]bool{}
	chain := ""
	for _, message := range messages {
		_, hash, err := sessionMessageHash(message)
		if err != nil {
			return nil, err
		}
		chain = sessionDigest(chain + ":" + hash)
		prefixes[chain] = true
	}
	var candidates []SessionTurn
	// 一条会话的检查点通常只有数百条；按会话及代数有界读取，避免为长历史拼接超长 SQL 参数列表。
	if err := db.Where("session_id = ? AND generation = ? AND status = ? AND detached = ? AND system_hash = ? AND model = ? AND output_depth <= ?", sessionID, generation, "completed", false, systemHash, model, len(messages)).Find(&candidates).Error; err != nil {
		return nil, err
	}
	matches := []SessionTurn{}
	for _, candidate := range candidates {
		if candidate.AssistantUUID != "" && prefixes[candidate.OutputChainHash] {
			matches = append(matches, candidate)
		}
	}
	sort.Slice(matches, func(i, j int) bool {
		if matches[i].OutputDepth == matches[j].OutputDepth {
			return matches[i].ID > matches[j].ID
		}
		return matches[i].OutputDepth > matches[j].OutputDepth
	})
	return matches, nil
}

// ListPendingSessionTurns 只读取当前绑定代数中尚需核对的轮次，拒绝与完成结果不混入。
func ListPendingSessionTurns(sessionID uint, generation int) ([]SessionTurn, error) {
	turns := []SessionTurn{}
	err := db.Where("session_id = ? AND generation = ? AND status IN ?", sessionID, generation, []string{"pending", "uncertain"}).Order("id ASC").Find(&turns).Error
	return turns, err
}

// CountSessionTurns 判断旧会话是否已经接管，不能因新代数没有记录而反复导入旧历史。
func CountSessionTurns(sessionID uint) (int64, error) {
	var count int64
	err := db.Model(&SessionTurn{}).Where("session_id = ?", sessionID).Count(&count).Error
	return count, err
}

// CountSessionCheckpoints 统计当前绑定可供续聊的不同输出边界，不把轮次数量当作分支数量。
func CountSessionCheckpoints(sessionID uint, generation int) (int64, error) {
	var count int64
	err := db.Model(&SessionTurn{}).Where("session_id = ? AND generation = ? AND status = ? AND detached = ? AND output_head_id <> 0 AND assistant_uuid <> ?", sessionID, generation, "completed", false, "").Distinct("output_head_id").Count(&count).Error
	return count, err
}

func sessionMessageHash(raw json.RawMessage) (json.RawMessage, string, error) {
	var message any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	// 工具参数可能包含超过 float64 精度的大整数，规范键序不能改写业务值。
	decoder.UseNumber()
	if err := decoder.Decode(&message); err != nil {
		return nil, "", fmt.Errorf("会话消息 JSON 需要检查: %w", err)
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return nil, "", errors.New("会话消息必须包含一个完整 JSON 值")
	}
	canonical, err := json.Marshal(message)
	if err != nil {
		return nil, "", err
	}
	return canonical, sessionDigest(string(canonical)), nil
}

func sessionDigest(text string) string {
	digest := sha256.Sum256([]byte(text))
	return hex.EncodeToString(digest[:])
}
