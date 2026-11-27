package service

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"claude2api/internal/config"
	"claude2api/internal/repository"
)

const sessionCapacityInterval = time.Minute

var sessionAttachmentGrowth atomic.Int64

var sessionCapacity = struct {
	refreshMu sync.Mutex
	mu        sync.Mutex
	root      string
	measured  int64
	baseline  int64
	reserved  int64
}{}

func storageGrowth() int64 {
	return repository.SessionStorageGrowth() + sessionAttachmentGrowth.Load()
}

func refreshSessionCapacity(ctx context.Context, force bool) error {
	sessionCapacity.refreshMu.Lock()
	defer sessionCapacity.refreshMu.Unlock()
	root := config.DataDir()
	sessionCapacity.mu.Lock()
	ready := sessionCapacity.root == root
	sessionCapacity.mu.Unlock()
	if ready && !force {
		return nil
	}
	// 校准开始后的增量保守地计入下一窗口，不会因并发写入而被覆盖掉。
	baseline := storageGrowth()
	measured, err := repository.SessionStorageBytesContext(ctx)
	if err != nil {
		return err
	}
	attachments := filepath.Join(root, "attachments")
	err = filepath.WalkDir(attachments, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if entry.Type().IsRegular() && strings.HasSuffix(path, ".bin") {
			info, err := entry.Info()
			if err != nil && !os.IsNotExist(err) {
				return err
			}
			if info != nil {
				measured += info.Size()
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("校准会话附件容量失败: %w", err)
	}
	sessionCapacity.mu.Lock()
	sessionCapacity.root, sessionCapacity.measured, sessionCapacity.baseline = root, measured, baseline
	sessionCapacity.mu.Unlock()
	return nil
}

func reserveSessionCapacity(ctx context.Context, additional int64) (func(), error) {
	if free, err := availableSessionDisk(config.DataDir()); err == nil && free < 1024*1024*1024 {
		return nil, fmt.Errorf("服务器剩余磁盘不足 1GB，请先释放空间")
	}
	// 启动时已完成校准。仅在测试或启动校准失败后补一次，正常请求不查询历史表。
	sessionCapacity.mu.Lock()
	ready := sessionCapacity.root == config.DataDir()
	sessionCapacity.mu.Unlock()
	if !ready {
		if err := refreshSessionCapacity(ctx, false); err != nil {
			return nil, err
		}
	}
	limit := int64(config.Get().StorageLimitMB) * 1024 * 1024
	sessionCapacity.mu.Lock()
	used := sessionCapacity.measured + storageGrowth() - sessionCapacity.baseline
	if used+sessionCapacity.reserved+additional > limit {
		sessionCapacity.mu.Unlock()
		return nil, fmt.Errorf("会话存储接近容量限制，请清理过期会话或增加容量")
	}
	sessionCapacity.reserved += additional
	sessionCapacity.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			sessionCapacity.mu.Lock()
			sessionCapacity.reserved -= additional
			sessionCapacity.mu.Unlock()
		})
	}, nil
}
