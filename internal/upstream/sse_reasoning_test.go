package upstream

import (
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
)

// sseFrames 把 SSE 响应体拆成 data: 之后的载荷序列（末尾的 [DONE] 也在里面）。
func sseFrames(t *testing.T, body string) []string {
	t.Helper()
	out := []string{}
	for _, block := range strings.Split(body, "\n\n") {
		block = strings.TrimSpace(block)
		if block == "" {
			continue
		}
		if !strings.HasPrefix(block, "data:") {
			t.Fatalf("SSE 块缺少 data: 前缀：%q", block)
		}
		out = append(out, strings.TrimSpace(strings.TrimPrefix(block, "data:")))
	}
	return out
}

// decodeFrame 反序列化一帧 SSE 载荷。
func decodeFrame(t *testing.T, raw string) map[string]any {
	t.Helper()
	var frame map[string]any
	if err := json.Unmarshal([]byte(raw), &frame); err != nil {
		t.Fatalf("帧不是合法 JSON：%q（%v）", raw, err)
	}
	return frame
}

// firstChoice 取帧里的 choices[0]。
func firstChoice(t *testing.T, frame map[string]any) map[string]any {
	t.Helper()
	choices, _ := frame["choices"].([]any)
	if len(choices) == 0 {
		t.Fatalf("帧没有 choices：%v", frame)
	}
	choice, _ := choices[0].(map[string]any)
	if choice == nil {
		t.Fatalf("choices[0] 不是对象：%v", frame)
	}
	return choice
}

// frameDelta 取帧里的 choices[0].delta。
func frameDelta(t *testing.T, frame map[string]any) map[string]any {
	t.Helper()
	delta, _ := firstChoice(t, frame)["delta"].(map[string]any)
	return delta
}

// runStream 跑一次流式转换，返回录制器、data 载荷序列与返回错误。
func runStream(t *testing.T, sse string, promote bool) (*httptest.ResponseRecorder, []string, error) {
	t.Helper()
	w := httptest.NewRecorder()
	_, err := StreamWithErrorMode(w, strings.NewReader(sse), nil, "test-model", promote)
	return w, sseFrames(t, w.Body.String()), err
}

// reasoningSSE 构造「只发思考、正文为空」的上游流（终态由 finish 决定）。
func reasoningSSE(reasoning, finish string) string {
	chunk, _ := json.Marshal(map[string]any{
		"id": "chatcmpl-1", "object": "chat.completion.chunk", "created": 1,
		"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"reasoning_content": reasoning}}},
	})
	tail, _ := json.Marshal(map[string]any{
		"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": finish}},
	})
	return "data: " + string(chunk) + "\n\n" + "data: " + string(tail) + "\n\ndata: [DONE]\n\n"
}

// TestStreamPromoteReasoningBeforeFinish 守 B6 的帧序：
// 角色首帧 → 思考帧 → 补发正文帧 → finish 帧 → [DONE]，且 finish_reason 保持上游原值。
func TestStreamPromoteReasoningBeforeFinish(t *testing.T) {
	const reasoning = "先把条件列出来，再给出结论。"
	_, frames, err := runStream(t, reasoningSSE(reasoning, "length"), true)
	if err != nil {
		t.Fatalf("promote 模式不该报错：%v", err)
	}
	if len(frames) != 5 {
		t.Fatalf("帧序应为 角色/思考/补发/finish/[DONE] 共 5 帧，实际 %d 帧：%v", len(frames), frames)
	}

	role := decodeFrame(t, frames[0])
	if got := frameDelta(t, role)["role"]; got != "assistant" {
		t.Fatalf("首帧 delta.role 应为 assistant，实际 %v", got)
	}
	if got := frameDelta(t, role)["content"]; got != "" {
		t.Fatalf("首帧 delta.content 应为空，实际 %v", got)
	}

	if got := frameDelta(t, decodeFrame(t, frames[1]))["reasoning_content"]; got != reasoning {
		t.Fatalf("第二帧应转发思考原文，实际 %v", got)
	}

	promoted := decodeFrame(t, frames[2])
	delta := frameDelta(t, promoted)
	if got := delta["content"]; got != reasoning {
		t.Fatalf("补发帧 delta.content 应为思考原文，实际 %v", got)
	}
	if _, ok := delta["choices"]; ok {
		t.Fatalf("补发帧不许在 delta 里嵌 choices（send 收的是 delta map）：%v", delta)
	}
	if _, ok := firstChoice(t, promoted)["finish_reason"]; ok {
		t.Fatalf("补发帧不许带 finish_reason，否则客户端会提前认定流结束：%v", promoted)
	}

	final := decodeFrame(t, frames[3])
	if got := firstChoice(t, final)["finish_reason"]; got != "length" {
		t.Fatalf("finish_reason 必须保持上游原值 length，实际 %v", got)
	}
	if len(frameDelta(t, final)) != 0 {
		t.Fatalf("finish 帧的 delta 应为空对象，实际 %v", frameDelta(t, final))
	}

	if frames[4] != "[DONE]" {
		t.Fatalf("最后一帧应为 [DONE]，实际 %q", frames[4])
	}
}

