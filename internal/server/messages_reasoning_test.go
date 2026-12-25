package server

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/rsfree/xhx2api/internal/upstream"
)

// TestAnthropicErrorMapping 守 F31：Anthropic 入口的 code → status 映射。
//
// 网关对 OpenAI 客户端回 502 + 具体 code 是有意的（那是「网关侧可操作失败」），
// 但 Anthropic 客户端只看状态与 type：502 会被当成上游故障无限重试。
// reasoning_exhausted 是请求侧参数问题（max_tokens 太小），必须落成 400。
func TestAnthropicErrorMapping(t *testing.T) {
	// 既有 5 条不能变：它们是 Anthropic 客户端分支行为的依据。
	cases := []struct {
		code string
		want int
	}{
		{"insufficient_quota", http.StatusTooManyRequests},
		{"rate_limit_exceeded", http.StatusTooManyRequests},
		{"account_session_expired", http.StatusUnauthorized},
		{"model_not_found", http.StatusBadRequest},
		{"model_hidden", http.StatusBadRequest},
		{"invalid_request", http.StatusBadRequest},
		// 新增：思考吃光额度。
		{"reasoning_exhausted", http.StatusBadRequest},
		// 未知 code 保留调用方的原状态（默认 502）。
		{"upstream_error", 0},
		{"", 0},
	}
	for _, tc := range cases {
		if got := anthropicStatusOfCode(tc.code); got != tc.want {
			t.Fatalf("code %q 应映射成 %d，实际 %d", tc.code, tc.want, got)
		}
	}

	// 端到端：同一个上游 fixture，OpenAI 入口回 502、Anthropic 入口回 400。
	env := setupEnvWith(t, sseReasoningOnly("raccoon-8c4485"), func(c *Config) {
		// 兜底切成 error：promote 时思考会被补成正文，就走不到映射这条链。
		c.Upstream.SetRequestOptions(upstream.RequestOptions{
			ReasoningFallback: upstream.ReasoningFallbackError,
		})
	}, "1001")

	resp := env.post(t, "/v1/messages", map[string]any{
		"model":      "raccoon-8c4485",
		"max_tokens": 1024,
		"messages":   []any{map[string]any{"role": "user", "content": "只回复两个字：收到"}},
	})
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("Anthropic 入口应当把 reasoning_exhausted 落成 400，实际 %d: %s", resp.StatusCode, raw)
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatalf("错误体不是 JSON: %v（%s）", err, raw)
	}
	if obj["type"] != "error" {
		t.Fatalf("Anthropic 错误体顶层应为 type=error: %v", obj)
	}
	errObj, ok := obj["error"].(map[string]any)
	if !ok {
		t.Fatalf("错误体缺 error 对象: %v", obj)
	}
	if errObj["type"] != "invalid_request_error" {
		t.Fatalf("400 应当映射成 invalid_request_error，实际 %v", errObj["type"])
	}
	msg, _ := errObj["message"].(string)
	if strings.Contains(msg, "想了很久很久") || strings.Contains(msg, "[reasoning") {
		t.Fatalf("Anthropic 错误体不得回显上游原文或业务码: %q", msg)
	}
}

