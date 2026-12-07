package prompt

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
)

// 净化扩展载荷：工具调用参数、思考字段、Anthropic thinking/tool_use 块。
//
// 为什么这三类不能直接喂句子级正则（契约 A3）：
//   - `tool_calls[].function.arguments` 是「被编码成字符串的 JSON」。删跨引号片段
//     会让对端 `json.Unmarshal` 失败；无变化时若无条件 `json.Marshal` 回写，
//     `<`、`>`、`&` 会被转义成 `\u003c` 等，字节层面全变——等于凭空制造 diff
//     与新的可疑特征。
//   - `reasoning_content` / `reasoning` / `thinking` 与 Anthropic `thinking` 块
//     是客户端注入的思考前缀，与 system 同源，不是用户正文。
//   - `tool_use.input` 是递归对象，字符串值里同样可能带身份句。
//
// 纪律不变：user/assistant 的正文 `content` 仍然不动（只洗 system/developer），
// 这是「不篡改用户输入」的产品口径。

// reasoningFieldNames 是消息级思考字段。三种命名都收：OpenAI 中转自定义
// （`reasoning_content`）、部分客户端（`reasoning`）、Anthropic 入站折算（`thinking`）。
var reasoningFieldNames = []string{"reasoning_content", "reasoning", "thinking"}

// sanitizeMessageExtras 清洗单条消息上与正文无关的扩展载荷，返回是否有改写。
//
// 与 role 无关：任何角色的 tool_calls 与思考字段都要洗——它们都不是用户
// 自己打的字，而是客户端/模型框架注入的形状。
func sanitizeMessageExtras(msg map[string]any, opts SanitizeOptions) bool {
	changed := false
	if sanitizeToolCalls(msg["tool_calls"], opts) {
		changed = true
	}
	for _, name := range reasoningFieldNames {
		if text, ok := msg[name].(string); ok {
			if next := SanitizeText(text, opts); next != text {
				msg[name] = next
				changed = true
			}
		}
	}
	if blocks, ok := msg["content"].([]any); ok {
		for _, raw := range blocks {
			block, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			typ, _ := block["type"].(string)
			switch typ {
			case "thinking":
				if text, ok := block["thinking"].(string); ok {
					if next := SanitizeText(text, opts); next != text {
						block["thinking"] = next
						changed = true
					}
				}
			case "tool_use":
				// input 是递归对象：只洗其中的字符串值，键名一律不动
				// （键名是工具参数契约，改了就是另一个调用）。
				if input, ok := block["input"]; ok {
					if next, ok := sanitizeJSONValue(input, opts); ok {
						block["input"] = next
						changed = true
					}
				}
			}
		}
	}
	return changed
}

// sanitizeToolCalls 清洗 OpenAI 形态的 `tool_calls[].function.arguments`。
func sanitizeToolCalls(raw any, opts SanitizeOptions) bool {
	calls, ok := raw.([]any)
	if !ok {
		return false
	}
	changed := false
	for _, item := range calls {
		call, ok := item.(map[string]any)
		if !ok {
			continue
		}
		fn, ok := call["function"].(map[string]any)
		if !ok {
			continue
		}
		switch args := fn["arguments"].(type) {
		case string:
			if next, ok := sanitizeArgumentJSON(args, opts); ok {
				fn["arguments"] = next
				changed = true
			}
		case map[string]any, []any:
			// 少数客户端把 arguments 直接发成对象（不合 OpenAI 规范但真实存在）：
			// 递归洗字符串值即可，不需要再编码一层。
			if next, ok := sanitizeJSONValue(args, opts); ok {
				fn["arguments"] = next
				changed = true
			}
		}
	}
	return changed
}

// sanitizeArgumentJSON 深洗「JSON 字符串」形态的 arguments。三种出口（契约 A3）：
//
//  1. 解析成功且没有任何字符串被改 → 原样返回原串，调用方保留原字节（不 Marshal）；
//  2. 解析成功且有改写 → Marshal 且 SetEscapeHTML(false)，保住 `<`、`>`、`&`
//     的原始编码，不让回写本身变成新指纹；
//  3. 解析失败（半截 JSON、非 JSON 自由文本）→ 退化为整串 SanitizeText。
//
// 解析必须走 Decoder + UseNumber：`Unmarshal` 到 `any` 会把所有数字收成 float64，
// 一旦发生改写重新 Marshal，大整数就掉精度（9007199254740993 → …992）、
// `1e6` 变成 `1000000`、`-0.0` 变成 `-0`。工具参数里的数值是语义而不是文本，
// 改一位就是工具调用行为变了，所以数字一律按 json.Number 原字面量透传。
func sanitizeArgumentJSON(raw string, opts SanitizeOptions) (string, bool) {
	if strings.TrimSpace(raw) == "" {
		return raw, false
	}
	var decoded any
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&decoded); err != nil {
		next := SanitizeText(raw, opts)
		return next, next != raw
	}
	// Unmarshal 要求整串是单个值；Decoder 只吃第一个值，尾部还有东西时必须按
	// 解析失败处理，否则回写会把尾部内容静默丢掉。
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		next := SanitizeText(raw, opts)
		return next, next != raw
	}
	next, changed := sanitizeJSONValue(decoded, opts)
	if !changed {
		return raw, false
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(next); err != nil {
		// 编码失败宁可放弃这次改写，也不能把工具参数弄坏——坏参数=工具调用失败。
		return raw, false
	}
	// Encoder 会追加一个换行；原 arguments 没有它，去掉以保持字节形态。
	return strings.TrimSuffix(buf.String(), "\n"), true
}

// sanitizeJSONValue 递归清洗 JSON 值里的字符串值，返回新值与是否改写。
//
// 判断「有没有变」用的是逐字符串比较（SanitizeText 无命中时返回同一串），
// 所以「无变化保留原值」不是靠重新编码碰运气，而是可证的。
func sanitizeJSONValue(v any, opts SanitizeOptions) (any, bool) {
	switch t := v.(type) {
	case string:
		if next := SanitizeText(t, opts); next != t {
			return next, true
		}
		return v, false
	case map[string]any:
		changed := false
		for k, val := range t {
			if next, ok := sanitizeJSONValue(val, opts); ok {
				t[k] = next
				changed = true
			}
		}
		return t, changed
	case []any:
		changed := false
		for i, val := range t {
			if next, ok := sanitizeJSONValue(val, opts); ok {
				t[i] = next
				changed = true
			}
		}
		return t, changed
	}
	return v, false
}
