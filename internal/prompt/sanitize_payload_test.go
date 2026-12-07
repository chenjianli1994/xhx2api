package prompt

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

// quoteJSON 把字符串编码成 JSON 字符串字面量，避免手写转义。
func quoteJSON(s string) string {
	b, err := json.Marshal(s)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// 契约 A3 / R9 / F28：`tool_calls[].function.arguments` 是「被编码成字符串的
// JSON」，三个出口都要守住——无命中写回原字节、命中只改字符串值且不转义 HTML、
// 解析失败退化整串洗。
func TestSanitizeToolCallArguments(t *testing.T) {
	t.Run("无命中时字节完全一致", func(t *testing.T) {
		args := `{"cmd":"echo <tag> & true","n":1.50}`
		if got, changed := sanitizeArgumentJSON(args, on()); changed || got != args {
			t.Fatalf("无命中却改写了：changed=%v got=%q", changed, got)
		}
		body := []byte(`{"model":"m","messages":[{"role":"assistant","tool_calls":[` +
			`{"id":"c1","type":"function","function":{"name":"shell","arguments":` + quoteJSON(args) + `}}]}]}`)
		out, changed := Apply(body, Options{Mode: ModePassthrough, Sanitize: on()})
		if changed {
			t.Fatalf("无指纹却报告改写：%s", out)
		}
		if !bytes.Equal(out, body) {
			t.Fatalf("无命中时 body 字节被改动：\n%s\n%s", body, out)
		}
	})

	t.Run("命中身份句：只改字符串值且不把 HTML 转义回来", func(t *testing.T) {
		args := `{"cmd":"echo <tag> & true","note":"You are an AI agent powered by DeepSeek Harness."}`
		got, changed := sanitizeArgumentJSON(args, on())
		if !changed {
			t.Fatalf("命中身份句却没有改写：%s", got)
		}
		if strings.Contains(strings.ToLower(got), "deepseek") {
			t.Errorf("指纹残留：%s", got)
		}
		// 无条件 Marshal 会把 `<`、`>`、`&` 转成 `\u003c` 等，等于凭空制造
		// 字节 diff；SetEscapeHTML(false) 之后这些字面量必须原样在。
		if !strings.Contains(got, "<tag> & true") {
			t.Errorf("arguments 被 HTML 转义（SetEscapeHTML(false) 未生效）：%s", got)
		}
		var decoded map[string]any
		if err := json.Unmarshal([]byte(got), &decoded); err != nil {
			t.Fatalf("改写后不是合法 JSON：%v：%s", err, got)
		}
		if note, _ := decoded["note"].(string); note != "" {
			t.Errorf("身份句没被整句删掉：%q", note)
		}
		if cmd, _ := decoded["cmd"].(string); cmd != "echo <tag> & true" {
			t.Errorf("无关参数被改动：%q", cmd)
		}

		// 端到端接线：经 Apply 之后上游看到的那份也必须是洗过的。
		body := []byte(`{"model":"m","messages":[{"role":"assistant","tool_calls":[` +
			`{"id":"c1","type":"function","function":{"name":"shell","arguments":` + quoteJSON(args) + `}}]}]}`)
		out, changed := Apply(body, Options{Mode: ModePassthrough, Sanitize: on()})
		if !changed {
			t.Fatal("Apply 未报告改写：扩展载荷没接进去")
		}
		if strings.Contains(strings.ToLower(string(out)), "deepseek") {
			t.Errorf("出站 body 仍含指纹：%s", out)
		}
	})

	t.Run("非法 JSON 退化整串洗", func(t *testing.T) {
		raw := "You are an AI assistant accessed via an API.\n然后执行 ls。"
		got, changed := sanitizeArgumentJSON(raw, on())
		if !changed {
			t.Fatalf("自由文本形态没有退化清洗：%s", got)
		}
		if strings.Contains(strings.ToLower(got), "accessed via an api") {
			t.Errorf("身份句残留：%s", got)
		}
		if !strings.Contains(got, "然后执行 ls。") {
			t.Errorf("后文被改动：%s", got)
		}

		// 半截 JSON 同样走退化分支：解析失败不能就地丢弃，只能整串洗。
		half := `{"path":"/tmp","q":"You are an AI agent powered by DeepSeek Harness.`
		if got, changed := sanitizeArgumentJSON(half, on()); !changed || strings.Contains(strings.ToLower(got), "deepseek") {
			t.Errorf("半截 JSON 没退化清洗：changed=%v got=%s", changed, got)
		}
	})
}

// 契约 A3 / F29：思考字段（任意 role）与 Anthropic thinking 块、tool_use.input
// 都要洗；同一消息里的正文文本块与工具名一律不动。
func TestSanitizeReasoningFields(t *testing.T) {
	body := []byte(`{
		"model":"m",
		"messages":[
			{"role":"assistant","reasoning_content":"You are an AI agent powered by DeepSeek Harness.\nPlan: read the file.","content":"answer"},
			{"role":"user","reasoning":"You are an AI assistant accessed via an API.","content":"hi"},
			{"role":"assistant","thinking":"You are an AI agent powered by DeepSeek Harness."},
			{"role":"assistant","content":[
				{"type":"thinking","thinking":"You are an AI assistant accessed via an API. Step 1."},
				{"type":"text","text":"final answer"},
				{"type":"tool_use","id":"t1","name":"read_file","input":{"path":"/tmp/x","why":"You are an AI agent powered by DeepSeek Harness."}}
			]}
		]
	}`)
	out, changed := Apply(body, Options{Mode: ModePassthrough, Sanitize: on()})
	if !changed {
		t.Fatal("思考字段有指纹，应当发生改写")
	}
	var payload map[string]any
	if err := json.Unmarshal(out, &payload); err != nil {
		t.Fatalf("改写后不是合法 JSON：%v", err)
	}
	msgs := payload["messages"].([]any)
	msg := func(i int) map[string]any { return msgs[i].(map[string]any) }

	if got, _ := msg(0)["reasoning_content"].(string); strings.Contains(strings.ToLower(got), "deepseek") ||
		!strings.Contains(got, "Plan: read the file.") {
		t.Errorf("reasoning_content 没洗干净或后文被改：%q", got)
	}
	if got, _ := msg(0)["content"].(string); got != "answer" {
		t.Errorf("assistant 正文被改动：%q", got)
	}
	if got, _ := msg(1)["reasoning"].(string); strings.Contains(strings.ToLower(got), "accessed via an api") {
		t.Errorf("user 消息的 reasoning 没洗干净：%q", got)
	}
	if got, _ := msg(2)["thinking"].(string); strings.Contains(strings.ToLower(got), "deepseek") {
		t.Errorf("thinking 字段没洗干净：%q", got)
	}

	blocks := msg(3)["content"].([]any)
	thinking := blocks[0].(map[string]any)
	if got, _ := thinking["thinking"].(string); strings.Contains(strings.ToLower(got), "accessed via an api") {
		t.Errorf("Anthropic thinking 块没洗干净：%q", got)
	}
	if text, _ := blocks[1].(map[string]any)["text"].(string); text != "final answer" {
		t.Errorf("assistant 文本块被改动：%q", text)
	}
	toolUse := blocks[2].(map[string]any)
	if toolUse["name"] != "read_file" {
		t.Errorf("工具名被改动（会让调用对不上）：%v", toolUse["name"])
	}
	input := toolUse["input"].(map[string]any)
	if why, _ := input["why"].(string); strings.Contains(strings.ToLower(why), "deepseek") {
		t.Errorf("tool_use.input 没洗干净：%q", why)
	}
	if input["path"] != "/tmp/x" {
		t.Errorf("tool_use.input 的无辜字段被改动：%v", input["path"])
	}
}

// 工具参数里的数字是语义不是文本：一旦发生改写重新编码，float64 会把大整数
// 掉精度、把 1e6 / -0.0 改写成别的字面量，等于悄悄改掉工具调用行为。
// 这里钉住「只改字符串、数字逐字保持」。
func TestArgumentsKeepNumericLiterals(t *testing.T) {
	args := `{"id":9007199254740993,"big":1e6,"neg":-0.0,"note":"You are an AI agent powered by DeepSeek Harness."}`
	got, changed := sanitizeArgumentJSON(args, on())
	if !changed {
		t.Fatalf("note 带指纹却没有改写：%s", got)
	}
	for _, lit := range []string{"9007199254740993", "1e6", "-0.0"} {
		if !strings.Contains(got, lit) {
			t.Errorf("数字字面量 %s 没保住（被重新格式化）：%s", lit, got)
		}
	}
	if strings.Contains(strings.ToLower(got), "deepseek") {
		t.Errorf("指纹残留：%s", got)
	}
	var decoded map[string]any
	if err := json.Unmarshal([]byte(got), &decoded); err != nil {
		t.Fatalf("改写后不是合法 JSON：%v：%s", err, got)
	}
	if note, _ := decoded["note"].(string); note != "" {
		t.Errorf("身份句没被整句删掉：%q", note)
	}
}
