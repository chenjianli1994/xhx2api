package server

import (
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/rsfree/xhx2api/internal/prompt"
)

// 一段真实的 dsh system 指纹：身份句 + Web GUI 段 + @ 路径提示 + 品牌词。
// 上游按「句式形状」判定非官方客户端，回 429（code 200109）或 400（11-128）。
const dshFingerprintSystem = "You are an AI agent powered by DeepSeek Harness. " +
	"You are interacting with the user through the DeepSeek-Harness Web GUI at http://127.0.0.1:3094. " +
	"Rules:\n" +
	" - Tokens prefixed with @ are paths the user explicitly referenced.\n" +
	" - Brand voice: DeepSeek Harness.\n" +
	" - Keep answers short."

// TestOutboundBodyCarriesNoClientFingerprint 守「出站请求里不带第三方客户端指纹」。
//
// 这是端到端断言：抓的是**上游实际收到的字节**，不是 SanitizeText 的单元行为。
// 只测 prompt 包的话，「Handler 没把清洗接进去」这种接线错误测不出来——
// 而那正是最危险的状态：以为修好了，指纹照旧往外发。
func TestOutboundBodyCarriesNoClientFingerprint(t *testing.T) {
	var mu sync.Mutex
	var raw string
	env := setupEnvWith(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		raw = string(b)
		mu.Unlock()
		sseChat("raccoon-8c4485", "ok")(w, r)
	}, func(c *Config) {
		c.PromptSanitize = prompt.SanitizeOptions{Enabled: true}
	}, "1001")

	resp := env.post(t, "/v1/chat/completions", map[string]any{
		"model": "raccoon-8c4485", "stream": true,
		"messages": []any{
			map[string]any{"role": "system", "content": dshFingerprintSystem},
			map[string]any{"role": "user", "content": "用户自己的话"},
		},
		"tools": []any{map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        "codegraph_explore",
				"description": "Indexed by DeepSeek-Harness; tokens prefixed with @ are file paths.",
				"parameters":  map[string]any{"type": "object", "properties": map[string]any{}},
			},
		}},
	})
	if resp.StatusCode != 200 {
		t.Fatalf("HTTP %d", resp.StatusCode)
	}
	_ = readSSE(t, resp)

	mu.Lock()
	body := raw
	mu.Unlock()

	lower := strings.ToLower(body)
	for _, bad := range []string{
		"deepseek", "deepseek-harness", "deepseek harness",
		"harness web gui", "tokens prefixed with @",
		"you are an ai agent powered by", "you are interacting with the user",
	} {
		if strings.Contains(lower, bad) {
			t.Fatalf("出站 body 仍含指纹 %q:\n%s", bad, body)
		}
	}
	// 清洗不能顺手把用户内容或工具名改掉：前者是语义，后者是调用契约。
	if !strings.Contains(body, "用户自己的话") {
		t.Fatalf("用户消息被改动:\n%s", body)
	}
	if !strings.Contains(body, "codegraph_explore") {
		t.Fatalf("工具名被改动:\n%s", body)
	}
}

// 显式关闭时必须一个字节都不改（排障时要能拿原始指纹去对上游行为）。
func TestOutboundBodyKeepsFingerprintWhenSanitizeOff(t *testing.T) {
	var mu sync.Mutex
	var raw string
	env := setupEnvWith(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		raw = string(b)
		mu.Unlock()
		sseChat("raccoon-8c4485", "ok")(w, r)
	}, func(c *Config) {
		c.PromptSanitize = prompt.SanitizeOptions{Enabled: false}
	}, "1001")

	resp := env.post(t, "/v1/chat/completions", map[string]any{
		"model": "raccoon-8c4485", "stream": true,
		"messages": []any{
			map[string]any{"role": "system", "content": dshFingerprintSystem},
			map[string]any{"role": "user", "content": "hi"},
		},
	})
	if resp.StatusCode != 200 {
		t.Fatalf("HTTP %d", resp.StatusCode)
	}
	_ = readSSE(t, resp)

	mu.Lock()
	defer mu.Unlock()
	if !strings.Contains(raw, "You are an AI agent powered by DeepSeek Harness") {
		t.Fatalf("关闭清洗后 system 被改动了:\n%s", raw)
	}
}
