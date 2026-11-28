package service

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"claude2api/internal/config"
)

// 会话历史保留结构，图片正文只写磁盘一次，避免历史 Base64 在数据库中成倍增长。
func normalizeSessionHistory(raw json.RawMessage, images []string, scope string) ([]json.RawMessage, error) {
	var messages []map[string]any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&messages); err != nil {
		return nil, fmt.Errorf("会话消息格式不正确")
	}
	imageIndex := 0
	out := make([]json.RawMessage, 0, len(messages))
	for _, message := range messages {
		content := message["content"]
		if text, ok := content.(string); ok {
			content = []any{map[string]any{"type": "text", "text": text}}
		}
		if blocks, ok := content.([]any); ok {
			for _, item := range blocks {
				block, ok := item.(map[string]any)
				if !ok {
					continue
				}
				delete(block, "cache_control")
				if block["type"] != "image" {
					continue
				}
				if imageIndex >= len(images) {
					return nil, fmt.Errorf("图片与消息关联不完整，请重新发送图片")
				}
				bytes, err := base64.StdEncoding.DecodeString(images[imageIndex])
				imageIndex++
				if err != nil {
					return nil, fmt.Errorf("图片编码需要重新检查")
				}
				identity := hashSession([]byte(scope))[:16]
				digest := hashSession(bytes)
				ref := filepath.Join("attachments", identity, digest+".bin")
				if err := storeSessionAttachment(filepath.Join(config.DataDir(), ref), bytes); err != nil {
					return nil, err
				}
				block["source"] = map[string]any{"type": "local_reference", "path": filepath.ToSlash(ref), "sha256": digest}
			}
		}
		message["content"] = content
		encoded, err := json.Marshal(message)
		if err != nil {
			return nil, err
		}
		out = append(out, encoded)
	}
	return out, nil
}

var sessionAttachmentWriteMu sync.Mutex

func storeSessionAttachment(path string, data []byte) error {
	// 同一内容只写入和计量一次；文件写完整后才发布，避免并发续聊读取半截附件。
	sessionAttachmentWriteMu.Lock()
	defer sessionAttachmentWriteMu.Unlock()
	info, err := os.Stat(path)
	var previous int64
	if err == nil {
		previous = info.Size()
		if info.Mode().IsRegular() && previous == int64(len(data)) {
			return nil
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".upload-*.bin")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, writeErr := tmp.Write(data)
	if err := tmp.Close(); err != nil {
		return err
	}
	if writeErr != nil {
		return writeErr
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	sessionAttachmentGrowth.Add(max(0, int64(len(data))-previous))
	return nil
}

func hashSession(data []byte) string { sum := sha256.Sum256(data); return hex.EncodeToString(sum[:]) }

// 工具 ID 由协议层生成，历史比对只忽略块自身 ID，不改动工具参数里的业务 id。
func semanticMessage(raw json.RawMessage) string {
	var message map[string]any
	if json.Unmarshal(raw, &message) != nil {
		return string(raw)
	}
	if text, ok := message["content"].(string); ok {
		message["content"] = []any{map[string]any{"type": "text", "text": text}}
	}
	if blocks, ok := message["content"].([]any); ok {
		for _, item := range blocks {
			if b, ok := item.(map[string]any); ok {
				// Claude Code 随轮次移动缓存提示，不应因此重建会话；工具参数里的同名业务字段保留。
				delete(b, "cache_control")
				switch b["type"] {
				case "tool_use":
					delete(b, "id")
				case "tool_result":
					delete(b, "tool_use_id")
				}
			}
		}
	}
	encoded, _ := json.Marshal(message)
	return string(encoded)
}

func historyPrefix(history, incoming []json.RawMessage) bool {
	if len(history) > len(incoming) {
		return false
	}
	for i := range history {
		if semanticMessage(history[i]) != semanticMessage(incoming[i]) {
			return false
		}
	}
	return true
}

func historyImages(messages []json.RawMessage) ([]string, error) {
	var images []string
	for _, raw := range messages {
		var message map[string]any
		_ = json.Unmarshal(raw, &message)
		blocks, _ := message["content"].([]any)
		for _, item := range blocks {
			b, ok := item.(map[string]any)
			if !ok || b["type"] != "image" {
				continue
			}
			source, _ := b["source"].(map[string]any)
			ref, _ := source["path"].(string)
			if !strings.HasPrefix(ref, "attachments/") || strings.Contains(ref, "..") {
				return nil, fmt.Errorf("图片引用需要恢复")
			}
			bytes, err := os.ReadFile(filepath.Join(config.DataDir(), filepath.FromSlash(ref)))
			if err != nil {
				return nil, fmt.Errorf("历史图片不可读取，请重新上传")
			}
			images = append(images, base64.StdEncoding.EncodeToString(bytes))
		}
	}
	return images, nil
}

func marshalHistory(messages []json.RawMessage) json.RawMessage {
	raw, _ := json.Marshal(messages)
	return raw
}
