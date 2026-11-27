package service

import (
	"fmt"
	"net/http"
	"testing"
	"time"
)

// 采用线上429的两种包装形式，验证只等待耗尽窗口，并与 Retry-After 合并。
func TestRateLimitUntil(t *testing.T) {
	now := time.Date(2026, 11, 27, 9, 0, 0, 0, time.UTC)
	reset := now.Add(30 * time.Minute)
	window := fmt.Sprintf(`{"type":"exceeded_limit","resetsAt":%d,"windows":{"5h":{"status":"exceeded_limit","resets_at":%d,"utilization":1},"7d":{"status":"within_limit","resets_at":%d,"utilization":0.29}}}`, reset.Unix(), reset.Unix(), now.Add(5*24*time.Hour).Unix())
	cases := []struct {
		name       string
		body       string
		retryAfter string
		want       time.Time
	}{
		{"额度详情且七天未耗尽", fmt.Sprintf(`{"error":{"details":{"message_limit":%s}}}`, window), "120", reset},
		{"错误消息内嵌JSON", fmt.Sprintf(`{"error":{"message":%q}}`, window), "", reset},
		{"message_limit直接包装", fmt.Sprintf(`{"message_limit":%s}`, window), "", reset},
		{"两个耗尽窗口取最晚", fmt.Sprintf(`{"windows":{"5h":{"status":"exceeded_limit","resets_at":%d},"7d":{"utilization":1.01,"resets_at":%d}}}`, reset.Unix(), now.Add(time.Hour).Unix()), "", now.Add(time.Hour)},
		{"活动的已耗尽resolved", fmt.Sprintf(`{"resolved":{"status":"exceeded","limit":{"is_active":true,"resets_at":%q}}}`, reset.Format(time.RFC3339)), "", reset},
		{"RetryAfter秒数更晚", window, "3600", now.Add(time.Hour)},
		{"RetryAfter日期", `{}`, reset.Format(http.TimeFormat), reset},
		{"正常窗口不能作为阻塞", fmt.Sprintf(`{"windows":{"7d":{"status":"within_limit","utilization":0.2,"resets_at":%d}},"resolved":{"status":"ok","limit":{"is_active":true,"resets_at":%q}}}`, reset.Unix(), reset.Format(time.RFC3339)), "", now.Add(defaultRateLimitCooldown)},
		{"没有恢复时间冷却十分钟", `{"error":{"details":{"error_code":"credits_required"}}}`, "", now.Add(10 * time.Minute)},
		{"已过期或畸形时间不阻塞", fmt.Sprintf(`{"resetsAt":%d,"windows":{"5h":{"status":"exceeded_limit","resets_at":"暂未提供"}}}`, now.Add(-time.Minute).Unix()), "invalid", now.Add(defaultRateLimitCooldown)},
		{"单个字段畸形保留其他值", fmt.Sprintf(`{"resetsAt":"暂未提供","windows":{"5h":{"status":"exceeded_limit","resets_at":%d},"7d":false}}`, reset.Unix()), "", reset},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			if got := rateLimitUntil([]byte(test.body), test.retryAfter, now); !got.Equal(test.want) {
				t.Fatalf("冷却截止时间=%s，期望%s", got, test.want)
			}
		})
	}
	if got := explicitRateLimitReset([]byte(`{"resetsAt":null}`), now); !got.IsZero() {
		t.Fatalf("没有明确恢复时间时应返回零值，实际%s", got)
	}
}
