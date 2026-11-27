package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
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
var sessionAdmissions atomic.Int32
var sessionSlots = generationSlots{available: make(chan struct{})}

const InferredSessionPrefix = "implicit:"

type generationSlots struct {
	mu        sync.Mutex
	inUse     int
	available chan struct{}
}

func sessionLockKey(scope, userID, clientID string) string {
	key, _ := json.Marshal([3]string{scope, userID, clientID})
	return string(key)
}

// 不同账号可同时生成；取得账号锁之后才占用槽，避免同账号的等待堵住其他账号。
func (slots *generationSlots) acquire(ctx context.Context) (func(), error) {
	for {
		slots.mu.Lock()
		if err := ctx.Err(); err != nil {
			slots.mu.Unlock()
			return nil, err
		}
		limit := config.Get().SessionConcurrency
		if limit <= 0 {
			limit = config.DefaultSessionConcurrency
		}
		if slots.inUse < limit {
			slots.inUse++
			slots.mu.Unlock()
			return func() {
				slots.mu.Lock()
				slots.inUse--
				close(slots.available)
				slots.available = make(chan struct{})
				slots.mu.Unlock()
			}, nil
		}
		available := slots.available
		slots.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-available:
		}
	}
}

func admitSession(settings config.Settings) (func(), error) {
	concurrency := settings.SessionConcurrency
	if concurrency <= 0 {
		concurrency = config.DefaultSessionConcurrency
	}
	limit := int32(max(settings.SessionQueueLimit, 1) + concurrency)
	if sessionAdmissions.Add(1) > limit {
		sessionAdmissions.Add(-1)
		return nil, fmt.Errorf("请求排队已满，请稍后重试")
	}
	var once sync.Once
	return func() { once.Do(func() { sessionAdmissions.Add(-1) }) }, nil
}

// 同一逻辑会话串行；等待可取消，闲置锁不永久驻留内存。
func acquireSession(ctx context.Context, key string) (func(), error) {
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
		return nil, ctx.Err()
	}
	var once sync.Once
	return func() { once.Do(func() { <-gate.token; releaseRef() }) }, nil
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
