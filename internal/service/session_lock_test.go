package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"claude2api/internal/config"
)

// 独立请求占用账号时，持续会话必须能结束等待，不能拖住全局槽位。
func TestSessionAccountWaitCanCancel(t *testing.T) {
	account := &accountClient{}
	account.Lock()
	defer account.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	if err := lockSessionAccount(ctx, account); err == nil {
		account.Unlock()
		t.Fatal("已占用的账号锁不应被重复取得")
	}
}

func TestGenerationSlotsRespectConfig(t *testing.T) {
	previous := config.Get()
	config.Update(map[string]any{"session_concurrency": 2})
	t.Cleanup(func() { config.Update(map[string]any{"session_concurrency": previous.SessionConcurrency}) })
	slots := generationSlots{available: make(chan struct{})}
	releaseFirst, err := slots.acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	releaseSecond, err := slots.acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if release, err := slots.acquire(ctx); !errors.Is(err, context.DeadlineExceeded) || release != nil {
		t.Fatalf("满槽时应有界等待：%v", err)
	}
	releaseFirst()
	ctxNext, stop := context.WithTimeout(context.Background(), time.Second)
	defer stop()
	if release, err := slots.acquire(ctxNext); err != nil {
		t.Fatal("释放后应能立即占槽", err)
	} else {
		release()
	}
	releaseSecond()
}
