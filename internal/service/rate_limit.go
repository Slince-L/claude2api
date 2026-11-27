package service

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const defaultRateLimitCooldown = 10 * time.Minute

// rateLimitUntil 根据429正文和 Retry-After 计算冷却截止时间；均未提供有效未来时间时返回十分钟后。
func rateLimitUntil(body []byte, retryAfter string, now time.Time) time.Time {
	until := explicitRateLimitReset(body, now)
	value := strings.TrimSpace(retryAfter)
	if seconds, err := strconv.ParseInt(value, 10, 64); err == nil && seconds > 0 && seconds <= int64((1<<63-1)/time.Second) {
		until = laterRateLimitReset(until, now.Add(time.Duration(seconds)*time.Second), now)
	} else if date, err := http.ParseTime(value); err == nil {
		until = laterRateLimitReset(until, date, now)
	}
	if until.IsZero() {
		return now.UTC().Add(defaultRateLimitCooldown)
	}
	return until
}

// explicitRateLimitReset 只提取上游明确给出的未来恢复时间，供实时429及旧冷却记录修复共用；没有有效值时返回零值。
func explicitRateLimitReset(body []byte, now time.Time) time.Time {
	root := rateLimitObject(body)
	if root == nil {
		return time.Time{}
	}
	payloads := []map[string]json.RawMessage{root, rateLimitObject(root["message_limit"])}
	upstream := rateLimitObject(root["error"])
	details := rateLimitObject(upstream["details"])
	payloads = append(payloads, rateLimitObject(details["message_limit"]))
	// 网页会把同一 message_limit 再编码进 error.message，单独解码，不能依赖错误文本截取。
	var message string
	if json.Unmarshal(upstream["message"], &message) == nil {
		embedded := rateLimitObject([]byte(message))
		payloads = append(payloads, embedded, rateLimitObject(embedded["message_limit"]))
	}
	var until time.Time
	for _, payload := range payloads {
		until = laterRateLimitReset(until, rateLimitUnix(payload["resetsAt"]), now)
		windows := rateLimitObject(payload["windows"])
		for _, raw := range windows {
			window := rateLimitObject(raw)
			var status string
			var utilization float64
			_ = json.Unmarshal(window["status"], &status)
			_ = json.Unmarshal(window["utilization"], &utilization)
			// 未耗尽的七天等窗口也带重置时间，不能据此把账号冻结整周。
			if status == "exceeded_limit" || utilization >= 1 {
				until = laterRateLimitReset(until, rateLimitUnix(window["resets_at"]), now)
			}
		}
		resolved := rateLimitObject(payload["resolved"])
		var status string
		_ = json.Unmarshal(resolved["status"], &status)
		limit := rateLimitObject(resolved["limit"])
		var active bool
		var reset string
		_ = json.Unmarshal(limit["is_active"], &active)
		_ = json.Unmarshal(limit["resets_at"], &reset)
		if active && (status == "exceeded" || status == "exceeded_limit") {
			if date, err := time.Parse(time.RFC3339Nano, reset); err == nil {
				until = laterRateLimitReset(until, date, now)
			}
		}
	}
	return until
}

// rateLimitObject 单独解析每层对象，某个可选字段类型变化时保留其他有效恢复信息。
func rateLimitObject(raw []byte) map[string]json.RawMessage {
	var object map[string]json.RawMessage
	_ = json.Unmarshal(raw, &object)
	return object
}

func rateLimitUnix(raw []byte) time.Time {
	var seconds int64
	if json.Unmarshal(raw, &seconds) != nil || seconds <= 0 {
		return time.Time{}
	}
	return time.Unix(seconds, 0).UTC()
}

func laterRateLimitReset(current, candidate, now time.Time) time.Time {
	if candidate.After(now) && candidate.After(current) {
		return candidate.UTC()
	}
	return current
}
