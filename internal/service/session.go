package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"claude2api/internal/config"
	"claude2api/internal/repository"
)

type sessionGate struct {
	token chan struct{}
	users int
}

var sessionGates = struct {
	sync.Mutex
	items map[string]*sessionGate
}{items: map[string]*sessionGate{}}
var sessionSlots = make(chan struct{}, 1)
var sessionQueue = make(chan struct{}, 128)

// 同一逻辑会话串行；等待可取消，闲置锁不永久驻留内存。
func acquireSession(ctx context.Context, key string) (func(), error) {
	limit := config.Get().SessionQueueLimit
	if limit <= 0 {
		limit = 8
	}
	if len(sessionQueue) >= limit {
		return nil, fmt.Errorf("请求排队已满，请稍后重试")
	}
	select {
	case sessionQueue <- struct{}{}:
	default:
		return nil, fmt.Errorf("请求排队已满，请稍后重试")
	}
	sessionGates.Lock()
	gate := sessionGates.items[key]
	if gate == nil {
		gate = &sessionGate{token: make(chan struct{}, 1)}
		sessionGates.items[key] = gate
	}
	gate.users++
	sessionGates.Unlock()
	releaseRef := func() {
		sessionGates.Lock()
		gate.users--
		if gate.users == 0 {
			delete(sessionGates.items, key)
		}
		sessionGates.Unlock()
	}
	select {
	case gate.token <- struct{}{}:
	case <-ctx.Done():
		releaseRef()
		<-sessionQueue
		return nil, ctx.Err()
	}
	var once sync.Once
	return func() { once.Do(func() { <-gate.token; releaseRef(); <-sessionQueue }) }, nil
}

type sessionReplay struct {
	Output string                 `json:"output"`
	Usage  repository.UsageRecord `json:"usage"`
}

func lockSessionAccount(ctx context.Context, account *accountClient) error {
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		if account.TryLock() {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func saveCurrentSession(session *repository.ConversationSession) error {
	if session.ID == 0 {
		return repository.SaveSession(session)
	}
	return repository.SaveSessionVersion(session, session.Version)
}

func pickSessionAccount(model string, excluded map[uint]bool) *repository.Account {
	count := len(repository.LoadAccounts())
	for i := 0; i < count; i++ {
		account := pickAPIAccount(model)
		if account != nil && !excluded[account.ID] {
			return account
		}
	}
	return nil
}

func markSessionAccountFailure(account *repository.Account, status int, err error) {
	message := err.Error()
	lower := strings.ToLower(message)
	repository.UpdateAccount(account.Email, func(a *repository.Account) {
		a.LastError = message
		a.Failures++
		if status == 401 || strings.Contains(lower, "account_session_invalid") || strings.Contains(lower, "http 401") {
			a.Status = "expired"
			return
		}
		until := time.Now().UTC().Add(30 * time.Second)
		if status == 429 {
			a.Status = "rate_limited"
			duration := time.Minute
			var upstream *CompletionError
			if errors.As(err, &upstream) && upstream.RetryAfterSeconds > 0 {
				duration = time.Duration(upstream.RetryAfterSeconds) * time.Second
			}
			until = time.Now().UTC().Add(duration)
		}
		a.CooldownUntil = &until
	})
}
