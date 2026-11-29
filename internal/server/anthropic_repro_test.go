package server

import (
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

// 复现 /v1/messages 流式缺 content_block：用 VM 上抓到的真实上游帧重放。
// 环境变量 ANTHROPIC_REPRO_FILE 指向抓包文件（OpenAI SSE 原文），缺省用内联样例。
func TestAnthropicStreamReasoning(t *testing.T) {
	raw := os.Getenv("ANTHROPIC_REPRO_RAW")
	if raw == "" {
		frames := []string{
			`data: {"choices":[{"delta":{"role":"assistant"},"finish_reason":null,"index":0}],"created":1794353073,"id":"32ae","model":"deepseek-v4-pro","object":"chat.completion.chunk","usage":null}`,
			`data: {"choices":[{"delta":{"reasoning_content":"We"},"finish_reason":null,"index":0}]}`,
			`data: {"choices":[{"delta":{"reasoning_content":" need"},"finish_reason":null,"index":0}]}`,
			`data: {"choices":[{"delta":{"content":"4"},"finish_reason":null,"index":0}]}`,
			`data: {"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":3}}`,
			`data: [DONE]`,
		}
		// 回归（2026-11-11 实测）：上游会把 ": heartbeat" 注释行与 data 行写进同一个
		// SSE 帧（单 \n 分隔）——整帧 json.Unmarshal 会失败导致 delta 全部被吞。
		raw = ": heartbeat\ndata: {\"choices\":[{\"delta\":{\"content\":\"4\",\"role\":\"assistant\"},\"finish_reason\":null,\"index\":0}]}\n\n" +
			strings.Join(frames, "\n\n") + "\n\n"
	}
	rec := httptest.NewRecorder()
	aw := newAnthropicWriter(rec, "cn:deepseek-v4-pro", true)
	aw.Write([]byte(raw))
	aw.finish()

	out := rec.Body.String()
	nEvents := strings.Count(out, "event: ")
	t.Logf("events=%d bytes=%d", nEvents, rec.Body.Len())
	for _, want := range []string{"message_start", "content_block_start", "thinking_delta", "text_delta", "message_delta", "message_stop"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q", want)
		}
	}
	if nEvents < 6 {
		t.Errorf("event 数异常: %d\nOUTPUT:\n%s", nEvents, out[:min(len(out), 2000)])
	}
}
