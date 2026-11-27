package service

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"claude2api/internal/config"
	"claude2api/internal/repository"
)

// 启动时只恢复未确认状态；过期清理由单个有界任务执行。
func StartSessionMaintenance() {
	if err := repository.RecoverPendingSessions(); err != nil {
		slog.Error("[会话] 恢复在途状态未完成", "err", err)
	}
	go func() {
		timer := time.NewTicker(10 * time.Minute)
		defer timer.Stop()
		for range timer.C {
			if err := cleanupSessions(); err != nil {
				slog.Warn("[会话] 清理稍后重试", "err", err)
			}
		}
	}()
}

func checkSessionCapacity(additional int64) error {
	stored, err := repository.SessionStorageBytes()
	if err != nil {
		return err
	}
	root := filepath.Join(config.DataDir(), "attachments")
	_ = filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err == nil && !entry.IsDir() {
			if info, e := entry.Info(); e == nil {
				stored += info.Size()
			}
		}
		return nil
	})
	if stored+additional > int64(config.Get().StorageLimitMB)*1024*1024 {
		return fmt.Errorf("会话存储接近容量限制，请清理过期会话或增加容量")
	}
	if free, err := availableSessionDisk(config.DataDir()); err == nil && free < 1024*1024*1024 {
		return fmt.Errorf("服务器剩余磁盘不足 1GB，请先释放空间")
	}
	return nil
}

func cleanupSessions() error {
	expired, err := repository.ListExpiredSessions(time.Now().UTC(), 10)
	if err != nil {
		return err
	}
	for _, session := range expired {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		release, err := acquireSession(ctx, session.Scope+":"+session.UserID+":"+session.ClientSessionID)
		cancel()
		if err != nil {
			continue
		}
		current, err := repository.SessionByID(session.ID)
		if err != nil || current == nil || current.State == "pending" || current.ExpiresAt.After(time.Now()) {
			release()
			continue
		}
		current.State = "expired"
		if err = repository.SaveSessionVersion(current, current.Version); err != nil {
			release()
			continue
		}
		versions, _ := repository.ListSessionVersions(current.ID)
		discarded, _ := repository.ListDiscardedSessionChats(current.ID)
		versions = append(versions, discarded...)
		versions = append(versions, repository.SessionVersion{AccountID: current.AccountID, ConversationUUID: current.ConversationUUID, OrgUUID: current.OrgUUID})
		if current.CandidateConversationUUID != "" {
			versions = append(versions, repository.SessionVersion{AccountID: current.CandidateAccountID, OrgUUID: current.CandidateOrgUUID, ConversationUUID: current.CandidateConversationUUID})
		}
		for _, version := range versions {
			for _, account := range repository.LoadAccounts() {
				if account.ID != version.AccountID || version.ConversationUUID == "" || version.OrgUUID == "" || !AccountUsable(&account) {
					continue
				}
				lease := clientFor(&account, config.Get().Proxy)
				if !lease.TryLock() {
					continue
				}
				if _, prepareErr := prepareAccountClient(lease, &account, config.Get().Proxy, "", version.OrgUUID); prepareErr != nil {
					lease.Unlock()
					continue
				}
				deleteCtx, stop := context.WithTimeout(context.Background(), 15*time.Second)
				lease.ClaudeAI.requestContext = deleteCtx
				if deleteErr := lease.ClaudeAI.DeleteConversation(version.ConversationUUID); upstreamRateLimit(deleteErr) != nil {
					if saveErr := coolAccount(&account, lease, deleteErr); saveErr != nil {
						slog.Error("[账号冷却] 清理限流暂未保存", "err", saveErr)
					}
				}
				stop()
				lease.Unlock()
			}
		}
		_ = repository.PurgeSessionPayload(current.ID)
		_ = repository.AddSessionEvent(&repository.SessionEvent{SessionID: current.ID, Kind: "expired", Reason: "空闲保留期已到，本地恢复资料已释放；网页清理按账号可用性尝试"})
		release()
	}
	refs := map[string]bool{}
	err = repository.WalkActiveSessionHistories(func(raw json.RawMessage) error {
		var value any
		if json.Unmarshal(raw, &value) != nil {
			return nil
		}
		var visit func(any)
		visit = func(item any) {
			switch v := item.(type) {
			case map[string]any:
				if v["type"] == "local_reference" {
					if path, ok := v["path"].(string); ok {
						refs[path] = true
					}
				}
				for _, child := range v {
					visit(child)
				}
			case []any:
				for _, child := range v {
					visit(child)
				}
			}
		}
		visit(value)
		return nil
	})
	if err != nil {
		return err
	}
	base := config.DataDir()
	_ = filepath.WalkDir(filepath.Join(base, "attachments"), func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return nil
		}
		ref, _ := filepath.Rel(base, path)
		info, e := entry.Info()
		if e == nil && !refs[filepath.ToSlash(ref)] && time.Since(info.ModTime()) > 10*time.Minute && strings.HasSuffix(path, ".bin") {
			return os.Remove(path)
		}
		return nil
	})
	return nil
}