// TestStreamPromoteOnStopFinishEmptyContent 守 R13：判据脱离 finish=="length"，
// stop 终态 + 正文空 + 有思考同样是病理性空回复，也要补发。
func TestStreamPromoteOnStopFinishEmptyContent(t *testing.T) {
	const reasoning = "结论是四十二。"
	_, frames, err := runStream(t, reasoningSSE(reasoning, "stop"), true)
	if err != nil {
		t.Fatalf("promote 模式不该报错：%v", err)
	}
	if len(frames) != 5 {
		t.Fatalf("帧序应为 5 帧，实际 %d 帧：%v", len(frames), frames)
	}
	if got := frameDelta(t, decodeFrame(t, frames[2]))["content"]; got != reasoning {
		t.Fatalf("stop 终态也应补发正文，实际 %v", got)
	}
	if got := firstChoice(t, decodeFrame(t, frames[3]))["finish_reason"]; got != "stop" {
		t.Fatalf("finish_reason 应为 stop，实际 %v", got)
	}
	if frames[4] != "[DONE]" {
		t.Fatalf("最后一帧应为 [DONE]，实际 %q", frames[4])
	}
}

// TestStreamPromoteEmptyReasoningKeepsError 守 R11：思考去标签后只剩空白，
// 不能拿空白冒充正文，仍要回落 reasoning_exhausted。
func TestStreamPromoteEmptyReasoningKeepsError(t *testing.T) {
	_, frames, err := runStream(t, reasoningSSE("<thinking>   </thinking>", "length"), true)
	if !errors.Is(err, ErrReasoningExhausted) {
		t.Fatalf("空思考应返回 ErrReasoningExhausted，实际 %v", err)
	}
	if len(frames) == 0 {
		t.Fatal("应至少写出角色帧与错误帧")
	}
	if frames[len(frames)-1] != "[DONE]" {
		t.Fatalf("错误帧之后应以 [DONE] 收尾，实际 %q", frames[len(frames)-1])
	}
	errorFrame := decodeFrame(t, frames[len(frames)-2])
	errObj, _ := errorFrame["error"].(map[string]any)
	if errObj == nil {
		t.Fatalf("倒数第二帧应为 error 帧，实际 %v", errorFrame)
	}
	if got := errObj["code"]; got != "reasoning_exhausted" {
		t.Fatalf("错误码应为 reasoning_exhausted，实际 %v", got)
	}
	for _, raw := range frames[:len(frames)-2] {
		if raw == "[DONE]" {
			continue
		}
		if got, _ := frameDelta(t, decodeFrame(t, raw))["content"].(string); strings.TrimSpace(got) != "" {
			t.Fatalf("不该补发空白正文，实际帧 %q", raw)
		}
	}
}