// TestPromoteDoesNotDoubleInAnthropic 守 promote 兜底的呈现口径：
// 思考原文已经被写进 content（text 块）后，thinking 块不能把同一段文字再吐一遍。
// 否则 Claude Code 这类客户端会把同一段答案显示两次，而 Anthropic SDK 对没有
// signature 的 thinking 块本来就可能判非法——重复块只会放大这个风险。
func TestPromoteDoesNotDoubleInAnthropic(t *testing.T) {
	env := setupEnvWith(t, sseReasoningOnly("raccoon-8c4485"), func(c *Config) {
		c.Upstream.SetRequestOptions(upstream.RequestOptions{
			ReasoningFallback: upstream.ReasoningFallbackPromote,
		})
	}, "1001")

	resp := env.post(t, "/v1/messages", map[string]any{
		"model":      "raccoon-8c4485",
		"max_tokens": 1024,
		"messages":   []any{map[string]any{"role": "user", "content": "只回复两个字：收到"}},
	})
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("promote 后 Anthropic 入口应当 200，实际 %d: %s", resp.StatusCode, raw)
	}
	var out struct {
		Content []struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			Thinking string `json:"thinking"`
		} `json:"content"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("解析响应: %v（%s）", err, raw)
	}
	texts := 0
	for _, block := range out.Content {
		switch block.Type {
		case "thinking":
			t.Fatalf("promote 后不该再吐 thinking 块（与 text 重复）: %q", block.Thinking)
		case "text":
			texts++
			if strings.TrimSpace(block.Text) != "想了很久很久" {
				t.Fatalf("text 块应当是思考原文，实际 %q", block.Text)
			}
		}
	}
	if texts != 1 {
		t.Fatalf("应当只有一个 text 块，实际 %d（blocks=%d）", texts, len(out.Content))
	}
}

// TestStreamPromoteDoesNotDoubleInAnthropic 守流式侧的同一条口径：
// thinking_delta 已经吐过思考原文，promote 后上游再送 content 时不能再吐一遍
// text_delta。判据按「累积文本」比较，不是跳过第一个增量。
func TestStreamPromoteDoesNotDoubleInAnthropic(t *testing.T) {
	env := setupEnvWith(t, sseReasoningOnly("raccoon-8c4485"), func(c *Config) {
		c.Upstream.SetRequestOptions(upstream.RequestOptions{
			ReasoningFallback: upstream.ReasoningFallbackPromote,
		})
	}, "1001")

	resp := env.post(t, "/v1/messages", map[string]any{
		"model":      "raccoon-8c4485",
		"max_tokens": 1024,
		"stream":     true,
		"messages":   []any{map[string]any{"role": "user", "content": "只回复两个字：收到"}},
	})
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("流式 promote 应当 200，实际 %d: %s", resp.StatusCode, raw)
	}
	frames := readSSE(t, resp)
	var thinking, text strings.Builder
	for _, f := range frames {
		if f[0] != "content_block_delta" {
			continue
		}
		var payload map[string]any
		if json.Unmarshal([]byte(f[1]), &payload) != nil {
			continue
		}
		delta, _ := payload["delta"].(map[string]any)
		switch delta["type"] {
		case "thinking_delta":
			d, _ := delta["thinking"].(string)
			thinking.WriteString(d)
		case "text_delta":
			d, _ := delta["text"].(string)
			text.WriteString(d)
		}
	}
	if got := strings.TrimSpace(thinking.String()); got != "想了很久很久" {
		t.Fatalf("thinking_delta 应当完整吐出思考原文，实际 %q", got)
	}
	if got := strings.TrimSpace(text.String()); got != "" {
		t.Fatalf("promote 后不该再吐 text_delta 重复思考原文，实际 %q", got)
	}
}

// TestStreamPromoteResponsesNoDouble 守 Responses 流式侧的同一形态：
// response.reasoning_summary_text.delta 已经吐过思考原文，
// response.output_text.delta 不能再重复一遍。
func TestStreamPromoteResponsesNoDouble(t *testing.T) {
	env := setupEnvWith(t, sseReasoningOnly("raccoon-8c4485"), func(c *Config) {
		c.Upstream.SetRequestOptions(upstream.RequestOptions{
			ReasoningFallback: upstream.ReasoningFallbackPromote,
		})
	}, "1001")

	resp := env.post(t, "/v1/responses", map[string]any{
		"model":  "raccoon-8c4485",
		"input":  "只回复两个字：收到",
		"stream": true,
	})
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("流式 promote 应当 200，实际 %d: %s", resp.StatusCode, raw)
	}
	frames := readSSE(t, resp)
	var reason, text strings.Builder
	for _, f := range frames {
		var payload map[string]any
		if json.Unmarshal([]byte(f[1]), &payload) != nil {
			continue
		}
		d, _ := payload["delta"].(string)
		switch f[0] {
		case "response.reasoning_summary_text.delta":
			reason.WriteString(d)
		case "response.output_text.delta":
			text.WriteString(d)
		}
	}
	if got := strings.TrimSpace(reason.String()); got != "想了很久很久" {
		t.Fatalf("reasoning 增量应当完整吐出思考原文，实际 %q", got)
	}
	if got := strings.TrimSpace(text.String()); got != "" {
		t.Fatalf("promote 后不该再吐 output_text.delta 重复思考原文，实际 %q", got)
	}
}
