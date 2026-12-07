// Package prompt 处理「是否用网关自有提示词替换 system」。
//
// 两种模式：
//
//	passthrough  原样透传（默认）。用户写什么上游就看到什么，最适合编码代理——
//	             它们对 system 的结构敏感，替换会让工具调用退化。
//	custom       用配置文件里的文本替换 system。上游对「非官方客户端」的识别
//	             有一部分来自 system 特征，替换成固定文案能降低被判定为
//	             批量代理的概率；代价是丢掉客户端自己的指令。
package prompt

import (
	"encoding/json"
	"os"
	"strings"
)

// Modes 支持的取值。
const (
	ModePassthrough = "passthrough"
	ModeCustom      = "custom"
)

// Options 是注入参数。
type Options struct {
	Mode string
	Text string
	// Sanitize 是出站指纹清洗。它与 Mode 正交：passthrough 下也能开，
	// 只动 system 与 tools[].description，不改用户消息。
	Sanitize SanitizeOptions
}

// Normalize 校验模式（未知值回落 passthrough，不阻断启动）。
func Normalize(mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case ModeCustom:
		return ModeCustom
	default:
		return ModePassthrough
	}
}

// LoadText 读提示词文件；file 为空时返回空串（custom 模式下等同于「删除 system」）。
func LoadText(file string) (string, error) {
	if strings.TrimSpace(file) == "" {
		return "", nil
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(raw)), nil
}

// Apply 按模式改写请求体里的 messages，并在开启时清洗出站指纹。
//
// 返回改写后的 body 与是否发生了改写。解析失败时原样返回（让上游去报 JSON 错，
// 网关不替它编错误信息）。
func Apply(body []byte, opts Options) ([]byte, bool) {
	mode := Normalize(opts.Mode)
	if mode != ModeCustom && !opts.Sanitize.Enabled {
		return body, false // 两件事都不做：零解析、零分配
	}
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		return body, false
	}
	changed := false
	if mode == ModeCustom {
		var ok bool
		payload, ok = applyCustom(payload, opts.Text)
		if ok {
			changed = true
		}
	}
	if opts.Sanitize.Enabled && sanitizePayload(payload, opts.Sanitize) {
		changed = true
	}
	if !changed {
		return body, false
	}
	next, err := json.Marshal(payload)
	if err != nil {
		return body, false
	}
	return next, true
}

// applyCustom 用固定文案替换 messages 里的全部 system。
func applyCustom(payload map[string]any, text string) (map[string]any, bool) {
	messages, ok := payload["messages"].([]any)
	if !ok {
		// Anthropic 入站的 system 是顶层字段；协议桥已经把它折算成 messages，
		// 走到这里说明是 Responses 入站或空对话——两种都不该动。
		return payload, false
	}
	out := make([]any, 0, len(messages)+1)
	if strings.TrimSpace(text) != "" {
		out = append(out, map[string]any{"role": "system", "content": text})
	}
	for _, raw := range messages {
		msg, ok := raw.(map[string]any)
		if !ok {
			out = append(out, raw)
			continue
		}
		if role, _ := msg["role"].(string); role == "system" {
			continue // custom 模式：客户端自己的 system 一律丢弃
		}
		out = append(out, msg)
	}
	payload["messages"] = out
	return payload, true
}

// sanitizePayload 清洗 system 消息与 tools[].description，返回是否有改写。
//
// 为什么不碰用户消息与工具名：前者是用户内容，改了就是篡改；后者参与客户端
// 与上游的工具名匹配，动一个字符工具调用就对不上（参考项目同口径）。
func sanitizePayload(payload map[string]any, opts SanitizeOptions) bool {
	changed := false
	if messages, ok := payload["messages"].([]any); ok {
		for _, raw := range messages {
			msg, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			// 正文只洗 system/developer：user/assistant 是用户内容，改了就是篡改
			//（契约 R10）。developer 是 system 的等价物，同属客户端注入。
			role, _ := msg["role"].(string)
			if role == "system" || role == "developer" {
				if next, ok := sanitizeContent(msg["content"], opts); ok {
					msg["content"] = next
					changed = true
				}
			}
			// 扩展载荷与 role 无关，见 sanitize_payload.go。
			if sanitizeMessageExtras(msg, opts) {
				changed = true
			}
		}
	}
	// Anthropic 入站的 system 是顶层字符串（协议桥通常已折算，这里兜一手）。
	if sys, ok := payload["system"].(string); ok {
		if next := SanitizeText(sys, opts); next != sys {
			payload["system"] = next
			changed = true
		}
	}
	if tools, ok := payload["tools"].([]any); ok {
		for _, raw := range tools {
			tool, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			// OpenAI 形状：{"type":"function","function":{"name","description"}}；
			// Anthropic 形状：{"name","description"}。两种都认，name 一律不动。
			if fn, ok := tool["function"].(map[string]any); ok {
				if desc, ok := fn["description"].(string); ok {
					if next := SanitizeText(desc, opts); next != desc {
						fn["description"] = next
						changed = true
					}
				}
				continue
			}
			if desc, ok := tool["description"].(string); ok {
				if next := SanitizeText(desc, opts); next != desc {
					tool["description"] = next
					changed = true
				}
			}
		}
	}
	return changed
}

// sanitizeContent 处理 content 的两种合法形态：字符串与文本块数组。
func sanitizeContent(content any, opts SanitizeOptions) (any, bool) {
	switch v := content.(type) {
	case string:
		if next := SanitizeText(v, opts); next != v {
			return next, true
		}
	case []any:
		changed := false
		for _, raw := range v {
			block, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			text, ok := block["text"].(string)
			if !ok {
				continue
			}
			if next := SanitizeText(text, opts); next != text {
				block["text"] = next
				changed = true
			}
		}
		if changed {
			return v, true
		}
	}
	return content, false
}
