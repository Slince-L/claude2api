package service

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"claude2api/internal/config"
	"claude2api/internal/repository"
)

func TestSessionCapacityReservesAndTracksCommittedGrowth(t *testing.T) {
	newSessionFlowFixture(t)
	config.Update(map[string]any{"session_storage_limit_mb": 1})
	ctx := t.Context()
	first, err := reserveSessionCapacity(ctx, 700*1024)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(first)
	if other, err := reserveSessionCapacity(ctx, 400*1024); err == nil {
		other()
		t.Fatal("两个并发预留不能共同越过容量")
	}
	first()
	first()
	session := &repository.ConversationSession{Scope: "test", UserID: "tester", ClientSessionID: "quota"}
	if err := repository.SaveSession(session); err != nil {
		t.Fatal(err)
	}
	message := json.RawMessage(`{"role":"user","content":"` + strings.Repeat("x", 700*1024) + `"}`)
	if _, err := repository.SaveSessionHistory(session.ID, []json.RawMessage{message}); err != nil {
		t.Fatal(err)
	}
	if other, err := reserveSessionCapacity(ctx, 400*1024); err == nil {
		other()
		t.Fatal("无需重新扫描，已提交的正文也应计入容量")
	}
	if err := repository.PurgeSessionPayload(session.ID); err != nil {
		t.Fatal(err)
	}
	if err := refreshSessionCapacity(ctx, true); err != nil {
		t.Fatal(err)
	}
	if other, err := reserveSessionCapacity(ctx, 400*1024); err != nil {
		t.Fatal("后台校准应回收已释放的历史空间", err)
	} else {
		other()
	}
}

func TestConcurrentSessionAttachmentPublish(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "attachment.bin")
	data := bytes.Repeat([]byte("完整附件"), 4096)
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	before := sessionAttachmentGrowth.Load()
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if err := storeSessionAttachment(path, data); err != nil {
				t.Error(err)
				return
			}
			if actual, err := os.ReadFile(path); err != nil || !bytes.Equal(actual, data) {
				t.Errorf("附件应在发布后完整可读：%v", err)
			}
		})
	}
	wg.Wait()
	if growth := sessionAttachmentGrowth.Load() - before; growth != int64(len(data)) {
		t.Fatalf("同一附件只能记一次容量：%d", growth)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
		t.Fatalf("不应留下临时附件：%v，%v", entries, err)
	}
}
