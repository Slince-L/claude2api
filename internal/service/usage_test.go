package service

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"claude2api/internal/repository"
	"claude2api/internal/utils"
)

func TestUsageMeteringDoesNotDependOnDeltaChunks(t *testing.T) {
	for _, split := range []bool{false, true} {
		var source strings.Builder
		writeEvent := func(event any) {
			encoded, err := json.Marshal(event)
			if err != nil {
				t.Fatal(err)
			}
			source.WriteString("data: " + string(encoded) + "\n\n")
		}
		writeEvent(map[string]any{"type": "message_start", "message": map[string]any{"model": "test-model"}})
		blocks := []struct {
			deltaType string
			field     string
			parts     []string
		}{
			{"text_delta", "text", []string{"中文abcdefgh"}},
			{"thinking_delta", "thinking", []string{"思考"}},
			{"input_json_delta", "partial_json", []string{`{"x":1}`}},
		}
		if split {
			blocks[0].parts = []string{"中", "文abc", "defgh"}
			blocks[1].parts = []string{"思", "考"}
			blocks[2].parts = []string{`{"x":`, `1}`}
		}
		for _, block := range blocks {
			for _, part := range block.parts {
				writeEvent(map[string]any{"type": "content_block_delta", "delta": map[string]any{"type": block.deltaType, block.field: part}})
			}
			writeEvent(map[string]any{"type": "content_block_stop"})
		}
		writeEvent(map[string]any{"type": "message_stop"})
		record := &repository.UsageRecord{CreatedAt: time.Now().UTC()}
		stream := CaptureAccountUsage(io.NopCloser(strings.NewReader(source.String())), record, 17)
		if _, err := io.ReadAll(stream); err != nil {
			t.Fatal(err)
		}
		if err := stream.Close(); err != nil {
			t.Fatal(err)
		}
		// 文本 6、工具参数 2、思考 3；不能逐分片取整，也不能重复统计参数。
		if !record.Success || record.InputTokens != 17 || record.OutputTokens != 8 || record.ThinkingTokens != 3 {
			t.Fatalf("split=%v 计量与分片有关或内容遗漏：%+v", split, record)
		}
	}
}

func TestCapturedCompletionUsage(t *testing.T) {
	body, err := os.ReadFile("testdata/completion.sse")
	if err != nil {
		t.Fatal(err)
	}
	for _, complete := range []bool{true, false} {
		input := body
		if !complete {
			input = body[:bytes.Index(body, []byte("event: message_stop"))]
		}
		record := &repository.UsageRecord{CreatedAt: time.Now().UTC()}
		stream := CaptureAccountUsage(io.NopCloser(iotest.OneByteReader(bytes.NewReader(input))), record, 7)
		output, err := io.ReadAll(stream)
		if err != nil {
			t.Fatal(err)
		}
		if err := stream.Close(); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(input, output) {
			t.Fatal("采集改变了对话流")
		}
		if record.InputTokens != 7 || record.OutputTokens != utils.EstimateTokens("17 × 23 = **391**") || record.ThinkingTokens != 0 || record.Model != "claude-sonnet-4-6" || record.Success != complete {
			t.Fatalf("采集结果不符合真实样本，complete=%v record=%+v", complete, record)
		}
	}
}

// Close 返回后采集 goroutine 必须已经结束，调用方读取 record 才不会与它竞争。
func TestUsageStreamCloseWaitsForCollector(t *testing.T) {
	body, err := os.ReadFile("testdata/completion.sse")
	if err != nil {
		t.Fatal(err)
	}
	record := &repository.UsageRecord{CreatedAt: time.Now().UTC()}
	stream := CaptureAccountUsage(io.NopCloser(bytes.NewReader(body)), record, 11)
	if _, err := io.ReadAll(stream); err != nil {
		t.Fatal(err)
	}
	if err := stream.Close(); err != nil {
		t.Fatal(err)
	}
	if record.InputTokens != 11 || record.OutputTokens == 0 || !record.Success {
		t.Fatalf("Close 返回时采集尚未完成: %+v", record)
	}
	// 显式关闭与 defer 关闭并存时，重复关闭也要安全。
	if err := stream.Close(); err != nil {
		t.Fatalf("重复关闭失败: %v", err)
	}
}