// TestStreamReasoningFallbackError 守 F24：error 模式下保持既有的
// reasoning_exhausted 错误帧，不补发正文。
func TestStreamReasoningFallbackError(t *testing.T) {
	const reasoning = "想了很多但一个字都没写。"
	_, frames, err := runStream(t, reasoningSSE(reasoning, "length"), false)
	if !errors.Is(err, ErrReasoningExhausted) {
		t.Fatalf("error 模式应返回 ErrReasoningExhausted，实际 %v", err)
	}
	if len(frames) != 4 {
		t.Fatalf("帧序应为 角色/思考/错误/[DONE] 共 4 帧，实际 %d 帧：%v", len(frames), frames)
	}
	if frames[3] != "[DONE]" {
		t.Fatalf("最后一帧应为 [DONE]，实际 %q", frames[3])
	}
	errObj, _ := decodeFrame(t, frames[2])["error"].(map[string]any)
	if errObj == nil {
		t.Fatalf("第三帧应为 error 帧，实际 %q", frames[2])
	}
	if got := errObj["code"]; got != "reasoning_exhausted" {
		t.Fatalf("错误码应为 reasoning_exhausted，实际 %v", got)
	}
	// 只查角色帧与思考帧：错误帧没有 choices，不能拿去取 delta。
	for _, raw := range frames[:2] {
		if got := frameDelta(t, decodeFrame(t, raw))["content"]; got != nil && got != "" {
			t.Fatalf("error 模式不许补发正文，实际帧 %q", raw)
		}
	}
}

// TestPromoteReasoningMessage 守 B6-7：非流式就地改写只动 content，不动 finish_reason。
func TestPromoteReasoningMessage(t *testing.T) {
	obj := map[string]any{
		"choices": []any{map[string]any{
			"index":         0,
			"finish_reason": "length",
			"message": map[string]any{
				"role": "assistant", "content": "",
				"reasoning_content": "<thinking>算下来是 42</thinking>",
			},
		}},
	}
	if !PromoteReasoningMessage(obj) {
		t.Fatal("正文为空且有思考时应发生改写")
	}
	choice := firstChoice(t, obj)
	if got := choice["finish_reason"]; got != "length" {
		t.Fatalf("finish_reason 不许改写，实际 %v", got)
	}
	msg, _ := choice["message"].(map[string]any)
	if got := msg["content"]; got != "算下来是 42" {
		t.Fatalf("content 应为去标签后的思考原文，实际 %v", got)
	}

	// 正文已有内容：不改写。
	kept := map[string]any{"choices": []any{map[string]any{
		"message": map[string]any{"content": "正经回答", "reasoning_content": "思考"},
	}}}
	if PromoteReasoningMessage(kept) {
		t.Fatal("正文非空时不该改写")
	}

	// 思考只有空白：不改写（不能拿空白冒充正文）。
	blank := map[string]any{"choices": []any{map[string]any{
		"message": map[string]any{"content": "", "reasoning_content": "   "},
	}}}
	if PromoteReasoningMessage(blank) {
		t.Fatal("思考为纯空白时不该改写")
	}
}

// TestEmptyContentWithReasoning 守终审 blocker 3：非流式「空正文 + 有思考」的
// 判据不许绑 finish_reason。stop 与 length 一样是空回复，工具调用不算。
func TestEmptyContentWithReasoning(t *testing.T) {
	mk := func(finish string, msg map[string]any) map[string]any {
		choice := map[string]any{"index": 0, "message": msg}
		if finish != "" {
			choice["finish_reason"] = finish
		}
		return map[string]any{"choices": []any{choice}}
	}

	cases := []struct {
		name string
		obj  map[string]any
		want bool
	}{
		{
			name: "length 空正文有思考",
			obj:  mk("length", map[string]any{"role": "assistant", "content": "", "reasoning_content": "想了很久"}),
			want: true,
		},
		{
			name: "stop 空正文有思考",
			obj:  mk("stop", map[string]any{"role": "assistant", "content": "", "reasoning_content": "<thinking>想了很久</thinking>"}),
			want: true,
		},
		{
			name: "有正文",
			obj:  mk("stop", map[string]any{"role": "assistant", "content": "正经回答", "reasoning_content": "想了很久"}),
			want: false,
		},
		{
			name: "有 tools",
			obj: mk("tool_calls", map[string]any{"role": "assistant", "content": "",
				"reasoning_content": "想了很久",
				"tool_calls":        []any{map[string]any{"id": "call_1", "type": "function"}}}),
			want: false,
		},
	}
	for _, tc := range cases {
		if got := EmptyContentWithReasoning(tc.obj); got != tc.want {
			t.Fatalf("%s：want %v，got %v", tc.name, tc.want, got)
		}
	}
}
