package adapter

import (
	"bytes"
	"container/list"
	"crypto/sha256"
	"encoding/json"
	"sync"
	"time"

	"claude2api/internal/repository"
	"claude2api/internal/service"
	"claude2api/internal/utils"
)

const (
	cacheMaxBreakpoints = 4
	cacheLookback       = 20
	cacheCapacity       = 16384
)

var simulatedPromptCache = newPromptCache(cacheCapacity)

type cachePrefix struct {
	digest [sha256.Size]byte
	tokens int
	ttl    time.Duration
}

type cachedPrefix struct {
	cachePrefix
	expires time.Time
}

type promptCache struct {
	mu       sync.Mutex
	entries  map[[sha256.Size]byte]*list.Element
	lru      list.List
	capacity int
}

func newPromptCache(capacity int) *promptCache {
	return &promptCache{entries: make(map[[sha256.Size]byte]*list.Element), capacity: capacity}
}

func meterPromptCache(model string, prompt service.Prompt, usage *repository.TextUsage) {
	if prompt.CacheScope == "" || prompt.Session == nil || prompt.Session.ClientID == "" || usage.InputTokens <= 0 {
		return
	}
	seed := []string{prompt.CacheScope, prompt.Session.ClientID, model}
	prefixes := buildCachePrefixes(seed, prompt.RawRequest)
	read, written := simulatedPromptCache.measure(prefixes, usage.InputTokens, time.Now())
	usage.CacheReadInputTokens = read
	usage.CacheCreationInputTokens = written
	if read+written > 0 {
		usage.CacheUsageSource = "simulated"
	}
}

// buildCachePrefixes 依据 Kiro 的断点思路，只为有 cache_control 的提示维护本地摘要。
// 计量从客户端原请求读取标记，和发送给网页的增量文本互不影响。
func buildCachePrefixes(seed []string, raw json.RawMessage) []cachePrefix {
	if !bytes.Contains(raw, []byte(`"cache_control"`)) {
		return nil
	}
	var request map[string]any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if decoder.Decode(&request) != nil {
		return nil
	}
	initial, _ := json.Marshal([]any{seed, request["tool_choice"], request["thinking"], request["output_config"]})
	digest := sha256.Sum256(initial)
	var prefixes []cachePrefix
	total, invalid := 0, false
	appendBlock := func(section, role string, value any) {
		if text, ok := value.(string); ok {
			value = map[string]any{"type": "text", "text": text}
		}
		block, ok := value.(map[string]any)
		if !ok {
			return
		}
		var ttl time.Duration
		if value, exists := block["cache_control"]; exists && value != nil {
			ttl = cacheTTL(value)
			invalid = invalid || ttl == 0
		}
		delete(block, "cache_control")
		if section == "tools" {
			total += utils.EstimateToolTokens(block)
		} else {
			total += utils.EstimateContentTokens(block)
		}
		encoded, _ := json.Marshal([]any{section, role, block})
		digest = sha256.Sum256(append(digest[:], encoded...))
		prefixes = append(prefixes, cachePrefix{digest: digest, tokens: total, ttl: ttl})
	}
	if tools, ok := request["tools"].([]any); ok {
		for _, tool := range tools {
			appendBlock("tools", "", tool)
		}
	}
	appendContent := func(section, role string, content any) {
		if blocks, ok := content.([]any); ok {
			for _, block := range blocks {
				appendBlock(section, role, block)
			}
		} else {
			appendBlock(section, role, content)
		}
	}
	appendContent("system", "", request["system"])
	if messages, ok := request["messages"].([]any); ok {
		for _, item := range messages {
			if message, ok := item.(map[string]any); ok {
				role, _ := message["role"].(string)
				appendContent("messages", role, message["content"])
			}
		}
	}
	if control := request["cache_control"]; control != nil && len(prefixes) > 0 {
		ttl := cacheTTL(control)
		last := &prefixes[len(prefixes)-1]
		if ttl == 0 || last.ttl != 0 && last.ttl != ttl {
			return nil
		}
		last.ttl = ttl
	}
	var previous time.Duration
	count := 0
	for _, prefix := range prefixes {
		if prefix.ttl > 0 {
			if previous != 0 && prefix.ttl > previous {
				return nil
			}
			count++
			previous = prefix.ttl
		}
	}
	if invalid || count == 0 || count > cacheMaxBreakpoints {
		return nil
	}
	return prefixes
}

func cacheTTL(value any) time.Duration {
	control, ok := value.(map[string]any)
	if !ok || control["type"] != "ephemeral" {
		return 0
	}
	switch control["ttl"] {
	case nil, "5m":
		return 5 * time.Minute
	case "1h":
		return time.Hour
	}
	return 0
}

func (cache *promptCache) measure(prefixes []cachePrefix, total int, now time.Time) (read, written int) {
	if len(prefixes) == 0 || total <= 0 {
		return 0, 0
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	covered := 0
	for i, prefix := range prefixes {
		if prefix.ttl == 0 {
			continue
		}
		covered = prefix.tokens
		for candidate := i; candidate >= max(0, i-cacheLookback+1); candidate-- {
			if hit := cache.entries[prefixes[candidate].digest]; hit != nil {
				entry := hit.Value.(cachedPrefix)
				if !entry.expires.After(now) {
					delete(cache.entries, entry.digest)
					cache.lru.Remove(hit)
					continue
				}
				entry.expires = now.Add(entry.ttl)
				hit.Value = entry
				cache.lru.MoveToFront(hit)
				read = max(read, entry.tokens)
				break
			}
		}
	}
	// 先查所有断点再写，避免把同一个请求刚写入的记录算作命中。
	for _, prefix := range prefixes {
		if prefix.ttl == 0 || prefix.tokens == 0 {
			continue
		}
		entry := cachedPrefix{cachePrefix: prefix, expires: now.Add(prefix.ttl)}
		if hit := cache.entries[prefix.digest]; hit != nil {
			hit.Value = entry
			cache.lru.MoveToFront(hit)
		} else {
			if cache.lru.Len() >= cache.capacity {
				last := cache.lru.Back()
				delete(cache.entries, last.Value.(cachedPrefix).digest)
				cache.lru.Remove(last)
			}
			cache.entries[prefix.digest] = cache.lru.PushFront(entry)
		}
	}
	return capSimulatedCacheUsage(total, covered, read)
}

func capSimulatedCacheUsage(total, covered, read int) (int, int) {
	const minNormalInput = 2
	// 优先缩减缓存创建量，创建量用完后再缩减缓存读取量。
	covered = min(covered, max(0, total-minNormalInput))
	read = min(read, covered)
	return read, covered - read
}
